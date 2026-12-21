package main

import (
	"bufio"
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed scripts/pwf_watcher.js
var pwfWatcherJS []byte

type PWFConfig struct {
	Enabled        bool
	MaxParkState   int           // 1..3 (PARKEN_BN_NIO=1, PARKEN_BN_IO=2, STANDFUNKTIONEN_KUNDE_NICHT_IM_FZG=3)
	Debounce       time.Duration // delay before sleeping BT after entering parked state
	PollInterval       time.Duration // optional getValue fallback poll if getter exists
	KeyEnabled         bool          // monitor Vehicle2.statusKeySearch indoor key-fob presence
	BtnEnabled         bool          // monitor steering-wheel Phone button via SteeringWheelPushButton
	BtnDebug           bool          // log other steering-wheel / FrontCCU button changes
	TelSnapback        bool          // snap back to AA UI after steering-wheel TEL popup
	UID                uint32
	GID                uint32
	ConfigPath         string
	SWPBConfigPath     string
	FCCUConfigPath     string
	ScriptDir          string
	NodeBin            string
	OnPhoneButton      func(button, state string)
	OnVehicleCondition func(state int, name string)
	OnKeySearch        func(state int, name string)
	OnFailOpen         func()
}

func isKeyInsideCabin(keyState int) bool {
	return keyState == 3 || keyState == 4
}

func shouldAllowAA(minPWF int, keyGate bool, pwfState int, keyState int) bool {
	if minPWF <= 0 {
		return true
	}
	if pwfState >= minPWF {
		return true
	}
	return keyGate && pwfState >= 5 && isKeyInsideCabin(keyState)
}

type btPowerControl interface {
	SetParked(parked bool) error
	HasActiveSCO() bool
}

type pwfController struct {
	cfg    PWFConfig
	radio  btPowerControl
	timers afterFunc

	mu            sync.Mutex
	lastState     int
	lastName      string
	parkedApplied bool
	pendingGen    uint64
	parkTimer     stopTimer
}

type stopTimer interface {
	Stop() bool
}

type afterFunc func(d time.Duration, fn func()) stopTimer

func realAfterFunc(d time.Duration, fn func()) stopTimer {
	return time.AfterFunc(d, fn)
}

func newPWFController(cfg PWFConfig, radio btPowerControl) *pwfController {
	return &pwfController{
		cfg:    cfg,
		radio:  radio,
		timers: realAfterFunc,
	}
}

func (c *pwfController) OnState(state int, name string) {
	if state < 1 || state > 12 {
		return
	}

	var wakeNow bool
	var schedulePark bool
	var gen uint64

	c.mu.Lock()
	prev := c.lastState
	c.lastState = state
	c.lastName = name

	if state <= c.cfg.MaxParkState {
		if !c.parkedApplied && c.parkTimer == nil {
			c.pendingGen++
			gen = c.pendingGen
			schedulePark = true
		}
	} else {
		// Awake state (WOHNEN=5, PRUEFEN_ANALYSE_DIAGNOSE=7, FAHRBEREITSCHAFT_HERSTELLEN=8, FAHREN=10, FAHRBEREITSCHAFT_BEENDEN=12)
		if c.parkTimer != nil {
			c.parkTimer.Stop()
			c.parkTimer = nil
			c.pendingGen++
		}
		if c.parkedApplied {
			c.parkedApplied = false
			wakeNow = true
		}
	}
	c.mu.Unlock()

	if prev != state {
		logDebugf("[PWF] VehicleCondition -> %d (%s)", state, name)
	}
	if c.cfg.OnVehicleCondition != nil {
		c.cfg.OnVehicleCondition(state, name)
	}

	if wakeNow {
		if err := c.radio.SetParked(false); err != nil {
			logWarnf("[PWF] WARN SetParked(false) failed: %v", err)
		}
		return
	}

	if schedulePark {
		if c.cfg.Debounce <= 0 {
			c.tryPark(gen)
			return
		}
		c.mu.Lock()
		// Double-check state didn't change between lock/unlock
		if c.pendingGen == gen && c.lastState >= 1 && c.lastState <= c.cfg.MaxParkState && !c.parkedApplied {
			c.parkTimer = c.timers(c.cfg.Debounce, func() {
				c.tryPark(gen)
			})
		}
		c.mu.Unlock()
	}
}

func (c *pwfController) tryPark(gen uint64) {
	c.mu.Lock()
	if c.pendingGen != gen || c.lastState < 1 || c.lastState > c.cfg.MaxParkState || c.parkedApplied {
		c.parkTimer = nil
		c.mu.Unlock()
		return
	}
	c.parkTimer = nil
	c.mu.Unlock()

	if c.radio.HasActiveSCO() {
		retry := c.cfg.Debounce
		if retry < 2*time.Second {
			retry = 2 * time.Second
		}
		logDebugf("[PWF] Parked state (%d/%s) observed, but SCO call is active; retrying in %v", c.lastState, c.lastName, retry)
		c.mu.Lock()
		if c.pendingGen == gen && c.lastState >= 1 && c.lastState <= c.cfg.MaxParkState && !c.parkedApplied {
			c.parkTimer = c.timers(retry, func() {
				c.tryPark(gen)
			})
		}
		c.mu.Unlock()
		return
	}

	if err := c.radio.SetParked(true); err != nil {
		logWarnf("[PWF] WARN SetParked(true) failed (leaving BT state unchanged): %v", err)
		return
	}

	c.mu.Lock()
	// Only mark parkedApplied if we didn't wake up concurrently during SetParked(true).
	if c.lastState >= 1 && c.lastState <= c.cfg.MaxParkState && c.pendingGen == gen {
		c.parkedApplied = true
	} else {
		c.mu.Unlock()
		_ = c.radio.SetParked(false)
		return
	}
	c.mu.Unlock()
}

func (c *pwfController) Stop() {
	c.mu.Lock()
	if c.parkTimer != nil {
		c.parkTimer.Stop()
		c.parkTimer = nil
	}
	c.pendingGen++
	c.mu.Unlock()
}

func (c *pwfController) ResetOnFailure() {
	c.Stop()
	c.mu.Lock()
	wasParked := c.parkedApplied
	c.parkedApplied = false
	c.mu.Unlock()
	if wasParked {
		if err := c.radio.SetParked(false); err != nil {
			logWarnf("[PWF] WARN failed to restore scan on watcher exit: %v", err)
		}
	}
	if c.cfg.OnFailOpen != nil {
		c.cfg.OnFailOpen()
	}
}

func cacheOAPSomeipConfig(dir, globPattern, fileName string) string {
	matches, _ := filepath.Glob(globPattern)
	for _, m := range matches {
		data, rerr := os.ReadFile(m)
		if rerr == nil && len(data) > 0 {
			cached := filepath.Join(dir, fileName)
			if werr := os.WriteFile(cached, data, 0644); werr == nil {
				return cached
			}
			return m
		}
	}
	return ""
}

func preparePWFScripts(cfg PWFConfig) (jsPath, vcPath, swpbPath, fccuPath string, err error) {
	dir := cfg.ScriptDir
	if dir == "" {
		dir = "/tmp"
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", "", "", "", err
	}
	jsPath = filepath.Join(dir, "pwf_watcher.js")
	if err := os.WriteFile(jsPath, pwfWatcherJS, 0644); err != nil {
		return "", "", "", "", err
	}

	vcPath = cfg.ConfigPath
	if vcPath == "" && cfg.Enabled {
		vcPath = cacheOAPSomeipConfig(dir,
			"/var/opt/public/oap/oap_*/someipInterfaces/de_bmw_infrastructure_VehicleCondition.json",
			"de_bmw_infrastructure_VehicleCondition.json")
	}
	swpbPath = cfg.SWPBConfigPath
	if swpbPath == "" && cfg.BtnEnabled {
		swpbPath = cacheOAPSomeipConfig(dir,
			"/var/opt/public/oap/oap_*/someipInterfaces/de_bmw_infotainment_controlelements_SteeringWheelPushButton.json",
			"de_bmw_infotainment_controlelements_SteeringWheelPushButton.json")
	}
	fccuPath = cfg.FCCUConfigPath
	if fccuPath == "" && cfg.BtnEnabled && cfg.BtnDebug {
		fccuPath = cacheOAPSomeipConfig(dir,
			"/var/opt/public/oap/oap_*/someipInterfaces/de_bmw_infotainment_controlelements_FrontCCU.json",
			"de_bmw_infotainment_controlelements_FrontCCU.json")
	}
	return jsPath, vcPath, swpbPath, fccuPath, nil
}

func parseStateLine(line, prefix string) (state int, name string, ok bool) {
	if !strings.HasPrefix(line, prefix) {
		return 0, "", false
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, "", false
	}
	n, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, "", false
	}
	if len(fields) >= 3 {
		name = fields[2]
	}
	return n, name, true
}

func parsePWFLine(line string) (state int, name string, ok bool) {
	return parseStateLine(line, "PWF ")
}

func parseKEYLine(line string) (state int, name string, ok bool) {
	return parseStateLine(line, "KEY ")
}

func parseBTNLine(line string) (button, state string, ok bool) {
	if !strings.HasPrefix(line, "BTN ") {
		return "", "", false
	}
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return "", "", false
	}
	return fields[1], fields[2], true
}

func boolFlagArg(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func buildPWFWatcherArgs(cfg PWFConfig, jsPath, cfgPath, swpbPath, fccuPath string) []string {
	args := []string{
		jsPath,
		"--pwf", boolFlagArg(cfg.Enabled),
		"--poll", strconv.FormatInt(cfg.PollInterval.Milliseconds(), 10),
		"--key", boolFlagArg(cfg.KeyEnabled),
		"--btn", boolFlagArg(cfg.BtnEnabled),
		"--btn-debug", boolFlagArg(cfg.BtnDebug),
		"--tel-snapback", boolFlagArg(cfg.BtnEnabled && cfg.TelSnapback),
	}
	if cfgPath != "" {
		args = append(args, "--config", cfgPath)
	}
	if swpbPath != "" {
		args = append(args, "--swpb-config", swpbPath)
	}
	if fccuPath != "" {
		args = append(args, "--fccu-config", fccuPath)
	}
	return args
}

func StartPWFWatcher(stopCh <-chan struct{}, cfg PWFConfig, hci *HCIManager, verbose bool) {
	if !cfg.Enabled && !cfg.BtnEnabled && !cfg.KeyEnabled {
		return
	}
	failOpen := func() {
		if cfg.OnFailOpen != nil {
			cfg.OnFailOpen()
		}
	}
	if _, err := os.Stat(cfg.NodeBin); err != nil {
		logWarnf("[PWF] Node binary %s unavailable (%v); skipping SOME/IP watcher (BT stays enabled)", cfg.NodeBin, err)
		failOpen()
		return
	}

	jsPath, cfgPath, swpbPath, fccuPath, err := preparePWFScripts(cfg)
	if err != nil {
		logWarnf("[PWF] WARN preparing pwf_watcher.js failed (%v); BT stays enabled", err)
		failOpen()
		return
	}

	ctrl := newPWFController(cfg, hci)
	defer ctrl.Stop()

	const maxRetries = 3
	for attempt := 0; attempt <= maxRetries; attempt++ {
		select {
		case <-stopCh:
			return
		default:
		}

		args := buildPWFWatcherArgs(cfg, jsPath, cfgPath, swpbPath, fccuPath)

		cmd := exec.Command(cfg.NodeBin, args...)
		cmd.Env = append(os.Environ(), "HOME=/tmp")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: cfg.UID, Gid: cfg.GID},
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			logWarnf("[PWF] WARN StdoutPipe failed (%v); BT stays enabled", err)
			failOpen()
			return
		}
		cmd.Stderr = os.Stderr

		if err := cmd.Start(); err != nil {
			logWarnf("[PWF] WARN start pwf_watcher failed (%v); failing open (BT stays enabled)", err)
			failOpen()
			return
		}

		doneCh := make(chan error, 1)
		lineCh := make(chan string, 16)
		go func() {
			sc := bufio.NewScanner(stdout)
			for sc.Scan() {
				lineCh <- sc.Text()
			}
			close(lineCh)
		}()
		go func() {
			doneCh <- cmd.Wait()
		}()

		fatalErr := false
		loopDone := false
		for !loopDone {
			select {
			case <-stopCh:
				_ = cmd.Process.Kill()
				<-doneCh
				return
			case line, ok := <-lineCh:
				if !ok {
					loopDone = true
					break
				}
				switch {
				case strings.HasPrefix(line, "READY "):
					logDebugf("[PWF] Watcher active (uid=%d, maxPark=%d, debounce=%v, %s)",
						cfg.UID, cfg.MaxParkState, cfg.Debounce, strings.TrimPrefix(line, "READY "))
				case strings.HasPrefix(line, "KEY_READY "):
					logDebugf("[KEY] Vehicle2.statusKeySearch watcher active (uid=%d, %s)",
						cfg.UID, strings.TrimPrefix(line, "KEY_READY "))
				case strings.HasPrefix(line, "KEY_AVAIL "):
					logDebugf("[KEY] Provider %s", line)
				case strings.HasPrefix(line, "KEY_ERR "):
					logWarnf("[KEY] WARN %s (interior key-fob gate unavailable; using PWF>=%d)",
						strings.TrimPrefix(line, "KEY_ERR "), cfg.MaxParkState+1)
				case strings.HasPrefix(line, "BTN_READY "):
					logDebugf("[BTN] SteeringWheelPushButton watcher active (uid=%d, %s)",
						cfg.UID, strings.TrimPrefix(line, "BTN_READY "))
				case strings.HasPrefix(line, "AVAIL "):
					logDebugf("[PWF] Provider %s", line)
				case strings.HasPrefix(line, "BTN_AVAIL "):
					logDebugf("[BTN] Provider %s", line)
				case strings.HasPrefix(line, "BTN_ERR "):
					logWarnf("[BTN] WARN %s (steering-wheel button disabled; PWF/BT unaffected)", strings.TrimPrefix(line, "BTN_ERR "))
				case strings.HasPrefix(line, "SNAP_READY "):
					logDebugf("[HMI] TEL snap-back active (uid=%d, %s)", cfg.UID, strings.TrimPrefix(line, "SNAP_READY "))
				case strings.HasPrefix(line, "SNAP_ERR "):
					logWarnf("[HMI] WARN %s (TEL snap-back disabled; BT/HFP unaffected)", strings.TrimPrefix(line, "SNAP_ERR "))
				case strings.HasPrefix(line, "SNAPBACK "):
					logInfof("[HMI] %s", strings.TrimPrefix(line, "SNAPBACK "))
				case strings.HasPrefix(line, "BC_READY "):
					logDebugf("[BC] HMIContext currentICWidget publisher active (uid=%d, %s)", cfg.UID, strings.TrimPrefix(line, "BC_READY "))
				case strings.HasPrefix(line, "BC_ERR "):
					logWarnf("[BC] WARN %s (cluster BC state publisher disabled; BT/HFP unaffected)", strings.TrimPrefix(line, "BC_ERR "))
				case strings.HasPrefix(line, "BC_WIDGET "):
					logDebugf("[BC] Widget update: %s", strings.TrimPrefix(line, "BC_WIDGET "))
				case strings.HasPrefix(line, "BTNDBG "):
					logTracef("[BTN-DBG] %s", strings.TrimPrefix(line, "BTNDBG "))
				case strings.HasPrefix(line, "ERR "):
					logWarnf("[PWF] WARN %s (failing open; Bluetooth stays enabled)", strings.TrimPrefix(line, "ERR "))
					failOpen()
					if !cfg.BtnEnabled && !cfg.KeyEnabled {
						fatalErr = true
						_ = cmd.Process.Kill()
						loopDone = true
					}
				default:
					if st, nm, parsed := parsePWFLine(line); parsed {
						ctrl.OnState(st, nm)
					} else if kst, knm, parsed := parseKEYLine(line); parsed {
						logDebugf("[KEY] statusKeySearch -> %d (%s)", kst, knm)
						if cfg.OnKeySearch != nil {
							cfg.OnKeySearch(kst, knm)
						}
					} else if btn, state, parsed := parseBTNLine(line); parsed {
						if cfg.OnPhoneButton != nil {
							cfg.OnPhoneButton(btn, state)
						}
					} else {
						logTracef("[PWF] %s", line)
					}
				}
			}
		}

		waitErr := <-doneCh
		if fatalErr {
			ctrl.ResetOnFailure()
			return
		}
		logWarnf("[PWF] WARN pwf_watcher exited (%v), attempt %d/%d", waitErr, attempt+1, maxRetries+1)
		if attempt >= maxRetries {
			logWarnf("[PWF] Max watcher restarts exceeded; failing open (Bluetooth stays enabled)")
			ctrl.ResetOnFailure()
			return
		}

		select {
		case <-stopCh:
			return
		case <-time.After(5 * time.Second):
		}
	}
}
