package main

import (
	"testing"
	"time"
)

func TestHFPHandlePhoneButtonCallStates(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var sent []string

	h := NewHFPHandler(false, 15)
	h.now = func() time.Time { return now }
	h.sendOverride = func(cmd string) { sent = append(sent, cmd) }

	// Load +CIND indicator layout (with custom ordering to verify index mapping).
	h.OnRFCOMMData(nil, 2, []byte("+CIND: (\"service\",(0-1)),(\"call\",(0,1)),(\"callsetup\",(0-3)),(\"callheld\",(0-2))\r\n"))
	h.OnRFCOMMData(nil, 2, []byte("+CIND: 1,0,0,0\r\n"))

	// Idle -> ignored.
	if got := h.HandlePhoneButton(false); got != "ignored-idle" {
		t.Fatalf("idle HandlePhoneButton = %q, want ignored-idle", got)
	}
	if len(sent) != 0 {
		t.Fatalf("expected no AT command when idle, got %v", sent)
	}

	// Incoming ringing (+CIEV callsetup=1) -> ATA, even when in-band ringtone opens SCO (activeSCO=true).
	h.OnRFCOMMData(nil, 2, []byte("+CIEV: 3,1\r\n"))
	if got := h.HandlePhoneButton(true); got != "answer" {
		t.Fatalf("ringing with in-band SCO HandlePhoneButton = %q, want answer", got)
	}
	if len(sent) != 1 || sent[0] != "ATA\r" {
		t.Fatalf("expected ATA\\r, got %v", sent)
	}

	// Debounce within 700ms prevents accidental double trigger.
	now = now.Add(300 * time.Millisecond)
	if got := h.HandlePhoneButton(false); got != "debounced" {
		t.Fatalf("within debounce HandlePhoneButton = %q, want debounced", got)
	}

	// Active call (+CIEV call=1, callsetup=0) after debounce -> AT+CHUP.
	now = now.Add(1 * time.Second)
	h.OnRFCOMMData(nil, 2, []byte("+CIEV: 2,1\r\n+CIEV: 3,0\r\n"))
	if got := h.HandlePhoneButton(true); got != "hangup" {
		t.Fatalf("active call HandlePhoneButton = %q, want hangup", got)
	}
	if len(sent) != 2 || sent[1] != "AT+CHUP\r" {
		t.Fatalf("expected AT+CHUP\\r, got %v", sent)
	}

	// Call ends -> idle again.
	now = now.Add(1 * time.Second)
	h.OnRFCOMMData(nil, 2, []byte("+CIEV: 2,0\r\n"))
	if got := h.HandlePhoneButton(false); got != "ignored-idle" {
		t.Fatalf("after call end HandlePhoneButton = %q, want ignored-idle", got)
	}

	// Outgoing dialing (callsetup=2) -> AT+CHUP.
	h.OnRFCOMMData(nil, 2, []byte("+CIEV: 3,2\r\n"))
	if got := h.HandlePhoneButton(false); got != "hangup" {
		t.Fatalf("outgoing dialing HandlePhoneButton = %q, want hangup", got)
	}
	if len(sent) != 3 || sent[2] != "AT+CHUP\r" {
		t.Fatalf("expected AT+CHUP\\r for dialing cancel, got %v", sent)
	}

	// Fallback RING detection if +CIEV was skipped.
	now = now.Add(1 * time.Second)
	h.OnRFCOMMData(nil, 2, []byte("+CIEV: 3,0\r\nRING\r\n"))
	if got := h.HandlePhoneButton(false); got != "answer" {
		t.Fatalf("RING fallback HandlePhoneButton = %q, want answer", got)
	}
}

func TestHFPWidebandCodecNegotiation(t *testing.T) {
	// 1. WBS enabled -> advertises AT+BAC=1,2 and accepts +BCS: 2
	var sent []string
	var selected []uint8
	h := NewHFPHandler(false, 15)
	h.SetWBSEnabled(true)
	h.sendOverride = func(cmd string) { sent = append(sent, cmd) }
	h.OnCodecSelected = func(c uint8) { selected = append(selected, c) }

	// Step 1 -> +BRSF triggers advanceSLC -> AT+BAC=1,2\r
	h.step = 1
	h.OnRFCOMMData(nil, 2, []byte("+BRSF: 1007\r\nOK\r\n"))
	if len(sent) == 0 || sent[0] != "AT+BAC=1,2\r" {
		t.Fatalf("expected AT+BAC=1,2\\r, got %v", sent)
	}

	// Phone selects mSBC (+BCS: 2)
	h.OnRFCOMMData(nil, 2, []byte("+BCS: 2\r\n"))
	if got := h.SelectedCodec(); got != 2 {
		t.Fatalf("SelectedCodec = %d, want 2", got)
	}
	if len(selected) != 1 || selected[0] != 2 {
		t.Fatalf("OnCodecSelected callbacks = %v, want [2]", selected)
	}
	if got := sent[len(sent)-1]; got != "AT+BCS=2\r" {
		t.Fatalf("expected AT+BCS=2\\r, got %q", got)
	}

	// 2. WBS disabled -> advertises AT+BAC=1 and rejects +BCS: 2 with AT+BAC=1
	sent = nil
	selected = nil
	hNarrow := NewHFPHandler(false, 15)
	hNarrow.SetWBSEnabled(false)
	hNarrow.sendOverride = func(cmd string) { sent = append(sent, cmd) }
	hNarrow.OnCodecSelected = func(c uint8) { selected = append(selected, c) }
	hNarrow.step = 1

	hNarrow.OnRFCOMMData(nil, 2, []byte("+BRSF: 1007\r\nOK\r\n"))
	if len(sent) == 0 || sent[0] != "AT+BAC=1\r" {
		t.Fatalf("expected AT+BAC=1\\r, got %v", sent)
	}
	hNarrow.OnRFCOMMData(nil, 2, []byte("+BCS: 2\r\n"))
	if got := hNarrow.SelectedCodec(); got != 1 {
		t.Fatalf("narrowband SelectedCodec = %d, want 1", got)
	}
	if len(selected) != 0 {
		t.Fatalf("expected no OnCodecSelected when rejecting +BCS: 2, got %v", selected)
	}
	if got := sent[len(sent)-1]; got != "AT+BAC=1\r" {
		t.Fatalf("expected fallback AT+BAC=1\\r on rejected +BCS: 2, got %q", got)
	}
}

func driveSLCToStep7(h *HFPHandler) {
	h.step = 1
	h.OnRFCOMMData(nil, 2, []byte("+BRSF: 1007\r\nOK\r\n"))
	h.OnRFCOMMData(nil, 2, []byte("OK\r\n"))
	h.OnRFCOMMData(nil, 2, []byte("+CIND: (\"call\",(0,1))\r\nOK\r\n"))
	h.OnRFCOMMData(nil, 2, []byte("+CIND: 0\r\nOK\r\n"))
	h.OnRFCOMMData(nil, 2, []byte("OK\r\n"))
	h.OnRFCOMMData(nil, 2, []byte("OK\r\n"))
}

func TestHFPDisablePhoneNREC(t *testing.T) {
	var sent []string
	h := NewHFPHandler(false, 15)
	h.SetDisablePhoneNREC(true)
	h.sendOverride = func(cmd string) { sent = append(sent, cmd) }

	driveSLCToStep7(h)
	// Step 7 sends AT+CLIP=1\r; next OK moves to step 8 -> AT+VGS=15\r; next OK -> AT+NREC=0\r
	if len(sent) == 0 || sent[len(sent)-1] != "AT+CLIP=1\r" {
		t.Fatalf("expected AT+CLIP=1\\r at step 7, got %v", sent)
	}
	h.OnRFCOMMData(nil, 2, []byte("OK\r\n"))
	if sent[len(sent)-1] != "AT+VGS=15\r" {
		t.Fatalf("expected AT+VGS=15\\r before AT+NREC=0, got %v", sent)
	}
	h.OnRFCOMMData(nil, 2, []byte("OK\r\n"))
	if sent[len(sent)-1] != "AT+NREC=0\r" {
		t.Fatalf("expected AT+NREC=0\\r after AT+VGS, got %v", sent)
	}
	if h.step != 9 {
		t.Fatalf("expected step=9 after AT+NREC=0, got %d", h.step)
	}

	// With vgs=-1, step 7 OK falls through directly from step 8 to AT+NREC=0\r (step 9)
	sent = nil
	hNoVGS := NewHFPHandler(false, -1)
	hNoVGS.SetDisablePhoneNREC(true)
	hNoVGS.sendOverride = func(cmd string) { sent = append(sent, cmd) }

	driveSLCToStep7(hNoVGS)
	hNoVGS.OnRFCOMMData(nil, 2, []byte("OK\r\n"))
	if len(sent) == 0 || sent[len(sent)-1] != "AT+NREC=0\r" {
		t.Fatalf("expected direct AT+NREC=0\\r when vgs=-1, got %v", sent)
	}
	if hNoVGS.step != 9 {
		t.Fatalf("expected step=9 after direct AT+NREC=0 (vgs=-1), got %d", hNoVGS.step)
	}
}
