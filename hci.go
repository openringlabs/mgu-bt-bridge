package main

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// HCI Opcodes
const (
	hciReset                  = 0x0c03
	hciSetEventMask           = 0x0c01
	hciWriteLocalName         = 0x0c13
	hciWritePageTimeout       = 0x0c18
	hciWriteScanEnable        = 0x0c1a
	hciWriteAuthEnable        = 0x0c20
	hciWriteClassOfDevice     = 0x0c24
	hciWriteVoiceSetting      = 0x0c26
	hciWriteSimplePairingMode = 0x0c56
	hciReadBufferSize         = 0x1005
	hciReadBDAddr             = 0x1009
	hciCreateConnection       = 0x0405
	hciDisconnect             = 0x0406
	hciAcceptConnReq          = 0x0409
	hciLinkKeyReqReply        = 0x040b
	hciLinkKeyReqNegReply     = 0x040c
	hciPinCodeReqReply        = 0x040d
	hciAuthRequested          = 0x0411
	hciSetConnEncryption      = 0x0413
	hciAcceptSyncConnReq      = 0x0429
	hciIOCapabilityReqReply   = 0x042b
	hciUserConfirmReqReply    = 0x042c
	hciUserPasskeyReqReply    = 0x042e
)

// HCI Event Codes
const (
	evtConnComplete        = 0x03
	evtConnRequest         = 0x04
	evtDisconnComplete     = 0x05
	evtAuthComplete        = 0x06
	evtEncryptionChange    = 0x08
	evtCmdComplete         = 0x0e
	evtCmdStatus           = 0x0f
	evtHardwareError       = 0x10
	evtNumCompletedPkts    = 0x13
	evtModeChange          = 0x14
	evtPinCodeReq          = 0x16
	evtLinkKeyReq          = 0x17
	evtLinkKeyNotification = 0x18
	evtMaxSlotsChange      = 0x1b
	evtSyncConnComplete    = 0x2c
	evtIOCapabilityReq     = 0x31
	evtIOCapabilityResp    = 0x32
	evtUserConfirmReq      = 0x33
	evtUserPasskeyReq      = 0x34
	evtSimplePairingComp   = 0x36
)

type cmdWaiter struct {
	opcode uint16
	ch     chan []byte
}

type ACLConn struct {
	Handle uint16
	Addr   [6]byte
	rxBuf  []byte
}

type HCIManager struct {
	usb      *USBTransport
	verbose  bool
	aclMTU   uint16
	localMac [6]byte

	waiterMu sync.Mutex
	waiters  map[uint16]chan []byte

	connMu sync.RWMutex
	conns  map[uint16]*ACLConn

	keysPath string
	keysMu   sync.Mutex
	linkKeys map[string]string // bdAddrStr -> hex(16-byte key)

	outMu      sync.Mutex
	outPending bool
	outAddr    [6]byte
	outDoneCh  chan byte // status byte from Connection_Complete

	scoHandle   uint16
	voiceCodec  uint8 // 1 = CVSD (0x0060), 2 = mSBC transparent (0x0003)
	parked      bool
	aaAllowed   bool
	scanEnabled bool
	wakeCh      chan struct{}

	OnACLConnected     func(handle uint16, addr [6]byte, outgoing bool)
	OnACLAuthenticated func(handle uint16, addr [6]byte)
	OnACLDisconnected  func(handle uint16, reason byte)
	OnSCOConnected     func(handle uint16, txPktLen uint16, rxPktLen uint16)
	OnSCODisconnected  func(handle uint16, reason byte)
	OnL2CAPPDU         func(handle uint16, cid uint16, payload []byte)
}

func NewHCIManager(usb *USBTransport, keysPath string, verbose bool) *HCIManager {
	m := &HCIManager{
		usb:        usb,
		verbose:    verbose,
		aclMTU:     310, // safe default, updated by Read_Buffer_Size
		waiters:    make(map[uint16]chan []byte),
		conns:      make(map[uint16]*ACLConn),
		keysPath:   keysPath,
		linkKeys:   make(map[string]string),
		voiceCodec:  1,
		aaAllowed:   true,
		scanEnabled: true,
		wakeCh:      make(chan struct{}, 1),
	}
	m.loadLinkKeys()
	return m
}

func formatBDAddr(addr [6]byte) string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X",
		addr[5], addr[4], addr[3], addr[2], addr[1], addr[0])
}

func parseBDAddr(s string) ([6]byte, bool) {
	var addr [6]byte
	b, err := hex.DecodeString(strings.ReplaceAll(s, ":", ""))
	if err != nil || len(b) != 6 {
		return addr, false
	}
	for i := 0; i < 6; i++ {
		addr[5-i] = b[i]
	}
	return addr, true
}

func (m *HCIManager) SavedAddrs() [][6]byte {
	m.keysMu.Lock()
	defer m.keysMu.Unlock()
	var addrs [][6]byte
	for k := range m.linkKeys {
		if a, ok := parseBDAddr(k); ok {
			addrs = append(addrs, a)
		}
	}
	return addrs
}

func (m *HCIManager) HasActiveConn() bool {
	m.connMu.RLock()
	defer m.connMu.RUnlock()
	return len(m.conns) > 0
}

func (m *HCIManager) HasActiveSCO() bool {
	m.connMu.RLock()
	defer m.connMu.RUnlock()
	return m.scoHandle != 0
}

func (m *HCIManager) IsParked() bool {
	m.connMu.RLock()
	defer m.connMu.RUnlock()
	return m.parked
}

func (m *HCIManager) SetScanEnable(discoverable, connectable bool) error {
	var mode byte
	if discoverable {
		mode |= 0x01
	}
	if connectable {
		mode |= 0x02
	}
	if resp, err := m.cmdSync(hciWriteScanEnable, []byte{mode}); err != nil {
		return fmt.Errorf("Write_Scan_Enable(0x%02x): %w", mode, err)
	} else if len(resp) > 0 && resp[0] != 0 {
		return fmt.Errorf("Write_Scan_Enable(0x%02x) status=0x%02x", mode, resp[0])
	}
	m.connMu.Lock()
	m.scanEnabled = mode != 0
	m.connMu.Unlock()
	return nil
}

// DisconnectAll sends HCI Disconnect for every active ACL handle.
// Disconnecting an ACL link also tears down any associated SCO/eSCO links.
func (m *HCIManager) DisconnectAll(reason byte) int {
	m.connMu.RLock()
	handles := make([]uint16, 0, len(m.conns))
	for h := range m.conns {
		handles = append(handles, h)
	}
	m.connMu.RUnlock()

	sent := 0
	for _, h := range handles {
		params := []byte{byte(h & 0xff), byte(h >> 8), reason}
		if err := m.usb.SendCommand(hciDisconnect, params); err != nil {
			log.Printf("[HCI] WARN Disconnect handle=0x%04x failed: %v", h, err)
			continue
		}
		log.Printf("[HCI] Sent Disconnect handle=0x%04x reason=0x%02x", h, reason)
		sent++
	}
	return sent
}

// SetParked transitions the Bluetooth radio between parked-off and awake-active states.
// When parked is true, inquiry/page scan is disabled and active ACL links are disconnected.
// When parked is false, scan is re-enabled and AutoConnectLoop is woken to re-page paired phones.
func (m *HCIManager) SetParked(parked bool) error {
	m.connMu.Lock()
	prev := m.parked
	m.parked = parked
	m.connMu.Unlock()

	if parked {
		n := m.DisconnectAll(0x13) // Remote User Terminated Connection
		if err := m.SetScanEnable(false, false); err != nil {
			return err
		}
		if !prev || n > 0 {
			log.Printf("[HCI] Radio parked: scan disabled (0x00), disconnected %d ACL link(s)", n)
		}
		return nil
	}

	if err := m.SetScanEnable(true, true); err != nil {
		return err
	}
	if prev {
		log.Printf("[HCI] Radio awake: scan re-enabled (0x03)")
	}
	m.TriggerAutoConnect()
	return nil
}

// TriggerAutoConnect wakes AutoConnectLoop for a fresh paging window.
func (m *HCIManager) TriggerAutoConnect() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *HCIManager) loadLinkKeys() {
	if m.keysPath == "" {
		return
	}
	data, err := os.ReadFile(m.keysPath)
	if err != nil {
		return
	}
	_ = json.Unmarshal(data, &m.linkKeys)
	if len(m.linkKeys) > 0 {
		log.Printf("[HCI] Loaded %d saved link key(s) from %s", len(m.linkKeys), m.keysPath)
	}
}

func (m *HCIManager) saveLinkKey(addr [6]byte, key []byte) {
	if len(key) != 16 {
		return
	}
	addrStr := formatBDAddr(addr)
	m.keysMu.Lock()
	m.linkKeys[addrStr] = hex.EncodeToString(key)
	data, err := json.MarshalIndent(m.linkKeys, "", "  ")
	m.keysMu.Unlock()
	if err != nil || m.keysPath == "" {
		return
	}
	if dir := filepath.Dir(m.keysPath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	if err := os.WriteFile(m.keysPath, data, 0600); err != nil {
		log.Printf("[HCI] WARN failed to save link key: %v", err)
	} else {
		log.Printf("[HCI] Saved link key for %s", addrStr)
	}
}

func (m *HCIManager) getLinkKey(addr [6]byte) ([]byte, bool) {
	addrStr := formatBDAddr(addr)
	m.keysMu.Lock()
	hexKey, ok := m.linkKeys[addrStr]
	m.keysMu.Unlock()
	if !ok {
		return nil, false
	}
	b, err := hex.DecodeString(hexKey)
	if err != nil || len(b) != 16 {
		return nil, false
	}
	return b, true
}

func (m *HCIManager) cmdSync(opcode uint16, params []byte) ([]byte, error) {
	ch := make(chan []byte, 1)
	m.waiterMu.Lock()
	m.waiters[opcode] = ch
	m.waiterMu.Unlock()

	if err := m.usb.SendCommand(opcode, params); err != nil {
		m.waiterMu.Lock()
		delete(m.waiters, opcode)
		m.waiterMu.Unlock()
		return nil, err
	}

	select {
	case resp := <-ch:
		return resp, nil
	case <-time.After(2 * time.Second):
		m.waiterMu.Lock()
		delete(m.waiters, opcode)
		m.waiterMu.Unlock()
		return nil, fmt.Errorf("timeout waiting for CmdComplete 0x%04x", opcode)
	}
}

func (m *HCIManager) Init(deviceName string, cod uint32) error {
	log.Printf("[HCI] Resetting Bluetooth controller...")
	if resp, err := m.cmdSync(hciReset, nil); err != nil {
		return fmt.Errorf("HCI_Reset: %w", err)
	} else if len(resp) > 0 && resp[0] != 0 {
		return fmt.Errorf("HCI_Reset status=0x%02x", resp[0])
	}

	if resp, err := m.cmdSync(hciReadBDAddr, nil); err == nil && len(resp) >= 7 && resp[0] == 0 {
		copy(m.localMac[:], resp[1:7])
		log.Printf("[HCI] Local BD_ADDR: %s", formatBDAddr(m.localMac))
	}

	if resp, err := m.cmdSync(hciReadBufferSize, nil); err == nil && len(resp) >= 8 && resp[0] == 0 {
		m.aclMTU = binary.LittleEndian.Uint16(resp[1:3])
		scoMTU := resp[3]
		aclPkts := binary.LittleEndian.Uint16(resp[4:6])
		log.Printf("[HCI] Buffer size: ACL MTU=%d (%d pkts), SCO MTU=%d", m.aclMTU, aclPkts, scoMTU)
	}

	// Enable all standard HCI events
	mask := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x3f}
	_, _ = m.cmdSync(hciSetEventMask, mask)

	// Write Class of Device (3 bytes little-endian)
	codBytes := []byte{byte(cod & 0xff), byte((cod >> 8) & 0xff), byte((cod >> 16) & 0xff)}
	if resp, err := m.cmdSync(hciWriteClassOfDevice, codBytes); err != nil {
		return fmt.Errorf("Write_Class_of_Device: %w", err)
	} else if len(resp) > 0 && resp[0] != 0 {
		return fmt.Errorf("Write_Class_of_Device status=0x%02x", resp[0])
	}
	log.Printf("[HCI] Class of Device set to 0x%06X", cod)

	// Write Local Name (248 bytes NUL-padded)
	nameBuf := make([]byte, 248)
	copy(nameBuf, []byte(deviceName))
	if resp, err := m.cmdSync(hciWriteLocalName, nameBuf); err != nil {
		return fmt.Errorf("Write_Local_Name: %w", err)
	} else if len(resp) > 0 && resp[0] != 0 {
		return fmt.Errorf("Write_Local_Name status=0x%02x", resp[0])
	}
	log.Printf("[HCI] Local Name set to %q", deviceName)

	// Page timeout 0x2000 (~5.12s)
	_, _ = m.cmdSync(hciWritePageTimeout, []byte{0x00, 0x20})

	// Voice setting 0x0060: 16-bit 2's complement Linear PCM, CVSD air coding
	m.connMu.Lock()
	m.voiceCodec = 1
	m.connMu.Unlock()
	_, _ = m.cmdSync(hciWriteVoiceSetting, []byte{0x60, 0x00})

	// Try SSP (will be rejected on BT 2.0 CSR8510, that's expected)
	if resp, err := m.cmdSync(hciWriteSimplePairingMode, []byte{0x01}); err == nil && len(resp) > 0 && resp[0] == 0 {
		log.Printf("[HCI] Secure Simple Pairing enabled")
	} else {
		log.Printf("[HCI] Legacy PIN pairing mode (BT 2.0 controller, PIN=0000)")
	}

	// Enable Inquiry Scan + Page Scan (0x03)
	if err := m.SetScanEnable(true, true); err != nil {
		return err
	}
	log.Printf("[HCI] Scan enabled (Discoverable + Connectable)")
	return nil
}

func (m *HCIManager) HandleEvent(pkt []byte) {
	if len(pkt) < 2 {
		return
	}
	evtCode := pkt[0]
	params := pkt[2:]

	switch evtCode {
	case evtCmdComplete:
		if len(params) < 3 {
			return
		}
		opcode := binary.LittleEndian.Uint16(params[1:3])
		retParams := params[3:]
		m.waiterMu.Lock()
		ch, ok := m.waiters[opcode]
		if ok {
			delete(m.waiters, opcode)
		}
		m.waiterMu.Unlock()
		if ok {
			ch <- retParams
		} else if m.verbose && len(retParams) > 0 && retParams[0] != 0 {
			log.Printf("[HCI] CmdComplete op=0x%04x status=0x%02x", opcode, retParams[0])
		}

	case evtCmdStatus:
		if len(params) >= 4 && params[0] != 0 {
			opcode := binary.LittleEndian.Uint16(params[2:4])
			log.Printf("[HCI] CmdStatus ERROR op=0x%04x status=0x%02x", opcode, params[0])
		}

	case evtConnRequest:
		if len(params) < 10 {
			return
		}
		var addr [6]byte
		copy(addr[:], params[0:6])
		linkType := params[9]
		if linkType == 0 || linkType == 2 {
			codec := m.VoiceCodec()
			maxLatency, voiceSetting, retxEffort, pktType := syncConnParamsForCodec(codec)
			log.Printf("[HCI] >>> Incoming SCO/eSCO request from %s (linkType=%d, codec=%d, voice=0x%04x) -> Accepting",
				formatBDAddr(addr), linkType, codec, voiceSetting)
			reply := make([]byte, 21)
			copy(reply[0:6], addr[:])
			binary.LittleEndian.PutUint32(reply[6:10], 8000)         // TX bandwidth
			binary.LittleEndian.PutUint32(reply[10:14], 8000)        // RX bandwidth
			binary.LittleEndian.PutUint16(reply[14:16], maxLatency)  // Max latency
			binary.LittleEndian.PutUint16(reply[16:18], voiceSetting) // 0x0060 CVSD or 0x0003 transparent mSBC
			reply[18] = retxEffort                                   // Retransmission effort
			binary.LittleEndian.PutUint16(reply[19:21], pktType)     // Allowed SCO/eSCO packet types
			_ = m.usb.SendCommand(hciAcceptSyncConnReq, reply)
			return
		}
		log.Printf("[HCI] >>> Incoming connection request from %s (linkType=%d) -> Accepting", formatBDAddr(addr), linkType)
		// Role 0x01 = remain peripheral
		reply := make([]byte, 7)
		copy(reply[0:6], addr[:])
		reply[6] = 0x01
		_ = m.usb.SendCommand(hciAcceptConnReq, reply)

	case evtConnComplete:
		if len(params) < 11 {
			return
		}
		status := params[0]
		handle := binary.LittleEndian.Uint16(params[1:3]) & 0x0fff
		var addr [6]byte
		copy(addr[:], params[3:9])
		linkType := params[9]

		m.outMu.Lock()
		isOutgoing := m.outPending && m.outAddr == addr
		var outCh chan byte
		if isOutgoing {
			m.outPending = false
			outCh = m.outDoneCh
			m.outDoneCh = nil
		}
		m.outMu.Unlock()
		if outCh != nil {
			outCh <- status
		}

		if status != 0 {
			if !isOutgoing || m.verbose {
				log.Printf("[HCI] Connection failed to %s status=0x%02x", formatBDAddr(addr), status)
			}
			return
		}
		if linkType != 1 { // only track ACL (linkType=1)
			return
		}
		log.Printf("[HCI] *** ACL link ESTABLISHED with %s (handle=0x%04x, outgoing=%v)", formatBDAddr(addr), handle, isOutgoing)
		m.connMu.Lock()
		m.conns[handle] = &ACLConn{Handle: handle, Addr: addr}
		m.connMu.Unlock()
		if m.OnACLConnected != nil {
			m.OnACLConnected(handle, addr, isOutgoing)
		}
		if isOutgoing {
			// Request authentication using saved link key
			var authP [2]byte
			binary.LittleEndian.PutUint16(authP[:], handle)
			_ = m.usb.SendCommand(hciAuthRequested, authP[:])
		}

	case evtDisconnComplete:
		if len(params) < 4 {
			return
		}
		status := params[0]
		handle := binary.LittleEndian.Uint16(params[1:3]) & 0x0fff
		reason := params[3]
		if status != 0 {
			return
		}
		m.connMu.Lock()
		isSCO := (m.scoHandle != 0 && handle == m.scoHandle)
		if isSCO {
			m.scoHandle = 0
		} else {
			delete(m.conns, handle)
		}
		aclRemaining := len(m.conns)
		m.connMu.Unlock()
		if isSCO {
			log.Printf("[HCI] --- SCO/eSCO link DISCONNECTED (handle=0x%04x, reason=0x%02x)", handle, reason)
			if m.OnSCODisconnected != nil {
				m.OnSCODisconnected(handle, reason)
			}
			return
		}
		if aclRemaining == 0 && m.VoiceCodec() != 1 {
			go func() { _ = m.SetVoiceCodec(1) }()
		}
		log.Printf("[HCI] --- ACL link DISCONNECTED (handle=0x%04x, reason=0x%02x)", handle, reason)
		if m.OnACLDisconnected != nil {
			m.OnACLDisconnected(handle, reason)
		}

	case evtSyncConnComplete:
		if len(params) < 17 {
			return
		}
		status := params[0]
		handle := binary.LittleEndian.Uint16(params[1:3]) & 0x0fff
		var addr [6]byte
		copy(addr[:], params[3:9])
		linkType := params[9]
		rxLen := binary.LittleEndian.Uint16(params[12:14])
		txLen := binary.LittleEndian.Uint16(params[14:16])
		if status != 0 {
			log.Printf("[HCI] SCO/eSCO failed for %s status=0x%02x", formatBDAddr(addr), status)
			return
		}
		m.connMu.Lock()
		m.scoHandle = handle
		m.connMu.Unlock()
		log.Printf("[HCI] *** SCO/eSCO ESTABLISHED with %s (handle=0x%04x, type=%d, tx=%d, rx=%d)",
			formatBDAddr(addr), handle, linkType, txLen, rxLen)
		if m.OnSCOConnected != nil {
			m.OnSCOConnected(handle, txLen, rxLen)
		}

	case evtPinCodeReq:
		if len(params) < 6 {
			return
		}
		var addr [6]byte
		copy(addr[:], params[0:6])
		log.Printf("[HCI] PIN code requested for %s -> Replying '0000'", formatBDAddr(addr))
		reply := make([]byte, 23)
		copy(reply[0:6], addr[:])
		reply[6] = 4 // PIN length
		copy(reply[7:11], []byte("0000"))
		_ = m.usb.SendCommand(hciPinCodeReqReply, reply)

	case evtLinkKeyReq:
		if len(params) < 6 {
			return
		}
		var addr [6]byte
		copy(addr[:], params[0:6])
		if key, ok := m.getLinkKey(addr); ok {
			log.Printf("[HCI] Link key requested for %s -> Replying with saved key", formatBDAddr(addr))
			reply := make([]byte, 22)
			copy(reply[0:6], addr[:])
			copy(reply[6:22], key)
			_ = m.usb.SendCommand(hciLinkKeyReqReply, reply)
		} else {
			log.Printf("[HCI] Link key requested for %s -> No saved key (negative reply)", formatBDAddr(addr))
			_ = m.usb.SendCommand(hciLinkKeyReqNegReply, addr[:])
		}

	case evtLinkKeyNotification:
		if len(params) < 23 {
			return
		}
		var addr [6]byte
		copy(addr[:], params[0:6])
		m.saveLinkKey(addr, params[6:22])

	case evtIOCapabilityReq:
		if len(params) < 6 {
			return
		}
		var addr [6]byte
		copy(addr[:], params[0:6])
		reply := make([]byte, 9)
		copy(reply[0:6], addr[:])
		reply[6] = 0x03 // NoInputNoOutput
		reply[7] = 0x00 // OOB not present
		reply[8] = 0x04 // MITM not required, general bonding
		_ = m.usb.SendCommand(hciIOCapabilityReqReply, reply)

	case evtUserConfirmReq:
		if len(params) < 6 {
			return
		}
		var addr [6]byte
		copy(addr[:], params[0:6])
		log.Printf("[HCI] SSP User Confirmation for %s -> Auto-Confirming", formatBDAddr(addr))
		_ = m.usb.SendCommand(hciUserConfirmReqReply, addr[:])

	case evtUserPasskeyReq:
		if len(params) < 6 {
			return
		}
		var addr [6]byte
		copy(addr[:], params[0:6])
		reply := make([]byte, 10)
		copy(reply[0:6], addr[:])
		_ = m.usb.SendCommand(hciUserPasskeyReqReply, reply)

	case evtAuthComplete:
		if len(params) >= 3 {
			status := params[0]
			handle := binary.LittleEndian.Uint16(params[1:3]) & 0x0fff
			log.Printf("[HCI] Auth complete handle=0x%04x status=0x%02x", handle, status)
			if status == 0 {
				enc := []byte{byte(handle & 0xff), byte(handle >> 8), 0x01}
				_ = m.usb.SendCommand(hciSetConnEncryption, enc)
			}
		}

	case evtEncryptionChange:
		if len(params) >= 4 {
			status := params[0]
			handle := binary.LittleEndian.Uint16(params[1:3]) & 0x0fff
			encEnabled := params[3]
			log.Printf("[HCI] Encryption change handle=0x%04x status=0x%02x enabled=%d", handle, status, encEnabled)
			if status == 0 && encEnabled != 0 && m.OnACLAuthenticated != nil {
				m.connMu.RLock()
				c := m.conns[handle]
				m.connMu.RUnlock()
				if c != nil {
					go m.OnACLAuthenticated(handle, c.Addr)
				}
			}
		}

	case evtNumCompletedPkts, evtMaxSlotsChange, evtModeChange, evtIOCapabilityResp, evtSimplePairingComp:
		// expected informational events
	case evtHardwareError:
		if len(params) >= 1 {
			log.Printf("[HCI] WARN Hardware error code=0x%02x", params[0])
		}
	default:
		if m.verbose {
			log.Printf("[HCI] Event 0x%02x len=%d", evtCode, len(params))
		}
	}
}

func (m *HCIManager) HandleACL(pkt []byte) {
	if len(pkt) < 4 {
		return
	}
	hdr := binary.LittleEndian.Uint16(pkt[0:2])
	handle := hdr & 0x0fff
	pb := (hdr >> 12) & 0x03
	dataLen := int(binary.LittleEndian.Uint16(pkt[2:4]))
	if len(pkt) < 4+dataLen {
		return
	}
	payload := pkt[4 : 4+dataLen]

	m.connMu.Lock()
	conn, ok := m.conns[handle]
	if !ok {
		conn = &ACLConn{Handle: handle}
		m.conns[handle] = conn
	}

	switch pb {
	case 0x02, 0x00: // First L2CAP fragment
		conn.rxBuf = append([]byte(nil), payload...)
	case 0x01: // Continuation fragment
		conn.rxBuf = append(conn.rxBuf, payload...)
	default:
		m.connMu.Unlock()
		return
	}

	type l2pdu struct {
		cid     uint16
		payload []byte
	}
	var pdus []l2pdu
	for len(conn.rxBuf) >= 4 {
		l2Len := int(binary.LittleEndian.Uint16(conn.rxBuf[0:2]))
		if len(conn.rxBuf) < 4+l2Len {
			break
		}
		cid := binary.LittleEndian.Uint16(conn.rxBuf[2:4])
		l2Payload := make([]byte, l2Len)
		copy(l2Payload, conn.rxBuf[4:4+l2Len])
		pdus = append(pdus, l2pdu{cid: cid, payload: l2Payload})
		if len(conn.rxBuf) == 4+l2Len {
			conn.rxBuf = nil
		} else {
			conn.rxBuf = append([]byte(nil), conn.rxBuf[4+l2Len:]...)
		}
	}
	m.connMu.Unlock()

	if m.OnL2CAPPDU != nil {
		for _, p := range pdus {
			m.OnL2CAPPDU(handle, p.cid, p.payload)
		}
	}
}

func (m *HCIManager) SendL2CAP(handle uint16, cid uint16, payload []byte) error {
	l2Pkt := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint16(l2Pkt[0:2], uint16(len(payload)))
	binary.LittleEndian.PutUint16(l2Pkt[2:4], cid)
	copy(l2Pkt[4:], payload)

	maxFrag := int(m.aclMTU)
	if maxFrag < 64 {
		maxFrag = 64
	}

	offset := 0
	first := true
	for offset < len(l2Pkt) {
		end := offset + maxFrag
		if end > len(l2Pkt) {
			end = len(l2Pkt)
		}
		chunk := l2Pkt[offset:end]
		pb := uint16(0x01) // Continuation
		if first {
			pb = 0x02 // First auto-flushable/non-auto-flushable
			first = false
		}
		hdr := (handle & 0x0fff) | (pb << 12)
		acl := make([]byte, 4+len(chunk))
		binary.LittleEndian.PutUint16(acl[0:2], hdr)
		binary.LittleEndian.PutUint16(acl[2:4], uint16(len(chunk)))
		copy(acl[4:], chunk)
		if err := m.usb.SendACL(acl); err != nil {
			return err
		}
		offset = end
	}
	return nil
}

func (m *HCIManager) CreateConnection(addr [6]byte) byte {
	ch := make(chan byte, 1)
	m.outMu.Lock()
	if m.outPending {
		m.outMu.Unlock()
		return 0xff
	}
	m.outPending = true
	m.outAddr = addr
	m.outDoneCh = ch
	m.outMu.Unlock()

	params := make([]byte, 13)
	copy(params[0:6], addr[:])
	binary.LittleEndian.PutUint16(params[6:8], 0xCC18) // DM1|DH1|DM3|DH3|DM5|DH5
	params[8] = 0x02                                 // Page Scan Repetition Mode R2
	params[9] = 0x00                                 // Reserved
	binary.LittleEndian.PutUint16(params[10:12], 0x0000)
	params[12] = 0x01 // Allow Role Switch

	if err := m.usb.SendCommand(hciCreateConnection, params); err != nil {
		m.outMu.Lock()
		m.outPending = false
		m.outDoneCh = nil
		m.outMu.Unlock()
		return 0xff
	}

	select {
	case status := <-ch:
		return status
	case <-time.After(7 * time.Second):
		m.outMu.Lock()
		m.outPending = false
		m.outDoneCh = nil
		m.outMu.Unlock()
		return 0x04 // Page Timeout
	}
}

func (m *HCIManager) AutoConnectLoop(stopCh <-chan struct{}, interval, window time.Duration) {
	// Wait briefly on startup before first page
	select {
	case <-stopCh:
		return
	case <-time.After(2 * time.Second):
	}

	var deadline time.Time
	if window > 0 {
		deadline = time.Now().Add(window)
	}
	windowLogged := false

	for {
		select {
		case <-stopCh:
			return
		case <-m.wakeCh:
			if window > 0 {
				deadline = time.Now().Add(window)
			}
			windowLogged = false
		default:
		}

		if m.IsParked() || !m.IsAAAllowed() {
			select {
			case <-stopCh:
				return
			case <-m.wakeCh:
				if window > 0 {
					deadline = time.Now().Add(window)
				}
				windowLogged = false
			}
			continue
		}

		if !deadline.IsZero() && time.Now().After(deadline) {
			if !windowLogged {
				log.Printf("[HCI] Auto-connect window (%v) elapsed; staying passively connectable", window)
				windowLogged = true
			}
			select {
			case <-stopCh:
				return
			case <-m.wakeCh:
				if window > 0 {
					deadline = time.Now().Add(window)
				}
				windowLogged = false
			}
			continue
		}

		if !m.HasActiveConn() && !m.IsParked() && m.IsAAAllowed() {
			addrs := m.SavedAddrs()
			for _, addr := range addrs {
				if m.HasActiveConn() || m.IsParked() || !m.IsAAAllowed() {
					break
				}
				select {
				case <-stopCh:
					return
				default:
				}
				if m.verbose {
					log.Printf("[HCI] Auto-connect paging %s...", formatBDAddr(addr))
				}
				status := m.CreateConnection(addr)
				if status == 0 {
					break
				}
			}
		}

		select {
		case <-stopCh:
			return
		case <-m.wakeCh:
			if window > 0 {
				deadline = time.Now().Add(window)
			}
			windowLogged = false
		case <-time.After(interval):
		}
	}
}

func syncConnParamsForCodec(codec uint8) (maxLatency uint16, voiceSetting uint16, retxEffort byte, pktType uint16) {
	if codec == 2 {
		// HFP 1.7 T2 mSBC parameters: 13ms max latency, transparent 0x0003 voice setting, 2-EV3 + EV3 allowed.
		return 0x000d, 0x0003, 0x02, 0x03bf
	}
	return 0x000a, 0x0060, 0xff, 0x003f
}

// SetAAAllowed gates auto-connect paging until vehicle key/ignition conditions permit AA.
func (m *HCIManager) SetAAAllowed(allowed bool) {
	m.connMu.Lock()
	prev := m.aaAllowed
	m.aaAllowed = allowed
	m.connMu.Unlock()
	if allowed && !prev {
		select {
		case m.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (m *HCIManager) IsAAAllowed() bool {
	m.connMu.RLock()
	allowed := m.aaAllowed
	m.connMu.RUnlock()
	return allowed
}

// VoiceCodec returns the active HFP codec ID (1=CVSD, 2=mSBC).
func (m *HCIManager) VoiceCodec() uint8 {
	m.connMu.RLock()
	codec := m.voiceCodec
	m.connMu.RUnlock()
	if codec == 2 {
		return 2
	}
	return 1
}

// SetVoiceCodec updates the controller's HCI voice setting for CVSD (1 -> 0x0060) or mSBC (2 -> 0x0003).
func (m *HCIManager) SetVoiceCodec(codec uint8) error {
	if codec != 2 {
		codec = 1
	}
	m.connMu.Lock()
	m.voiceCodec = codec
	m.connMu.Unlock()

	_, vs, _, _ := syncConnParamsForCodec(codec)
	var p [2]byte
	binary.LittleEndian.PutUint16(p[:], vs)
	if m.usb == nil {
		return nil
	}
	resp, err := m.cmdSync(hciWriteVoiceSetting, p[:])
	if err != nil {
		return fmt.Errorf("Write_Voice_Setting(0x%04x): %w", vs, err)
	}
	if len(resp) > 0 && resp[0] != 0 {
		return fmt.Errorf("Write_Voice_Setting(0x%04x) status=0x%02x", vs, resp[0])
	}
	log.Printf("[HCI] Voice setting set to 0x%04x (codec=%d)", vs, codec)
	return nil
}
