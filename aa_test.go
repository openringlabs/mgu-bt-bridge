package main

import (
	"testing"
	"time"
)

func TestAAGateHoldsAndTriggersOnAllow(t *testing.T) {
	sentCh := make(chan []byte, 4)
	aa := NewAAHandler(AAConfig{
		IP:    "172.16.222.97",
		Port:  7612,
		SSID:  "DIRECT-BMW-MGU",
		PSK:   "testpsk",
		BSSID: "11:22:33:44:55:66",
	}, false)
	aa.sendOverride = func(pkt []byte) {
		cp := make([]byte, len(pkt))
		copy(cp, pkt)
		sentCh <- cp
	}

	aa.SetAllowed(false)
	aa.OnRFCOMMOpen(nil, 1)

	select {
	case pkt := <-sentCh:
		t.Fatalf("expected no AA packet while !allowed, got %d bytes", len(pkt))
	case <-time.After(750 * time.Millisecond):
	}

	// Enabling gate after RFCOMM Ch 1 is already open should immediately launch handshake.
	aa.SetAllowed(true)
	select {
	case pkt := <-sentCh:
		if len(pkt) < 4 || pkt[2] != 0x00 || pkt[3] != 0x01 {
			t.Fatalf("expected WifiStartRequest (msgId 1), got %x", pkt)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("timed out waiting for WifiStartRequest after SetAllowed(true)")
	}

	// Closing channel prevents delayed SetAllowed(true) from sending anything.
	aa.SetAllowed(false)
	aa.OnRFCOMMClose(nil, 1)
	aa.SetAllowed(true)
	select {
	case pkt := <-sentCh:
		t.Fatalf("expected no packet after OnRFCOMMClose, got %x", pkt)
	case <-time.After(600 * time.Millisecond):
	}
}
