package main

import (
	"encoding/binary"
	"math"
)

const resampHalfTaps = 11
const resampTaps = resampHalfTaps*2 + 1 // 23-tap linear-phase FIR

var (
	fir16to24 [3][resampTaps]int32 // Q14 phase coefficients for mu = 0, 1/3, 2/3
	fir24to16 [2][resampTaps]int32 // Q14 phase coefficients for mu = 0, 1/2
)

func init() {
	// Downlink 16 -> 24 kHz: cutoff slightly below 16 kHz Nyquist (7.2 kHz / 16 kHz = 0.45 -> sinc(0.9 * dt))
	for p, mu := range []float64{0.0, 1.0 / 3.0, 2.0 / 3.0} {
		buildBlackmanSincQ14(&fir16to24[p], mu, 0.90)
	}
	// Uplink 24 -> 16 kHz: cutoff at 7.2 kHz / 24 kHz = 0.30 -> sinc(0.60 * dt)
	for p, mu := range []float64{0.0, 0.5} {
		buildBlackmanSincQ14(&fir24to16[p], mu, 0.60)
	}
}

func buildBlackmanSincQ14(dst *[resampTaps]int32, mu, bw float64) {
	var f [resampTaps]float64
	sum := 0.0
	for k := 0; k < resampTaps; k++ {
		d := float64(k-resampHalfTaps) - mu
		var sinc float64
		if math.Abs(d) < 1e-9 {
			sinc = bw
		} else {
			sinc = math.Sin(math.Pi*bw*d) / (math.Pi * d)
		}
		// Blackman window over [-resampHalfTaps..+resampHalfTaps] shifted by mu
		u := (float64(k) - mu) / float64(resampTaps-1)
		if u < 0 {
			u = 0
		} else if u > 1 {
			u = 1
		}
		win := 0.42 - 0.5*math.Cos(2*math.Pi*u) + 0.08*math.Cos(4*math.Pi*u)
		f[k] = sinc * win
		sum += f[k]
	}
	intSum := int32(0)
	for k := 0; k < resampTaps; k++ {
		dst[k] = int32(math.Round((f[k] / sum) * 16384.0))
		intSum += dst[k]
	}
	dst[resampHalfTaps] += 16384 - intSum
}

type resampHist struct {
	hist [resampTaps]int32
}

func (r *resampHist) push(s int32) {
	copy(r.hist[:resampTaps-1], r.hist[1:])
	r.hist[resampTaps-1] = s
}

func (r *resampHist) eval(taps *[resampTaps]int32) int16 {
	var acc int64
	for k := 0; k < resampTaps; k++ {
		acc += int64(r.hist[k]) * int64(taps[k])
	}
	return msbcClampS16(int32((acc + (1 << 13)) >> 14))
}

// Resample16to24 converts 16 kHz mono S16_LE PCM to 24 kHz mono S16_LE PCM (3:2 ratio).
type Resample16to24 struct {
	resampHist
	phase uint8 // 0 -> first of pair, 1 -> second of pair
}

func (r *Resample16to24) Process(pcm16 []byte) []byte {
	n := len(pcm16) / 2
	if n == 0 {
		return nil
	}
	out := make([]byte, 0, (n*3/2+2)*2)
	var b [2]byte
	for i := 0; i < n; i++ {
		s := int32(int16(binary.LittleEndian.Uint16(pcm16[i*2 : i*2+2])))
		r.push(s)
		if r.phase == 0 {
			// Emit t = n (mu=0) and t = n + 2/3 (mu=2/3)
			binary.LittleEndian.PutUint16(b[:], uint16(r.eval(&fir16to24[0])))
			out = append(out, b[:]...)
			binary.LittleEndian.PutUint16(b[:], uint16(r.eval(&fir16to24[2])))
			out = append(out, b[:]...)
			r.phase = 1
		} else {
			// Emit t = (n+1) + 1/3 (mu=1/3)
			binary.LittleEndian.PutUint16(b[:], uint16(r.eval(&fir16to24[1])))
			out = append(out, b[:]...)
			r.phase = 0
		}
	}
	return out
}

// Resample24to16 converts 24 kHz mono S16_LE PCM to 16 kHz mono S16_LE PCM (2:3 ratio).
type Resample24to16 struct {
	resampHist
	phase uint8 // 0, 1, 2 across 3-sample 24 kHz cycle
}

func (r *Resample24to16) Process(pcm24 []byte) []byte {
	n := len(pcm24) / 2
	if n == 0 {
		return nil
	}
	out := make([]byte, 0, (n*2/3+2)*2)
	var b [2]byte
	for i := 0; i < n; i++ {
		s := int32(int16(binary.LittleEndian.Uint16(pcm24[i*2 : i*2+2])))
		r.push(s)
		switch r.phase {
		case 0:
			// Emit at t = 0 (mu=0)
			binary.LittleEndian.PutUint16(b[:], uint16(r.eval(&fir24to16[0])))
			out = append(out, b[:]...)
			r.phase = 1
		case 1:
			// Emit at t = 1.5 (mu=0.5)
			binary.LittleEndian.PutUint16(b[:], uint16(r.eval(&fir24to16[1])))
			out = append(out, b[:]...)
			r.phase = 2
		default:
			r.phase = 0
		}
	}
	return out
}
