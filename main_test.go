package main

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestWaitForUSBTransportImmediate(t *testing.T) {
	stopCh := make(chan struct{})
	want := &USBTransport{vid: "0a12", pid: "0001", devPath: "/dev/bus/usb/001/002"}
	calls := 0

	got, err := waitForUSBTransport(stopCh, "auto", "auto", 5*time.Second, func(vid, pid string) (*USBTransport, error) {
		calls++
		return want, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func TestWaitForUSBTransportPollsUntilConnected(t *testing.T) {
	stopCh := make(chan struct{})
	want := &USBTransport{vid: "0bda", pid: "8771", devPath: "/dev/bus/usb/001/004"}
	calls := 0

	got, err := waitForUSBTransport(stopCh, "auto", "auto", 5*time.Millisecond, func(vid, pid string) (*USBTransport, error) {
		calls++
		if calls < 3 {
			return nil, fmt.Errorf("%w in /sys/bus/usb/devices", errNoUSBAdapter)
		}
		return want, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if calls != 3 {
		t.Fatalf("calls=%d, want 3", calls)
	}
}

func TestWaitForUSBTransportDisabledPollFailsImmediately(t *testing.T) {
	stopCh := make(chan struct{})
	missErr := fmt.Errorf("%w in /sys/bus/usb/devices", errNoUSBAdapter)

	_, err := waitForUSBTransport(stopCh, "auto", "auto", 0, func(vid, pid string) (*USBTransport, error) {
		return nil, missErr
	})
	if !errors.Is(err, errNoUSBAdapter) {
		t.Fatalf("err=%v, want errNoUSBAdapter", err)
	}
}

func TestWaitForUSBTransportStopsOnSignal(t *testing.T) {
	stopCh := make(chan struct{})
	go func() {
		time.Sleep(15 * time.Millisecond)
		close(stopCh)
	}()

	_, err := waitForUSBTransport(stopCh, "auto", "auto", 5*time.Millisecond, func(vid, pid string) (*USBTransport, error) {
		return nil, fmt.Errorf("%w in /sys/bus/usb/devices", errNoUSBAdapter)
	})
	if !errors.Is(err, errShuttingDown) {
		t.Fatalf("err=%v, want errShuttingDown", err)
	}
}

func TestSleepOrStop(t *testing.T) {
	stopCh := make(chan struct{})
	if sleepOrStop(stopCh, 5*time.Millisecond) {
		t.Fatal("expected false after normal timer expiry")
	}

	close(stopCh)
	if !sleepOrStop(stopCh, time.Second) {
		t.Fatal("expected true when stopCh is closed")
	}
}
