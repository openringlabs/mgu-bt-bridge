package main

import (
	"encoding/binary"
	"math"
	"testing"
)

func toneRMS(pcm []byte, skipSamples int) float64 {
	n := len(pcm)/2 - skipSamples
	if n <= 0 {
		return 0
	}
	var sum float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[(skipSamples+i)*2 : (skipSamples+i)*2+2])))
		sum += s * s
	}
	return math.Sqrt(sum / float64(n))
}

func TestResample16to24And24to16(t *testing.T) {
	rUp := &Resample16to24{}
	rDn := &Resample24to16{}

	// 1. 16 kHz -> 24 kHz on 1000 Hz and 5500 Hz tones
	for _, freq := range []float64{1000, 5500} {
		in16 := genSinePCM16(freq, 16000, 1600, 12000)
		up24 := rUp.Process(in16)
		if len(up24) != 2400*2 {
			t.Fatalf("16->24 len = %d, want %d", len(up24), 2400*2)
		}
		gotHz, snr := dominantFreqAndSNR(up24, 24000, freq, 60)
		if math.Abs(gotHz-freq) > 30 || snr < 35 {
			t.Fatalf("16->24 freq=%.0f: peak=%.0f SNR=%.1f dB", freq, gotHz, snr)
		}
		t.Logf("Resample16to24 %.0f Hz: peak=%.0f Hz SNR=%.1f dB", freq, gotHz, snr)
	}

	// 2. 24 kHz -> 16 kHz passband (1 kHz & 5.5 kHz) + stopband alias rejection (10 kHz)
	for _, freq := range []float64{1000, 5500} {
		in24 := genSinePCM16(freq, 24000, 2400, 12000)
		dn16 := rDn.Process(in24)
		if len(dn16) != 1600*2 {
			t.Fatalf("24->16 len = %d, want %d", len(dn16), 1600*2)
		}
		gotHz, snr := dominantFreqAndSNR(dn16, 16000, freq, 60)
		if math.Abs(gotHz-freq) > 30 || snr < 35 {
			t.Fatalf("24->16 freq=%.0f: peak=%.0f SNR=%.1f dB", freq, gotHz, snr)
		}
		t.Logf("Resample24to16 %.0f Hz: peak=%.0f Hz SNR=%.1f dB", freq, gotHz, snr)
	}

	// 10 kHz input at 24 kHz is above 16 kHz Nyquist (8 kHz) and must be strongly attenuated
	rAlias := &Resample24to16{}
	in10k := genSinePCM16(10000, 24000, 2400, 12000)
	dnAlias := rAlias.Process(in10k)
	rmsIn := toneRMS(in10k, 60)
	rmsOut := toneRMS(dnAlias, 60)
	attenDB := 20.0 * math.Log10(rmsIn/math.Max(rmsOut, 1))
	if attenDB < 40 {
		t.Fatalf("10 kHz stopband attenuation = %.1f dB, want >= 40 dB", attenDB)
	}
	t.Logf("Resample24to16 10 kHz alias rejection: %.1f dB", attenDB)
}

func TestWidebandUplinkDownlinkFullChainChunked96B(t *testing.T) {
	var dn Resample24to16
	var up Resample16to24
	var enc MSBCEncoder
	var dec MSBCDecoder

	// Simulate 150 ms of 1 kHz mic speech @ 24 kHz (3600 samples = 7200 bytes)
	in24 := genSinePCM16(1000, 24000, 3600, 12000)
	var pcm16Buf []byte
	var scoAir []byte
	// Feed in 360-byte (7.5 ms) chunks like uplinkLoop
	for off := 0; off < len(in24); off += 360 {
		pcm16Buf = append(pcm16Buf, dn.Process(in24[off:off+360])...)
		for len(pcm16Buf) >= MSBCFramePCMBytes {
			h2, err := enc.EncodeH2Packet(pcm16Buf[:MSBCFramePCMBytes])
			if err != nil {
				t.Fatalf("EncodeH2Packet: %v", err)
			}
			pcm16Buf = pcm16Buf[MSBCFramePCMBytes:]
			scoAir = append(scoAir, h2...)
		}
	}
	// Chunk into 96-byte USB SCO packets (alt=4 RecommendedTXLen) and decode via DecodeStream
	var accum, out24 []byte
	for off := 0; off+96 <= len(scoAir); off += 96 {
		p16, _, bad := dec.DecodeStream(&accum, scoAir[off:off+96], false)
		if bad > 0 {
			t.Fatalf("unexpected bad frame in loopback: %d", bad)
		}
		if len(p16) > 0 {
			out24 = append(out24, up.Process(p16)...)
		}
	}
	gotHz, snr := dominantFreqAndSNR(out24, 24000, 1000, 240)
	if math.Abs(gotHz-1000) > 30 || snr < 40 {
		t.Fatalf("full 24k->mSBC->96B->24k chain: peak=%.0f SNR=%.1f dB", gotHz, snr)
	}
	t.Logf("Full 24k->mSBC->96B->24k loopback: peak=%.0f Hz SNR=%.1f dB (bytes=%d)", gotHz, snr, len(out24))
}
