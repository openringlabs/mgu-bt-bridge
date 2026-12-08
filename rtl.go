package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

const (
	mfgCSR     uint16 = 0x000a
	mfgRealtek uint16 = 0x005d

	hciReadLocalVersion uint16 = 0x1001
	rtlOpReadROMVersion uint16 = 0xfc6d
	rtlOpDownload       uint16 = 0xfc20

	rtlROMLMP8761A uint16 = 0x8761
	rtlFragLen            = 252
)

var (
	rtlEpatchSignature    = []byte("Realtech")
	rtlExtensionSignature = []byte{0x51, 0x04, 0xfd, 0x77}
	rtlConfigMagic        = []byte{0x55, 0xab, 0x23, 0x87}
)

type LocalVersionInfo struct {
	HCIVer       uint8
	HCIRev       uint16
	LMPVer       uint8
	Manufacturer uint16
	LMPSubver    uint16
}

func (h *HCIManager) ReadLocalVersion() (LocalVersionInfo, error) {
	params, err := h.cmdSync(hciReadLocalVersion, nil)
	if err != nil {
		return LocalVersionInfo{}, err
	}
	// Command Complete returns status(1) + hci_ver(1) + hci_rev(2) + lmp_ver(1) + manufacturer(2) + lmp_subver(2)
	if len(params) < 9 {
		return LocalVersionInfo{}, fmt.Errorf("Read_Local_Version short response: %d bytes", len(params))
	}
	if params[0] != 0 {
		return LocalVersionInfo{}, fmt.Errorf("Read_Local_Version status=0x%02x", params[0])
	}
	return LocalVersionInfo{
		HCIVer:       params[1],
		HCIRev:       binary.LittleEndian.Uint16(params[2:4]),
		LMPVer:       params[4],
		Manufacturer: binary.LittleEndian.Uint16(params[5:7]),
		LMPSubver:    binary.LittleEndian.Uint16(params[7:9]),
	}, nil
}

func (h *HCIManager) ReadRealtekROMVersion() (uint8, error) {
	params, err := h.cmdSync(rtlOpReadROMVersion, nil)
	if err != nil {
		return 0, err
	}
	if len(params) < 2 {
		return 0, fmt.Errorf("RTL read ROM version short response: %d bytes", len(params))
	}
	if params[0] != 0 {
		return 0, fmt.Errorf("RTL read ROM version status=0x%02x", params[0])
	}
	return params[1], nil
}

// ParseRealtekEpatch parses a Realtek "Realtech" epatch container (.bin / .dat),
// extracts the patch entry matching chip_id == romVersion + 1, stamps the container
// fw_version into the trailing 4 bytes (matching Linux btrtl_parse_firmware), and
// optionally appends a validated Realtek config TLV blob.
func ParseRealtekEpatch(fwData []byte, romVersion uint8, cfgData []byte) ([]byte, uint32, uint8, error) {
	if len(fwData) < 14+4 || !bytes.Equal(fwData[:8], rtlEpatchSignature) {
		return nil, 0, 0, fmt.Errorf("invalid Realtek epatch header (len=%d)", len(fwData))
	}

	var projectID uint8
	foundProj := false
	if len(fwData) >= 14+4 && bytes.Equal(fwData[len(fwData)-4:], rtlExtensionSignature) {
		pos := len(fwData) - 4
		for pos > 14+2 {
			opcode := fwData[pos-1]
			if opcode == 0xff {
				break
			}
			length := int(fwData[pos-2])
			if pos-2-length < 14 {
				return nil, 0, 0, fmt.Errorf("truncated Realtek extension section at %d", pos)
			}
			if opcode == 0x00 && length == 1 {
				projectID = fwData[pos-3]
				foundProj = true
				break
			}
			pos -= length + 2
		}
	}

	fwVersion := binary.LittleEndian.Uint32(fwData[8:12])
	numPatches := int(binary.LittleEndian.Uint16(fwData[12:14]))
	tableEnd := 14 + numPatches*8
	if numPatches <= 0 || tableEnd > len(fwData) {
		return nil, 0, 0, fmt.Errorf("invalid patch count %d in epatch (len=%d)", numPatches, len(fwData))
	}

	targetChipID := uint16(romVersion) + 1
	patchLen := 0
	patchOff := 0
	matched := false
	for i := 0; i < numPatches; i++ {
		chipID := binary.LittleEndian.Uint16(fwData[14+2*i:])
		if chipID == targetChipID {
			patchLen = int(binary.LittleEndian.Uint16(fwData[14+2*numPatches+2*i:]))
			patchOff = int(binary.LittleEndian.Uint32(fwData[14+4*numPatches+4*i:]))
			matched = true
			break
		}
	}
	if !matched {
		return nil, 0, projectID, fmt.Errorf("no patch entry in epatch for chip_id=%d (romVersion=%d)", targetChipID, romVersion)
	}
	if patchLen < 4 || patchOff < tableEnd || patchOff > len(fwData) || patchLen > len(fwData)-patchOff {
		return nil, 0, projectID, fmt.Errorf("invalid patch bounds: off=%d len=%d file=%d", patchOff, patchLen, len(fwData))
	}

	if len(cfgData) > 0 {
		if len(cfgData) < 6 || !bytes.Equal(cfgData[:4], rtlConfigMagic) {
			return nil, 0, projectID, fmt.Errorf("invalid Realtek config magic/header (len=%d)", len(cfgData))
		}
		declaredLen := int(binary.LittleEndian.Uint16(cfgData[4:6]))
		if 6+declaredLen != len(cfgData) {
			return nil, 0, projectID, fmt.Errorf("Realtek config length mismatch: header=%d actual=%d", 6+declaredLen, len(cfgData))
		}
	}

	out := make([]byte, patchLen+len(cfgData))
	copy(out[:patchLen-4], fwData[patchOff:patchOff+patchLen-4])
	binary.LittleEndian.PutUint32(out[patchLen-4:patchLen], fwVersion)
	if len(cfgData) > 0 {
		copy(out[patchLen:], cfgData)
	}

	if !foundProj {
		projectID = 0xff
	}
	return out, fwVersion, projectID, nil
}

type rtlFragment struct {
	index byte
	data  []byte
}

// buildRealtekFragments splits an assembled firmware+config blob into <=252-byte
// 0xfc20 command payloads using Realtek's 1..0x7f index rollover and 0x80 end bit.
func buildRealtekFragments(payload []byte) []rtlFragment {
	fragNum := len(payload)/rtlFragLen + 1
	frags := make([]rtlFragment, 0, fragNum)
	j := byte(0)
	offset := 0
	for i := 0; i < fragNum; i++ {
		idx := j
		j++
		if idx == 0x7f {
			j = 1
		}
		chunkLen := rtlFragLen
		if i == fragNum-1 {
			idx |= 0x80
			chunkLen = len(payload) % rtlFragLen
		}
		chunk := make([]byte, chunkLen)
		if chunkLen > 0 {
			copy(chunk, payload[offset:offset+chunkLen])
		}
		frags = append(frags, rtlFragment{index: idx, data: chunk})
		offset += rtlFragLen
	}
	return frags
}

func resolveRealtekFiles(fwFlag, cfgFlag string) (fwPath string, cfgPath string, err error) {
	if fwFlag != "" {
		if _, statErr := os.Stat(fwFlag); statErr != nil {
			return "", "", fmt.Errorf("Realtek firmware %q not accessible: %w", fwFlag, statErr)
		}
		fwPath = fwFlag
	} else {
		var dirs []string
		if exe, exeErr := os.Executable(); exeErr == nil {
			dirs = append(dirs, filepath.Dir(exe))
		}
		dirs = append(dirs, "/var/opt/mgu-bt-bridge", "/lib/firmware/rtl_bt", ".")
		fwNames := []string{
			"rtl8761bu_fw.bin",
			"rtl8761b_fw.bin",
			"rtl8761b_mp_chip_bt40_fw_asic_rom_patch_new.dat",
		}
	searchFW:
		for _, dir := range dirs {
			for _, name := range fwNames {
				cand := filepath.Join(dir, name)
				if info, statErr := os.Stat(cand); statErr == nil && !info.IsDir() {
					fwPath = cand
					break searchFW
				}
			}
		}
		if fwPath == "" {
			return "", "", fmt.Errorf("Realtek RTL8761B/BU firmware not found (pass -rtl-fw or place rtl8761bu_fw.bin / rtl8761b_mp_chip_bt40_fw_asic_rom_patch_new.dat in /var/opt/mgu-bt-bridge or /lib/firmware/rtl_bt)")
		}
	}

	if cfgFlag != "" {
		if _, statErr := os.Stat(cfgFlag); statErr != nil {
			return "", "", fmt.Errorf("Realtek config %q not accessible: %w", cfgFlag, statErr)
		}
		return fwPath, cfgFlag, nil
	}

	cfgDirs := []string{filepath.Dir(fwPath), "/var/opt/mgu-bt-bridge", "/lib/firmware/rtl_bt"}
	cfgNames := []string{"rtl8761bu_config.bin", "rtl8761b_config.bin"}
	for _, dir := range cfgDirs {
		for _, name := range cfgNames {
			cand := filepath.Join(dir, name)
			if info, statErr := os.Stat(cand); statErr == nil && !info.IsDir() {
				cfgPath = cand
				return fwPath, cfgPath, nil
			}
		}
	}
	return fwPath, "", nil
}

// EnsureRealtekFirmware checks whether the attached USB controller is a Realtek
// Bluetooth chip in ROM mode and, if so, uploads its epatch firmware before HCI Init.
func EnsureRealtekFirmware(hci *HCIManager, fwFlag, cfgFlag string) error {
	ver, err := hci.ReadLocalVersion()
	if err != nil {
		return fmt.Errorf("read local version: %w", err)
	}
	log.Printf("[HCI] Controller version: hciVer=%d hciRev=0x%04x lmpVer=%d mfg=0x%04x lmpSubver=0x%04x",
		ver.HCIVer, ver.HCIRev, ver.LMPVer, ver.Manufacturer, ver.LMPSubver)

	if ver.Manufacturer != mfgRealtek {
		return nil
	}
	if ver.LMPSubver != rtlROMLMP8761A {
		log.Printf("[RTL] Realtek controller already patched (lmpSubver=0x%04x); skipping firmware upload", ver.LMPSubver)
		return nil
	}
	if ver.HCIRev != 0x000b {
		log.Printf("[RTL] Warning: unexpected RTL8761 hciRev=0x%04x (expected 0x000b for RTL8761B/BU)", ver.HCIRev)
	}

	romVer, err := hci.ReadRealtekROMVersion()
	if err != nil {
		return err
	}
	log.Printf("[RTL] ROM version=%d (chip_id=%d)", romVer, romVer+1)

	fwPath, cfgPath, err := resolveRealtekFiles(fwFlag, cfgFlag)
	if err != nil {
		return err
	}
	fwRaw, err := os.ReadFile(fwPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", fwPath, err)
	}
	var cfgRaw []byte
	if cfgPath != "" {
		cfgRaw, err = os.ReadFile(cfgPath)
		if err != nil {
			return fmt.Errorf("read %s: %w", cfgPath, err)
		}
	}

	payload, fwVersion, projectID, err := ParseRealtekEpatch(fwRaw, romVer, cfgRaw)
	if err != nil {
		return fmt.Errorf("parse %s: %w", fwPath, err)
	}
	if projectID != 0xff && projectID != 14 {
		log.Printf("[RTL] Warning: epatch project_id=%d (RTL8761B/BU expects 14)", projectID)
	}
	log.Printf("[RTL] Uploading %s (fw_ver=0x%08x, project_id=%d, cfg=%d B, total=%d B)",
		filepath.Base(fwPath), fwVersion, projectID, len(cfgRaw), len(payload))

	frags := buildRealtekFragments(payload)
	for i, frag := range frags {
		cmd := make([]byte, 1+len(frag.data))
		cmd[0] = frag.index
		copy(cmd[1:], frag.data)
		resp, err := hci.cmdSync(rtlOpDownload, cmd)
		if err != nil {
			return fmt.Errorf("download fragment %d/%d (idx=0x%02x): %w", i+1, len(frags), frag.index, err)
		}
		if len(resp) > 0 && resp[0] != 0 {
			return fmt.Errorf("download fragment %d/%d (idx=0x%02x) status=0x%02x", i+1, len(frags), frag.index, resp[0])
		}
	}

	time.Sleep(50 * time.Millisecond)
	if _, err := hci.cmdSync(hciReset, nil); err != nil {
		return fmt.Errorf("post-firmware HCI Reset: %w", err)
	}
	after, err := hci.ReadLocalVersion()
	if err != nil {
		return fmt.Errorf("post-firmware ReadLocalVersion: %w", err)
	}
	log.Printf("[RTL] Firmware active: lmpSubver 0x%04x -> 0x%04x (hciRev=0x%04x, %d fragments)",
		ver.LMPSubver, after.LMPSubver, after.HCIRev, len(frags))
	return nil
}
