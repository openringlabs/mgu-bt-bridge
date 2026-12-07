package main

import (
	"fmt"
	"log"
	"sync"
	"time"
)

// RFCOMM frame types (without P/F bit 0x10)
const (
	rfcommSABM = 0x2f
	rfcommUA   = 0x63
	rfcommDM   = 0x0f
	rfcommDISC = 0x43
	rfcommUIH  = 0xef
	rfcommPF   = 0x10
)

// RFCOMM MCC types (type byte >> 2)
const (
	mccPN   = 0x20 // Parameter Negotiation (0x80 >> 2)
	mccMSC  = 0x38 // Modem Status Command (0xe0 >> 2)
	mccRPN  = 0x24 // Remote Port Negotiation (0x90 >> 2)
	mccRLS  = 0x14 // Remote Line Status (0x50 >> 2)
	mccTest = 0x08 // Test (0x20 >> 2)
	mccFCon = 0x28
	mccFCoff = 0x18
	mccNSC  = 0x04
)

var rfcommCRCTable = func() [256]byte {
	var t [256]byte
	for i := 0; i < 256; i++ {
		data := byte(i)
		for b := 0; b < 8; b++ {
			if data&1 != 0 {
				data = (data >> 1) ^ 0xe0
			} else {
				data >>= 1
			}
		}
		t[i] = data
	}
	return t
}()

func rfcommFCS(data []byte) byte {
	fcs := byte(0xff)
	for _, b := range data {
		fcs = rfcommCRCTable[fcs^b]
	}
	return 0xff - fcs
}

type RFCOMMChannelHandler interface {
	OnRFCOMMOpen(session *RFCOMMSession, dlci uint8)
	OnRFCOMMData(session *RFCOMMSession, dlci uint8, data []byte)
	OnRFCOMMClose(session *RFCOMMSession, dlci uint8)
}

type dlcState struct {
	dlci       uint8
	channel    uint8
	open       bool
	creditFlow bool
	mtu        int
	rxCredits  int
	txCredits  int
	txQueue    [][]byte
	handler    RFCOMMChannelHandler
	pnCh       chan struct{}
	uaCh       chan struct{}
}

type RFCOMMSession struct {
	mgr            *RFCOMMManager
	l2ch           *L2CAPChannel
	isMuxInitiator bool
	mu             sync.Mutex
	muxOpen        bool
	muxCh          chan struct{}
	dlcs           map[uint8]*dlcState
}

type RFCOMMManager struct {
	l2cap    *L2CAPManager
	verbose  bool
	mu       sync.RWMutex
	sessions map[uint16]*RFCOMMSession // l2cap localCID -> session
	handlers map[uint8]RFCOMMChannelHandler
}

func NewRFCOMMManager(l2cap *L2CAPManager, verbose bool) *RFCOMMManager {
	return &RFCOMMManager{
		l2cap:    l2cap,
		verbose:  verbose,
		sessions: make(map[uint16]*RFCOMMSession),
		handlers: make(map[uint8]RFCOMMChannelHandler),
	}
}

func (r *RFCOMMManager) RegisterChannel(chNum uint8, h RFCOMMChannelHandler) {
	r.mu.Lock()
	r.handlers[chNum] = h
	r.mu.Unlock()
}

func (r *RFCOMMManager) OnChannelOpen(l2ch *L2CAPChannel) {
	r.mu.Lock()
	r.sessions[l2ch.LocalCID] = &RFCOMMSession{
		mgr:  r,
		l2ch: l2ch,
		dlcs: make(map[uint8]*dlcState),
	}
	r.mu.Unlock()
	if r.verbose {
		log.Printf("[RFCOMM] L2CAP channel open (handle=0x%04x, cid=0x%04x)", l2ch.Handle, l2ch.LocalCID)
	}
}

func (r *RFCOMMManager) OnChannelClose(l2ch *L2CAPChannel) {
	r.mu.Lock()
	sess, ok := r.sessions[l2ch.LocalCID]
	delete(r.sessions, l2ch.LocalCID)
	r.mu.Unlock()
	if !ok {
		return
	}
	sess.mu.Lock()
	var openDLCs []*dlcState
	for _, d := range sess.dlcs {
		if d.open {
			openDLCs = append(openDLCs, d)
		}
	}
	sess.dlcs = make(map[uint8]*dlcState)
	sess.mu.Unlock()

	for _, d := range openDLCs {
		h := d.handler
		if h == nil {
			r.mu.RLock()
			h = r.handlers[d.channel]
			r.mu.RUnlock()
		}
		if h != nil {
			h.OnRFCOMMClose(sess, d.dlci)
		}
	}
}

func (r *RFCOMMManager) OnChannelData(l2ch *L2CAPChannel, data []byte) {
	r.mu.RLock()
	sess, ok := r.sessions[l2ch.LocalCID]
	r.mu.RUnlock()
	if !ok {
		return
	}
	sess.handleFrame(data)
}

func (s *RFCOMMSession) sendFrame(addr, ctrl byte, info []byte) {
	var pkt []byte
	if len(info) <= 127 {
		pkt = make([]byte, 3+len(info)+1)
		pkt[0] = addr
		pkt[1] = ctrl
		pkt[2] = byte((len(info) << 1) | 1)
		copy(pkt[3:], info)
	} else {
		pkt = make([]byte, 4+len(info)+1)
		pkt[0] = addr
		pkt[1] = ctrl
		pkt[2] = byte((len(info) & 0x7f) << 1)
		pkt[3] = byte(len(info) >> 7)
		copy(pkt[4:], info)
	}
	if ctrl&^rfcommPF == rfcommUIH {
		pkt[len(pkt)-1] = rfcommFCS(pkt[:2])
	} else {
		pkt[len(pkt)-1] = rfcommFCS(pkt[:3])
	}
	if s.mgr.verbose {
		log.Printf("[RFCOMM >>] hex=%x", pkt)
	}
	if err := s.mgr.l2cap.Send(s.l2ch, pkt); err != nil {
		log.Printf("[RFCOMM] ERR l2cap.Send: %v", err)
	}
}

func (s *RFCOMMSession) crBit() byte {
	if s.isMuxInitiator {
		return 0x02
	}
	return 0x00
}

func (s *RFCOMMSession) SendData(dlci uint8, data []byte) {
	if len(data) == 0 {
		return
	}
	s.mu.Lock()
	d := s.dlcs[dlci]
	mtu := 1000
	creditFlow := false
	if d != nil {
		if d.mtu > 0 {
			mtu = d.mtu
		}
		creditFlow = d.creditFlow
	}

	// Split into chunks <= mtu
	var chunks [][]byte
	for off := 0; off < len(data); off += mtu {
		end := off + mtu
		if end > len(data) {
			end = len(data)
		}
		c := make([]byte, end-off)
		copy(c, data[off:end])
		chunks = append(chunks, c)
	}

	var toSend [][]byte
	if d == nil || !creditFlow {
		toSend = chunks
	} else {
		d.txQueue = append(d.txQueue, chunks...)
		for len(d.txQueue) > 0 && d.txCredits > 0 {
			toSend = append(toSend, d.txQueue[0])
			d.txQueue = d.txQueue[1:]
			d.txCredits--
		}
	}
	s.mu.Unlock()

	addr := (dlci << 2) | s.crBit() | 0x01
	if s.mgr.verbose {
		log.Printf("[RFCOMM] SendData dlci=%d sendNow=%d queued=%v creditFlow=%v", dlci, len(toSend), len(toSend) == 0, creditFlow)
	}
	for _, pkt := range toSend {
		s.sendFrame(addr, rfcommUIH, pkt)
	}
}

func (s *RFCOMMSession) sendCredits(dlci uint8, credits uint8) {
	addr := (dlci << 2) | s.crBit() | 0x01
	pkt := []byte{addr, rfcommUIH | rfcommPF, (0 << 1) | 1, credits, 0}
	pkt[4] = rfcommFCS(pkt[:2])
	_ = s.mgr.l2cap.Send(s.l2ch, pkt)
}

func (s *RFCOMMSession) handleFrame(frame []byte) {
	if len(frame) < 4 {
		return
	}
	addr := frame[0]
	ctrl := frame[1]
	dlci := addr >> 2
	cr := (addr >> 1) & 1
	pf := (ctrl & rfcommPF) != 0
	ftype := ctrl &^ rfcommPF

	hdrLen := 3
	infoLen := int(frame[2] >> 1)
	if frame[2]&1 == 0 {
		if len(frame) < 5 {
			return
		}
		hdrLen = 4
		infoLen = int(frame[2]>>1) | (int(frame[3]) << 7)
	}
	if len(frame) < hdrLen+infoLen+1 {
		return
	}
	info := frame[hdrLen : hdrLen+infoLen]

	switch ftype {
	case rfcommSABM:
		if dlci == 0 {
			s.mu.Lock()
			s.muxOpen = true
			s.mu.Unlock()
			if s.mgr.verbose {
				log.Printf("[RFCOMM] Mux SABM -> UA")
			}
			// UA response with EA=1, CR=cr (echo command/response)
			s.sendFrame((0<<2)|(cr<<1)|1, rfcommUA|rfcommPF, nil)
			return
		}

		chNum := dlci >> 1
		s.mgr.mu.RLock()
		h := s.mgr.handlers[chNum]
		s.mgr.mu.RUnlock()
		if h == nil {
			log.Printf("[RFCOMM] Rejecting SABM for unregistered channel %d (dlci=%d)", chNum, dlci)
			s.sendFrame((dlci<<2)|(cr<<1)|1, rfcommDM|rfcommPF, nil)
			return
		}

		s.mu.Lock()
		d, exists := s.dlcs[dlci]
		if !exists {
			d = &dlcState{dlci: dlci, channel: chNum, mtu: 1000, rxCredits: 20}
			s.dlcs[dlci] = d
		}
		d.open = true
		s.mu.Unlock()

		log.Printf("[RFCOMM] Channel %d (DLCI=%d) SABM -> UA (OPEN)", chNum, dlci)
		s.sendFrame((dlci<<2)|(cr<<1)|1, rfcommUA|rfcommPF, nil)

		// Send MSC (Modem Status Command) on DLCI 0 to signal ready (DTR/RTS/DCD)
		s.sendMSC((dlci << 2) | 0x03)
		h.OnRFCOMMOpen(s, dlci)

	case rfcommUA:
		if dlci == 0 {
			s.mu.Lock()
			s.muxOpen = true
			ch := s.muxCh
			s.muxCh = nil
			s.mu.Unlock()
			if ch != nil {
				close(ch)
			}
			return
		}
		s.mu.Lock()
		d := s.dlcs[dlci]
		var uaCh chan struct{}
		if d != nil {
			d.open = true
			uaCh = d.uaCh
			d.uaCh = nil
		}
		s.mu.Unlock()
		if uaCh != nil {
			close(uaCh)
		}

	case rfcommDISC:
		s.sendFrame((dlci<<2)|(cr<<1)|1, rfcommUA|rfcommPF, nil)
		if dlci == 0 {
			return
		}
		s.mu.Lock()
		d, ok := s.dlcs[dlci]
		if ok {
			d.open = false
			delete(s.dlcs, dlci)
		}
		s.mu.Unlock()
		if ok {
			h := d.handler
			if h == nil {
				s.mgr.mu.RLock()
				h = s.mgr.handlers[d.channel]
				s.mgr.mu.RUnlock()
			}
			if h != nil {
				h.OnRFCOMMClose(s, dlci)
			}
		}

	case rfcommUIH:
		if dlci == 0 {
			s.handleMCC(info)
			return
		}
		var payload []byte
		var grantedCredits int
		if pf {
			if len(info) < 1 {
				return
			}
			grantedCredits = int(info[0])
			payload = info[1:]
		} else {
			payload = info
		}
		s.mu.Lock()
		d := s.dlcs[dlci]
		var creditFlow bool
		var chNum uint8
		var flushPkts [][]byte
		if d != nil {
			creditFlow = d.creditFlow
			chNum = d.channel
			if creditFlow && grantedCredits > 0 {
				d.txCredits += grantedCredits
				for len(d.txQueue) > 0 && d.txCredits > 0 {
					flushPkts = append(flushPkts, d.txQueue[0])
					d.txQueue = d.txQueue[1:]
					d.txCredits--
				}
			}
			if len(payload) > 0 && creditFlow {
				d.rxCredits--
			}
		}
		needCredits := creditFlow && d != nil && d.rxCredits <= 5
		if needCredits {
			d.rxCredits += 15
		}
		s.mu.Unlock()

		if s.mgr.verbose && dlci != 0 {
			log.Printf("[RFCOMM] RX UIH dlci=%d pf=%v granted=%d payloadLen=%d", dlci, pf, grantedCredits, len(payload))
		}
		if len(flushPkts) > 0 {
			addr := (dlci << 2) | s.crBit() | 0x01
			for _, pkt := range flushPkts {
				s.sendFrame(addr, rfcommUIH, pkt)
			}
		}

		if needCredits {
			s.sendCredits(dlci, 15)
		}

		if len(payload) > 0 && d != nil {
			h := d.handler
			if h == nil {
				s.mgr.mu.RLock()
				h = s.mgr.handlers[chNum]
				s.mgr.mu.RUnlock()
			}
			if h != nil {
				h.OnRFCOMMData(s, dlci, payload)
			}
		}
	}
}

func (s *RFCOMMSession) sendMSC(dlciAddr byte) {
	// MCC MSC command: type=0xe3 (CR=1, EA=1), len=(2<<1)|1=0x05, dlciAddr, v24=0x8d (DV|RTR|RTC|EA)
	mcc := []byte{0xe3, 0x05, dlciAddr, 0x8d}
	s.sendFrame(0x01|s.crBit(), rfcommUIH, mcc)
}

func (s *RFCOMMSession) handleMCC(info []byte) {
	if len(info) < 2 {
		return
	}
	mccType := info[0] >> 2
	mccCR := (info[0] >> 1) & 1
	mccLen := int(info[1] >> 1)
	if len(info) < 2+mccLen {
		return
	}
	val := info[2 : 2+mccLen]
	if s.mgr.verbose {
		log.Printf("[RFCOMM] RX MCC type=0x%02x cr=%d val=%x", mccType, mccCR, val)
	}

	if mccCR == 0 {
		// Response to our command
		if mccType == mccPN && len(val) >= 8 {
			dlci := val[0] & 0x3f
			clBits := val[1] & 0xf0
			peerMTU := int(val[4]) | (int(val[5]) << 8)
			s.mu.Lock()
			d := s.dlcs[dlci]
			var pnCh chan struct{}
			if d != nil {
				if peerMTU > 0 {
					d.mtu = peerMTU
				}
				d.creditFlow = (clBits == 0xe0 || clBits == 0xf0)
				d.txCredits = int(val[7])
				pnCh = d.pnCh
				d.pnCh = nil
			}
			s.mu.Unlock()
			if s.mgr.verbose {
				log.Printf("[RFCOMM] PN Resp dlci=%d cl=0x%02x mtu=%d txCredits=%d", dlci, clBits, peerMTU, val[7])
			}
			if pnCh != nil {
				close(pnCh)
			}
		}
		return
	}

	switch mccType {
	case mccPN:
		if len(val) < 8 {
			return
		}
		dlci := val[0] & 0x3f
		clBits := val[1] & 0xf0
		peerMTU := int(val[4]) | (int(val[5]) << 8)
		if peerMTU > 1000 || peerMTU == 0 {
			peerMTU = 1000
		}
		creditFlow := (clBits == 0xf0)
		respCL := byte(0x00)
		initCredits := byte(0)
		if creditFlow {
			respCL = 0xe0
			initCredits = 7
		}

		s.mu.Lock()
		d, exists := s.dlcs[dlci]
		if !exists {
			d = &dlcState{dlci: dlci, channel: dlci >> 1}
			s.dlcs[dlci] = d
		}
		d.mtu = peerMTU
		d.creditFlow = creditFlow
		d.rxCredits = int(initCredits)
		d.txCredits = int(val[7])
		s.mu.Unlock()

		if s.mgr.verbose {
			log.Printf("[RFCOMM] PN dlci=%d ch=%d mtu=%d creditFlow=%v txCredits=%d", dlci, dlci>>1, peerMTU, creditFlow, d.txCredits)
		}

		resp := make([]byte, 10)
		resp[0] = (mccPN << 2) | 0x01 // CR=0, EA=1
		resp[1] = (8 << 1) | 1
		resp[2] = dlci
		resp[3] = respCL
		resp[4] = val[2] // priority
		resp[5] = 0      // T1
		resp[6] = byte(peerMTU & 0xff)
		resp[7] = byte(peerMTU >> 8)
		resp[8] = 0           // N2
		resp[9] = initCredits // K (initial credits)
		s.sendFrame(0x01|s.crBit(), rfcommUIH, resp)

	case mccMSC:
		if len(val) < 2 {
			return
		}
		// Echo MSC response (CR=0)
		resp := make([]byte, 2+len(val))
		resp[0] = (mccMSC << 2) | 0x01
		resp[1] = byte((len(val) << 1) | 1)
		copy(resp[2:], val)
		s.sendFrame(0x01|s.crBit(), rfcommUIH, resp)

	case mccRPN:
		resp := make([]byte, 2+len(val))
		resp[0] = (mccRPN << 2) | 0x01
		resp[1] = byte((len(val) << 1) | 1)
		copy(resp[2:], val)
		s.sendFrame(0x01|s.crBit(), rfcommUIH, resp)

	case mccRLS:
		resp := make([]byte, 2+len(val))
		resp[0] = (mccRLS << 2) | 0x01
		resp[1] = byte((len(val) << 1) | 1)
		copy(resp[2:], val)
		s.sendFrame(0x01|s.crBit(), rfcommUIH, resp)

	case mccTest:
		resp := make([]byte, 2+len(val))
		resp[0] = (mccTest << 2) | 0x01
		resp[1] = byte((len(val) << 1) | 1)
		copy(resp[2:], val)
		s.sendFrame(0x01|s.crBit(), rfcommUIH, resp)

	default:
		// Non-Supported Command (NSC)
		resp := []byte{(mccNSC << 2) | 0x01, (1 << 1) | 1, info[0]}
		s.sendFrame(0x01|s.crBit(), rfcommUIH, resp)
	}
}

func (r *RFCOMMManager) ConnectChannel(handle uint16, remoteCh uint8, handler RFCOMMChannelHandler) error {
	l2ch, err := r.l2cap.Connect(handle, l2capPSMRFCOMM)
	if err != nil {
		return err
	}

	muxCh := make(chan struct{})
	sess := &RFCOMMSession{
		mgr:            r,
		l2ch:           l2ch,
		isMuxInitiator: true,
		muxCh:          muxCh,
		dlcs:           make(map[uint8]*dlcState),
	}
	r.mu.Lock()
	r.sessions[l2ch.LocalCID] = sess
	r.mu.Unlock()

	// 1. Open RFCOMM Multiplexer (DLCI 0)
	sess.sendFrame(0x03, rfcommSABM|rfcommPF, nil)
	select {
	case <-muxCh:
	case <-time.After(4 * time.Second):
		return fmt.Errorf("RFCOMM mux SABM timeout")
	}

	// 2. Parameter Negotiation for remote server channel (D=0)
	dlci := remoteCh << 1
	pnCh := make(chan struct{})
	uaCh := make(chan struct{})
	sess.mu.Lock()
	sess.dlcs[dlci] = &dlcState{
		dlci:       dlci,
		channel:    remoteCh,
		mtu:        256,
		creditFlow: true,
		rxCredits:  7,
		handler:    handler,
		pnCh:       pnCh,
		uaCh:       uaCh,
	}
	sess.mu.Unlock()

	pn := make([]byte, 10)
	pn[0] = (mccPN << 2) | 0x03 // CR=1, EA=1
	pn[1] = (8 << 1) | 1
	pn[2] = dlci
	pn[3] = 0xf0 // Credit-based flow control
	pn[4] = 0x07 // Priority
	pn[5] = 0
	pn[6] = 0x00 // MTU 256
	pn[7] = 0x01
	pn[8] = 0
	pn[9] = 7 // Initial credits (3-bit K field, max 7)
	sess.sendFrame(0x03, rfcommUIH, pn)

	select {
	case <-pnCh:
	case <-time.After(4 * time.Second):
		return fmt.Errorf("RFCOMM PN timeout ch=%d", remoteCh)
	}

	// 3. Open DLC with SABM
	sess.sendFrame((dlci<<2)|0x03, rfcommSABM|rfcommPF, nil)
	select {
	case <-uaCh:
	case <-time.After(4 * time.Second):
		return fmt.Errorf("RFCOMM DLC SABM timeout dlci=%d", dlci)
	}

	// 4. Send MSC and notify handler
	sess.sendMSC((dlci << 2) | 0x03)
	log.Printf("[RFCOMM] Outgoing Channel %d (DLCI=%d) OPEN", remoteCh, dlci)
	if handler != nil {
		handler.OnRFCOMMOpen(sess, dlci)
	}
	return nil
}
