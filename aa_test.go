package main

import (
	"bytes"
	"os"
	"path/filepath"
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

func TestResolveWifiFromConnmanAndSysfsDynamic(t *testing.T) {
	dir := t.TempDir()
	connmanPath := filepath.Join(dir, "settings")
	macPath := filepath.Join(dir, "address")

	initial := `[global]
OfflineMode=false

[P2P]
Enable=true
P2PDevice.PeerName=BMW 12345
P2PDevice.SsidPostfix=BMW 12345
P2PDevice.Passphrase=initial_pass
`
	if err := os.WriteFile(connmanPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(macPath, []byte("02:11:22:33:44:5a\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if got := resolveBTName("auto", connmanPath); got != "BMW 12345" {
		t.Fatalf("resolveBTName(auto) = %q, want %q", got, "BMW 12345")
	}
	if got := resolveBTName("Custom MGU", connmanPath); got != "Custom MGU" {
		t.Fatalf("resolveBTName(explicit) = %q, want %q", got, "Custom MGU")
	}

	cfg := AAConfig{
		IP:                  "172.16.222.97",
		Port:                7612,
		SSID:                "auto",
		PSK:                 "auto",
		BSSID:               "auto",
		ConnmanSettingsPath: connmanPath,
		P2PAddrPath:         macPath,
		P2PAddrGlob:         filepath.Join(dir, "none-*"),
	}
	ssid, psk, bssid := cfg.resolveWifi()
	if ssid != "DIRECT-BMW 12345" || psk != "initial_pass" || bssid != "02:11:22:33:44:5A" {
		t.Fatalf("resolveWifi initial = (%q, %q, %q)", ssid, psk, bssid)
	}

	// Updating ConnMan settings is picked up dynamically on the next WifiInfoResponse without restart.
	updated := "[P2P]\nP2PDevice.SsidPostfix=BMW 12345\nP2PDevice.Passphrase=rotated=psk!\n"
	if err := os.WriteFile(connmanPath, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	aa := NewAAHandler(cfg, false)
	pkt := aa.buildWifiInfoResponse()
	if !bytes.Contains(pkt, []byte("rotated=psk!")) {
		t.Fatalf("expected updated passphrase in WifiInfoResponse packet, got %x", pkt)
	}
	if !bytes.Contains(pkt, []byte("DIRECT-BMW 12345")) || !bytes.Contains(pkt, []byte("02:11:22:33:44:5A")) {
		t.Fatalf("expected SSID and uppercased BSSID in packet, got %x", pkt)
	}

	// Explicit overrides stay untouched even when ConnMan exists.
	explicit := AAConfig{
		SSID:                "CUSTOM-SSID",
		PSK:                 "explicit_psk",
		BSSID:               "11:22:33:44:55:66",
		ConnmanSettingsPath: connmanPath,
		P2PAddrPath:         macPath,
	}
	es, ep, eb := explicit.resolveWifi()
	if es != "CUSTOM-SSID" || ep != "explicit_psk" || eb != "11:22:33:44:55:66" {
		t.Fatalf("explicit override mutated: (%q, %q, %q)", es, ep, eb)
	}

	// Placeholder values ("CHANGE_ME", zero MAC) also resolve from ConnMan/sysfs.
	placeholder := cfg
	placeholder.PSK = "CHANGE_ME"
	placeholder.BSSID = "00:00:00:00:00:00"
	_, pp, pb := placeholder.resolveWifi()
	if pp != "rotated=psk!" || pb != "02:11:22:33:44:5A" {
		t.Fatalf("placeholder resolution = (%q, %q)", pp, pb)
	}
}
