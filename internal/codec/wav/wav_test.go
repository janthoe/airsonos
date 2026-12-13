package wav

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestWAVEncoderBoundaries(t *testing.T) {
	enc := New()
	if enc.MimeType() != "audio/wav" || enc.ProtocolInfo() != "http-get:*:audio/wav:*" {
		t.Fatalf("unexpected metadata: %s %s", enc.MimeType(), enc.ProtocolInfo())
	}

	var buf bytes.Buffer
	if err := enc.WriteHeader(&buf); err != nil {
		t.Fatal(err)
	}
	hdr := buf.Bytes()
	if len(hdr) != 44 {
		t.Fatalf("header len=%d want 44", len(hdr))
	}
	if string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WAVE" || string(hdr[12:16]) != "fmt " || string(hdr[36:40]) != "data" {
		t.Fatalf("invalid RIFF/WAVE markers: %q", hdr)
	}
	if binary.LittleEndian.Uint32(hdr[4:8]) != 0xFFFFFFFF || binary.LittleEndian.Uint32(hdr[40:44]) != 0xFFFFFFFF {
		t.Fatalf("expected 0xFFFFFFFF streaming lengths")
	}
	if binary.LittleEndian.Uint32(hdr[24:28]) != 44100 || binary.LittleEndian.Uint16(hdr[22:24]) != 2 || binary.LittleEndian.Uint16(hdr[34:36]) != 16 {
		t.Fatalf("unexpected audio format fields in WAV header")
	}

	// Zero-sample encode writes nothing.
	buf.Reset()
	if err := enc.Encode(nil, &buf); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes for empty PCM slice, got %d", buf.Len())
	}

	// Extreme int16 values in little-endian order.
	samples := []int16{-32768, 0, 32767, -1}
	if err := enc.Encode(samples, &buf); err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x00, 0x80, // -32768
		0x00, 0x00, // 0
		0xFF, 0x7F, // 32767
		0xFF, 0xFF, // -1
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("got %x want %x", buf.Bytes(), want)
	}
	if err := enc.Flush(&buf); err != nil {
		t.Fatal(err)
	}
}
