package main

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestClampS16(t *testing.T) {
	if got := clampS16(-40000); got != -32768 {
		t.Fatalf("clampS16(-40000) = %d, want -32768", got)
	}
	if got := clampS16(40000); got != 32767 {
		t.Fatalf("clampS16(40000) = %d, want 32767", got)
	}
	if got := clampS16(-1234); got != -1234 {
		t.Fatalf("clampS16(-1234) = %d, want -1234", got)
	}
}

func TestUpsample8kTo24kDCAndPLC(t *testing.T) {
	var hist [6]int32
	var prev int16

	// 16 samples @ 8 kHz constant 10000 -> steady-state 24 kHz output should equal 10000
	in := make([]byte, 32)
	for i := 0; i < 16; i++ {
		binary.LittleEndian.PutUint16(in[i*2:i*2+2], uint16(10000))
	}
	out := upsample8kTo24k(&hist, &prev, in, false)
	if len(out) != 3*len(in) {
		t.Fatalf("len(out) = %d, want %d", len(out), 3*len(in))
	}
	lastSample := int16(binary.LittleEndian.Uint16(out[len(out)-2:]))
	if lastSample < 9990 || lastSample > 10010 {
		t.Fatalf("steady DC sample = %d, want ~10000", lastSample)
	}

	// Bad packet PLC should decay prev smoothly rather than jumping to 0 or noise
	badOut := upsample8kTo24k(&hist, &prev, make([]byte, 16), true)
	if len(badOut) != 48 {
		t.Fatalf("len(badOut) = %d, want 48", len(badOut))
	}
	firstBad := int16(binary.LittleEndian.Uint16(badOut[0:2]))
	lastBad := int16(binary.LittleEndian.Uint16(badOut[len(badOut)-2:]))
	if firstBad <= lastBad || lastBad <= 0 {
		t.Fatalf("PLC decay unexpected: first=%d last=%d", firstBad, lastBad)
	}
}

func TestUpsample8kTo24kSine(t *testing.T) {
	var hist [6]int32
	var prev int16

	in := make([]byte, 48) // 24 samples = 3 ms @ 8 kHz (1 kHz tone)
	for i := 0; i < 24; i++ {
		v := int16(16000 * math.Sin(2*math.Pi*1000*float64(i)/8000.0))
		binary.LittleEndian.PutUint16(in[i*2:i*2+2], uint16(v))
	}
	out := upsample8kTo24k(&hist, &prev, in, false)
	if len(out) != 144 {
		t.Fatalf("len(out) = %d, want 144", len(out))
	}
	var peak int16
	for i := 0; i < len(out)/2; i++ {
		s := int16(binary.LittleEndian.Uint16(out[i*2 : i*2+2]))
		if s > peak {
			peak = s
		}
	}
	if peak < 14000 || peak > 17000 {
		t.Fatalf("1 kHz sine peak = %d, want ~16000", peak)
	}
}

func TestAudioBridgeOnSCOISODataMSBC(t *testing.T) {
	var enc MSBCEncoder
	in16 := make([]byte, MSBCFramePCMBytes)
	for i := 0; i < MSBCFrameSamples; i++ {
		v := int16(12000 * math.Sin(2*math.Pi*1000*float64(i)/float64(MSBCSampleRate)))
		binary.LittleEndian.PutUint16(in16[i*2:i*2+2], uint16(v))
	}
	h2, err := enc.EncodeH2Packet(in16)
	if err != nil {
		t.Fatalf("EncodeH2Packet: %v", err)
	}

	b := NewAudioBridge(AudioConfig{Enabled: true}, nil)
	b.active = true
	b.scoHandle = 0x0041
	b.codec = 2
	b.downCh = make(chan []byte, 4)

	scoPkt := make([]byte, 3+len(h2))
	binary.LittleEndian.PutUint16(scoPkt[0:2], 0x0041)
	scoPkt[2] = byte(len(h2))
	copy(scoPkt[3:], h2)

	b.onSCOISOData(scoPkt)
	select {
	case pcm24 := <-b.downCh:
		// 120 samples @ 16 kHz upsample 3:2 -> 180 samples (360 bytes) @ 24 kHz
		if len(pcm24) != 360 {
			t.Fatalf("downCh len = %d, want 360 bytes", len(pcm24))
		}
	default:
		t.Fatalf("expected decoded 24 kHz PCM in downCh")
	}
}
