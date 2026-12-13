package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
)

func buildSyntheticEpatch(fwVer uint32, projectID *uint8, patches []struct {
	chipID uint16
	data   []byte
}) []byte {
	n := len(patches)
	tableStart := 14
	curOff := tableStart + n*8

	buf := make([]byte, curOff)
	copy(buf[:8], "Realtech")
	binary.LittleEndian.PutUint32(buf[8:12], fwVer)
	binary.LittleEndian.PutUint16(buf[12:14], uint16(n))

	for i, p := range patches {
		binary.LittleEndian.PutUint16(buf[tableStart+2*i:], p.chipID)
		binary.LittleEndian.PutUint16(buf[tableStart+2*n+2*i:], uint16(len(p.data)))
		binary.LittleEndian.PutUint32(buf[tableStart+4*n+4*i:], uint32(curOff))
		buf = append(buf, p.data...)
		curOff += len(p.data)
	}

	if projectID != nil {
		buf = append(buf, 0xff, *projectID, 0x01, 0x00)
	}
	buf = append(buf, 0x51, 0x04, 0xfd, 0x77)
	return buf
}

func TestParseRealtekEpatch(t *testing.T) {
	proj := uint8(14)
	patch0 := bytes.Repeat([]byte{0x11}, 128)
	patch1 := bytes.Repeat([]byte{0x22}, 256)
	raw := buildSyntheticEpatch(0xddd5c761, &proj, []struct {
		chipID uint16
		data   []byte
	}{
		{chipID: 1, data: patch0},
		{chipID: 2, data: patch1},
	})

	cfg := []byte{0x55, 0xab, 0x23, 0x87, 0x00, 0x00}
	out, fwVer, gotProj, err := ParseRealtekEpatch(raw, 1, cfg)
	if err != nil {
		t.Fatalf("ParseRealtekEpatch failed: %v", err)
	}
	if fwVer != 0xddd5c761 {
		t.Fatalf("fwVer = 0x%08x, want 0xddd5c761", fwVer)
	}
	if gotProj != 14 {
		t.Fatalf("projectID = %d, want 14", gotProj)
	}
	if len(out) != 256+6 {
		t.Fatalf("len(out) = %d, want %d", len(out), 256+6)
	}
	if !bytes.Equal(out[:252], patch1[:252]) {
		t.Fatalf("patch body mismatch")
	}
	if got := binary.LittleEndian.Uint32(out[252:256]); got != 0xddd5c761 {
		t.Fatalf("stamped fwVersion = 0x%08x, want 0xddd5c761", got)
	}
	if !bytes.Equal(out[256:], cfg) {
		t.Fatalf("config tail mismatch: %x", out[256:])
	}

	// Bad config magic must fail.
	if _, _, _, err := ParseRealtekEpatch(raw, 1, []byte{1, 2, 3, 4, 0, 0}); err == nil {
		t.Fatalf("expected error on bad config magic")
	}
}

func TestBuildRealtekFragmentsRollover(t *testing.T) {
	// 131 chunks (> 0x7f) + partial tail to verify 0x7f -> 1 rollover and 0x80 end bit.
	payload := make([]byte, 130*rtlFragLen+77)
	for i := range payload {
		payload[i] = byte(i*7 + 3)
	}
	frags := buildRealtekFragments(payload)
	wantCount := len(payload)/rtlFragLen + 1
	if len(frags) != wantCount {
		t.Fatalf("len(frags) = %d, want %d", len(frags), wantCount)
	}
	if frags[0].index != 0x00 {
		t.Fatalf("frag[0].index = 0x%02x, want 0x00", frags[0].index)
	}
	if frags[127].index != 0x7f {
		t.Fatalf("frag[127].index = 0x%02x, want 0x7f", frags[127].index)
	}
	if frags[128].index != 0x01 {
		t.Fatalf("frag[128].index = 0x%02x, want 0x01 (rollover after 0x7f)", frags[128].index)
	}
	last := frags[len(frags)-1]
	if last.index&0x80 == 0 {
		t.Fatalf("last frag index 0x%02x missing 0x80 end bit", last.index)
	}
	if len(last.data) != 77 {
		t.Fatalf("last frag len = %d, want 77", len(last.data))
	}

	var reassembled []byte
	for _, f := range frags {
		reassembled = append(reassembled, f.data...)
	}
	if !bytes.Equal(reassembled, payload) {
		t.Fatalf("reassembled payload mismatch")
	}
}

func TestParseSCOAltSizes(t *testing.T) {
	// Minimal descriptor stream with Interface 0 (bulk/int) and Interface 1 (alt 0..5 ISO EPs).
	desc := []byte{
		// Interface 0 alt 0
		9, 0x04, 0, 0, 3, 0xe0, 0x01, 0x01, 0,
		7, 0x05, 0x81, 0x03, 16, 0, 1,
		7, 0x05, 0x02, 0x02, 64, 0, 0,
		7, 0x05, 0x82, 0x02, 64, 0, 0,
		// Interface 1 alt 0..5
		9, 0x04, 1, 0, 2, 0xe0, 0x01, 0x01, 0,
		7, 0x05, 0x03, 0x01, 0, 0, 1,
		7, 0x05, 0x83, 0x01, 0, 0, 1,
		9, 0x04, 1, 1, 2, 0xe0, 0x01, 0x01, 0,
		7, 0x05, 0x03, 0x01, 9, 0, 1,
		7, 0x05, 0x83, 0x01, 9, 0, 1,
		9, 0x04, 1, 2, 2, 0xe0, 0x01, 0x01, 0,
		7, 0x05, 0x03, 0x01, 17, 0, 1,
		7, 0x05, 0x83, 0x01, 17, 0, 1,
		9, 0x04, 1, 5, 2, 0xe0, 0x01, 0x01, 0,
		7, 0x05, 0x03, 0x01, 49, 0, 1,
		7, 0x05, 0x83, 0x01, 49, 0, 1,
	}
	alts := parseSCOAltSizes(desc)
	want := map[uint8]uint16{0: 0, 1: 9, 2: 17, 5: 49}
	for k, v := range want {
		if alts[k] != v {
			t.Fatalf("alt[%d] = %d, want %d", k, alts[k], v)
		}
	}
}

func TestParseWindowsRTL8761BPatchIfPresent(t *testing.T) {
	const winPatch = "/mnt/c/Windows/System32/DriverStore/FileRepository/rtkfilter.inf_amd64_3879f51049ca8130/rtl8761b_mp_chip_bt40_fw_asic_rom_patch_new.dat"
	raw, err := os.ReadFile(winPatch)
	if err != nil {
		t.Skipf("host RTL8761B patch not mounted: %v", err)
	}
	payload, fwVer, proj, err := ParseRealtekEpatch(raw, 1, nil)
	if err != nil {
		t.Fatalf("ParseRealtekEpatch(windows dat): %v", err)
	}
	if fwVer != 0xddd5c761 || proj != 14 || len(payload) != 29124 {
		t.Fatalf("unexpected metadata: fwVer=0x%08x proj=%d len=%d", fwVer, proj, len(payload))
	}
}

func TestPickSCOAltAndRecommendedTXLen(t *testing.T) {
	u := &USBTransport{
		scoAltSizes: map[uint8]uint16{
			0: 0,
			1: 9,
			2: 17,
			3: 25,
			4: 33,
			5: 49,
		},
	}

	if alt, mps := u.pickSCOAlt(48, 0); alt != 2 || mps != 17 {
		t.Fatalf("tx=48: got alt=%d mps=%d, want alt=2 mps=17", alt, mps)
	}
	if alt, mps := u.pickSCOAlt(60, 0); alt != 3 || mps != 25 {
		t.Fatalf("tx=60: got alt=%d mps=%d, want alt=3 mps=25", alt, mps)
	} else if rec := (&SCOSession{pktSize: mps}).RecommendedTXLen(); rec != 72 {
		t.Fatalf("alt=3 RecommendedTXLen = %d, want 72", rec)
	}
	if !u.SupportsWBS() {
		t.Fatalf("expected RTL-like adapter with alt 3/4/5 to support WBS")
	}
	if alt, mps := u.pickSCOAltForCodec(60, 2, 0); alt != 4 || mps != 33 {
		t.Fatalf("mSBC tx=60: got alt=%d mps=%d, want alt=4 mps=33", alt, mps)
	}

	// CSR8510 BT 2.0 layout (max alt=2, 17B/ms) must stay on narrowband CVSD.
	csr := &USBTransport{scoAltSizes: map[uint8]uint16{0: 0, 1: 9, 2: 17}}
	if csr.SupportsWBS() {
		t.Fatalf("expected BT 2.0 adapter (max mps=17) not to advertise WBS")
	}

	// Verify transparent HCI voice setting and T2 packet mask for mSBC.
	if lat, vs, retx, pkt := syncConnParamsForCodec(2); vs != 0x0003 || lat != 0x000d || retx != 0x02 || pkt != 0x03bf {
		t.Fatalf("mSBC syncConnParams = (0x%04x, 0x%04x, 0x%02x, 0x%04x)", lat, vs, retx, pkt)
	}
	if _, vs, _, _ := syncConnParamsForCodec(1); vs != 0x0060 {
		t.Fatalf("CVSD voice setting = 0x%04x, want 0x0060", vs)
	}
}
