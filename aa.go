package main

import (
	"encoding/binary"
	"encoding/hex"
	"log"
	"sync"
	"time"
)

const (
	msgWifiStartRequest  uint16 = 1
	msgWifiInfoRequest   uint16 = 2
	msgWifiInfoResponse  uint16 = 3
	msgWifiConnectStatus uint16 = 6
	msgWifiStartResponse uint16 = 7
)

type AAConfig struct {
	IP    string
	Port  uint32
	SSID  string
	PSK   string
	BSSID string
}

type AAState int

const (
	aaIdle AAState = iota
	aaChannelOpen
	aaSentStartReq
	aaSentInfoResp
	aaComplete
)

type AAHandler struct {
	cfg     AAConfig
	verbose bool

	mu           sync.Mutex
	session      *RFCOMMSession
	dlci         uint8
	state        AAState
	rxBuf        []byte
	gen          uint64
	allowed      bool
	sendOverride func(pkt []byte)
}

func NewAAHandler(cfg AAConfig, verbose bool) *AAHandler {
	return &AAHandler{
		cfg:     cfg,
		verbose: verbose,
		allowed: true,
	}
}

// SetAllowed controls whether Android Auto Wi-Fi handoff (WifiStartRequest) is permitted.
// If Channel 1 is already open and waiting when allowed transitions to true, the handoff starts immediately.
func (a *AAHandler) SetAllowed(allowed bool) {
	a.mu.Lock()
	prev := a.allowed
	a.allowed = allowed
	var startGen uint64
	shouldStart := !prev && allowed && (a.session != nil || a.sendOverride != nil) && a.state == aaChannelOpen
	if shouldStart {
		startGen = a.gen
	}
	a.mu.Unlock()

	if prev != allowed {
		log.Printf("[AA] Android Auto start gate -> allowed=%v", allowed)
	}
	if shouldStart {
		log.Printf("[AA] Vehicle gate cleared with Ch 1 open -> starting Android Auto handoff")
		go a.launchHandshake(startGen)
	}
}

func (a *AAHandler) IsAllowed() bool {
	a.mu.Lock()
	allowed := a.allowed
	a.mu.Unlock()
	return allowed
}

func appendVarint(buf []byte, v uint32) []byte {
	for v >= 0x80 {
		buf = append(buf, byte(v|0x80))
		v >>= 7
	}
	return append(buf, byte(v))
}

func appendStringField(buf []byte, fieldNum uint32, s string) []byte {
	buf = appendVarint(buf, (fieldNum<<3)|2)
	buf = appendVarint(buf, uint32(len(s)))
	return append(buf, []byte(s)...)
}

func appendUintField(buf []byte, fieldNum uint32, v uint32) []byte {
	buf = appendVarint(buf, (fieldNum<<3)|0)
	return appendVarint(buf, v)
}

func frameAAPacket(msgID uint16, payload []byte) []byte {
	pkt := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint16(pkt[0:2], uint16(len(payload)))
	binary.BigEndian.PutUint16(pkt[2:4], msgID)
	copy(pkt[4:], payload)
	return pkt
}

func (a *AAHandler) buildWifiStartRequest() []byte {
	var p []byte
	p = appendStringField(p, 1, a.cfg.IP)
	p = appendUintField(p, 2, a.cfg.Port)
	return frameAAPacket(msgWifiStartRequest, p)
}

func (a *AAHandler) buildWifiInfoResponse() []byte {
	var p []byte
	p = appendStringField(p, 1, a.cfg.SSID)
	p = appendStringField(p, 2, a.cfg.PSK)
	p = appendStringField(p, 3, a.cfg.BSSID)
	p = appendUintField(p, 4, 8) // WPA2_PERSONAL
	p = appendUintField(p, 5, 1) // STATIC
	return frameAAPacket(msgWifiInfoResponse, p)
}

func (a *AAHandler) OnRFCOMMOpen(session *RFCOMMSession, dlci uint8) {
	a.mu.Lock()
	a.session = session
	a.dlci = dlci
	a.state = aaChannelOpen
	a.rxBuf = nil
	a.gen++
	gen := a.gen
	allowed := a.allowed
	a.mu.Unlock()

	log.Printf("[AA] *** PHONE CONNECTED TO ANDROID AUTO RFCOMM CHANNEL 1! ***")
	if !allowed {
		log.Printf("[AA] Holding WifiStartRequest (key/ignition VehicleCondition gate not met yet)")
		return
	}
	go a.launchHandshake(gen)
}

func (a *AAHandler) launchHandshake(gen uint64) {
	// Stage 1: 300ms after open -> WifiStartRequest
	// Stage 2: 500ms later -> proactive WifiInfoResponse if not already sent
	// Stage 3: 4s retry guard -> re-send WifiInfoResponse if not complete
	time.Sleep(300 * time.Millisecond)
	if !a.isGenActive(gen) || !a.IsAllowed() {
		return
	}
	a.sendWifiStart(gen)

	time.Sleep(500 * time.Millisecond)
	a.mu.Lock()
	shouldProactive := a.gen == gen && (a.session != nil || a.sendOverride != nil) && a.state == aaSentStartReq && a.allowed
	a.mu.Unlock()
	if shouldProactive {
		log.Printf("[AA] Proactively transmitting WifiInfoResponse...")
		a.sendWifiInfo(gen)
	}

	time.Sleep(4 * time.Second)
	a.mu.Lock()
	shouldRetry := a.gen == gen && (a.session != nil || a.sendOverride != nil) && a.state == aaSentInfoResp && a.allowed
	a.mu.Unlock()
	if shouldRetry {
		log.Printf("[AA] Retry guard: Re-transmitting WifiInfoResponse...")
		a.sendWifiInfo(gen)
	}
}

func (a *AAHandler) OnRFCOMMClose(session *RFCOMMSession, dlci uint8) {
	a.mu.Lock()
	if a.session == session && a.dlci == dlci {
		a.session = nil
		a.state = aaIdle
		a.gen++
	}
	a.mu.Unlock()
	log.Printf("[AA] RFCOMM Channel 1 closed")
}

func (a *AAHandler) isGenActive(gen uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gen == gen && (a.session != nil || a.sendOverride != nil)
}

func (a *AAHandler) sendPacket(sess *RFCOMMSession, dlci uint8, pkt []byte) {
	a.mu.Lock()
	ov := a.sendOverride
	a.mu.Unlock()
	if ov != nil {
		ov(pkt)
		return
	}
	if sess != nil {
		sess.SendData(dlci, pkt)
	}
}

func (a *AAHandler) sendWifiStart(gen uint64) {
	a.mu.Lock()
	if a.gen != gen || (a.session == nil && a.sendOverride == nil) || !a.allowed {
		a.mu.Unlock()
		return
	}
	sess := a.session
	dlci := a.dlci
	a.state = aaSentStartReq
	a.mu.Unlock()

	pkt := a.buildWifiStartRequest()
	a.sendPacket(sess, dlci, pkt)
	log.Printf("[AA >>] SENT WifiStartRequest (%s:%d) hex=%s", a.cfg.IP, a.cfg.Port, hex.EncodeToString(pkt))
}

func (a *AAHandler) sendWifiInfo(gen uint64) {
	a.mu.Lock()
	if a.gen != gen || (a.session == nil && a.sendOverride == nil) || !a.allowed {
		a.mu.Unlock()
		return
	}
	sess := a.session
	dlci := a.dlci
	if a.state < aaSentInfoResp {
		a.state = aaSentInfoResp
	}
	a.mu.Unlock()

	pkt := a.buildWifiInfoResponse()
	a.sendPacket(sess, dlci, pkt)
	log.Printf("[AA >>] SENT WifiInfoResponse (SSID=%q BSSID=%s) hex=%s", a.cfg.SSID, a.cfg.BSSID, hex.EncodeToString(pkt))
}

func (a *AAHandler) OnRFCOMMData(session *RFCOMMSession, dlci uint8, data []byte) {
	a.mu.Lock()
	a.rxBuf = append(a.rxBuf, data...)
	gen := a.gen
	var pkts [][]byte
	for len(a.rxBuf) >= 4 {
		msgLen := int(binary.BigEndian.Uint16(a.rxBuf[0:2]))
		if len(a.rxBuf) < 4+msgLen {
			break
		}
		pkt := make([]byte, 4+msgLen)
		copy(pkt, a.rxBuf[:4+msgLen])
		a.rxBuf = a.rxBuf[4+msgLen:]
		pkts = append(pkts, pkt)
	}
	a.mu.Unlock()

	for _, pkt := range pkts {
		msgID := binary.BigEndian.Uint16(pkt[2:4])
		msgLen := binary.BigEndian.Uint16(pkt[0:2])
		log.Printf("[AA <<] RECV msgID=%d len=%d hex=%s", msgID, msgLen, hex.EncodeToString(pkt))

		switch msgID {
		case msgWifiInfoRequest:
			if !a.IsAllowed() {
				log.Printf("[AA <<] -> MSG_WIFI_INFO_REQUEST held (key/ignition gate not cleared)")
				continue
			}
			log.Printf("[AA <<] -> MSG_WIFI_INFO_REQUEST: Answering immediately!")
			a.sendWifiInfo(gen)
		case msgWifiStartResponse:
			log.Printf("[AA <<] -> MSG_WIFI_START_RESPONSE: Phone accepted projection params!")
		case msgWifiConnectStatus:
			a.mu.Lock()
			a.state = aaComplete
			a.mu.Unlock()
			log.Printf("[AA <<] *** ANDROID AUTO WIRELESS HANDSHAKE COMPLETE! ***")
		}
	}
}
