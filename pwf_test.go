package main

import (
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
