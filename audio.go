package main

import (
	"bufio"
	_ "embed"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed scripts/am_helper.js
var amHelperJS []byte

//go:embed scripts/am_alsa_bridge.py
var amAlsaBridgePY []byte

type AudioConfig struct {
	Enabled     bool
	SourceID    uint16 // e.g. 291 (eSimCallSource) or 274 (AndroidAutoVoice)
	SinkID      uint16 // e.g. 1024 (MediaSink_Front)
	CapSourceID uint16 // e.g. 129 (Microphones)
	CapSinkID   uint16 // e.g. 398 (eSimCallSink)
	PlayDev     string // e.g. smartx:eSimCallSource_CF_24_MONO
	CapDev      string // e.g. smartx:eSimCallSink_CF_24_MONO
	SCOAlt      uint8  // 0 = auto, or explicit Interface 1 ISO altsetting
	SCOTXLen    uint16 // 0 = negotiated txPktLen, or explicit SCO payload bytes
	ScriptDir   string // e.g. /var/opt/mgu-bt-bridge
	PythonBin   string // e.g. /var/opt/mgu-python/versions/1.0.3/bin/python3
	NodeBin     string // e.g. /usr/bin/node
}

type AudioBridge struct {
	cfg AudioConfig
	usb *USBTransport

	mu          sync.Mutex
	active      bool
	scoHandle   uint16
	txPktLen    uint16
	codec       uint8 // 1 = CVSD (8 kHz), 2 = mSBC (16 kHz)
	scoSess     *SCOSession
	amConnID    int
	amMicConnID int
	alsaCmd     *exec.Cmd
	alsaStdin   io.WriteCloser
	stopCh      chan struct{}
	downCh      chan []byte
	prevDown    int16
	downHist    [6]int32
	rxAccum     []byte
	msbcEnc     MSBCEncoder
	msbcDec     MSBCDecoder
	msbcAccum   []byte
	resampUp    Resample16to24
	resampDn    Resample24to16
	rxBytes     uint64
	rxPkts      uint64
	rxBad       uint64
	rxResyncs   uint64
	downDrops   uint64
	alsaWr      uint64
	alsaRd      uint64
	txPkts      uint64
	micPeak     int32
	maxMicPeak  int32
	callStart   time.Time
}

func codecLabel(codec uint8) string {
	if codec == 2 {
		return "mSBC 16kHz"
	}
	return "CVSD 8kHz"
}

func pipeALSAStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.Contains(line, "XRUN") || strings.Contains(line, "Error") || strings.Contains(line, "Traceback") {
			logWarnf("[AUDIO] %s", line)
		} else {
			logDebugf("[AUDIO] %s", line)
		}
	}
}

func NewAudioBridge(cfg AudioConfig, usb *USBTransport) *AudioBridge {
	return &AudioBridge{cfg: cfg, usb: usb}
}

func (b *AudioBridge) ensureScripts() (string, string, error) {
	dir := b.cfg.ScriptDir
	if dir == "" {
		dir = "/tmp"
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", "", err
	}
	jsPath := filepath.Join(dir, "am_helper.js")
	pyPath := filepath.Join(dir, "am_alsa_bridge.py")
	if err := os.WriteFile(jsPath, amHelperJS, 0644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(pyPath, amAlsaBridgePY, 0644); err != nil {
		return "", "", err
	}
	return jsPath, pyPath, nil
}

func (b *AudioBridge) runAMHelper(jsPath string, args ...string) (string, error) {
	cmdArgs := append([]string{jsPath}, args...)
	cmd := exec.Command(b.cfg.NodeBin, cmdArgs...)
	cmd.Env = append(os.Environ(), "HOME=/tmp")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: 13006, Gid: 13006},
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}

	lines := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	var line string
	select {
	case l, ok := <-lines:
		if !ok {
			_ = cmd.Wait()
			return "", fmt.Errorf("am_helper exited without output")
		}
		line = l
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return "", fmt.Errorf("timeout waiting for am_helper (%v)", args)
	}

	// Kill cleanly because someip.node hangs in C++ atexit on normal node exit.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if strings.HasPrefix(line, "ERR ") {
		return line, fmt.Errorf("%s", line)
	}
	return line, nil
}

func (b *AudioBridge) StartCall(handle uint16, txPktLen uint16, codec uint8) {
	if !b.cfg.Enabled {
		return
	}
	if codec != 2 {
		codec = 1
	}
	b.StopCall()

	jsPath, pyPath, err := b.ensureScripts()
	if err != nil {
		logErrorf("[AUDIO] ERR writing helper scripts: %v", err)
		return
	}

	defaultTX := uint16(48)
	if codec == 2 {
		defaultTX = MSBCH2FrameBytes
	}
	if b.cfg.SCOTXLen > 0 {
		txPktLen = b.cfg.SCOTXLen
	} else if txPktLen == 0 || txPktLen > 120 {
		txPktLen = defaultTX
	}

	// 1. Connect AudioManager route via one-shot SOME/IP call as uid=13006 (cia_13006)
	connLine, err := b.runAMHelper(jsPath, "connect", strconv.Itoa(int(b.cfg.SourceID)), strconv.Itoa(int(b.cfg.SinkID)))
	if err != nil || (!strings.Contains(connLine, "E_OK") && !strings.Contains(connLine, "E_ALREADY_EXISTS")) {
		logErrorf("[AUDIO] ERR AudioManager connect(%d,%d): %v (%s)", b.cfg.SourceID, b.cfg.SinkID, err, connLine)
		return
	}
	amConnID := 0
	if fields := strings.Fields(connLine); len(fields) >= 2 {
		if id, perr := strconv.Atoi(fields[1]); perr == nil && strings.Contains(connLine, "E_OK") {
			amConnID = id
		}
	}
	logDebugf("[AUDIO] AudioManager connected (%s)", connLine)

	amMicConnID := 0
	if b.cfg.CapSourceID > 0 && b.cfg.CapSinkID > 0 {
		micLine, merr := b.runAMHelper(jsPath, "connect", strconv.Itoa(int(b.cfg.CapSourceID)), strconv.Itoa(int(b.cfg.CapSinkID)))
		logDebugf("[AUDIO] AudioManager mic route(%d,%d): %s err=%v", b.cfg.CapSourceID, b.cfg.CapSinkID, micLine, merr)
		if merr == nil && strings.Contains(micLine, "E_OK") {
			if fields := strings.Fields(micLine); len(fields) >= 2 {
				if id, perr := strconv.Atoi(fields[1]); perr == nil {
					amMicConnID = id
				}
			}
		}
	}

	// Give SmartX ~200ms to wire the graph before opening ALSA
	time.Sleep(200 * time.Millisecond)

	// 2. Start USB Isochronous SCO transport (Interface 1 altsetting 2) before ALSA capture
	// so uplinkLoop drains captured mic frames immediately with zero startup backlog.
	stopCh := make(chan struct{})
	downCh := make(chan []byte, 64)
	b.mu.Lock()
	b.active = true
	b.scoHandle = handle
	b.txPktLen = txPktLen
	b.codec = codec
	b.amConnID = amConnID
	b.amMicConnID = amMicConnID
	b.stopCh = stopCh
	b.downCh = downCh
	b.prevDown = 0
	b.downHist = [6]int32{}
	b.rxAccum = nil
	b.msbcEnc = MSBCEncoder{}
	b.msbcDec = MSBCDecoder{}
	b.msbcAccum = nil
	b.resampUp = Resample16to24{}
	b.resampDn = Resample24to16{}
	b.rxBytes = 0
	b.rxPkts = 0
	b.rxBad = 0
	b.rxResyncs = 0
	b.downDrops = 0
	b.alsaWr = 0
	b.alsaRd = 0
	b.txPkts = 0
	b.micPeak = 0
	b.maxMicPeak = 0
	b.callStart = time.Now()
	b.mu.Unlock()

	scoSess, err := b.usb.StartSCOForCodec(int(txPktLen), codec, b.cfg.SCOAlt, b.onSCOISOData)
	if err != nil {
		logErrorf("[AUDIO] ERR StartSCO: %v", err)
		b.StopCall()
		return
	}

	b.mu.Lock()
	if !b.active {
		b.mu.Unlock()
		scoSess.Close()
		return
	}
	b.scoSess = scoSess
	if b.cfg.SCOTXLen == 0 && b.usb != nil && len(b.usb.scoAltSizes) > 0 {
		if rec := scoSess.RecommendedTXLen(); rec > 0 && rec <= 252 {
			txPktLen = uint16(rec)
			b.txPktLen = txPktLen
		}
	}
	b.mu.Unlock()

	// 3. Start Python ALSA SmartX bridge (runs as root for /dev/shm/smartx_*)
	alsaCmd := exec.Command(b.cfg.PythonBin, pyPath, b.cfg.PlayDev, b.cfg.CapDev)
	alsaStdin, err := alsaCmd.StdinPipe()
	if err != nil {
		logErrorf("[AUDIO] ERR alsaStdin: %v", err)
		b.StopCall()
		return
	}
	alsaStdout, err := alsaCmd.StdoutPipe()
	if err != nil {
		logErrorf("[AUDIO] ERR alsaStdout: %v", err)
		_ = alsaStdin.Close()
		b.StopCall()
		return
	}
	alsaStderr, err := alsaCmd.StderrPipe()
	if err != nil {
		alsaCmd.Stderr = os.Stderr
	}
	if err := alsaCmd.Start(); err != nil {
		logErrorf("[AUDIO] ERR starting am_alsa_bridge: %v", err)
		_ = alsaStdin.Close()
		b.StopCall()
		return
	}
	if alsaStderr != nil {
		go pipeALSAStderr(alsaStderr)
	}

	b.mu.Lock()
	if !b.active {
		b.mu.Unlock()
		_ = alsaStdin.Close()
		stopSubprocess(alsaCmd, 1*time.Second)
		return
	}
	b.alsaCmd = alsaCmd
	b.alsaStdin = alsaStdin
	b.mu.Unlock()

	// 4. Downlink writer, Uplink reader, and 3s stats ticker
	go b.downlinkLoop(alsaStdin, downCh, stopCh)
	go b.uplinkLoop(alsaStdout, stopCh, scoSess, handle, int(txPktLen), codec)
	go b.statsLoop(stopCh, scoSess)
	logInfof("[CALL] Started (handle=0x%04x, codec=%s, tx=%dB, alt=%d)", handle, codecLabel(codec), txPktLen, scoSess.alt)
}

func (b *AudioBridge) downlinkLoop(alsaStdin io.WriteCloser, downCh <-chan []byte, stopCh <-chan struct{}) {
	for {
		select {
		case <-stopCh:
			return
		case pcm, ok := <-downCh:
			if !ok {
				return
			}
			n, err := alsaStdin.Write(pcm)
			if n > 0 {
				b.mu.Lock()
				b.alsaWr += uint64(n)
				b.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}
}

func (b *AudioBridge) statsLoop(stopCh <-chan struct{}, sco *SCOSession) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-t.C:
			b.mu.Lock()
			peak := b.micPeak
			b.micPeak = 0
			logDebugf("[AUDIO-STATS] rxURBs=%d isoZero=%d isoErr=%d rxBytes=%d rxPkts=%d bad=%d resync=%d alsaWr=%d downDrop=%d alsaRd=%d micPeak=%d txPkts=%d txURBs=%d txErr=%d txDrop=%d",
				sco.rxURBs, sco.rxISOZero, sco.rxISOErrs, b.rxBytes, b.rxPkts, b.rxBad, b.rxResyncs, b.alsaWr, b.downDrops, b.alsaRd, peak, b.txPkts, sco.txURBs, sco.txISOErrs, sco.txDrops)
			b.mu.Unlock()
		}
	}
}

func (b *AudioBridge) onSCOISOData(chunk []byte) {
	b.mu.Lock()
	if !b.active || b.downCh == nil {
		b.mu.Unlock()
		return
	}
	b.rxBytes += uint64(len(chunk))
	b.rxAccum = append(b.rxAccum, chunk...)
	handle := b.scoHandle
	downCh := b.downCh

	var pcm24k []byte
	for len(b.rxAccum) >= 3 {
		rawHdr := binary.LittleEndian.Uint16(b.rxAccum[0:2])
		h := rawHdr & 0x0fff
		pktStatus := (rawHdr >> 12) & 0x03
		pktLen := int(b.rxAccum[2])
		if h != handle || pktLen == 0 || pktLen > 252 || (b.codec != 2 && pktLen%2 != 0) {
			// Resynchronize stream byte-by-byte
			b.rxAccum = b.rxAccum[1:]
			b.rxResyncs++
			continue
		}
		if len(b.rxAccum) < 3+pktLen {
			break
		}
		payload := b.rxAccum[3 : 3+pktLen]
		b.rxAccum = b.rxAccum[3+pktLen:]
		b.rxPkts++
		if pktStatus != 0 {
			b.rxBad++
		}
		if b.codec == 2 {
			inChunk := payload
			if pktStatus == 2 && len(b.msbcAccum) == 0 {
				inChunk = nil
			}
			pcm16k, _, badFrames := b.msbcDec.DecodeStream(&b.msbcAccum, inChunk, pktStatus != 0)
			if pktStatus == 0 && badFrames > 0 {
				b.rxBad += uint64(badFrames)
			}
			if len(pcm16k) > 0 {
				pcm24k = append(pcm24k, b.resampUp.Process(pcm16k)...)
			}
		} else {
			pcm24k = append(pcm24k, upsample8kTo24k(&b.downHist, &b.prevDown, payload, pktStatus != 0)...)
		}
	}
	if len(pcm24k) > 0 {
		select {
		case downCh <- pcm24k:
		default:
			b.downDrops++
		}
	}
	b.mu.Unlock()
}

func clampS16(v int32) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}

// upsample8kTo24k interpolates 8 kHz S16_LE PCM to 24 kHz S16_LE PCM (L=3)
// using a 6-tap/phase Blackman-windowed sinc FIR (Q10, each phase summing to 1024).
// When bad is true, packet loss concealment decays prevDown smoothly through the delay line.
func upsample8kTo24k(hist *[6]int32, prevDown *int16, pcm8 []byte, bad bool) []byte {
	nSamples := len(pcm8) / 2
	if nSamples == 0 {
		return nil
	}
	out := make([]byte, nSamples*3*2)
	prev := *prevDown
	for i := 0; i < nSamples; i++ {
		if bad {
			prev = int16((int32(prev) * 7) / 8)
		} else {
			prev = int16(binary.LittleEndian.Uint16(pcm8[i*2 : i*2+2]))
		}
		copy(hist[:5], hist[1:])
		hist[5] = int32(prev)

		y0 := clampS16((-10*hist[0] + 51*hist[1] + 942*hist[2] + 51*hist[3] - 10*hist[4]) >> 10)
		y1 := clampS16((3*hist[0] - 69*hist[1] + 764*hist[2] + 375*hist[3] - 50*hist[4] + hist[5]) >> 10)
		y2 := clampS16((hist[0] - 50*hist[1] + 375*hist[2] + 764*hist[3] - 69*hist[4] + 3*hist[5]) >> 10)

		binary.LittleEndian.PutUint16(out[i*6+0:i*6+2], uint16(y0))
		binary.LittleEndian.PutUint16(out[i*6+2:i*6+4], uint16(y1))
		binary.LittleEndian.PutUint16(out[i*6+4:i*6+6], uint16(y2))
	}
	*prevDown = prev
	return out
}

func (b *AudioBridge) uplinkLoop(micOut io.ReadCloser, stopCh <-chan struct{}, sco *SCOSession, handle uint16, txPktLen int, codec uint8) {
	readSize := 144 // 3ms @ 24kHz = 72 samples -> 24 samples @ 8kHz (1x 48B CVSD pkt)
	if codec == 2 {
		readSize = 360 // 7.5ms @ 24kHz = 180 samples -> 120 samples @ 16kHz (1x 60B mSBC H2 pkt)
	}
	buf := make([]byte, readSize)
	var hist [160]int32
	histLen := 4 // 4-sample overlap for symmetric 7-tap CVSD anti-alias filter
	var rem []byte
	var pcm16Rem []byte
	var scoAir []byte

	for {
		select {
		case <-stopCh:
			return
		default:
		}
		n, err := micOut.Read(buf)
		if err != nil {
			return
		}
		if n <= 0 {
			continue
		}
		var chunkPeak int32
		for i := 0; i+1 < n; i += 2 {
			v := int32(int16(binary.LittleEndian.Uint16(buf[i : i+2])))
			if v < 0 {
				v = -v
			}
			if v > chunkPeak {
				chunkPeak = v
			}
		}
		b.mu.Lock()
		b.alsaRd += uint64(n)
		if chunkPeak > b.micPeak {
			b.micPeak = chunkPeak
		}
		if chunkPeak > b.maxMicPeak {
			b.maxMicPeak = chunkPeak
		}
		b.mu.Unlock()

		if codec == 2 {
			pcm16k := b.resampDn.Process(buf[:n])
			pcm16Rem = append(pcm16Rem, pcm16k...)
			for len(pcm16Rem) >= MSBCFramePCMBytes {
				h2Pkt, encErr := b.msbcEnc.EncodeH2Packet(pcm16Rem[:MSBCFramePCMBytes])
				pcm16Rem = pcm16Rem[MSBCFramePCMBytes:]
				if encErr == nil {
					scoAir = append(scoAir, h2Pkt...)
				}
			}
		} else {
			rem = append(rem, buf[:n]...)
			for len(rem) >= 6 {
				nSamples := len(rem) / 2
				usable := (nSamples / 3) * 3
				if usable > len(hist)-histLen {
					usable = ((len(hist) - histLen) / 3) * 3
				}
				total := histLen + usable
				for i := 0; i < usable; i++ {
					hist[histLen+i] = int32(int16(binary.LittleEndian.Uint16(rem[i*2 : i*2+2])))
				}
				rem = rem[usable*2:]
				for idx := 3; idx+3 < total; idx += 3 {
					// Coeffs [38, 122, 218, 268, 218, 122, 38] -> sum 1024
					acc := 38*(hist[idx-3]+hist[idx+3]) +
						122*(hist[idx-2]+hist[idx+2]) +
						218*(hist[idx-1]+hist[idx+1]) +
						268*hist[idx]
					var sample [2]byte
					binary.LittleEndian.PutUint16(sample[:], uint16(clampS16(acc>>10)))
					scoAir = append(scoAir, sample[:]...)
				}
				copy(hist[0:4], hist[total-4:total])
				histLen = 4
			}
		}
		if len(scoAir) > txPktLen*6 {
			// Cap queued TX audio (~18ms-45ms) so transient stalls cannot build persistent mic delay
			if codec == 2 {
				dropFrames := (len(scoAir) - txPktLen*2) / MSBCH2FrameBytes
				if dropFrames > 0 && dropFrames*MSBCH2FrameBytes < len(scoAir) {
					scoAir = scoAir[dropFrames*MSBCH2FrameBytes:]
				}
			} else {
				scoAir = scoAir[len(scoAir)-txPktLen*2:]
			}
		}
		for len(scoAir) >= txPktLen {
			pkt := make([]byte, 3+txPktLen)
			binary.LittleEndian.PutUint16(pkt[0:2], handle&0x0fff)
			pkt[2] = byte(txPktLen)
			copy(pkt[3:], scoAir[:txPktLen])
			scoAir = scoAir[txPktLen:]
			sco.WriteSCO(pkt)
			b.mu.Lock()
			b.txPkts++
			b.mu.Unlock()
		}
	}
}

func (b *AudioBridge) StopCall() {
	b.mu.Lock()
	if !b.active {
		b.mu.Unlock()
		return
	}
	b.active = false
	close(b.stopCh)
	scoSess := b.scoSess
	b.scoSess = nil
	b.downCh = nil
	alsaStdin := b.alsaStdin
	alsaCmd := b.alsaCmd
	b.alsaStdin = nil
	b.alsaCmd = nil
	amConnID := b.amConnID
	amMicConnID := b.amMicConnID
	b.amConnID = 0
	b.amMicConnID = 0
	codec := b.codec
	rxPkts := b.rxPkts
	txPkts := b.txPkts
	rxBad := b.rxBad
	rxResyncs := b.rxResyncs
	maxPeak := b.maxMicPeak
	dur := time.Since(b.callStart).Round(time.Second)
	b.mu.Unlock()

	if scoSess != nil {
		scoSess.Close()
	}
	if alsaStdin != nil {
		_ = alsaStdin.Close()
	}
	if alsaCmd != nil {
		stopSubprocess(alsaCmd, 1*time.Second)
	}
	if amMicConnID > 0 || amConnID > 0 {
		jsPath, _, err := b.ensureScripts()
		if err == nil {
			if amMicConnID > 0 {
				res, derr := b.runAMHelper(jsPath, "disconnect", strconv.Itoa(amMicConnID))
				logDebugf("[AUDIO] AudioManager mic disconnect(%d): %s err=%v", amMicConnID, res, derr)
			}
			if amConnID > 0 {
				res, derr := b.runAMHelper(jsPath, "disconnect", strconv.Itoa(amConnID))
				logDebugf("[AUDIO] AudioManager disconnect(%d): %s err=%v", amConnID, res, derr)
			}
		}
	}
	logInfof("[CALL] Ended (duration=%s, codec=%s, rxPkts=%d, txPkts=%d, bad=%d, resync=%d, micPeak=%d)",
		dur, codecLabel(codec), rxPkts, txPkts, rxBad, rxResyncs, maxPeak)
}

func stopSubprocess(cmd *exec.Cmd, waitTimeout time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(waitTimeout):
		_ = cmd.Process.Kill()
		<-done
	}
}
