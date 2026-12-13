package main

import (
	"encoding/binary"
	"errors"
	"math"
)

const (
	MSBCSampleRate    = 16000
	MSBCSubbands      = 8
	MSBCBlocks        = 15
	MSBCBitpool       = 26
	MSBCFrameSamples  = MSBCBlocks * MSBCSubbands // 120 samples = 7.5 ms @ 16 kHz
	MSBCFramePCMBytes = MSBCFrameSamples * 2      // 240 bytes S16_LE mono
	MSBCFrameBytes    = 57                        // mSBC compressed frame bytes
	MSBCH2FrameBytes  = 60                        // 2B H2 header + 57B mSBC + 1B zero padding
	MSBCSyncWord      = 0xAD
)

var h2SyncHeaders = [4][2]byte{
	{0x01, 0x08},
	{0x01, 0x38},
	{0x01, 0xC8},
	{0x01, 0xF8},
}

// Bluetooth A2DP Appendix B Table B.2 / BlueZ sbc_proto_8_80 prototype window
// (absolute magnitudes with A2DP signed block convention for polyphase analysis/synthesis).
var sbcProto8_80 = [80]float64{
	0.00000000e+00, 1.56575398e-04, 3.43256425e-04, 5.54620202e-04,
	8.23919506e-04, 1.13992507e-03, 1.47640169e-03, 1.78371725e-03,
	2.01182542e-03, 2.10371989e-03, 1.99454554e-03, 1.61656283e-03,
	9.02154502e-04, -1.78805361e-04, -1.64973098e-03, -3.49717454e-03,
	5.65949473e-03, 8.02941163e-03, 1.04584443e-02, 1.27472335e-02,
	1.46525263e-02, 1.59045603e-02, 1.62208471e-02, 1.53184106e-02,
	1.29371806e-02, 8.85757540e-03, 2.92408442e-03, -4.91578024e-03,
	-1.46404076e-02, -2.61098752e-02, -3.90751381e-02, -5.31873032e-02,
	6.79989431e-02, 8.29847578e-02, 9.75753918e-02, 1.11196689e-01,
	1.23264548e-01, 1.33264415e-01, 1.40753505e-01, 1.45389847e-01,
	1.46955068e-01, 1.45389847e-01, 1.40753505e-01, 1.33264415e-01,
	1.23264548e-01, 1.11196689e-01, 9.75753918e-02, 8.29847578e-02,
	-6.79989431e-02, -5.31873032e-02, -3.90751381e-02, -2.61098752e-02,
	-1.46404076e-02, -4.91578024e-03, 2.92408442e-03, 8.85757540e-03,
	1.29371806e-02, 1.53184106e-02, 1.62208471e-02, 1.59045603e-02,
	1.46525263e-02, 1.27472335e-02, 1.04584443e-02, 8.02941163e-03,
	-5.65949473e-03, -3.49717454e-03, -1.64973098e-03, -1.78805361e-04,
	9.02154502e-04, 1.61656283e-03, 1.99454554e-03, 2.10371989e-03,
	2.01182542e-03, 1.78371725e-03, 1.47640169e-03, 1.13992507e-03,
	8.23919506e-04, 5.54620202e-04, 3.43256425e-04, 1.56575398e-04,
}

// Unsigned smooth prototype window for analysis/synthesis.
var sbcProto8Smooth [80]float64
var sbcAnalyzeCos [8][16]float64
var sbcSynthCos [16][8]float64
var sbcCRC8Table [256]byte

// 16 kHz 8-subband loudness bit allocation offsets (A2DP Table B.1 row 0).
var sbcOffset8_16k = [8]int{-2, 0, 0, 0, 0, 0, 0, 1}

func init() {
	for i := 0; i < 80; i++ {
		v := sbcProto8_80[i]
		// Table B.2 already carries the (-1)^j polyphase sign alternation for blocks [16..31] and [48..63].
		sbcProto8Smooth[i] = v
	}
	for k := 0; k < 8; k++ {
		for i := 0; i < 16; i++ {
			sbcAnalyzeCos[k][i] = math.Cos((float64(k) + 0.5) * float64(i-4) * math.Pi / 8.0)
			sbcSynthCos[i][k] = math.Cos((float64(k) + 0.5) * float64(i+4) * math.Pi / 8.0)
		}
	}
	for i := 0; i < 256; i++ {
		crc := byte(i)
		for b := 0; b < 8; b++ {
			if (crc & 0x80) != 0 {
				crc = (crc << 1) ^ 0x1d
			} else {
				crc <<= 1
			}
		}
		sbcCRC8Table[i] = crc
	}
}

func msbcCRC8(frame []byte) byte {
	// A2DP SBC CRC-8 over bytes [1..2] and scale factors [4..7], init 0x0F.
	crc := byte(0x0f)
	crc = sbcCRC8Table[crc^frame[1]]
	crc = sbcCRC8Table[crc^frame[2]]
	crc = sbcCRC8Table[crc^frame[4]]
	crc = sbcCRC8Table[crc^frame[5]]
	crc = sbcCRC8Table[crc^frame[6]]
	crc = sbcCRC8Table[crc^frame[7]]
	return crc
}

func msbcBitAllocation(sf [8]int) [8]int {
	var bitneed [8]int
	maxBitneed := 0
	for sb := 0; sb < 8; sb++ {
		if sf[sb] == 0 {
			bitneed[sb] = -5
		} else {
			loudness := sf[sb] - sbcOffset8_16k[sb]
			if loudness > 0 {
				bitneed[sb] = loudness / 2
			} else {
				bitneed[sb] = loudness
			}
		}
		if bitneed[sb] > maxBitneed {
			maxBitneed = bitneed[sb]
		}
	}

	bitcount := 0
	slicecount := 0
	bitslice := maxBitneed + 1
	for {
		bitslice--
		bitcount += slicecount
		slicecount = 0
		for sb := 0; sb < 8; sb++ {
			if bitneed[sb] > bitslice+1 && bitneed[sb] < bitslice+16 {
				slicecount++
			} else if bitneed[sb] == bitslice+1 {
				slicecount += 2
			}
		}
		if bitcount+slicecount >= MSBCBitpool {
			break
		}
	}
	if bitcount+slicecount == MSBCBitpool {
		bitcount += slicecount
		bitslice--
	}

	var bits [8]int
	for sb := 0; sb < 8; sb++ {
		if bitneed[sb] < bitslice+2 {
			bits[sb] = 0
		} else {
			b := bitneed[sb] - bitslice
			if b > 16 {
				b = 16
			}
			bits[sb] = b
		}
	}

	for sb := 0; sb < 8 && bitcount < MSBCBitpool; sb++ {
		if bits[sb] >= 2 && bits[sb] < 16 {
			bits[sb]++
			bitcount++
		} else if bitneed[sb] == bitslice+1 && MSBCBitpool > bitcount+1 {
			bits[sb] = 2
			bitcount += 2
		}
	}
	for sb := 0; sb < 8 && bitcount < MSBCBitpool; sb++ {
		if bits[sb] < 16 {
			bits[sb]++
			bitcount++
		}
	}
	return bits
}

// MSBCEncoder encodes 16 kHz mono S16_LE PCM into Bluetooth HFP mSBC frames.
type MSBCEncoder struct {
	x   [80]float64
	seq uint8
}

// EncodeFrame encodes 120 S16_LE mono samples (240 bytes) into a 57-byte mSBC frame.
func (e *MSBCEncoder) EncodeFrame(pcm16 []byte) ([]byte, error) {
	if len(pcm16) != MSBCFramePCMBytes {
		return nil, errors.New("msbc: encode frame requires 240 bytes (120 samples)")
	}

	var sbSamples [MSBCBlocks][MSBCSubbands]float64
	for blk := 0; blk < MSBCBlocks; blk++ {
		copy(e.x[8:], e.x[:72])
		base := blk * MSBCSubbands * 2
		for i := 0; i < MSBCSubbands; i++ {
			s := int16(binary.LittleEndian.Uint16(pcm16[base+i*2 : base+i*2+2]))
			e.x[7-i] = float64(s)
		}
		var y [16]float64
		for i := 0; i < 16; i++ {
			sum := 0.0
			for j := 0; j < 5; j++ {
				idx := i + 16*j
				sum += sbcProto8Smooth[idx] * e.x[idx]
			}
			y[i] = sum
		}
		for k := 0; k < MSBCSubbands; k++ {
			acc := 0.0
			for i := 0; i < 16; i++ {
				acc += sbcAnalyzeCos[k][i] * y[i]
			}
			sbSamples[blk][k] = acc
		}
	}

	var sf [MSBCSubbands]int
	for sb := 0; sb < MSBCSubbands; sb++ {
		maxAbs := 0.0
		for blk := 0; blk < MSBCBlocks; blk++ {
			v := math.Abs(sbSamples[blk][sb])
			if v > maxAbs {
				maxAbs = v
			}
		}
		s := 0
		for s < 15 && maxAbs >= float64(int(1)<<(s+1)) {
			s++
		}
		sf[sb] = s
	}

	bits := msbcBitAllocation(sf)

	frame := make([]byte, MSBCFrameBytes)
	frame[0] = MSBCSyncWord
	frame[1] = 0x00
	frame[2] = 0x00
	for sb := 0; sb < 4; sb++ {
		frame[4+sb] = byte((sf[sb*2]&0x0f)<<4 | (sf[sb*2+1] & 0x0f))
	}
	frame[3] = msbcCRC8(frame)

	bitPos := 64 // 8 bytes (header + scale factors)
	for blk := 0; blk < MSBCBlocks; blk++ {
		for sb := 0; sb < MSBCSubbands; sb++ {
			b := bits[sb]
			if b == 0 {
				continue
			}
			levels := float64((uint32(1) << uint(b)) - 1)
			scale := float64(uint32(1) << uint(sf[sb]+1))
			norm := sbSamples[blk][sb] / scale
			q := int(math.Floor(((norm + 1.0) * levels) / 2.0))
			maxQ := int((uint32(1) << uint(b)) - 2)
			if q < 0 {
				q = 0
			} else if q > maxQ {
				q = maxQ
			}
			writeBitsMSB(frame, bitPos, b, uint32(q))
			bitPos += b
		}
	}
	return frame, nil
}

// EncodeH2Packet encodes 120 S16_LE mono samples (240 bytes) into a 60-byte H2+mSBC eSCO packet.
func (e *MSBCEncoder) EncodeH2Packet(pcm16 []byte) ([]byte, error) {
	frame, err := e.EncodeFrame(pcm16)
	if err != nil {
		return nil, err
	}
	pkt := make([]byte, MSBCH2FrameBytes)
	hdr := h2SyncHeaders[e.seq&0x03]
	e.seq = (e.seq + 1) & 0x03
	pkt[0] = hdr[0]
	pkt[1] = hdr[1]
	copy(pkt[2:2+MSBCFrameBytes], frame)
	pkt[59] = 0x00
	return pkt, nil
}

func writeBitsMSB(buf []byte, bitPos, nbits int, val uint32) {
	for i := nbits - 1; i >= 0; i-- {
		byteIdx := bitPos >> 3
		bitIdx := 7 - (bitPos & 7)
		if ((val >> uint(i)) & 1) != 0 {
			buf[byteIdx] |= 1 << uint(bitIdx)
		}
		bitPos++
	}
}

func readBitsMSB(buf []byte, bitPos, nbits int) uint32 {
	var v uint32
	for i := 0; i < nbits; i++ {
		byteIdx := bitPos >> 3
		bitIdx := 7 - (bitPos & 7)
		v = (v << 1) | uint32((buf[byteIdx]>>uint(bitIdx))&1)
		bitPos++
	}
	return v
}

// MSBCDecoder decodes Bluetooth HFP mSBC frames (and handles stream framing + PLC).
type MSBCDecoder struct {
	v        [160]float64
	lastPCM  [MSBCFrameSamples]int16
	havePrev bool
}

// DecodeFrame decodes a 57-byte mSBC frame into 240 bytes (120 samples) of S16_LE mono PCM.
func (d *MSBCDecoder) DecodeFrame(frame []byte) ([]byte, error) {
	if len(frame) < MSBCFrameBytes {
		return nil, errors.New("msbc: short frame")
	}
	if frame[0] != MSBCSyncWord {
		return nil, errors.New("msbc: bad syncword")
	}
	if msbcCRC8(frame) != frame[3] {
		return nil, errors.New("msbc: CRC mismatch")
	}

	var sf [MSBCSubbands]int
	for sb := 0; sb < 4; sb++ {
		sf[sb*2] = int(frame[4+sb] >> 4)
		sf[sb*2+1] = int(frame[4+sb] & 0x0f)
	}
	bits := msbcBitAllocation(sf)

	out := make([]byte, MSBCFramePCMBytes)
	bitPos := 64
	for blk := 0; blk < MSBCBlocks; blk++ {
		var sbVal [MSBCSubbands]float64
		for sb := 0; sb < MSBCSubbands; sb++ {
			b := bits[sb]
			if b == 0 {
				sbVal[sb] = 0
				continue
			}
			q := readBitsMSB(frame, bitPos, b)
			bitPos += b
			levels := float64((uint32(1) << uint(b)) - 1)
			scale := float64(uint32(1) << uint(sf[sb]+1))
			sbVal[sb] = (((float64(q)*2.0 + 1.0) / levels) - 1.0) * scale
		}

		// Synthesis filterbank (A2DP Appendix B Section B.2)
		copy(d.v[16:], d.v[:144])
		for i := 0; i < 16; i++ {
			acc := 0.0
			for k := 0; k < MSBCSubbands; k++ {
				acc += sbcSynthCos[i][k] * sbVal[k]
			}
			d.v[i] = acc
		}
		var u [80]float64
		for i := 0; i < 5; i++ {
			for j := 0; j < 8; j++ {
				u[i*16+j] = d.v[i*32+j]
				u[i*16+8+j] = d.v[i*32+24+j]
			}
		}
		for j := 0; j < 8; j++ {
			sum := 0.0
			for i := 0; i < 10; i++ {
				idx := j + 8*i
				sum += -8.0 * sbcProto8Smooth[idx] * u[idx]
			}
			sample := msbcClampS16(int32(math.Round(sum)))
			d.lastPCM[blk*8+j] = sample
			off := (blk*8 + j) * 2
			binary.LittleEndian.PutUint16(out[off:off+2], uint16(sample))
		}
	}
	d.havePrev = true
	return out, nil
}

func msbcClampS16(v int32) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}

// ConcealFrame produces 240 bytes (120 samples) of decayed replacement PCM for a lost/corrupt mSBC packet.
func (d *MSBCDecoder) ConcealFrame() []byte {
	out := make([]byte, MSBCFramePCMBytes)
	if !d.havePrev {
		return out
	}
	for i := 0; i < MSBCFrameSamples; i++ {
		// Exponentially fade previous frame to avoid audible clicks on packet loss
		s := int16((int32(d.lastPCM[i]) * 7) / 8)
		d.lastPCM[i] = s
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(s))
	}
	return out
}

func isH2Header(b0, b1 byte) bool {
	if b0 != 0x01 || (b1&0x0f) != 0x08 {
		return false
	}
	hi := b1 >> 4
	return hi == 0x0 || hi == 0x3 || hi == 0xc || hi == 0xf
}

// DecodeStream feeds raw RX SCO payload bytes into an H2+mSBC resynchronizing framer
// and returns decoded 16 kHz S16_LE PCM bytes plus bad/concealed frame count.
func (d *MSBCDecoder) DecodeStream(accum *[]byte, chunk []byte, pktBad bool) (pcm16 []byte, decoded int, badFrames int) {
	if pktBad && len(chunk) == 0 {
		return d.ConcealFrame(), 0, 1
	}
	*accum = append(*accum, chunk...)
	buf := *accum
	for len(buf) >= MSBCFrameBytes {
		if len(buf) >= MSBCH2FrameBytes && isH2Header(buf[0], buf[1]) && buf[2] == MSBCSyncWord {
			frame := buf[2 : 2+MSBCFrameBytes]
			if p, err := d.DecodeFrame(frame); err == nil {
				pcm16 = append(pcm16, p...)
				decoded++
				buf = buf[MSBCH2FrameBytes:]
				continue
			}
			// Corrupt frame matching H2 header: advance 60 bytes and conceal
			pcm16 = append(pcm16, d.ConcealFrame()...)
			badFrames++
			buf = buf[MSBCH2FrameBytes:]
			continue
		}
		if buf[0] == MSBCSyncWord && msbcCRC8(buf[:MSBCFrameBytes]) == buf[3] {
			if p, err := d.DecodeFrame(buf[:MSBCFrameBytes]); err == nil {
				pcm16 = append(pcm16, p...)
				decoded++
				buf = buf[MSBCFrameBytes:]
				continue
			}
		}
		// Advance 1 byte to regain sync
		buf = buf[1:]
	}
	if len(buf) > MSBCH2FrameBytes*4 {
		buf = buf[len(buf)-MSBCH2FrameBytes*2:]
	}
	*accum = buf
	return pcm16, decoded, badFrames
}
