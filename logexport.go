package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	usbExportReqPath    = "/dev/shm/mgu-log-export.req"
	usbExportStatusPath = "/dev/shm/mgu-log-export.status"
)

var usbLogSentinelNames = []string{
	"MGU_EXPORT_LOGS",
	"MGU_EXPORT_LOGS.txt",
}

var usbLogRoots = []string{
	"/media",
	"/run/media",
	"/mnt",
	"/var/opt/media",
}

var usbLogFSTypes = map[string]bool{
	"vfat":    true,
	"msdos":   true,
	"texfat":  true,
	"exfat":   true,
	"tntfs":   true,
	"ntfs":    true,
	"fuseblk": true,
	"ext2":    true,
	"ext3":    true,
	"ext4":    true,
}

type usbMount struct {
	Device     string
	MountPoint string
	FSType     string
	ReadOnly   bool
}

func (m usbMount) key() string {
	return m.Device + "|" + m.MountPoint
}

type logExportStatus struct {
	State     string   `json:"state"`
	Message   string   `json:"message"`
	Mount     string   `json:"mount,omitempty"`
	OutputDir string   `json:"outputDir,omitempty"`
	Files     []string `json:"files,omitempty"`
	UpdatedAt string   `json:"updatedAt"`
}

type usbExporterDeps struct {
	readMounts func() ([]byte, error)
	stat       func(string) (os.FileInfo, error)
	remount    func(mountPoint string, rw bool) error
	syncFS     func()
	writeLogs  func(mount usbMount, outDir string) ([]string, error)
	now        func() time.Time
}

func defaultUSBExporterDeps() usbExporterDeps {
	return usbExporterDeps{
		readMounts: func() ([]byte, error) { return os.ReadFile("/proc/mounts") },
		stat:       os.Lstat,
		remount: func(mountPoint string, rw bool) error {
			opt := "remount,ro"
			if rw {
				opt = "remount,rw"
			}
			out, err := exec.Command("mount", "-o", opt, mountPoint).CombinedOutput()
			if err != nil {
				return fmt.Errorf("mount -o %s %s: %w (%s)", opt, mountPoint, err, strings.TrimSpace(string(out)))
			}
			return nil
		},
		syncFS:    syscall.Sync,
		writeLogs: collectAllLogsToDir,
		now:       time.Now,
	}
}

func unescapeMountField(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isAllowedUSBMountPath(mp string) bool {
	if mp == "" || strings.Contains(mp, "..") {
		return false
	}
	for _, root := range usbLogRoots {
		prefix := root + "/"
		if strings.HasPrefix(mp, prefix) && len(mp) > len(prefix) {
			return true
		}
	}
	return false
}

func hasMountOption(opts, target string) bool {
	for _, opt := range strings.Split(opts, ",") {
		if opt == target {
			return true
		}
	}
	return false
}

func parseUSBMounts(raw []byte) []usbMount {
	var out []usbMount
	seen := make(map[string]bool)
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		dev := fields[0]
		if !strings.HasPrefix(dev, "/dev/sd") {
			continue
		}
		mp := unescapeMountField(fields[1])
		if !isAllowedUSBMountPath(mp) {
			continue
		}
		fsType := strings.ToLower(fields[2])
		if !usbLogFSTypes[fsType] {
			continue
		}
		if seen[mp] {
			continue
		}
		seen[mp] = true
		out = append(out, usbMount{
			Device:     dev,
			MountPoint: mp,
			FSType:     fsType,
			ReadOnly:   hasMountOption(fields[3], "ro"),
		})
	}
	return out
}

func hasSentinelMarker(mp string, statFn func(string) (os.FileInfo, error)) string {
	for _, name := range usbLogSentinelNames {
		cand := filepath.Join(mp, name)
		if info, err := statFn(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

type usbLogWatcher struct {
	deps     usbExporterDeps
	reqPath  string
	statPath string
	exported map[string]bool
}

func newUSBLogWatcher(deps usbExporterDeps) *usbLogWatcher {
	return &usbLogWatcher{
		deps:     deps,
		reqPath:  usbExportReqPath,
		statPath: usbExportStatusPath,
		exported: make(map[string]bool),
	}
}

func (w *usbLogWatcher) step() {
	raw, err := w.deps.readMounts()
	if err != nil {
		return
	}
	mounts := parseUSBMounts(raw)

	active := make(map[string]bool, len(mounts))
	for _, m := range mounts {
		active[m.key()] = true
	}
	for k := range w.exported {
		if !active[k] {
			delete(w.exported, k)
		}
	}

	reqTriggered := false
	if info, statErr := w.deps.stat(w.reqPath); statErr == nil && !info.IsDir() {
		reqTriggered = true
		_ = os.Remove(w.reqPath)
	}

	if reqTriggered {
		if len(mounts) == 0 {
			w.writeStatus(logExportStatus{
				State:     "error",
				Message:   "No USB stick mounted under /media, /run/media, or /mnt",
				UpdatedAt: w.deps.now().Format(time.RFC3339),
			})
		} else {
			m := mounts[0]
			outDir, files, expErr := w.exportToMount(m, "request")
			if expErr != nil {
				logErrorf("[LOG-EXPORT] ERR request export to %s: %v", m.MountPoint, expErr)
				w.writeStatus(logExportStatus{
					State:     "error",
					Message:   expErr.Error(),
					Mount:     m.MountPoint,
					UpdatedAt: w.deps.now().Format(time.RFC3339),
				})
			} else {
				w.exported[m.key()] = true
				w.writeStatus(logExportStatus{
					State:     "ok",
					Message:   fmt.Sprintf("Exported %d log files to %s", len(files), filepath.Base(outDir)),
					Mount:     m.MountPoint,
					OutputDir: outDir,
					Files:     files,
					UpdatedAt: w.deps.now().Format(time.RFC3339),
				})
			}
		}
	}

	for _, m := range mounts {
		if w.exported[m.key()] {
			continue
		}
		marker := hasSentinelMarker(m.MountPoint, w.deps.stat)
		if marker == "" {
			continue
		}
		w.exported[m.key()] = true
		outDir, files, expErr := w.exportToMount(m, "sentinel:"+filepath.Base(marker))
		if expErr != nil {
			logErrorf("[LOG-EXPORT] ERR sentinel export (%s) to %s: %v", filepath.Base(marker), m.MountPoint, expErr)
			continue
		}
		w.writeStatus(logExportStatus{
			State:     "ok",
			Message:   fmt.Sprintf("Sentinel %s exported %d files to %s", filepath.Base(marker), len(files), filepath.Base(outDir)),
			Mount:     m.MountPoint,
			OutputDir: outDir,
			Files:     files,
			UpdatedAt: w.deps.now().Format(time.RFC3339),
		})
	}
}

func (w *usbLogWatcher) exportToMount(m usbMount, reason string) (string, []string, error) {
	logInfof("[LOG-EXPORT] Starting USB log export (%s) to %s (ro=%v)", reason, m.MountPoint, m.ReadOnly)
	if m.ReadOnly {
		if err := w.deps.remount(m.MountPoint, true); err != nil {
			return "", nil, err
		}
		defer func() {
			w.deps.syncFS()
			if err := w.deps.remount(m.MountPoint, false); err != nil {
				logWarnf("[LOG-EXPORT] WARN remount ro on %s: %v", m.MountPoint, err)
			}
		}()
	} else {
		defer w.deps.syncFS()
	}

	outDir := filepath.Join(m.MountPoint, "mgu_logs_"+w.deps.now().Format("20060102_150405"))
	files, err := w.deps.writeLogs(m, outDir)
	if err != nil {
		return outDir, files, err
	}
	logInfof("[LOG-EXPORT] Exported %d files to %s", len(files), outDir)
	return outDir, files, nil
}

func (w *usbLogWatcher) writeStatus(st logExportStatus) {
	if w.statPath == "" {
		return
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := w.statPath + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return
	}
	_ = os.Chmod(tmp, 0o644)
	_ = os.Rename(tmp, w.statPath)
}

func StartUSBLogExporter(stopCh <-chan struct{}, pollInterval time.Duration) {
	if pollInterval <= 0 {
		return
	}
	w := newUSBLogWatcher(defaultUSBExporterDeps())
	logDebugf("[LOG-EXPORT] Sentinel USB watcher active (poll=%v, markers=%v)", pollInterval, usbLogSentinelNames)
	w.step()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			w.step()
		}
	}
}

func collectAllLogsToDir(m usbMount, outDir string) ([]string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", outDir, err)
	}

	var exported []string
	var summary []string
	summary = append(summary,
		fmt.Sprintf("timestamp=%s", time.Now().Format(time.RFC3339)),
		fmt.Sprintf("mount=%s (%s, %s)", m.MountPoint, m.Device, m.FSType),
	)

	writeCmdOut := func(filename string, name string, args ...string) {
		dest := filepath.Join(outDir, filename)
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil && len(out) == 0 {
			summary = append(summary, fmt.Sprintf("SKIP %s: %v", filename, err))
			return
		}
		if err := os.WriteFile(dest, out, 0o644); err != nil {
			summary = append(summary, fmt.Sprintf("ERR  %s: %v", filename, err))
			return
		}
		exported = append(exported, filename)
		if err != nil {
			summary = append(summary, fmt.Sprintf("PART %s (%d B): %v", filename, len(out), err))
		} else {
			summary = append(summary, fmt.Sprintf("OK   %s (%d B)", filename, len(out)))
		}
	}

	// Customer / custom bridge & Store services
	writeCmdOut("mgu-bt-bridge.log", "journalctl", "-u", "mgu-bt-bridge", "-n", "10000", "--no-pager")
	writeCmdOut("cluster-render.journal.log", "journalctl", "-u", "cluster-render", "-n", "5000", "--no-pager")
	writeCmdOut("store_services.log", "journalctl",
		"-u", "mgu-updater",
		"-u", "mgu-deploy",
		"-u", "mgu-render",
		"-u", "mgu-uplink",
		"-u", "iteriodev-drplay",
		"-u", "iteriodev-driverec-rx",
		"-n", "5000", "--no-pager",
	)

	// Internal BMW / MGU daemons
	writeCmdOut("bmw_internal_services.log", "journalctl",
		"-u", "aapd",
		"-u", "carplay",
		"-u", "devicemanager",
		"-u", "wicome",
		"-u", "HmiMain3D",
		"-u", "oapcontroller",
		"-u", "connman",
		"-u", "mdnsd",
		"-u", "vsomeipd",
		"-n", "5000", "--no-pager",
	)
	writeCmdOut("system_errors.log", "journalctl", "-b", "-p", "err..emerg", "-n", "1000", "--no-pager")
	writeCmdOut("dmesg.log", "dmesg", "-T")

	snapDest := filepath.Join(outDir, "system_snapshot.txt")
	if snap := buildSystemSnapshot(); len(snap) > 0 {
		if err := os.WriteFile(snapDest, snap, 0o644); err == nil {
			exported = append(exported, "system_snapshot.txt")
			summary = append(summary, fmt.Sprintf("OK   system_snapshot.txt (%d B)", len(snap)))
		}
	}

	// Standalone tool & OAP app file logs
	copyFile := func(src, relDest string) {
		info, err := os.Stat(src)
		if err != nil || info.IsDir() {
			return
		}
		dest := filepath.Join(outDir, relDest)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return
		}
		in, err := os.Open(src)
		if err != nil {
			summary = append(summary, fmt.Sprintf("ERR  %s: %v", relDest, err))
			return
		}
		defer in.Close()
		out, err := os.Create(dest)
		if err != nil {
			summary = append(summary, fmt.Sprintf("ERR  %s: %v", relDest, err))
			return
		}
		n, cErr := io.Copy(out, in)
		closeErr := out.Close()
		if cErr != nil || closeErr != nil {
			summary = append(summary, fmt.Sprintf("ERR  %s: copy=%v close=%v", relDest, cErr, closeErr))
			return
		}
		exported = append(exported, filepath.ToSlash(relDest))
		summary = append(summary, fmt.Sprintf("OK   %s (%d B)", filepath.ToSlash(relDest), n))
	}

	copyFile("/var/opt/cluster-render/log/cluster-render.log", filepath.Join("files", "cluster-render.log"))
	copyFile("/tmp/mgu-updater.log", filepath.Join("files", "mgu-updater.log"))
	copyFile("/tmp/mgu-updater.log.1", filepath.Join("files", "mgu-updater.log.1"))
	if appLogs, err := filepath.Glob("/var/opt/public/oap/*/data/*.log*"); err == nil {
		for _, src := range appLogs {
			appDir := filepath.Base(filepath.Dir(filepath.Dir(src)))
			copyFile(src, filepath.Join("apps", appDir+"_"+filepath.Base(src)))
		}
	}

	sumText := strings.Join(summary, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(outDir, "EXPORT_SUMMARY.txt"), []byte(sumText), 0o644); err == nil {
		exported = append(exported, "EXPORT_SUMMARY.txt")
	}

	return exported, nil
}

func buildSystemSnapshot() []byte {
	var buf bytes.Buffer
	appendSection := func(title, cmd string, args ...string) {
		buf.WriteString("=== " + title + " ===\n")
		out, err := exec.Command(cmd, args...).CombinedOutput()
		if len(out) > 0 {
			buf.Write(out)
			if out[len(out)-1] != '\n' {
				buf.WriteByte('\n')
			}
		}
		if err != nil {
			buf.WriteString(fmt.Sprintf("[err: %v]\n", err))
		}
		buf.WriteByte('\n')
	}

	appendSection("uname", "uname", "-a")
	appendSection("uptime", "uptime")
	appendSection("systemctl --failed", "systemctl", "--failed", "--no-pager")
	appendSection("systemctl running", "systemctl", "list-units", "--type=service", "--state=running", "--no-pager")
	appendSection("ps", "ps")
	return buf.Bytes()
}
