package wav

import (
	"encoding/binary"
	"io"
)

// Encoder streams 44.1 kHz 16-bit stereo little-endian PCM inside a streaming RIFF/WAVE header.
type Encoder struct {
	buf []byte
}

// New creates a streaming WAV encoder.
func New() *Encoder {
	return &Encoder{}
}

func (e *Encoder) Name() string         { return "wav" }
func (e *Encoder) Ext() string          { return "wav" }
func (e *Encoder) MimeType() string     { return "audio/wav" }
func (e *Encoder) ProtocolInfo() string { return "http-get:*:audio/wav:*" }

// WriteHeader emits the 44-byte RIFF/WAVE header with 0xFFFFFFFF unknown stream lengths.
func (e *Encoder) WriteHeader(w io.Writer) error {
	var hdr [44]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 0xFFFFFFFF)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)     // PCM fmt chunk size
	binary.LittleEndian.PutUint16(hdr[20:22], 1)      // AudioFormat = PCM
	binary.LittleEndian.PutUint16(hdr[22:24], 2)      // NumChannels = 2
	binary.LittleEndian.PutUint32(hdr[24:28], 44100)  // SampleRate
	binary.LittleEndian.PutUint32(hdr[28:32], 176400) // ByteRate = 44100 * 2 * 2
	binary.LittleEndian.PutUint16(hdr[32:34], 4)      // BlockAlign = 4
	binary.LittleEndian.PutUint16(hdr[34:36], 16)     // BitsPerSample = 16
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], 0xFFFFFFFF)
	_, err := w.Write(hdr[:])
	return err
}

// Encode writes interleaved int16 samples in little-endian byte order.
func (e *Encoder) Encode(pcm []int16, w io.Writer) error {
	if len(pcm) == 0 {
		return nil
	}
	need := len(pcm) * 2
	if cap(e.buf) < need {
		e.buf = make([]byte, need)
	} else {
		e.buf = e.buf[:need]
	}
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(e.buf[i*2:], uint16(s))
	}
	_, err := w.Write(e.buf)
	return err
}

// Flush is a no-op for unbuffered WAV PCM.
func (e *Encoder) Flush(io.Writer) error { return nil }
