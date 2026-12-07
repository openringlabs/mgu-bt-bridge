package main

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HFPHandler implements the HFP Hands-Free (HF) AT Service Level Connection (SLC)
// on RFCOMM Channel 2 so Android recognizes the device as "Connected for calls"
// and triggers Android Auto Wireless on RFCOMM Channel 1.
type HFPHandler struct {
	mu           sync.Mutex
	session      *RFCOMMSession
	dlci         uint8
	step         int
	rxBuf        string
	verbose      bool
	vgs          int
	callIdx      int
	callSetupIdx int
	callHeldIdx  int
	call         int
	callSetup    int
	callHeld     int
	lastRing     time.Time
	lastBtnTime  time.Time
	now          func() time.Time
	sendOverride func(cmd string)
}

func NewHFPHandler(verbose bool, vgs int) *HFPHandler {
	return &HFPHandler{
		verbose:      verbose,
		vgs:          vgs,
		callIdx:      1,
		callSetupIdx: 2,
		callHeldIdx:  7,
		now:          time.Now,
	}
}

func (h *HFPHandler) OnRFCOMMOpen(session *RFCOMMSession, dlci uint8) {
	h.mu.Lock()
	h.session = session
	h.dlci = dlci
	h.step = 1
	h.rxBuf = ""
	h.call = 0
	h.callSetup = 0
	h.callHeld = 0
	h.lastRing = time.Time{}
	h.mu.Unlock()

	log.Printf("[HFP] RFCOMM Channel 2 opened -> Starting AT SLC handshake")
	// Supported features: EC/NR(1) + 3-way(2) + CLI(4) + RemoteVol(16) + ECS(32) + CodecNeg(128) = 183
	go func(sess *RFCOMMSession, d uint8) {
		time.Sleep(150 * time.Millisecond)
		h.mu.Lock()
		active := (h.session == sess && h.dlci == d && h.step == 1)
		h.mu.Unlock()
		if active {
			h.sendAT("AT+BRSF=183\r")
		}
	}(session, dlci)
}

func (h *HFPHandler) OnRFCOMMClose(session *RFCOMMSession, dlci uint8) {
	h.mu.Lock()
	if h.session == session && h.dlci == dlci {
		h.session = nil
		h.step = 0
		h.call = 0
		h.callSetup = 0
		h.callHeld = 0
		h.lastRing = time.Time{}
	}
	h.mu.Unlock()
	log.Printf("[HFP] RFCOMM Channel 2 closed")
}

func (h *HFPHandler) sendAT(cmd string) {
	h.mu.Lock()
	sess := h.session
	dlci := h.dlci
	override := h.sendOverride
	h.mu.Unlock()
	if override != nil {
		override(cmd)
		return
	}
	if sess == nil {
		return
	}
	if h.verbose {
		log.Printf("[HFP >>] %s", strings.TrimSpace(cmd))
	}
	sess.SendData(dlci, []byte(cmd))
}

func (h *HFPHandler) OnRFCOMMData(session *RFCOMMSession, dlci uint8, data []byte) {
	h.mu.Lock()
	h.rxBuf += string(data)
	buf := h.rxBuf
	// Process complete lines terminated by \r or \n
	var lines []string
	for {
		idx := strings.IndexAny(buf, "\r\n")
		if idx < 0 {
			break
		}
		line := strings.TrimSpace(buf[:idx])
		buf = buf[idx+1:]
		if line != "" {
			lines = append(lines, line)
		}
	}
	h.rxBuf = buf
	h.mu.Unlock()

	for _, line := range lines {
		if h.verbose || strings.HasPrefix(line, "+CIEV:") || strings.HasPrefix(line, "+CLIP:") || strings.HasPrefix(line, "+BCS:") || strings.HasPrefix(line, "+VGS:") || strings.HasPrefix(line, "+VGM:") || line == "RING" {
			log.Printf("[HFP <<] %s", line)
		}
		if strings.HasPrefix(line, "+BCS:") {
			codec := strings.TrimSpace(strings.TrimPrefix(line, "+BCS:"))
			if codec == "" {
				codec = "1"
			}
			log.Printf("[HFP] Codec selected (%s) -> AT+BCS=%s", line, codec)
			h.sendAT("AT+BCS=" + codec + "\r")
			continue
		}
		if strings.HasPrefix(line, "+CIND:") {
			h.parseCIND(strings.TrimSpace(strings.TrimPrefix(line, "+CIND:")))
			continue
		}
		if strings.HasPrefix(line, "+CIEV:") {
			h.parseCIEV(strings.TrimSpace(strings.TrimPrefix(line, "+CIEV:")))
			continue
		}
		if line == "RING" {
			h.mu.Lock()
			h.lastRing = h.now()
			h.mu.Unlock()
			continue
		}
		if line == "OK" || strings.HasPrefix(line, "ERROR") || strings.HasPrefix(line, "+CME ERROR") {
			h.advanceSLC()
		}
	}
}

func (h *HFPHandler) parseCIND(body string) {
	if strings.Contains(body, "(") {
		// Indicator list form: ("call",(0,1)),("callsetup",(0-3)),...
		idx := 0
		for i := 0; i < len(body); i++ {
			if body[i] != '"' {
				continue
			}
			end := strings.IndexByte(body[i+1:], '"')
			if end < 0 {
				break
			}
			name := strings.ToLower(body[i+1 : i+1+end])
			// Top-level indicator names appear right after '(' (e.g. ("call",...)).
			if i > 0 && body[i-1] == '(' {
				idx++
				h.mu.Lock()
				switch name {
				case "call":
					h.callIdx = idx
				case "callsetup", "call_setup":
					h.callSetupIdx = idx
				case "callheld":
					h.callHeldIdx = idx
				}
				h.mu.Unlock()
			}
			i += end + 1
		}
		return
	}

	// Status value form: 0,0,1,4,0,2,0
	parts := strings.Split(body, ",")
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, p := range parts {
		val, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			continue
		}
		ind := i + 1
		switch ind {
		case h.callIdx:
			h.call = val
		case h.callSetupIdx:
			h.callSetup = val
		case h.callHeldIdx:
			h.callHeld = val
		}
	}
}

func (h *HFPHandler) parseCIEV(body string) {
	parts := strings.Split(body, ",")
	if len(parts) < 2 {
		return
	}
	idx, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	val, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	switch idx {
	case h.callIdx:
		h.call = val
		if val == 0 && h.callSetup == 0 {
			h.lastRing = time.Time{}
		}
	case h.callSetupIdx:
		h.callSetup = val
		if val == 1 {
			h.lastRing = h.now()
		} else if val == 0 {
			h.lastRing = time.Time{}
		}
	case h.callHeldIdx:
		h.callHeld = val
	}
}

func (h *HFPHandler) Answer() {
	h.sendAT("ATA\r")
}

func (h *HFPHandler) Hangup() {
	h.sendAT("AT+CHUP\r")
}

// HandlePhoneButton maps a steering-wheel Phone button press edge to ATA or AT+CHUP
// using current HFP +CIND/+CIEV call state (and active SCO status).
func (h *HFPHandler) HandlePhoneButton(activeSCO bool) string {
	now := h.now()

	h.mu.Lock()
	if h.session == nil && h.sendOverride == nil {
		h.mu.Unlock()
		return "no-hfp"
	}
	if !h.lastBtnTime.IsZero() && now.Sub(h.lastBtnTime) < 700*time.Millisecond {
		h.mu.Unlock()
		return "debounced"
	}

	ringing := h.callSetup == 1 || (h.call == 0 && !h.lastRing.IsZero() && now.Sub(h.lastRing) < 6*time.Second)
	var action string
	switch {
	case h.call > 0:
		action = "hangup"
		h.lastBtnTime = now
	case ringing:
		// Check incoming ring BEFORE activeSCO because phones with in-band ringtone
		// open SCO (activeSCO=true) while call=0 and callSetup=1.
		action = "answer"
		h.lastBtnTime = now
	case h.callSetup == 2 || h.callSetup == 3 || h.callHeld > 0 || activeSCO:
		action = "hangup"
		h.lastBtnTime = now
	default:
		action = "ignored-idle"
	}
	h.mu.Unlock()

	switch action {
	case "answer":
		log.Printf("[HFP] Phone button -> ATA (answer)")
		h.Answer()
	case "hangup":
		log.Printf("[HFP] Phone button -> AT+CHUP (hangup)")
		h.Hangup()
	}
	return action
}

func (h *HFPHandler) advanceSLC() {
	h.mu.Lock()
	h.step++
	step := h.step
	h.mu.Unlock()

	switch step {
	case 2:
		h.sendAT("AT+BAC=1\r")
	case 3:
		h.sendAT("AT+CIND=?\r")
	case 4:
		h.sendAT("AT+CIND?\r")
		// Watchdog: if phone didn't reply to AT+CIND? within 2s, retry once then try AT+CMER
		go func(sess *RFCOMMSession, dlci uint8) {
			time.Sleep(2 * time.Second)
			h.mu.Lock()
			stalled := (h.session == sess && h.dlci == dlci && h.step == 4)
			h.mu.Unlock()
			if stalled {
				log.Printf("[HFP] No reply to AT+CIND? after 2s -> retrying AT+CIND?")
				h.sendAT("AT+CIND?\r")
				time.Sleep(2 * time.Second)
				h.mu.Lock()
				stillStalled := (h.session == sess && h.dlci == dlci && h.step == 4)
				if stillStalled {
					h.step = 5
				}
				h.mu.Unlock()
				if stillStalled {
					log.Printf("[HFP] Still no reply to AT+CIND? -> sending AT+CMER=3,0,0,1")
					h.sendAT("AT+CMER=3,0,0,1\r")
				}
			}
		}(h.session, h.dlci)
	case 5:
		h.sendAT("AT+CMER=3,0,0,1\r")
	case 6:
		h.sendAT("AT+CHLD=?\r")
	case 7:
		log.Printf("[HFP] *** HANDS-FREE SLC ESTABLISHED! Phone should now launch Android Auto on Ch 1 ***")
		h.sendAT("AT+CLIP=1\r")
	case 8:
		if h.vgs >= 0 && h.vgs <= 15 {
			h.sendAT(fmt.Sprintf("AT+VGS=%d\r", h.vgs))
		}
	}
}
