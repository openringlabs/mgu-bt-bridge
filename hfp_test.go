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
