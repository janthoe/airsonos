package flac

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"testing"
)

// decodeAndVerifyFLAC parses a complete FLAC stream produced by Encoder, checks fLaC magic,
// STREAMINFO, sync codes, CRC-8, CRC-16, and decodes every frame back to int16 stereo PCM.
func decodeAndVerifyFLAC(t *testing.T, data []byte) []int16 {
	t.Helper()
	if len(data) < 42 || string(data[0:4]) != "fLaC" {
		t.Fatalf("missing fLaC magic (len=%d)", len(data))
	}
	if data[4] != 0x80 {
		t.Fatalf("expected STREAMINFO last-block byte 0x80, got 0x%02x", data[4])
	}
	// Total samples in STREAMINFO must be 0 for live streaming.
	packed := binary.BigEndian.Uint64(data[18:26])
	totalSamples := packed & ((1 << 36) - 1)
	if totalSamples != 0 {
		t.Fatalf("expected STREAMINFO total_samples=0, got %d", totalSamples)
	}

	br := &bitReader{buf: data[42:]}
	var out []int16
	var expectedSamplePos uint64

	for br.bytePos < len(br.buf) {
		frameStart := br.bytePos
		sync := br.readBits(16)
		if sync != 0xFFF9 {
			t.Fatalf("offset %d: bad frame sync 0x%04x", frameStart, sync)
		}
		blkCode := br.readBits(4)
		srCode := br.readBits(4)
		if blkCode != 0b0111 || srCode != 0b1001 {
			t.Fatalf("unexpected block/sr codes: %b / %b", blkCode, srCode)
		}
		chAssign := br.readBits(4)
		bpsCode := br.readBits(3)
		resBit := br.readBits(1)
		if bpsCode != 0b100 || resBit != 0 {
			t.Fatalf("unexpected bps/res: %b / %d", bpsCode, resBit)
		}

		sampleNum := readUTF8Uint64(t, br)
		if sampleNum != expectedSamplePos {
			t.Fatalf("sampleNum=%d want %d", sampleNum, expectedSamplePos)
		}
		blkSize := int(br.readBits(16)) + 1
		expectedSamplePos += uint64(blkSize)

		hdrEnd := br.bytePos
		wantCRC8 := crc8(br.buf[frameStart:hdrEnd])
		gotCRC8 := byte(br.readBits(8))
		if gotCRC8 != wantCRC8 {
			t.Fatalf("header CRC-8 mismatch: got 0x%02x want 0x%02x", gotCRC8, wantCRC8)
		}

		bps0, bps1 := 16, 16
		if chAssign == 10 {
			bps1 = 17
		}
		ch0 := decodeSubframe(t, br, blkSize, bps0)
		ch1 := decodeSubframe(t, br, blkSize, bps1)
		br.alignByte()

		frameEnd := br.bytePos
		wantCRC16 := crc16(br.buf[frameStart:frameEnd])
		gotCRC16 := uint16(br.readBits(16))
		if gotCRC16 != wantCRC16 {
			t.Fatalf("frame CRC-16 mismatch: got 0x%04x want 0x%04x", gotCRC16, wantCRC16)
		}

		for i := 0; i < blkSize; i++ {
			var l, r int32
			if chAssign == 10 {
				mid := ch0[i]
				side := ch1[i]
				mid2 := (mid << 1) | (side & 1)
				l = (mid2 + side) >> 1
				r = (mid2 - side) >> 1
			} else {
				l = ch0[i]
				r = ch1[i]
			}
			out = append(out, int16(l), int16(r))
		}
	}
	return out
}

func decodeSubframe(t *testing.T, br *bitReader, n, bps int) []int32 {
	t.Helper()
	if br.readBits(1) != 0 {
		t.Fatal("non-zero subframe pad bit")
	}
	subType := br.readBits(6)
	if br.readBits(1) != 0 {
		t.Fatal("unexpected wasted bits flag")
	}

	out := make([]int32, n)
	switch {
	case subType == 0: // CONSTANT
		v := br.readSigned(bps)
		for i := range out {
			out[i] = v
		}
	case subType == 1: // VERBATIM
		for i := range out {
			out[i] = br.readSigned(bps)
		}
	case subType >= 8 && subType <= 12: // FIXED order 0..4
		order := int(subType - 8)
		for i := 0; i < order; i++ {
			out[i] = br.readSigned(bps)
		}
		method := br.readBits(2)
		partOrder := int(br.readBits(4))
		kBits := 4
		if method == 1 {
			kBits = 5
		}
		parts := 1 << uint(partOrder)
		partSamples := n / parts
		pos := order
		for p := 0; p < parts; p++ {
			count := partSamples
			if p == 0 {
				count -= order
			}
			k := int(br.readBits(kBits))
			for i := 0; i < count; i++ {
				var q uint64
				for br.readBits(1) == 0 {
					q++
				}
				rem := br.readBits(k)
				u := (q << uint(k)) | rem
				var res int32
				if u&1 == 0 {
					res = int32(u >> 1)
				} else {
					res = -int32((u >> 1) + 1)
				}
				var pred int32
				switch order {
				case 0:
					pred = 0
				case 1:
					pred = out[pos-1]
				case 2:
					pred = 2*out[pos-1] - out[pos-2]
				case 3:
					pred = 3*out[pos-1] - 3*out[pos-2] + out[pos-3]
				case 4:
					pred = 4*out[pos-1] - 6*out[pos-2] + 4*out[pos-3] - out[pos-4]
				}
				out[pos] = pred + res
				pos++
			}
		}
	default:
		t.Fatalf("unsupported subframe type %d", subType)
	}
	return out
}

type bitReader struct {
	buf     []byte
	bytePos int
	bitPos  int
}

func (br *bitReader) readBits(n int) uint64 {
	var res uint64
	for i := 0; i < n; i++ {
		b := br.buf[br.bytePos]
		bit := (b >> uint(7-br.bitPos)) & 1
		res = (res << 1) | uint64(bit)
		br.bitPos++
		if br.bitPos == 8 {
			br.bitPos = 0
			br.bytePos++
		}
	}
	return res
}

func (br *bitReader) readSigned(n int) int32 {
	v := int64(br.readBits(n))
	shift := uint(64 - n)
	return int32((v << shift) >> shift)
}

func (br *bitReader) alignByte() {
	if br.bitPos > 0 {
		br.bitPos = 0
		br.bytePos++
	}
}

func readUTF8Uint64(t *testing.T, br *bitReader) uint64 {
	t.Helper()
	b0 := byte(br.readBits(8))
	if b0 < 0x80 {
		return uint64(b0)
	}
	ones := 0
	for m := byte(0x80); b0&m != 0; m >>= 1 {
		ones++
	}
	val := uint64(b0 & byte(0xFF>>uint(ones+1)))
	for i := 1; i < ones; i++ {
		b := byte(br.readBits(8))
		val = (val << 6) | uint64(b&0x3F)
	}
	return val
}

func TestFLACEncoder_LosslessRoundTripBoundaries(t *testing.T) {
	signals := []struct {
		name      string
		blockSize int
		gen       func(totalPairs int) []int16
	}{
		{
			name:      "silence_block_4096",
			blockSize: 4096,
			gen:       func(n int) []int16 { return make([]int16, n*2) },
		},
		{
			name:      "constant_extreme_neg32768_and_pos32767",
			blockSize: 1152,
			gen: func(n int) []int16 {
				out := make([]int16, n*2)
				for i := 0; i < n; i++ {
					out[i*2] = -32768
					out[i*2+1] = 32767
				}
				return out
			},
		},
		{
			name:      "alternating_full_scale_extremes_overflow_test",
			blockSize: 1152,
			gen: func(n int) []int16 {
				out := make([]int16, n*2)
				for i := 0; i < n; i++ {
					if i%2 == 0 {
						out[i*2] = 32767
						out[i*2+1] = -32768
					} else {
						out[i*2] = -32768
						out[i*2+1] = 32767
					}
				}
				return out
			},
		},
		{
			name:      "sine_wave_partial_flush_tail",
			blockSize: 4096,
			gen: func(n int) []int16 {
				// 4096 + 352 partial frame on flush
				total := 4096 + 352
				out := make([]int16, total*2)
				for i := 0; i < total; i++ {
					v := int16(18000 * math.Sin(2*math.Pi*440*float64(i)/44100))
					out[i*2] = v
					out[i*2+1] = -v / 2
				}
				return out
			},
		},
		{
			name:      "white_noise_block_16384",
			blockSize: 16384,
			gen: func(n int) []int16 {
				rng := rand.New(rand.NewSource(42))
				out := make([]int16, 16384*2)
				for i := range out {
					out[i] = int16(rng.Intn(65536) - 32768)
				}
				return out
			},
		},
	}

	for _, sc := range signals {
		t.Run(sc.name, func(t *testing.T) {
			enc, err := New(sc.blockSize)
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			if err := enc.WriteHeader(&buf); err != nil {
				t.Fatal(err)
			}

			pcm := sc.gen(sc.blockSize)
			// Feed in AirPlay-sized 352-sample chunks to exercise buffering.
			for off := 0; off < len(pcm); off += 704 {
				end := off + 704
				if end > len(pcm) {
					end = len(pcm)
				}
				if err := enc.Encode(pcm[off:end], &buf); err != nil {
					t.Fatal(err)
				}
			}
			if err := enc.Flush(&buf); err != nil {
				t.Fatal(err)
			}

			decoded := decodeAndVerifyFLAC(t, buf.Bytes())
			if len(decoded) != len(pcm) {
				t.Fatalf("decoded len=%d want %d", len(decoded), len(pcm))
			}
			for i := range pcm {
				if decoded[i] != pcm[i] {
					t.Fatalf("sample %d mismatch: got %d want %d", i, decoded[i], pcm[i])
				}
			}
		})
	}

	if _, err := New(15); err == nil {
		t.Fatal("expected error for blockSize < 16")
	}
	if _, err := New(70000); err == nil {
		t.Fatal("expected error for blockSize > 65535")
	}
	_ = fmt.Sprint("ok")
}
