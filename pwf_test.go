package main

import (
	"reflect"
	"sync"
	"testing"
	"time"
)

type fakeBTPower struct {
	mu       sync.Mutex
	calls    []bool
	sco      bool
	setErr   error
}

func (f *fakeBTPower) SetParked(parked bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, parked)
	return f.setErr
}

func (f *fakeBTPower) HasActiveSCO() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sco
}

func (f *fakeBTPower) history() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]bool, len(f.calls))
	copy(out, f.calls)
	return out
}

type fakeTimer struct {
	mu      sync.Mutex
	stopped bool
	fn      func()
	delay   time.Duration
}

func (t *fakeTimer) Stop() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	wasActive := !t.stopped
	t.stopped = true
	return wasActive
}

func (t *fakeTimer) fire() {
	t.mu.Lock()
	stopped := t.stopped
	fn := t.fn
	t.stopped = true
	t.mu.Unlock()
	if !stopped && fn != nil {
		fn()
	}
}

func newTestPWFController(maxPark int, debounce time.Duration) (*pwfController, *fakeBTPower, *[]*fakeTimer) {
	radio := &fakeBTPower{}
	cfg := PWFConfig{
		Enabled:      true,
		MaxParkState: maxPark,
		Debounce:     debounce,
	}
	ctrl := newPWFController(cfg, radio)
	var scheduled []*fakeTimer
	ctrl.timers = func(d time.Duration, fn func()) stopTimer {
		ft := &fakeTimer{fn: fn, delay: d}
		scheduled = append(scheduled, ft)
		return ft
	}
	return ctrl, radio, &scheduled
}

func TestParsePWFLine(t *testing.T) {
	st, nm, ok := parsePWFLine("PWF 2 PARKEN_BN_IO")
	if !ok || st != 2 || nm != "PARKEN_BN_IO" {
		t.Fatalf("unexpected parse result: ok=%v st=%d nm=%q", ok, st, nm)
	}
	if _, _, ok := parsePWFLine("READY catalog"); ok {
		t.Fatalf("expected non-PWF line to return ok=false")
	}
	if _, _, ok := parsePWFLine("PWF bad PARK"); ok {
		t.Fatalf("expected invalid state number to fail")
	}
}

func TestParseBTNLine(t *testing.T) {
	btn, st, ok := parseBTNLine("BTN TEL DOWN")
	if !ok || btn != "TEL" || st != "DOWN" {
		t.Fatalf("unexpected parseBTNLine: ok=%v btn=%q st=%q", ok, btn, st)
	}
	if _, _, ok := parseBTNLine("BTN TEL"); ok {
		t.Fatalf("expected incomplete BTN line to fail")
	}
}

func TestPWFControllerParkAndWake(t *testing.T) {
	ctrl, radio, timers := newTestPWFController(3, 2*time.Second)

	ctrl.OnState(10, "FAHREN")
	ctrl.OnState(5, "WOHNEN")
	if len(*timers) != 0 || len(radio.history()) != 0 {
		t.Fatalf("awake states should not schedule park or toggle radio")
	}

	// Entering parked state schedules debounce timer without immediate disconnect.
	ctrl.OnState(3, "STANDFUNKTIONEN_KUNDE_NICHT_IM_FZG")
	if len(*timers) != 1 {
		t.Fatalf("expected 1 debounce timer, got %d", len(*timers))
	}
	if len(radio.history()) != 0 {
		t.Fatalf("expected no immediate SetParked call before debounce")
	}

	// Fire debounce -> BT should enter parked mode.
	(*timers)[0].fire()
	got := radio.history()
	if len(got) != 1 || !got[0] {
		t.Fatalf("expected SetParked(true), got %v", got)
	}

	// Transition back to WOHNEN -> BT should wake immediately.
	ctrl.OnState(5, "WOHNEN")
	got = radio.history()
	if len(got) != 2 || got[1] {
		t.Fatalf("expected [true, false], got %v", got)
	}
}

func TestPWFControllerCancelsDebounceOnWakeAndIgnoresUnknown(t *testing.T) {
	ctrl, radio, timers := newTestPWFController(3, 2*time.Second)

	ctrl.OnState(2, "PARKEN_BN_IO")
	if len(*timers) != 1 {
		t.Fatalf("expected 1 timer, got %d", len(*timers))
	}

	// Unknown state (15) must not cancel pending transition.
	ctrl.OnState(15, "INVALID")
	// Awakening cancels pending park timer cleanly.
	ctrl.OnState(7, "PRUEFEN_ANALYSE_DIAGNOSE")

	(*timers)[0].fire() // should be a no-op because timer was stopped
	if len(radio.history()) != 0 {
		t.Fatalf("expected cancelled park timer not to call SetParked, got %v", radio.history())
	}
}

func TestPWFControllerDefersParkDuringActiveSCO(t *testing.T) {
	ctrl, radio, timers := newTestPWFController(3, 2*time.Second)
	radio.mu.Lock()
	radio.sco = true
	radio.mu.Unlock()

	ctrl.OnState(2, "PARKEN_BN_IO")
	if len(*timers) != 1 {
		t.Fatalf("expected 1 timer, got %d", len(*timers))
	}
	(*timers)[0].fire()
	if len(radio.history()) != 0 {
		t.Fatalf("must not park while SCO call is active")
	}
	if len(*timers) != 2 {
		t.Fatalf("expected retry timer while SCO active, got %d timers", len(*timers))
	}

	// End SCO call, fire retry -> now BT sleeps.
	radio.mu.Lock()
	radio.sco = false
	radio.mu.Unlock()
	(*timers)[1].fire()
	got := radio.history()
	if len(got) != 1 || !got[0] {
		t.Fatalf("expected SetParked(true) after SCO ends, got %v", got)
	}
}

func TestPWFControllerResetOnFailureRestoresAwake(t *testing.T) {
	ctrl, radio, timers := newTestPWFController(3, 2*time.Second)
	ctrl.OnState(2, "PARKEN_BN_IO")
	(*timers)[0].fire()
	ctrl.ResetOnFailure()
	got := radio.history()
	if len(got) != 2 || !got[0] || got[1] {
		t.Fatalf("expected ResetOnFailure to restore SetParked(false), got %v", got)
	}
}

func TestPWFControllerVehicleConditionAndFailOpenCallbacks(t *testing.T) {
	var states []int
	failOpenCount := 0
	radio := &fakeBTPower{}
	ctrl := newPWFController(PWFConfig{
		Enabled:      true,
		MaxParkState: 3,
		Debounce:     2 * time.Second,
		OnVehicleCondition: func(state int, _ string) {
			states = append(states, state)
		},
		OnFailOpen: func() {
			failOpenCount++
		},
	}, radio)
	ctrl.timers = func(d time.Duration, fn func()) stopTimer {
		return &fakeTimer{fn: fn, delay: d}
	}

	ctrl.OnState(5, "WOHNEN")
	ctrl.OnState(7, "PRUEFEN_ANALYSE_DIAGNOSE")
	ctrl.OnState(15, "INVALID") // ignored
	ctrl.OnState(2, "PARKEN_BN_IO")
	ctrl.OnState(8, "FAHRBEREITSCHAFT_HERSTELLEN")

	want := []int{5, 7, 2, 8}
	if len(states) != len(want) {
		t.Fatalf("OnVehicleCondition calls = %v, want %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("OnVehicleCondition[%d] = %d, want %d", i, states[i], want[i])
		}
	}

	ctrl.ResetOnFailure()
	if failOpenCount != 1 {
		t.Fatalf("OnFailOpen count = %d, want 1", failOpenCount)
	}
}

func TestParseKEYLineAndAAGateLogic(t *testing.T) {
	st, nm, ok := parseKEYLine("KEY 4 SCHLUESSEL_IM_INNENRAUM_GEFUNDEN")
	if !ok || st != 4 || nm != "SCHLUESSEL_IM_INNENRAUM_GEFUNDEN" {
		t.Fatalf("unexpected parseKEYLine result: ok=%v st=%d nm=%q", ok, st, nm)
	}
	if _, _, ok := parseKEYLine("PWF 5 WOHNEN"); ok {
		t.Fatalf("expected PWF line not to match KEY parser")
	}

	cases := []struct {
		pwf, key int
		gate     bool
		want     bool
	}{
		{3, 3, true, false},   // Parked -> blocked even with stale key=3
		{5, 0, true, false},   // WOHNEN + key NOT inside -> blocked
		{5, 1, true, false},   // WOHNEN + key presence unknown (door open) -> blocked
		{5, 15, true, false},  // WOHNEN + unbefuellt -> blocked
		{5, 4, true, true},    // WOHNEN + key FOUND inside cabin -> allowed!
		{5, 3, true, true},    // WOHNEN + key confirmed inside by logic -> allowed!
		{5, 3, false, false},  // WOHNEN with keyGate disabled -> wait for PWF>=7
		{7, 0, true, true},    // PAD/ignition -> allowed regardless of key sensor
		{10, 15, true, true},  // FAHREN -> allowed
	}
	for _, tc := range cases {
		if got := shouldAllowAA(7, tc.gate, tc.pwf, tc.key); got != tc.want {
			t.Fatalf("shouldAllowAA(7, gate=%v, pwf=%d, key=%d) = %v, want %v", tc.gate, tc.pwf, tc.key, got, tc.want)
		}
	}
	if !shouldAllowAA(0, true, 1, 0) {
		t.Fatalf("expected minPWF=0 to disable gate completely")
	}
}

func TestBuildPWFWatcherArgs(t *testing.T) {
	got := buildPWFWatcherArgs(PWFConfig{
		Enabled:      true,
		PollInterval: 3 * time.Second,
		KeyEnabled:   true,
		BtnEnabled:   true,
		TelSnapback:  true,
	}, "/tmp/pwf_watcher.js", "/tmp/vc.json", "", "")
	want := []string{
		"/tmp/pwf_watcher.js",
		"--pwf", "1",
		"--poll", "3000",
		"--key", "1",
		"--btn", "1",
		"--btn-debug", "0",
		"--tel-snapback", "1",
		"--config", "/tmp/vc.json",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildPWFWatcherArgs = %v, want %v", got, want)
	}

	// TelSnapback must stay off when BtnEnabled is false.
	gotDisabled := buildPWFWatcherArgs(PWFConfig{
		BtnEnabled:  false,
		TelSnapback: true,
	}, "/tmp/pwf_watcher.js", "", "", "")
	wantDisabled := []string{
		"/tmp/pwf_watcher.js",
		"--pwf", "0",
		"--poll", "0",
		"--key", "0",
		"--btn", "0",
		"--btn-debug", "0",
		"--tel-snapback", "0",
	}
	if !reflect.DeepEqual(gotDisabled, wantDisabled) {
		t.Fatalf("buildPWFWatcherArgs(btn=false) = %v, want %v", gotDisabled, wantDisabled)
	}
}
