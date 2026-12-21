package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

const (
	appVersion = "2.0.1"
	defaultCOD = 0x6C0420 // Car Audio / Hands-Free Telephony
)

var errShuttingDown = errors.New("shutting down")

type bridgeConfig struct {
	vid          string
	pid          string
	usbPoll      time.Duration
	rtlFW        string
	rtlCfg       string
	btName       string
	aapdIP       string
	aapdPort     uint
	wifiSSID     string
	wifiPSK      string
	wifiBSSID    string
	keysPath     string
	autoConnect  bool
	autoInterval time.Duration
	autoWindow   time.Duration
	scoAudio     bool
	amSource     uint
	amSink       uint
	amCapSource  uint
	amCapSink    uint
	amPlayDev    string
	amCapDev     string
	scoAlt       uint
	scoTXLen     uint
	wbs          bool
	hfpVGS       int
	hfpNREC      bool
	scriptDir    string
	pythonBin    string
	nodeBin      string
	pwfWatch     bool
	pwfMaxPark   int
	pwfDebounce  time.Duration
	pwfPoll      time.Duration
	pwfUID       uint
	pwfConfig    string
	aaMinPWF     int
	aaKeyGate    bool
	btnWatch     bool
	telSnapback  bool
}

func waitForUSBTransport(stopCh <-chan struct{}, vid, pid string, pollInterval time.Duration, openFn func(string, string) (*USBTransport, error)) (*USBTransport, error) {
	usb, err := openFn(vid, pid)
	if err == nil {
		return usb, nil
	}
	if pollInterval <= 0 {
		return nil, err
	}

	var lastErr string
	logMiss := func(openErr error) {
		msg := openErr.Error()
		if msg == lastErr {
			return
		}
		lastErr = msg
		if errors.Is(openErr, errNoUSBAdapter) {
			logInfof("[USB] %v; waiting in-process for dongle (poll=%v)...", openErr, pollInterval)
		} else {
			logWarnf("[USB] WARN OpenUSBTransport: %v; retrying in %v...", openErr, pollInterval)
		}
	}
	logMiss(err)

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return nil, errShuttingDown
		case <-ticker.C:
			usb, err = openFn(vid, pid)
			if err == nil {
				logInfof("[USB] Bluetooth adapter detected (%s:%s on %s)", usb.vid, usb.pid, usb.devPath)
				return usb, nil
			}
			logMiss(err)
		}
	}
}

func sleepOrStop(stopCh <-chan struct{}, d time.Duration) bool {
	if d <= 0 {
		select {
		case <-stopCh:
			return true
		default:
			return false
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-stopCh:
		return true
	case <-t.C:
		return false
	}
}

func runBridgeSession(quitCh <-chan struct{}, cfg bridgeConfig, lvl LogLevel, usb *USBTransport) (bool, error) {
	verbOn := lvl >= LevelDebug
	logDebugf("[USB] Opened %s (%s:%s)", usb.devPath, usb.vid, usb.pid)

	hci := NewHCIManager(usb, cfg.keysPath, verbOn)
	l2cap := NewL2CAPManager(hci, verbOn)
	sdp := NewSDPServer(l2cap, verbOn)
	rfcomm := NewRFCOMMManager(l2cap, verbOn)
	hfp := NewHFPHandler(verbOn, cfg.hfpVGS)
	aa := NewAAHandler(AAConfig{
		IP:    cfg.aapdIP,
		Port:  uint32(cfg.aapdPort),
		SSID:  cfg.wifiSSID,
		PSK:   cfg.wifiPSK,
		BSSID: cfg.wifiBSSID,
	}, verbOn)

	l2cap.RegisterPSM(l2capPSMSDP, sdp)
	wbsActive := cfg.wbs && usb.SupportsWBS()
	hfp.SetWBSEnabled(wbsActive)
	hfp.SetDisablePhoneNREC(!cfg.hfpNREC)
	if wbsActive {
		logDebugf("[HFP] Wideband Speech (mSBC 16 kHz) enabled (AT+BAC=1,2)")
	} else {
		logDebugf("[HFP] Narrowband Speech (CVSD 8 kHz) only (wbs=%v, supportsWBS=%v)", cfg.wbs, usb.SupportsWBS())
	}

	l2cap.RegisterPSM(l2capPSMRFCOMM, rfcomm)
	rfcomm.RegisterChannel(1, aa)
	rfcomm.RegisterChannel(2, hfp)

	audio := NewAudioBridge(AudioConfig{
		Enabled:     cfg.scoAudio,
		SourceID:    uint16(cfg.amSource),
		SinkID:      uint16(cfg.amSink),
		CapSourceID: uint16(cfg.amCapSource),
		CapSinkID:   uint16(cfg.amCapSink),
		PlayDev:     cfg.amPlayDev,
		CapDev:      cfg.amCapDev,
		SCOAlt:      uint8(cfg.scoAlt),
		SCOTXLen:    uint16(cfg.scoTXLen),
		ScriptDir:   cfg.scriptDir,
		PythonBin:   cfg.pythonBin,
		NodeBin:     cfg.nodeBin,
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

	var ioWg sync.WaitGroup
	var bgWg sync.WaitGroup
	var stopOnce sync.Once
	cleanup := func() {
		stopOnce.Do(func() {
			audio.StopCall()
			close(stopCh)
			usb.Close()
			ioWg.Wait()
			bgWg.Wait()
		})
	}

	ioWg.Add(2)
	go func() {
		defer ioWg.Done()
		usb.ReadEvents(stopCh, hci.HandleEvent, onUSBErr)
	}()
	go func() {
		defer ioWg.Done()
		usb.ReadACL(stopCh, hci.HandleACL, onUSBErr)
	}()

	if err := EnsureRealtekFirmware(hci, cfg.rtlFW, cfg.rtlCfg); err != nil {
		cleanup()
		return true, fmt.Errorf("Realtek firmware init: %w", err)
	}
	resolvedName := resolveBTName(cfg.btName, "")
	if err := hci.Init(resolvedName, defaultCOD); err != nil {
		cleanup()
		return true, fmt.Errorf("HCI Init: %w", err)
	}

	var onVehicleCondition func(state int, name string)
	var onKeySearch func(state int, name string)
	var onPWFFailOpen func()
	keyGateActive := cfg.pwfWatch && cfg.aaMinPWF > 0 && cfg.aaKeyGate
	if cfg.pwfWatch && cfg.aaMinPWF > 0 {
		hci.SetAAAllowed(false)
		aa.SetAllowed(false)
		logDebugf("[AA] Key/ignition gate active (VehicleCondition >= %d, or WOHNEN>=5 with interior key-fob=%v)", cfg.aaMinPWF, cfg.aaKeyGate)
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
			allowed := shouldAllowAA(cfg.aaMinPWF, cfg.aaKeyGate, pwfState, keyState)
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

	if cfg.autoConnect {
		bgWg.Add(1)
		go func() {
			defer bgWg.Done()
			hci.AutoConnectLoop(stopCh, cfg.autoInterval, cfg.autoWindow)
		}()
	}
	if cfg.pwfWatch || cfg.btnWatch || keyGateActive {
		bgWg.Add(1)
		go func() {
			defer bgWg.Done()
			StartPWFWatcher(stopCh, PWFConfig{
				Enabled:            cfg.pwfWatch,
				MaxParkState:       cfg.pwfMaxPark,
				Debounce:           cfg.pwfDebounce,
				PollInterval:       cfg.pwfPoll,
				KeyEnabled:         keyGateActive,
				BtnEnabled:         cfg.btnWatch,
				BtnDebug:           lvl >= LevelTrace,
				TelSnapback:        cfg.btnWatch && cfg.telSnapback,
				UID:                uint32(cfg.pwfUID),
				GID:                uint32(cfg.pwfUID),
				ConfigPath:         cfg.pwfConfig,
				ScriptDir:          cfg.scriptDir,
				NodeBin:            cfg.nodeBin,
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
		}()
	}

	resolvedSSID, resolvedPSK, resolvedBSSID := aa.cfg.resolveWifi()
	logInfof("mgu-bt-bridge v%s READY (usb=%s:%s bt=%q wifi=%q bssid=%s aapd=%s:%d wbs=%v log=%s)",
		appVersion, usb.vid, usb.pid, resolvedName, resolvedSSID, resolvedBSSID, cfg.aapdIP, cfg.aapdPort, wbsActive, lvl)
	if resolvedPSK == "" || resolvedBSSID == "" || resolvedBSSID == "00:00:00:00:00:00" {
		logWarnf("[AA] WARN Wi-Fi Direct PSK and/or BSSID unavailable (checked ConnMan/sysfs + CLI flags); configure via /var/lib/connman/settings or -ssid/-psk/-bssid")
	}

	select {
	case <-quitCh:
		logInfof("Shutting down mgu-bt-bridge...")
		cleanup()
		return false, nil
	case err := <-usbErrCh:
		if cfg.usbPoll > 0 {
			logWarnf("[USB] USB transport disconnected (%v); waiting for adapter reconnect...", err)
		} else {
			logErrorf("USB transport disconnected (%v), exiting for service restart...", err)
		}
		cleanup()
		return cfg.usbPoll > 0, nil
	}
}

func main() {
	showVer := flag.Bool("version", false, "Print version and exit")
	vid := flag.String("vid", "auto", "USB vendor ID hex, or 'auto' to detect CSR8510 / Realtek RTL8761B(U)")
	pid := flag.String("pid", "auto", "USB product ID hex, or 'auto'")
	usbPoll := flag.Duration("usb-poll", 5*time.Second, "Poll interval when waiting for a USB Bluetooth adapter (0=exit immediately)")
	logExportPoll := flag.Duration("log-export-poll", 5*time.Second, "Poll interval for sentinel USB log export and export requests (0=disabled)")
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

	if *showVer {
		fmt.Printf("mgu-bt-bridge %s\n", appVersion)
		return
	}

	lvl, err := resolveEffectiveLogLevel(*logLevelFlag, *verbose)
	if err != nil {
		log.Fatalf("ERR %v", err)
	}
	setLogLevel(lvl)

	cfg := bridgeConfig{
		vid:          *vid,
		pid:          *pid,
		usbPoll:      *usbPoll,
		rtlFW:        *rtlFW,
		rtlCfg:       *rtlCfg,
		btName:       *btName,
		aapdIP:       *aapdIP,
		aapdPort:     *aapdPort,
		wifiSSID:     *wifiSSID,
		wifiPSK:      *wifiPSK,
		wifiBSSID:    *wifiBSSID,
		keysPath:     *keysPath,
		autoConnect:  *autoConnect,
		autoInterval: *autoInterval,
		autoWindow:   *autoWindow,
		scoAudio:     *scoAudio,
		amSource:     *amSource,
		amSink:       *amSink,
		amCapSource:  *amCapSource,
		amCapSink:    *amCapSink,
		amPlayDev:    *amPlayDev,
		amCapDev:     *amCapDev,
		scoAlt:       *scoAlt,
		scoTXLen:     *scoTXLen,
		wbs:          *wbs,
		hfpVGS:       *hfpVGS,
		hfpNREC:      *hfpNREC,
		scriptDir:    *scriptDir,
		pythonBin:    *pythonBin,
		nodeBin:      *nodeBin,
		pwfWatch:     *pwfWatch,
		pwfMaxPark:   *pwfMaxPark,
		pwfDebounce:  *pwfDebounce,
		pwfPoll:      *pwfPoll,
		pwfUID:       *pwfUID,
		pwfConfig:    *pwfConfig,
		aaMinPWF:     *aaMinPWF,
		aaKeyGate:    *aaKeyGate,
		btnWatch:     *btnWatch,
		telSnapback:  *telSnapback,
	}

	quitCh := make(chan struct{})
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		close(quitCh)
	}()

	var exportWg sync.WaitGroup
	if *logExportPoll > 0 {
		exportWg.Add(1)
		go func() {
			defer exportWg.Done()
			StartUSBLogExporter(quitCh, *logExportPoll)
		}()
	}
	defer exportWg.Wait()

	for {
		usb, err := waitForUSBTransport(quitCh, cfg.vid, cfg.pid, cfg.usbPoll, OpenUSBTransport)
		if err != nil {
			if errors.Is(err, errShuttingDown) {
				logInfof("Shutting down mgu-bt-bridge...")
				return
			}
			log.Fatalf("ERR OpenUSBTransport: %v", err)
		}

		retry, sessionErr := runBridgeSession(quitCh, cfg, lvl, usb)
		if sessionErr != nil {
			if !retry || cfg.usbPoll <= 0 {
				log.Fatalf("ERR %v", sessionErr)
			}
			logWarnf("[USB] WARN %v; retrying in %v...", sessionErr, cfg.usbPoll)
			if sleepOrStop(quitCh, cfg.usbPoll) {
				logInfof("Shutting down mgu-bt-bridge...")
				return
			}
			continue
		}
		if !retry {
			return
		}
		if cfg.usbPoll <= 0 {
			os.Exit(1)
		}
	}
}
