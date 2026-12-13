package main

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func genSinePCM16(freqHz, sampleRate float64, nSamples int, amp float64) []byte {
	out := make([]byte, nSamples*2)
	for i := 0; i < nSamples; i++ {
		v := msbcClampS16(int32(math.Round(amp * math.Sin(2*math.Pi*freqHz*float64(i)/sampleRate))))
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(v))
	}
	return out
}

func dominantFreqAndSNR(pcm []byte, sampleRate, targetHz float64, skipSamples int) (float64, float64) {
	n := len(pcm)/2 - skipSamples
	if n <= 0 {
		return 0, -100
	}
	bestHz := 0.0
	bestMag := -1.0
	// Coarse scan from 300..7500 Hz
	for hz := 300.0; hz <= 7500.0; hz += 25.0 {
		var re, im float64
		for i := 0; i < n; i++ {
			s := float64(int16(binary.LittleEndian.Uint16(pcm[(skipSamples+i)*2 : (skipSamples+i)*2+2])))
			ph := 2 * math.Pi * hz * float64(i) / sampleRate
			re += s * math.Cos(ph)
			im -= s * math.Sin(ph)
		}
		mag := re*re + im*im
		if mag > bestMag {
			bestMag = mag
			bestHz = hz
		}
	}

	// Best-fit amplitude at targetHz for SNR check
	var re, im, sigPow float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[(skipSamples+i)*2 : (skipSamples+i)*2+2])))
		ph := 2 * math.Pi * targetHz * float64(i) / sampleRate
		re += s * math.Cos(ph)
		im -= s * math.Sin(ph)
		sigPow += s * s
	}
	amp := 2.0 * math.Sqrt(re*re+im*im) / float64(n)
	phase := math.Atan2(im, re)
	errPow := 0.0
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[(skipSamples+i)*2 : (skipSamples+i)*2+2])))
		ref := amp * math.Cos(2*math.Pi*targetHz*float64(i)/sampleRate+phase)
		diff := s - ref
		errPow += diff * diff
	}
	if errPow < 1 {
		errPow = 1
	}
	snrDB := 10.0 * math.Log10(sigPow/errPow)
	return bestHz, snrDB
}

func TestMSBCRoundTripWidebandSine(t *testing.T) {
	// Test both 1 kHz voice fundamental and 5.5 kHz wideband consonant frequency (impossible in 8 kHz CVSD)
	for _, freq := range []float64{1000, 5500} {
		enc := &MSBCEncoder{}
		dec := &MSBCDecoder{}
		in := genSinePCM16(freq, 16000, 120*12, 14000)

		var stream []byte
		for off := 0; off+MSBCFramePCMBytes <= len(in); off += MSBCFramePCMBytes {
			pkt, err := enc.EncodeH2Packet(in[off : off+MSBCFramePCMBytes])
			if err != nil {
				t.Fatalf("EncodeH2Packet: %v", err)
			}
			if len(pkt) != MSBCH2FrameBytes {
				t.Fatalf("H2 pkt len = %d, want 60", len(pkt))
			}
			stream = append(stream, pkt...)
		}

		// Simulate unaligned HCI SCO chunking (e.g. 72 B TX packets) + leading garbage bytes
		var accum []byte
		var out []byte
		raw := append([]byte{0x99, 0xaa, 0xbb}, stream...)
		for off := 0; off < len(raw); off += 72 {
			end := off + 72
			if end > len(raw) {
				end = len(raw)
			}
			pcm, _, bad := dec.DecodeStream(&accum, raw[off:end], false)
			if bad > 0 {
				t.Fatalf("unexpected bad frames: %d", bad)
			}
			out = append(out, pcm...)
		}

		if len(out) != len(in) {
			t.Fatalf("decoded len = %d, want %d", len(out), len(in))
		}
		gotHz, snr := dominantFreqAndSNR(out, 16000, freq, 240)
		if math.Abs(gotHz-freq) > 30 || snr < 18 {
			t.Fatalf("freq=%.0f: got peak=%.0f Hz SNR=%.1f dB (want >18 dB)", freq, gotHz, snr)
		}
		t.Logf("mSBC %.0f Hz round-trip: peak=%.0f Hz, SNR=%.1f dB", freq, gotHz, snr)
	}
}

func TestMSBCConcealmentAndCRCErrors(t *testing.T) {
	enc := &MSBCEncoder{}
	dec := &MSBCDecoder{}
	in := genSinePCM16(1000, 16000, 120*4, 12000)

	// Decode 2 good frames first
	var accum []byte
	for i := 0; i < 2; i++ {
		pkt, err := enc.EncodeH2Packet(in[i*MSBCFramePCMBytes : (i+1)*MSBCFramePCMBytes])
		if err != nil {
			t.Fatal(err)
		}
		pcm, decoded, bad := dec.DecodeStream(&accum, pkt, false)
		if decoded != 1 || bad != 0 || len(pcm) != MSBCFramePCMBytes {
			t.Fatalf("frame %d: decoded=%d bad=%d len=%d", i, decoded, bad, len(pcm))
		}
	}

	// Corrupt CRC on frame 3 -> decoder must emit a smoothly decayed 240-byte PLC frame
	badPkt, err := enc.EncodeH2Packet(in[2*MSBCFramePCMBytes : 3*MSBCFramePCMBytes])
	if err != nil {
		t.Fatal(err)
	}
	badPkt[5] ^= 0xff
	pcmPLC, decoded, bad := dec.DecodeStream(&accum, badPkt, false)
	if decoded != 0 || bad != 1 || len(pcmPLC) != MSBCFramePCMBytes {
		t.Fatalf("corrupt frame: decoded=%d bad=%d len=%d", decoded, bad, len(pcmPLC))
	}

	// Empty packet with pktStatus != 0 must also emit PLC frame
	pcmZero, decoded2, bad2 := dec.DecodeStream(&accum, nil, true)
	if decoded2 != 0 || bad2 != 1 || len(pcmZero) != MSBCFramePCMBytes {
		t.Fatalf("pktBad PLC: decoded=%d bad=%d len=%d", decoded2, bad2, len(pcmZero))
	}
}

func TestMSBCInteroperabilityWithFFmpegIfPresent(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skipf("ffmpeg not installed in PATH: %v", err)
	}
	tmp := t.TempDir()
	// 1. Encode 16 kHz 1 kHz sine via our MSBCEncoder -> decode with ffmpeg -f sbc
	enc := &MSBCEncoder{}
	in := genSinePCM16(1000, 16000, 120*15, 14000)
	var rawSBC bytes.Buffer
	for off := 0; off+MSBCFramePCMBytes <= len(in); off += MSBCFramePCMBytes {
		f, err := enc.EncodeFrame(in[off : off+MSBCFramePCMBytes])
		if err != nil {
			t.Fatalf("EncodeFrame: %v", err)
		}
		rawSBC.Write(f)
	}
	sbcPath := filepath.Join(tmp, "go.msbc")
	ffOutPath := filepath.Join(tmp, "ff_dec.pcm")
	if err := os.WriteFile(sbcPath, rawSBC.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ffmpeg", "-y", "-f", "sbc", "-i", sbcPath, "-f", "s16le", "-acodec", "pcm_s16le", ffOutPath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg decode failed: %v\n%s", err, string(out))
	}
	ffDec, err := os.ReadFile(ffOutPath)
	if err != nil {
		t.Fatal(err)
	}
	gotHz, snr := dominantFreqAndSNR(ffDec, 16000, 1000, 240)
	if math.Abs(gotHz-1000) > 30 || snr < 18 {
		t.Fatalf("Go->FFmpeg mSBC decode failed: peak=%.0f Hz SNR=%.1f dB", gotHz, snr)
	}
	t.Logf("Go->FFmpeg mSBC decode: peak=%.0f Hz SNR=%.1f dB", gotHz, snr)

	// 2. Encode 16 kHz 4.5 kHz sine with ffmpeg -msbc 1 -> decode with MSBCDecoder
	in4500 := genSinePCM16(4500, 16000, 120*15, 14000)
	pcmInPath := filepath.Join(tmp, "in4500.pcm")
	ffSBCPath := filepath.Join(tmp, "ff.msbc")
	if err := os.WriteFile(pcmInPath, in4500, 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ffmpeg", "-y", "-f", "s16le", "-ar", "16000", "-ac", "1", "-i", pcmInPath, "-c:a", "sbc", "-msbc", "1", "-f", "sbc", ffSBCPath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg encode failed: %v\n%s", err, string(out))
	}
	ffBytes, err := os.ReadFile(ffSBCPath)
	if err != nil {
		t.Fatal(err)
	}
	dec := &MSBCDecoder{}
	var accum []byte
	goDec, decoded, bad := dec.DecodeStream(&accum, ffBytes, false)
	if bad > 0 || decoded < 10 {
		t.Fatalf("FFmpeg->Go DecodeStream decoded=%d bad=%d", decoded, bad)
	}
	gotHz2, snr2 := dominantFreqAndSNR(goDec, 16000, 4500, 240)
	if math.Abs(gotHz2-4500) > 30 || snr2 < 18 {
		t.Fatalf("FFmpeg->Go mSBC decode failed: peak=%.0f Hz SNR=%.1f dB", gotHz2, snr2)
	}
	t.Logf("FFmpeg->Go mSBC decode: decoded=%d peak=%.0f Hz SNR=%.1f dB", decoded, gotHz2, snr2)

	// 3. Broadband multi-tone waveform: compare Go decoder sample-by-sample against FFmpeg decoder
	nSamp := 120 * 20
	multi := make([]byte, nSamp*2)
	for i := 0; i < nSamp; i++ {
		tSec := float64(i) / 16000.0
		val := 3200*math.Sin(2*math.Pi*310*tSec) +
			2800*math.Sin(2*math.Pi*870*tSec) +
			2400*math.Sin(2*math.Pi*1950*tSec) +
			2000*math.Sin(2*math.Pi*3420*tSec) +
			1600*math.Sin(2*math.Pi*5300*tSec)
		binary.LittleEndian.PutUint16(multi[i*2:i*2+2], uint16(int16(math.Round(val))))
	}
	multiPcmPath := filepath.Join(tmp, "multi_in.pcm")
	multiFFSBCPath := filepath.Join(tmp, "multi_ff.msbc")
	multiFFDecPath := filepath.Join(tmp, "multi_ff_dec.pcm")
	if err := os.WriteFile(multiPcmPath, multi, 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ffmpeg", "-y", "-f", "s16le", "-ar", "16000", "-ac", "1", "-i", multiPcmPath, "-c:a", "sbc", "-msbc", "1", "-f", "sbc", multiFFSBCPath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg multi encode failed: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("ffmpeg", "-y", "-f", "sbc", "-i", multiFFSBCPath, "-f", "s16le", "-acodec", "pcm_s16le", multiFFDecPath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg multi decode failed: %v\n%s", err, string(out))
	}
	multiSBCBytes, err := os.ReadFile(multiFFSBCPath)
	if err != nil {
		t.Fatal(err)
	}
	ffMultiDec, err := os.ReadFile(multiFFDecPath)
	if err != nil {
		t.Fatal(err)
	}
	decM := &MSBCDecoder{}
	var accM []byte
	goMultiDec, decCnt, badCnt := decM.DecodeStream(&accM, multiSBCBytes, false)
	if badCnt > 0 || decCnt == 0 {
		t.Fatalf("multi DecodeStream decoded=%d bad=%d", decCnt, badCnt)
	}
	// Compare Go decoded vs FFmpeg decoded (accounting for possible 1-frame / 40-sample filter delay offset)
	minN := len(goMultiDec) / 2
	if len(ffMultiDec)/2 < minN {
		minN = len(ffMultiDec) / 2
	}
	bestRMS := 1e9
	bestLag := 0
	for lag := -120; lag <= 120; lag++ {
		var sq float64
		var cnt int
		for i := 240; i < minN-240; i++ {
			j := i + lag
			if j < 0 || j >= len(ffMultiDec)/2 {
				continue
			}
			gs := float64(int16(binary.LittleEndian.Uint16(goMultiDec[i*2 : i*2+2])))
			fs := float64(int16(binary.LittleEndian.Uint16(ffMultiDec[j*2 : j*2+2])))
			d := gs - fs
			sq += d * d
			cnt++
		}
		if cnt > 0 {
			rms := math.Sqrt(sq / float64(cnt))
			if rms < bestRMS {
				bestRMS = rms
				bestLag = lag
			}
		}
	}
	t.Logf("Broadband Go-vs-FFmpeg decode diff: bestLag=%d rmsDiff=%.2f LSB", bestLag, bestRMS)
	if bestRMS > 5 {
		t.Fatalf("Go decoder diverges from FFmpeg on broadband mSBC (rmsDiff=%.2f LSB)", bestRMS)
	}

	// Also verify Go EncodeFrame -> FFmpeg Decode matches FFmpeg Encode -> FFmpeg Decode quality
	encM := &MSBCEncoder{}
	var goSBCBuf bytes.Buffer
	for off := 0; off+MSBCFramePCMBytes <= len(multi); off += MSBCFramePCMBytes {
		f, err := encM.EncodeFrame(multi[off : off+MSBCFramePCMBytes])
		if err != nil {
			t.Fatal(err)
		}
		goSBCBuf.Write(f)
	}
	goMultiSBCPath := filepath.Join(tmp, "multi_go.msbc")
	goMultiFFDecPath := filepath.Join(tmp, "multi_go_ffdec.pcm")
	_ = os.WriteFile(goMultiSBCPath, goSBCBuf.Bytes(), 0644)
	if out, err := exec.Command("ffmpeg", "-y", "-f", "sbc", "-i", goMultiSBCPath, "-f", "s16le", "-acodec", "pcm_s16le", goMultiFFDecPath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg decode goMulti failed: %v\n%s", err, string(out))
	}
	goFFDec, _ := os.ReadFile(goMultiFFDecPath)
	// Compare Go-encoded -> FF-decoded against original input waveform (with filterbank delay compensation)
	minN2 := len(goFFDec) / 2
	if len(multi)/2 < minN2 {
		minN2 = len(multi) / 2
	}
	bestSNR2 := -99.0
	bestLag2 := 0
	for lag := -120; lag <= 120; lag++ {
		var sig, errP float64
		for i := 240; i < minN2-240; i++ {
			j := i + lag
			if j < 0 || j >= len(multi)/2 {
				continue
			}
			ds := float64(int16(binary.LittleEndian.Uint16(goFFDec[i*2 : i*2+2])))
			osig := float64(int16(binary.LittleEndian.Uint16(multi[j*2 : j*2+2])))
			sig += osig * osig
			d := ds - osig
			errP += d * d
		}
		if errP > 0 {
			snr := 10 * math.Log10(sig/errP)
			if snr > bestSNR2 {
				bestSNR2 = snr
				bestLag2 = lag
			}
		}
	}
	t.Logf("Broadband Go-Encode->FF-Decode vs Input: lag=%d SNR=%.1f dB", bestLag2, bestSNR2)
	if bestSNR2 < 20 {
		t.Fatalf("Go encoder broadband SNR too low: %.1f dB", bestSNR2)
	}
}
