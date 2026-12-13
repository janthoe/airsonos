package flac

import (
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
)

const (
	DefaultBlockSize = 4096
	sampleRate       = 44100
	channels         = 2
	bitsPerSample    = 16
)

// Encoder is a pure-Go streaming FLAC encoder for 44.1 kHz 16-bit stereo audio.
// Uses variable-blocksize frames (sample-number UTF-8 header + 16-bit blocksize)
// with CONSTANT, FIXED (orders 0-4 + Rice), and VERBATIM subframes, plus mid-side
// stereo evaluation, exact CRC-8 frame headers, and CRC-16 frame footers.
type Encoder struct {
	blockSize int
	pending   []int16
	samplePos uint64
	leftBuf   []int32
	rightBuf  []int32
	midBuf    []int32
	sideBuf   []int32
	bestFrame []byte
	candFrame []byte
}

// New creates a streaming FLAC encoder with the given blockSize (defaults to 4096 if <= 0).
func New(blockSize int) (*Encoder, error) {
	if blockSize == 0 {
		blockSize = DefaultBlockSize
	}
	if blockSize < 16 || blockSize > 65535 {
		return nil, fmt.Errorf("invalid FLAC blockSize %d (must be 16..65535)", blockSize)
	}
	return &Encoder{
		blockSize: blockSize,
		pending:   make([]int16, 0, blockSize*channels),
		leftBuf:   make([]int32, blockSize),
		rightBuf:  make([]int32, blockSize),
		midBuf:    make([]int32, blockSize),
		sideBuf:   make([]int32, blockSize),
	}, nil
}

func (e *Encoder) Name() string         { return "flac" }
func (e *Encoder) Ext() string          { return "flac" }
func (e *Encoder) MimeType() string     { return "audio/flac" }
func (e *Encoder) ProtocolInfo() string { return "http-get:*:audio/flac:*" }

// WriteHeader emits the 4-byte "fLaC" stream marker and 38-byte STREAMINFO metadata block.
func (e *Encoder) WriteHeader(w io.Writer) error {
	var hdr [42]byte
	copy(hdr[0:4], "fLaC")
	// Last-metadata-block flag (1) + BlockType STREAMINFO (0) = 0x80, length = 34
	hdr[4] = 0x80
	hdr[5] = 0
	hdr[6] = 0
	hdr[7] = 34

	// STREAMINFO (34 bytes at hdr[8:42]):
	// min blocksize (16), max blocksize (16)
	binary.BigEndian.PutUint16(hdr[8:10], uint16(e.blockSize))
	binary.BigEndian.PutUint16(hdr[10:12], uint16(e.blockSize))
	// min/max frame size unknown (0) -> hdr[12:18] already 0

	// 20-bit sampleRate (44100) | 3-bit (channels-1) (1) | 5-bit (bps-1) (15) | 36-bit totalSamples (0)
	packed := (uint64(sampleRate) << 44) | (uint64(channels-1) << 41) | (uint64(bitsPerSample-1) << 36)
	binary.BigEndian.PutUint64(hdr[18:26], packed)
	// MD5 signature hdr[26:42] left zero (unknown live stream)

	_, err := w.Write(hdr[:])
	return err
}

// Encode buffers interleaved stereo int16 samples and writes complete FLAC frames.
func (e *Encoder) Encode(pcm []int16, w io.Writer) error {
	if len(pcm)%2 != 0 {
		return fmt.Errorf("odd interleaved stereo sample count %d", len(pcm))
	}
	e.pending = append(e.pending, pcm...)
	need := e.blockSize * channels
	for len(e.pending) >= need {
		if err := e.writeFrame(e.pending[:need], w); err != nil {
			return err
		}
		rem := copy(e.pending, e.pending[need:])
		e.pending = e.pending[:rem]
	}
	return nil
}

// Flush writes any remaining buffered samples as a partial final FLAC frame.
func (e *Encoder) Flush(w io.Writer) error {
	if len(e.pending) == 0 {
		return nil
	}
	if err := e.writeFrame(e.pending, w); err != nil {
		return err
	}
	e.pending = e.pending[:0]
	return nil
}

func (e *Encoder) writeFrame(pcm []int16, w io.Writer) error {
	n := len(pcm) / 2
	for i := 0; i < n; i++ {
		l := int32(pcm[i*2])
		r := int32(pcm[i*2+1])
		e.leftBuf[i] = l
		e.rightBuf[i] = r
		e.midBuf[i] = (l + r) >> 1
		e.sideBuf[i] = l - r
	}

	// Try independent stereo (assignment 1) vs mid-side stereo (assignment 10) and pick smaller.
	indep := e.encodeFramePair(e.bestFrame[:0], n, 1, e.leftBuf[:n], bitsPerSample, e.rightBuf[:n], bitsPerSample)
	ms := e.encodeFramePair(e.candFrame[:0], n, 10, e.midBuf[:n], bitsPerSample, e.sideBuf[:n], bitsPerSample+1)

	chosen := indep
	if len(ms) < len(indep) {
		chosen = ms
		e.candFrame = indep
		e.bestFrame = ms
	} else {
		e.bestFrame = indep
		e.candFrame = ms
	}

	e.samplePos += uint64(n)
	_, err := w.Write(chosen)
	return err
}

func (e *Encoder) encodeFramePair(dst []byte, blockSize int, chAssign uint8, ch0 []int32, bps0 int, ch1 []int32, bps1 int) []byte {
	var bw bitWriter
	bw.buf = dst

	// Frame header (variable blocksize strategy = 1 -> sync 0xFFF9):
	// sync(14)=0x3FFE, reserved(1)=0, blocking(1)=1 -> 0xFFF9
	bw.writeBits(0xFFF9, 16)
	// blocksize code 0111 (16-bit blocksize-1 at end of header) | samplerate code 1001 (44100Hz)
	bw.writeBits(0b0111, 4)
	bw.writeBits(0b1001, 4)
	// channel assignment (4) | sample size code 100 (16-bit) | reserved (1)=0
	bw.writeBits(uint64(chAssign), 4)
	bw.writeBits(0b100, 3)
	bw.writeBits(0, 1)

	// UTF-8 coded sample number.
	writeUTF8Uint64(&bw, e.samplePos)
	// 16-bit (blockSize - 1).
	bw.writeBits(uint64(blockSize-1), 16)

	// CRC-8 over header bytes.
	hdrCRC := crc8(bw.buf)
	bw.writeBits(uint64(hdrCRC), 8)

	// Subframes.
	encodeSubframe(&bw, ch0, bps0)
	encodeSubframe(&bw, ch1, bps1)

	bw.alignByte()
	frameCRC := crc16(bw.buf)
	bw.writeBits(uint64(frameCRC), 16)
	return bw.buf
}

func encodeSubframe(bw *bitWriter, samples []int32, bps int) {
	n := len(samples)
	// Check CONSTANT.
	allEqual := true
	first := samples[0]
	for i := 1; i < n; i++ {
		if samples[i] != first {
			allEqual = false
			break
		}
	}
	if allEqual {
		// Subframe header: 0 | type 000000 | wasted=0
		bw.writeBits(0, 8)
		bw.writeSigned(int64(first), bps)
		return
	}

	verbatimBits := 8 + n*bps

	// Evaluate FIXED predictors orders 0..4 and pick smallest bit count under verbatimBits.
	bestOrder := -1
	bestBits := verbatimBits
	var bestPartOrder int
	var bestK [16]int
	var bestMethod int

	var residualsBuf [4096 * 4]int32 // fallback stack/heap scratch
	var res []int32
	if n <= len(residualsBuf) {
		res = residualsBuf[:n]
	} else {
		res = make([]int32, n)
	}

	for order := 0; order <= 4 && order < n; order++ {
		computeFixedResiduals(samples, order, res)
		partOrder, method, ks, totalBits, ok := planRice(res[order:], n, order, bps)
		if ok && totalBits < bestBits {
			bestBits = totalBits
			bestOrder = order
			bestPartOrder = partOrder
			bestK = ks
			bestMethod = method
		}
	}

	if bestOrder < 0 {
		// VERBATIM: 0 | 000001 | 0 = 0x02
		bw.writeBits(0x02, 8)
		for _, s := range samples {
			bw.writeSigned(int64(s), bps)
		}
		return
	}

	// FIXED header: 0 | (001000 | order) | 0
	bw.writeBits(0, 1)
	bw.writeBits(uint64(0b001000|bestOrder), 6)
	bw.writeBits(0, 1)
	for i := 0; i < bestOrder; i++ {
		bw.writeSigned(int64(samples[i]), bps)
	}

	computeFixedResiduals(samples, bestOrder, res)
	writeRiceResidual(bw, res[bestOrder:], n, bestOrder, bestPartOrder, bestMethod, bestK[:])
}

func computeFixedResiduals(s []int32, order int, res []int32) {
	n := len(s)
	switch order {
	case 0:
		copy(res, s)
	case 1:
		for i := 1; i < n; i++ {
			res[i] = s[i] - s[i-1]
		}
	case 2:
		for i := 2; i < n; i++ {
			res[i] = s[i] - 2*s[i-1] + s[i-2]
		}
	case 3:
		for i := 3; i < n; i++ {
			res[i] = s[i] - 3*s[i-1] + 3*s[i-2] - s[i-3]
		}
	case 4:
		for i := 4; i < n; i++ {
			res[i] = s[i] - 4*s[i-1] + 6*s[i-2] - 4*s[i-3] + s[i-4]
		}
	}
}

func zigZag(r int32) uint64 {
	if r >= 0 {
		return uint64(r) << 1
	}
	return (uint64(-int64(r)) << 1) - 1
}

func planRice(res []int32, blockSize, order, bps int) (partOrder int, method int, ks [16]int, totalBits int, ok bool) {
	// Choose largest partition order <= 3 such that blockSize is divisible by (1<<p) and partitionSize > order.
	maxP := 0
	for p := 3; p >= 0; p-- {
		parts := 1 << uint(p)
		if blockSize%parts == 0 && (blockSize/parts) > order {
			maxP = p
			break
		}
	}

	parts := 1 << uint(maxP)
	partSamples := blockSize / parts
	method = 0
	maxK := 14

	// If residuals can exceed Rice 4-bit maxK=14 (e.g. 17-bit side channel), check Rice2 (5-bit).
	var maxU uint64
	for _, r := range res {
		if u := zigZag(r); u > maxU {
			maxU = u
		}
	}
	if maxU > (1 << 18) {
		method = 1
		maxK = 30
	}

	kBits := 4
	if method == 1 {
		kBits = 5
	}

	bitsTotal := 8 + order*bps + 2 + 4 // subframe hdr + warmup + residual coding method + partOrder
	pos := 0
	for p := 0; p < parts; p++ {
		count := partSamples
		if p == 0 {
			count -= order
		}
		seg := res[pos : pos+count]
		pos += count

		var sum uint64
		var segMax uint64
		for _, r := range seg {
			u := zigZag(r)
			sum += u
			if u > segMax {
				segMax = u
			}
		}

		// Estimate optimal Rice parameter k from mean folded value.
		k := 0
		if count > 0 && sum > uint64(count) {
			mean := sum / uint64(count)
			k = bits.Len64(mean) - 1
			if k < 0 {
				k = 0
			}
		}
		// Ensure quotient never causes huge unary runs (> 64 bits per sample).
		for k < maxK && (segMax>>uint(k)) > 32 {
			k++
		}
		if (segMax >> uint(k)) > 64 {
			return 0, 0, ks, 0, false
		}

		ks[p] = k
		bitsTotal += kBits
		for _, r := range seg {
			u := zigZag(r)
			bitsTotal += int(u>>uint(k)) + 1 + k
		}
	}

	return maxP, method, ks, bitsTotal, true
}

func writeRiceResidual(bw *bitWriter, res []int32, blockSize, order, partOrder, method int, ks []int) {
	bw.writeBits(uint64(method), 2)
	bw.writeBits(uint64(partOrder), 4)
	kBits := 4
	if method == 1 {
		kBits = 5
	}

	parts := 1 << uint(partOrder)
	partSamples := blockSize / parts
	pos := 0
	for p := 0; p < parts; p++ {
		count := partSamples
		if p == 0 {
			count -= order
		}
		k := ks[p]
		bw.writeBits(uint64(k), kBits)
		for _, r := range res[pos : pos+count] {
			u := zigZag(r)
			q := int(u >> uint(k))
			for i := 0; i < q; i++ {
				bw.writeBits(0, 1)
			}
			bw.writeBits(1, 1)
			if k > 0 {
				bw.writeBits(u&((uint64(1)<<uint(k))-1), k)
			}
		}
		pos += count
	}
}

func writeUTF8Uint64(bw *bitWriter, v uint64) {
	if v < 0x80 {
		bw.writeBits(v, 8)
		return
	}
	var bytesNeeded int
	switch {
	case v < (1 << 11):
		bytesNeeded = 2
	case v < (1 << 16):
		bytesNeeded = 3
	case v < (1 << 21):
		bytesNeeded = 4
	case v < (1 << 26):
		bytesNeeded = 5
	case v < (1 << 31):
		bytesNeeded = 6
	default:
		bytesNeeded = 7
	}
	var out [7]byte
	for i := bytesNeeded - 1; i > 0; i-- {
		out[i] = 0x80 | byte(v&0x3F)
		v >>= 6
	}
	prefix := byte(0xFF << uint(8-bytesNeeded))
	out[0] = prefix | byte(v)
	for i := 0; i < bytesNeeded; i++ {
		bw.writeBits(uint64(out[i]), 8)
	}
}

type bitWriter struct {
	buf []byte
	cur byte
	bit int // bits currently filled in cur (0..7)
}

func (bw *bitWriter) writeBits(val uint64, n int) {
	for n > 0 {
		avail := 8 - bw.bit
		take := n
		if take > avail {
			take = avail
		}
		shift := n - take
		bitsVal := byte((val >> uint(shift)) & ((1 << uint(take)) - 1))
		bw.cur = (bw.cur << uint(take)) | bitsVal
		bw.bit += take
		n -= take
		if bw.bit == 8 {
			bw.buf = append(bw.buf, bw.cur)
			bw.cur = 0
			bw.bit = 0
		}
	}
}

func (bw *bitWriter) writeSigned(val int64, n int) {
	mask := (uint64(1) << uint(n)) - 1
	bw.writeBits(uint64(val)&mask, n)
}

func (bw *bitWriter) alignByte() {
	if bw.bit > 0 {
		bw.cur <<= uint(8 - bw.bit)
		bw.buf = append(bw.buf, bw.cur)
		bw.cur = 0
		bw.bit = 0
	}
}

var (
	crc8Table  [256]byte
	crc16Table [256]uint16
)

func init() {
	for i := 0; i < 256; i++ {
		c8 := byte(i)
		for j := 0; j < 8; j++ {
			if c8&0x80 != 0 {
				c8 = (c8 << 1) ^ 0x07
			} else {
				c8 <<= 1
			}
		}
		crc8Table[i] = c8

		c16 := uint16(i) << 8
		for j := 0; j < 8; j++ {
			if c16&0x8000 != 0 {
				c16 = (c16 << 1) ^ 0x8005
			} else {
				c16 <<= 1
			}
		}
		crc16Table[i] = c16
	}
}

func crc8(data []byte) byte {
	var crc byte
	for _, b := range data {
		crc = crc8Table[crc^b]
	}
	return crc
}

func crc16(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc = (crc << 8) ^ crc16Table[byte(crc>>8)^b]
	}
	return crc
}
