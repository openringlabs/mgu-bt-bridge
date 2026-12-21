package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseUSBMounts(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"/dev/mmcblk0p1 / ext4 ro,relatime 0 0",
		"tmpfs /dev/shm tmpfs rw,nosuid,nodev 0 0",
		"/dev/sda1 /media/BMW\\040USB vfat ro,nosuid,nodev,iocharset=utf8 0 0",
		"/dev/sdb1 /run/media/root/DIAG exfat rw,relatime 0 0",
		"/dev/sdc1 /home/other vfat ro 0 0",
		"/dev/sdd1 /mnt/flash ext4 ro 0 0",
	}, "\n"))

	mounts := parseUSBMounts(raw)
	if len(mounts) != 3 {
		t.Fatalf("got %d mounts, want 3: %+v", len(mounts), mounts)
	}
	if mounts[0].MountPoint != "/media/BMW USB" || !mounts[0].ReadOnly || mounts[0].FSType != "vfat" {
		t.Fatalf("unexpected mount[0]: %+v", mounts[0])
	}
	if mounts[1].MountPoint != "/run/media/root/DIAG" || mounts[1].ReadOnly || mounts[1].FSType != "exfat" {
		t.Fatalf("unexpected mount[1]: %+v", mounts[1])
	}
	if mounts[2].MountPoint != "/mnt/flash" || !mounts[2].ReadOnly || mounts[2].FSType != "ext4" {
		t.Fatalf("unexpected mount[2]: %+v", mounts[2])
	}
}

func TestUSBLogWatcherSentinelOncePerMountAndRemountsRO(t *testing.T) {
	tmp := t.TempDir()
	stickPath := "/media/TEST_USB"
	mounts := "/dev/sda1 " + stickPath + " vfat ro,relatime 0 0\n"
	hasMarker := false

	var remountCalls []bool
	var syncCalls int
	var writeCalls int
	statTarget := ""

	deps := usbExporterDeps{
		readMounts: func() ([]byte, error) { return []byte(mounts), nil },
		stat: func(p string) (os.FileInfo, error) {
			if strings.HasSuffix(p, "MGU_EXPORT_LOGS") && hasMarker {
				statTarget = p
				return os.Stat(tmp) // unused IsDir check overridden below? Wait: use real file!
			}
			return nil, os.ErrNotExist
		},
		remount: func(mp string, rw bool) error {
			remountCalls = append(remountCalls, rw)
			return nil
		},
		syncFS: func() { syncCalls++ },
		writeLogs: func(m usbMount, outDir string) ([]string, error) {
			writeCalls++
			return []string{"mgu-bt-bridge.log", "EXPORT_SUMMARY.txt"}, nil
		},
		now: func() time.Time { return time.Date(2026, 12, 21, 19, 30, 0, 0, time.UTC) },
	}

	// Create a real regular file for statFileInfo so !info.IsDir() passes.
	markerFile := filepath.Join(tmp, "MGU_EXPORT_LOGS")
	if err := os.WriteFile(markerFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	deps.stat = func(p string) (os.FileInfo, error) {
		if hasMarker && filepath.Base(p) == "MGU_EXPORT_LOGS" {
			statTarget = p
			return os.Lstat(markerFile)
		}
		return nil, os.ErrNotExist
	}

	w := newUSBLogWatcher(deps)
	w.reqPath = filepath.Join(tmp, "none.req")
	w.statPath = filepath.Join(tmp, "export.status")

	// Normal music USB without marker -> ignored
	w.step()
	if writeCalls != 0 || len(remountCalls) != 0 {
		t.Fatalf("unexpected export without sentinel: writes=%d remounts=%v", writeCalls, remountCalls)
	}

	// Sentinel present -> remount rw, write once, sync, remount ro
	hasMarker = true
	w.step()
	if writeCalls != 1 || statTarget == "" {
		t.Fatalf("expected 1 sentinel export, got writes=%d statTarget=%q", writeCalls, statTarget)
	}
	if len(remountCalls) != 2 || !remountCalls[0] || remountCalls[1] {
		t.Fatalf("expected [true false] remount sequence, got %v", remountCalls)
	}
	if syncCalls != 1 {
		t.Fatalf("syncCalls=%d, want 1", syncCalls)
	}

	// Still plugged in -> should NOT export again
	w.step()
	if writeCalls != 1 {
		t.Fatalf("expected no repeat export while plugged in, got writes=%d", writeCalls)
	}

	// Unplugged, then replugged -> exports again cleanly
	mounts = ""
	w.step()
	mounts = "/dev/sda1 " + stickPath + " vfat ro,relatime 0 0\n"
	w.step()
	if writeCalls != 2 {
		t.Fatalf("expected 2nd export after replug, got writes=%d", writeCalls)
	}
}

func TestUSBLogWatcherRequestTriggerAndStatus(t *testing.T) {
	tmp := t.TempDir()
	reqPath := filepath.Join(tmp, "export.req")
	statPath := filepath.Join(tmp, "export.status")
	if err := os.WriteFile(reqPath, []byte("{}"), 0o666); err != nil {
		t.Fatal(err)
	}

	deps := usbExporterDeps{
		readMounts: func() ([]byte, error) {
			return []byte("/dev/sda1 /media/DIAG_USB exfat rw,relatime 0 0\n"), nil
		},
		stat: os.Lstat,
		remount: func(mp string, rw bool) error {
			t.Fatalf("should not remount rw mount")
			return nil
		},
		syncFS: func() {},
		writeLogs: func(m usbMount, outDir string) ([]string, error) {
			return []string{"mgu-bt-bridge.log"}, nil
		},
		now: func() time.Time { return time.Date(2026, 12, 21, 19, 31, 0, 0, time.UTC) },
	}

	w := newUSBLogWatcher(deps)
	w.reqPath = reqPath
	w.statPath = statPath
	w.step()

	if _, err := os.Stat(reqPath); !os.IsNotExist(err) {
		t.Fatalf("expected req file removed, got err=%v", err)
	}
	b, err := os.ReadFile(statPath)
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	var st logExportStatus
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if st.State != "ok" || st.Mount != "/media/DIAG_USB" || len(st.Files) != 1 {
		t.Fatalf("unexpected status: %+v", st)
	}
}
