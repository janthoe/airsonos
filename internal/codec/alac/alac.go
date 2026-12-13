package alac

import (
	"errors"
	"fmt"
	"math/bits"
)

const riceThreshold = 8

// Decoder decodes 16-bit stereo Apple Lossless (ALAC) AirPlay frames into
// interleaved int16 PCM samples [L0, R0, L1, R1, ...].
type Decoder struct {
	maxSamplesPerFrame uint32
	sampleSize         int
	numChannels        int
	riceHistoryMult    int
	riceInitialHistory int
	riceKModifier      int

	predErrA []int32
	predErrB []int32
	outA     []int32
	outB     []int32
	uncompA  []int32
	uncompB  []int32

	buf    []byte
	byteIx int
	bitAcc int
}

// NewDecoder creates an ALAC decoder configured from an RTSP ANNOUNCE fmtp slice
// (12 integers: [pt, maxSamples, 7a, sampleSize, historyMult, initialHist, kMod, 7f, 80, 82, 86, rate]).
func NewDecoder(fmtp []int) (*Decoder, error) {
	if len(fmtp) < 12 {
		return nil, fmt.Errorf("invalid fmtp length %d (need >= 12)", len(fmtp))
	}
	maxSamples := fmtp[1]
	sampleSize := fmtp[3]
	if sampleSize != 16 {
		return nil, fmt.Errorf("unsupported ALAC sample size %d (must be 16)", sampleSize)
	}
	if maxSamples <= 0 || maxSamples > 16384 {
		return nil, fmt.Errorf("invalid ALAC maxSamplesPerFrame %d", maxSamples)
	}

	return &Decoder{
		maxSamplesPerFrame: uint32(maxSamples),
		sampleSize:         sampleSize,
		numChannels:        2,
		riceHistoryMult:    fmtp[4],
		riceInitialHistory: fmtp[5],
		riceKModifier:      fmtp[6],
		predErrA:           make([]int32, maxSamples),
		predErrB:           make([]int32, maxSamples),
		outA:               make([]int32, maxSamples),
		outB:               make([]int32, maxSamples),
		uncompA:            make([]int32, maxSamples),
		uncompB:            make([]int32, maxSamples),
	}, nil
}

// MaxSamplesPerFrame returns the configured frame sample count per channel.
func (d *Decoder) MaxSamplesPerFrame() int {
	return int(d.maxSamplesPerFrame)
}

func (d *Decoder) readBits16(n int) uint32 {
	if n == 0 {
		return 0
	}
	// d.buf is padded with 4 trailing zero bytes so reading 3 bytes is always in bounds
	// as long as byteIx stays clamped.
	idx := d.byteIx
	if idx+2 >= len(d.buf) {
		idx = len(d.buf) - 3
	}
	res := (uint32(d.buf[idx]) << 16) | (uint32(d.buf[idx+1]) << 8) | uint32(d.buf[idx+2])
	res = (res << uint(d.bitAcc)) & 0x00ffffff
	res >>= uint(24 - n)

	newAcc := d.bitAcc + n
	d.byteIx += newAcc >> 3
	d.bitAcc = newAcc & 7
	return res
}

func (d *Decoder) readBits(n int) uint32 {
	var res uint32
	if n > 16 {
		n -= 16
		res = d.readBits16(16) << uint(n)
	}
	res |= d.readBits16(n)
	return res
}

func (d *Decoder) readBit() int {
	idx := d.byteIx
	if idx >= len(d.buf) {
		return 0
	}
	res := (int(d.buf[idx]) << d.bitAcc) >> 7 & 1
	newAcc := d.bitAcc + 1
	d.byteIx += newAcc >> 3
	d.bitAcc = newAcc & 7
	return res
}

func (d *Decoder) unreadBits(n int) {
	newAcc := d.bitAcc - n
	d.byteIx += newAcc >> 3
	d.bitAcc = newAcc & 7
}

func (d *Decoder) entropyDecodeValue(readSampleSize, k, riceKModMask int) int32 {
	var x int32
	for x <= riceThreshold && d.readBit() != 0 {
		x++
	}
	if x > riceThreshold {
		val := d.readBits(readSampleSize)
		val &= uint32(0xffffffff) >> uint(32-readSampleSize)
		x = int32(val)
	} else if k != 1 {
		extra := int32(d.readBits(k))
		x *= int32(((1 << uint(k)) - 1) & riceKModMask)
		if extra > 1 {
			x += extra - 1
		} else {
			d.unreadBits(1)
		}
	}
	return x
}

func (d *Decoder) entropyRiceDecode(out []int32, outputSize, readSampleSize, initHist, kMod, histMult, kModMask int) {
	history := initHist
	signMod := int32(0)

	for i := 0; i < outputSize; i++ {
		if d.byteIx >= len(d.buf)-4 {
			// Truncated input: zero remaining output cleanly without panicking.
			for j := i; j < outputSize; j++ {
				out[j] = 0
			}
			return
		}

		k := 31 - kMod - bits.LeadingZeros32(uint32((history>>9)+3))
		if k < 0 {
			k += kMod
		} else {
			k = kMod
		}

		decoded := d.entropyDecodeValue(readSampleSize, k, -1)
		decoded += signMod
		finalVal := (decoded + 1) / 2
		if decoded&1 != 0 {
			finalVal = -finalVal
		}
		out[i] = finalVal
		signMod = 0

		history += (int(decoded) * histMult) - ((history * histMult) >> 9)
		if decoded > 0xFFFF {
			history = 0xFFFF
		}

		if history < 128 && i+1 < outputSize {
			signMod = 1
			k = bits.LeadingZeros32(uint32(history)) + ((history + 16) / 64) - 24
			blockSize := int(d.entropyDecodeValue(16, k, kModMask))
			if blockSize > 0 {
				limit := outputSize - 1 - i
				if blockSize > limit {
					blockSize = limit
				}
				clear(out[i+1 : i+1+blockSize])
				i += blockSize
			}
			if blockSize > 0xFFFF {
				signMod = 0
			}
			history = 0
		}
	}
}

func signExtend32(val int32, bitsCount int) int32 {
	shift := uint(32 - bitsCount)
	return (val << shift) >> shift
}

func signOnly(v int32) int32 {
	if v < 0 {
		return -1
	}
	if v > 0 {
		return 1
	}
	return 0
}

func predictorDecompressFIRAdapt(errBuf, outBuf []int32, outputSize, readSampleSize int, coefTable []int16, coefNum, quant int) {
	if outputSize <= 0 {
		return
	}
	outBuf[0] = errBuf[0]

	if coefNum == 0 {
		if outputSize > 1 {
			copy(outBuf[1:outputSize], errBuf[1:outputSize])
		}
		return
	}

	if coefNum == 0x1f {
		for i := 0; i < outputSize-1; i++ {
			outBuf[i+1] = signExtend32(outBuf[i]+errBuf[i+1], readSampleSize)
		}
		return
	}

	for i := 0; i < coefNum && i+1 < outputSize; i++ {
		outBuf[i+1] = signExtend32(outBuf[i]+errBuf[i+1], readSampleSize)
	}

	for i := coefNum + 1; i < outputSize; i++ {
		baseIdx := i - (coefNum + 1)
		var sum int32
		for j := 0; j < coefNum; j++ {
			sum += (outBuf[baseIdx+coefNum-j] - outBuf[baseIdx]) * int32(coefTable[j])
		}
		errVal := errBuf[i]
		outVal := (int32(1) << uint(quant-1)) + sum
		outVal >>= uint(quant)
		outVal += outBuf[baseIdx] + errVal
		outVal = signExtend32(outVal, readSampleSize)
		outBuf[i] = outVal

		if errVal > 0 {
			for pNum := coefNum - 1; pNum >= 0 && errVal > 0; pNum-- {
				val := outBuf[baseIdx] - outBuf[baseIdx+coefNum-pNum]
				sign := signOnly(val)
				coefTable[pNum] -= int16(sign)
				val *= sign
				errVal -= (val >> uint(quant)) * int32(coefNum-pNum)
			}
		} else if errVal < 0 {
			for pNum := coefNum - 1; pNum >= 0 && errVal < 0; pNum-- {
				val := outBuf[baseIdx] - outBuf[baseIdx+coefNum-pNum]
				sign := -signOnly(val)
				coefTable[pNum] -= int16(sign)
				val *= sign
				errVal -= (val >> uint(quant)) * int32(coefNum-pNum)
			}
		}
	}
}

func deinterlace16(bufA, bufB []int32, out []int16, numSamples int, shift, leftWeight uint8) {
	if numSamples <= 0 {
		return
	}
	if leftWeight != 0 {
		for i := 0; i < numSamples; i++ {
			midright := bufA[i]
			diff := bufB[i]
			right := int16(midright - ((diff * int32(leftWeight)) >> shift))
			left := int16(int32(right) + diff)
			out[i*2] = left
			out[i*2+1] = right
		}
		return
	}
	for i := 0; i < numSamples; i++ {
		out[i*2] = int16(bufA[i])
		out[i*2+1] = int16(bufB[i])
	}
}

// DecodeFrame decodes one ALAC packet into out (len >= 2 * maxSamplesPerFrame),
// returning the number of interleaved int16 samples written (2 * samplesPerChannel).
func (d *Decoder) DecodeFrame(in []byte, out []int16) (int, error) {
	if len(in) == 0 {
		return 0, errors.New("empty ALAC packet")
	}

	// Pad by 4 bytes so readBits16 24-bit lookahead is always safe even on short packets.
	need := len(in) + 4
	if cap(d.buf) < need {
		d.buf = make([]byte, need)
	} else {
		d.buf = d.buf[:need]
	}
	copy(d.buf, in)
	clear(d.buf[len(in):])
	d.byteIx = 0
	d.bitAcc = 0

	channels := d.readBits(3)
	outputSamples := int(d.maxSamplesPerFrame)

	switch channels {
	case 0: // mono
		d.readBits(4)
		d.readBits(12)
		hasSize := d.readBits(1)
		uncompBytes := int(d.readBits(2))
		isNotCompressed := d.readBits(1)
		if hasSize != 0 {
			outputSamples = int(d.readBits(32))
		}
		if outputSamples <= 0 || outputSamples > int(d.maxSamplesPerFrame) {
			return 0, fmt.Errorf("invalid ALAC frame sample count %d", outputSamples)
		}
		if len(out) < outputSamples*2 {
			return 0, fmt.Errorf("output buffer too small: %d < %d", len(out), outputSamples*2)
		}

		readSampleSize := d.sampleSize - (uncompBytes * 8)
		if isNotCompressed == 0 {
			var coef [32]int16
			d.readBits(8)
			d.readBits(8)
			predType := d.readBits(4)
			predQuant := int(d.readBits(4))
			riceMod := int(d.readBits(3))
			coefNum := int(d.readBits(5))
			for i := 0; i < coefNum; i++ {
				coef[i] = int16(d.readBits(16))
			}
			if uncompBytes != 0 {
				for i := 0; i < outputSamples; i++ {
					d.uncompA[i] = int32(d.readBits(uncompBytes * 8))
				}
			}
			d.entropyRiceDecode(d.predErrA, outputSamples, readSampleSize,
				d.riceInitialHistory, d.riceKModifier,
				riceMod*d.riceHistoryMult/4, (1<<uint(d.riceKModifier))-1)
			if predType != 0 {
				return 0, fmt.Errorf("unhandled ALAC prediction type %d", predType)
			}
			predictorDecompressFIRAdapt(d.predErrA, d.outA, outputSamples, readSampleSize, coef[:], coefNum, predQuant)
		} else {
			for i := 0; i < outputSamples; i++ {
				v := int32(d.readBits(d.sampleSize))
				d.outA[i] = signExtend32(v, d.sampleSize)
			}
		}

		for i := 0; i < outputSamples; i++ {
			s := int16(d.outA[i])
			out[i*2] = s
			out[i*2+1] = 0
		}
		return outputSamples * 2, nil

	case 1: // stereo
		d.readBits(4)
		d.readBits(12)
		hasSize := d.readBits(1)
		uncompBytes := int(d.readBits(2))
		isNotCompressed := d.readBits(1)
		if hasSize != 0 {
			outputSamples = int(d.readBits(32))
		}
		if outputSamples <= 0 || outputSamples > int(d.maxSamplesPerFrame) {
			return 0, fmt.Errorf("invalid ALAC frame sample count %d", outputSamples)
		}
		if len(out) < outputSamples*2 {
			return 0, fmt.Errorf("output buffer too small: %d < %d", len(out), outputSamples*2)
		}

		readSampleSize := d.sampleSize - (uncompBytes * 8) + 1
		var shift, leftWeight uint8

		if isNotCompressed == 0 {
			var coefA, coefB [32]int16
			shift = uint8(d.readBits(8))
			leftWeight = uint8(d.readBits(8))

			predTypeA := d.readBits(4)
			predQuantA := int(d.readBits(4))
			riceModA := int(d.readBits(3))
			coefNumA := int(d.readBits(5))
			for i := 0; i < coefNumA; i++ {
				coefA[i] = int16(d.readBits(16))
			}

			predTypeB := d.readBits(4)
			predQuantB := int(d.readBits(4))
			riceModB := int(d.readBits(3))
			coefNumB := int(d.readBits(5))
			for i := 0; i < coefNumB; i++ {
				coefB[i] = int16(d.readBits(16))
			}

			if uncompBytes != 0 {
				for i := 0; i < outputSamples; i++ {
					d.uncompA[i] = int32(d.readBits(uncompBytes * 8))
					d.uncompB[i] = int32(d.readBits(uncompBytes * 8))
				}
			}

			kMask := (1 << uint(d.riceKModifier)) - 1
			d.entropyRiceDecode(d.predErrA, outputSamples, readSampleSize,
				d.riceInitialHistory, d.riceKModifier, riceModA*d.riceHistoryMult/4, kMask)
			if predTypeA != 0 {
				return 0, fmt.Errorf("unhandled ALAC prediction type A %d", predTypeA)
			}
			predictorDecompressFIRAdapt(d.predErrA, d.outA, outputSamples, readSampleSize, coefA[:], coefNumA, predQuantA)

			d.entropyRiceDecode(d.predErrB, outputSamples, readSampleSize,
				d.riceInitialHistory, d.riceKModifier, riceModB*d.riceHistoryMult/4, kMask)
			if predTypeB != 0 {
				return 0, fmt.Errorf("unhandled ALAC prediction type B %d", predTypeB)
			}
			predictorDecompressFIRAdapt(d.predErrB, d.outB, outputSamples, readSampleSize, coefB[:], coefNumB, predQuantB)
		} else {
			for i := 0; i < outputSamples; i++ {
				a := int32(d.readBits(d.sampleSize))
				b := int32(d.readBits(d.sampleSize))
				d.outA[i] = signExtend32(a, d.sampleSize)
				d.outB[i] = signExtend32(b, d.sampleSize)
			}
		}

		deinterlace16(d.outA, d.outB, out, outputSamples, shift, leftWeight)
		return outputSamples * 2, nil

	default:
		return 0, fmt.Errorf("unsupported ALAC channel tag %d", channels)
	}
}
