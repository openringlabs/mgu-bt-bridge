package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	defaultCOD = 0x6C0420 // Car Audio / Hands-Free Telephony
)

func main() {
	vid := flag.String("vid", "auto", "USB vendor ID hex, or 'auto' to detect CSR8510 / Realtek RTL8761B(U)")
	pid := flag.String("pid", "auto", "USB product ID hex, or 'auto'")
	rtlFW := flag.String("rtl-fw", "", "Path to Realtek RTL8761B/BU epatch firmware (.bin/.dat); auto-searched if empty")
	rtlCfg := flag.String("rtl-cfg", "", "Optional path to Realtek RTL8761B/BU config TLV (.bin); auto-searched if empty")
	btName := flag.String("name", "auto", "Bluetooth Classic device name ('auto' reads P2PDevice.PeerName from ConnMan)")
	aapdIP := flag.String("ip", "172.16.222.97", "MGU aapd IP address")
	aapdPort := flag.Uint("port", 7612, "MGU aapd TCP port")
	wifiSSID := flag.String("ssid", "auto", "MGU Wi-Fi Direct SSID ('auto' reads /var/lib/connman/settings)")
	wifiPSK := flag.String("psk", "auto", "MGU Wi-Fi Direct passphrase ('auto' reads /var/lib/connman/settings)")
	wifiBSSID := flag.String("bssid", "auto", "MGU Wi-Fi Direct BSSID ('auto' reads p2p-wlan0-0 MAC)")
	keysPath := flag.String("keys", "/var/opt/mgu-bt-bridge/link_keys.json", "Path to persist Bluetooth link keys")
	autoConnect := flag.Bool("autoconnect", true, "Automatically page and connect HFP to paired phones")
	autoInterval := flag.Duration("autoconnect-interval", 5*time.Second, "Interval between auto-connect page attempts")
	autoWindow := flag.Duration("autoconnect-window", 2*time.Minute, "Duration after startup to actively page paired phones (0 = unlimited)")
	scoAudio := flag.Bool("sco-audio", true, "Bridge HFP SCO voice calls to MGU AudioManager/SmartX")
	amSource := flag.Uint("am-source", 291, "AudioManager sourceID for call playback (291=eSimCallSource, 274=AndroidAutoVoice)")
	amSink := flag.Uint("am-sink", 1024, "AudioManager sinkID for call playback (1024=MediaSink_Front)")
	amCapSource := flag.Uint("am-cap-source", 129, "AudioManager sourceID for call mic routing (129=Microphones, 0=skip)")
	amCapSink := flag.Uint("am-cap-sink", 398, "AudioManager sinkID for call mic routing (398=eSimCallSink, 0=skip)")
	amPlayDev := flag.String("am-play-dev", "smartx:eSimCallSource_CF_24_MONO", "SmartX ALSA playback device")
	amCapDev := flag.String("am-cap-dev", "smartx:eSimCallSink_CF_24_MONO", "SmartX ALSA capture device")
	scoAlt := flag.Uint("sco-alt", 0, "USB Interface 1 ISO altsetting (0=auto, 2=17B, 3=25B, 4=33B, 5=49B)")
	scoTXLen := flag.Uint("sco-tx-len", 0, "Override outgoing SCO packet payload bytes (0=controller tx_len)")
	wbs := flag.Bool("wbs", true, "Enable HFP Wideband Speech (mSBC 16 kHz HD Voice) when supported by the USB controller")
	hfpVGS := flag.Int("hfp-vgs", 15, "Initial HFP speaker gain 0..15 sent via AT+VGS after SLC (-1=disabled)")
	hfpNREC := flag.Bool("hfp-nrec", false, "Keep phone-side HFP EC/NR enabled (false sends AT+NREC=0 after SLC so only car ECNR runs)")
	scriptDir := flag.String("script-dir", "/var/opt/mgu-bt-bridge", "Directory for extracted helper scripts")
	pythonBin := flag.String("python", "/var/opt/mgu-python/versions/1.0.3/bin/python3", "Python3 binary path")
	nodeBin := flag.String("node", "/usr/bin/node", "Node.js binary path")
	pwfWatch := flag.Bool("pwf-watch", true, "Monitor BMW VehicleCondition (PWF) and disable BT when parked")
	pwfMaxPark := flag.Int("pwf-max-park", 3, "Max VehicleCondition state treated as parked/off (2=PARKEN_BN_IO, 3=STANDFUNKTIONEN_KUNDE_NICHT_IM_FZG)")
	pwfDebounce := flag.Duration("pwf-debounce", 2*time.Second, "Delay after entering parked state before disconnecting BT")
	pwfPoll := flag.Duration("pwf-poll", 3*time.Second, "Fallback VehicleCondition poll interval if getter is present")
	pwfUID := flag.Uint("pwf-uid", 5000, "UID/GID for SOME/IP watcher (5000=HMI allows PWF+Buttons, 12201=oap-mainapp PWF-only)")
	pwfConfig := flag.String("pwf-config", "", "Optional explicit path to de_bmw_infrastructure_VehicleCondition.json")
	aaMinPWF := flag.Int("aa-min-pwf", 7, "Minimum VehicleCondition state to start Android Auto without key sensor (7=PAD/ignition, 5=WOHNEN, 0=disabled)")
	aaKeyGate := flag.Bool("aa-key-gate", true, "Allow Android Auto during WOHNEN (5) when Vehicle2.statusKeySearch confirms key fob inside cabin")
	btnWatch := flag.Bool("btn-watch", true, "Monitor BMW steering-wheel Phone button over SOME/IP to answer/hangup HFP calls")
	telSnapback := flag.Bool("tel-snapback", true, "Snap back to Android Auto UI after steering-wheel TEL popup")
	logLevelFlag := flag.String("log-level", "info", "Log level: error, warn, info, debug, trace")
	verbose := flag.Bool("v", false, "Shorthand for -log-level=debug")
	flag.Parse()

	lvl, err := resolveEffectiveLogLevel(*logLevelFlag, *verbose)
	if err != nil {
		log.Fatalf("ERR %v", err)
	}
	setLogLevel(lvl)
	verbOn := lvl >= LevelDebug

	usb, err := OpenUSBTransport(*vid, *pid)
	if err != nil {
		log.Fatalf("ERR OpenUSBTransport: %v", err)
	}
	defer usb.Close()
	logDebugf("[USB] Opened %s (%s:%s)", usb.devPath, usb.vid, usb.pid)

	hci := NewHCIManager(usb, *keysPath, verbOn)
	l2cap := NewL2CAPManager(hci, verbOn)
	sdp := NewSDPServer(l2cap, verbOn)
	rfcomm := NewRFCOMMManager(l2cap, verbOn)
	hfp := NewHFPHandler(verbOn, *hfpVGS)
	aa := NewAAHandler(AAConfig{
		IP:    *aapdIP,
		Port:  uint32(*aapdPort),
		SSID:  *wifiSSID,
		PSK:   *wifiPSK,
		BSSID: *wifiBSSID,
	}, verbOn)

	l2cap.RegisterPSM(l2capPSMSDP, sdp)
	wbsActive := *wbs && usb.SupportsWBS()
	hfp.SetWBSEnabled(wbsActive)
	hfp.SetDisablePhoneNREC(!*hfpNREC)
	if wbsActive {
		logDebugf("[HFP] Wideband Speech (mSBC 16 kHz) enabled (AT+BAC=1,2)")
	} else {
		logDebugf("[HFP] Narrowband Speech (CVSD 8 kHz) only (wbs=%v, supportsWBS=%v)", *wbs, usb.SupportsWBS())
	}

	l2cap.RegisterPSM(l2capPSMRFCOMM, rfcomm)
	rfcomm.RegisterChannel(1, aa)
	rfcomm.RegisterChannel(2, hfp)

	audio := NewAudioBridge(AudioConfig{
		Enabled:     *scoAudio,
		SourceID:    uint16(*amSource),
		SinkID:      uint16(*amSink),
		CapSourceID: uint16(*amCapSource),
		CapSinkID:   uint16(*amCapSink),
		PlayDev:     *amPlayDev,
		CapDev:      *amCapDev,
		SCOAlt:      uint8(*scoAlt),
		SCOTXLen:    uint16(*scoTXLen),
		ScriptDir:   *scriptDir,
		PythonBin:   *pythonBin,
		NodeBin:     *nodeBin,
	}, usb)

	hfp.OnCodecSelected = func(codec uint8) {
		if err := hci.SetVoiceCodec(codec); err != nil {
			logErrorf("[HCI] ERR SetVoiceCodec(%d): %v", codec, err)
		}
	}

	hci.OnL2CAPPDU = l2cap.HandlePDU
	hci.OnACLDisconnected = func(handle uint16, reason byte) {
		audio.StopCall()
		l2cap.HandleDisconnect(handle)
	}
	hci.OnSCOConnected = func(handle uint16, txPktLen uint16, rxPktLen uint16) {
		codec := hci.VoiceCodec()
		go audio.StartCall(handle, txPktLen, codec)
	}
	hci.OnSCODisconnected = func(handle uint16, reason byte) {
		audio.StopCall()
	}
	hci.OnACLAuthenticated = func(handle uint16, addr [6]byte) {
		logDebugf("[AUTO] Authenticated with %s -> querying HFP AG SDP...", formatBDAddr(addr))
		agCh, err := sdp.QueryHFPAGChannel(handle)
		if err != nil {
			logWarnf("[AUTO] SDP HFP AG query failed: %v", err)
			return
		}
		logDebugf("[AUTO] Found phone HFP AG on RFCOMM channel %d -> connecting HFP...", agCh)
		if err := rfcomm.ConnectChannel(handle, agCh, hfp); err != nil {
			logWarnf("[AUTO] HFP RFCOMM connect failed: %v", err)
		}
	}

	stopCh := make(chan struct{})
	usbErrCh := make(chan error, 2)
	onUSBErr := func(err error) {
		select {
		case usbErrCh <- err:
		default:
		}
	}
	go usb.ReadEvents(stopCh, hci.HandleEvent, onUSBErr)
	go usb.ReadACL(stopCh, hci.HandleACL, onUSBErr)

	if err := EnsureRealtekFirmware(hci, *rtlFW, *rtlCfg); err != nil {
		close(stopCh)
		log.Fatalf("ERR Realtek firmware init: %v", err)
	}
	resolvedName := resolveBTName(*btName, "")
	if err := hci.Init(resolvedName, defaultCOD); err != nil {
		close(stopCh)
		log.Fatalf("ERR HCI Init: %v", err)
	}

	var onVehicleCondition func(state int, name string)
	var onKeySearch func(state int, name string)
	var onPWFFailOpen func()
	keyGateActive := *pwfWatch && *aaMinPWF > 0 && *aaKeyGate
	if *pwfWatch && *aaMinPWF > 0 {
		hci.SetAAAllowed(false)
		aa.SetAllowed(false)
		logDebugf("[AA] Key/ignition gate active (VehicleCondition >= %d, or WOHNEN>=5 with interior key-fob=%v)", *aaMinPWF, *aaKeyGate)
		var gateKnown, prevAllowed bool
		var pwfState, keyState int
		pwfName, keyName := "UNKNOWN", "UNKNOWN"
		setAAGate := func(allowed bool, reason string) {
			hci.SetAAAllowed(allowed)
			aa.SetAllowed(allowed)
			if !gateKnown || prevAllowed != allowed {
				gateKnown = true
				prevAllowed = allowed
				logInfof("[AA] Gate -> allowed=%v (%s)", allowed, reason)
			}
		}
		evalGate := func() {
			allowed := shouldAllowAA(*aaMinPWF, *aaKeyGate, pwfState, keyState)
			setAAGate(allowed, fmt.Sprintf("PWF=%d %s, Key=%d %s", pwfState, pwfName, keyState, keyName))
		}
		onVehicleCondition = func(state int, name string) {
			pwfState, pwfName = state, name
			evalGate()
		}
		onKeySearch = func(state int, name string) {
			keyState, keyName = state, name
			evalGate()
		}
		onPWFFailOpen = func() {
			setAAGate(true, "PWF watcher unavailable; failing open")
		}
	}

	if *autoConnect {
		go hci.AutoConnectLoop(stopCh, *autoInterval, *autoWindow)
	}
	if *pwfWatch || *btnWatch || keyGateActive {
		go StartPWFWatcher(stopCh, PWFConfig{
			Enabled:            *pwfWatch,
			MaxParkState:       *pwfMaxPark,
			Debounce:           *pwfDebounce,
			PollInterval:       *pwfPoll,
			KeyEnabled:         keyGateActive,
			BtnEnabled:         *btnWatch,
			BtnDebug:           lvl >= LevelTrace,
			TelSnapback:        *btnWatch && *telSnapback,
			UID:                uint32(*pwfUID),
			GID:                uint32(*pwfUID),
			ConfigPath:         *pwfConfig,
			ScriptDir:          *scriptDir,
			NodeBin:            *nodeBin,
			OnVehicleCondition: onVehicleCondition,
			OnKeySearch:        onKeySearch,
			OnFailOpen:         onPWFFailOpen,
			OnPhoneButton: func(btn, state string) {
				if btn == "TEL" && state == "DOWN" {
					action := hfp.HandlePhoneButton(hci.HasActiveSCO())
					if action == "answer" || action == "hangup" {
						logInfof("[BTN] Steering-wheel %s (%s) -> HFP action=%s", btn, state, action)
					} else {
						logDebugf("[BTN] Steering-wheel %s (%s) -> HFP action=%s", btn, state, action)
					}
				}
			},
		}, hci, verbOn)
	}

	resolvedSSID, resolvedPSK, resolvedBSSID := aa.cfg.resolveWifi()
	logInfof("mgu-bt-bridge READY (usb=%s:%s bt=%q wifi=%q bssid=%s aapd=%s:%d wbs=%v log=%s)",
		usb.vid, usb.pid, resolvedName, resolvedSSID, resolvedBSSID, *aapdIP, *aapdPort, wbsActive, lvl)
	if resolvedPSK == "" || resolvedBSSID == "" || resolvedBSSID == "00:00:00:00:00:00" {
		logWarnf("[AA] WARN Wi-Fi Direct PSK and/or BSSID unavailable (checked ConnMan/sysfs + CLI flags); configure via /var/lib/connman/settings or -ssid/-psk/-bssid")
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sigCh:
		logInfof("Shutting down mgu-bt-bridge...")
		audio.StopCall()
		close(stopCh)
	case err := <-usbErrCh:
		logErrorf("USB transport disconnected (%v), exiting for service restart...", err)
		audio.StopCall()
		close(stopCh)
		usb.Close()
		os.Exit(1)
	}
}
