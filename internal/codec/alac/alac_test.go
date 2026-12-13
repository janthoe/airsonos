package alac

import (
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func decodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func decodeOutHex(t *testing.T, s string) []int16 {
	t.Helper()
	b := decodeHex(t, s)
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.BigEndian.Uint16(b[i*2:]))
	}
	return out
}

func TestALACDecoder_BitExactParityWithC(t *testing.T) {
	fmtp := []int{96, 8, 0, 16, 40, 10, 14, 2, 255, 0, 0, 44100}

	vectors := []struct {
		name string
		in   string
		out  string
	}{
		{
			name: "stereo_uncomp",
			in:   "2000120000001000000000ffff00010000fffe09a5d3a40003fffe7d007d01ff380190fffefffe",
			out:  "000000007fff800080007fff04d2e9d20001ffff3e803e80ff9c00c87fff7fff",
		},
		{
			name: "stereo_comp_order0_silence",
			in:   "2000000000150015000000000000000000000000000000000000000000000000",
			out:  "00000000ffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		},
		{
			name: "stereo_comp_order31",
			in:   "2000000402153e0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000153e00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001a64aef9438dd6206ab4ff4993dc2670bb054f99e22c76c10b559fe8327cc7115ba5ee3882cd1761abf43e88d31d67b1fa448ed9236db6004a94df2973bc0650",
			out:  "000000000000000000000000fffffffffffffffffffffffffffffffffffdfffd",
		},
		{
			name: "stereo_comp_order4",
			in:   "2000000404150807d003e9fe7000c815080641fda8012dff9c0e78e34db6208af55fc8329d0771da44af1983ec56c12b95fe68d33da6107ae54fb8228cf761ca349f0973dc46b11b85ee58c32d96006ad53fa8127ce751ba24",
			out:  "0000000000020002000200020004000400040004000600060004000400060006",
		},
	}

	for _, tc := range vectors {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := NewDecoder(fmtp)
			if err != nil {
				t.Fatal(err)
			}
			out := make([]int16, 16)
			n, err := dec.DecodeFrame(decodeHex(t, tc.in), out)
			if err != nil {
				t.Fatal(err)
			}
			want := decodeOutHex(t, tc.out)
			if n != len(want) {
				t.Fatalf("decoded len=%d want %d", n, len(want))
			}
			for i := range want {
				if out[i] != want[i] {
					t.Fatalf("sample[%d] = %d (0x%04x) want %d (0x%04x)", i, out[i], uint16(out[i]), want[i], uint16(want[i]))
				}
			}
		})
	}
}

func TestALACDecoder_Boundaries(t *testing.T) {
	// Non-16-bit sample size rejected.
	if _, err := NewDecoder([]int{96, 352, 0, 24, 40, 10, 14, 2, 255, 0, 0, 44100}); err == nil {
		t.Fatal("expected error for 24-bit sample size")
	}
	// Frame size 0 rejected.
	if _, err := NewDecoder([]int{96, 0, 0, 16, 40, 10, 14, 2, 255, 0, 0, 44100}); err == nil {
		t.Fatal("expected error for 0 maxSamplesPerFrame")
	}
	// Short fmtp rejected.
	if _, err := NewDecoder([]int{96, 352, 0}); err == nil {
		t.Fatal("expected error for short fmtp")
	}

	// Max 4096 samples uncompressed stereo frame.
	dec4096, err := NewDecoder([]int{96, 4096, 0, 16, 40, 10, 14, 2, 255, 0, 0, 44100})
	if err != nil {
		t.Fatal(err)
	}
	// Empty packet rejected.
	if _, err := dec4096.DecodeFrame(nil, make([]int16, 4096*2)); err == nil {
		t.Fatal("expected error for empty packet")
	}

	// Short/truncated packets must never panic (4-byte padding protects readBits16).
	dec352, err := NewDecoder([]int{96, 352, 0, 16, 40, 10, 14, 2, 255, 0, 0, 44100})
	if err != nil {
		t.Fatal(err)
	}
	out352 := make([]int16, 352*2)
	for _, pkt := range [][]byte{
		{0x20},
		{0x20, 0x00, 0x00},
		{0x20, 0x00, 0x00, 0x00, 0x00, 0x00},
		{0x00, 0x00, 0x00, 0x00}, // mono truncated
	} {
		_, _ = dec352.DecodeFrame(pkt, out352)
	}

	// Output buffer too small rejected cleanly.
	if _, err := dec352.DecodeFrame([]byte{0x20, 0x00, 0x00, 0x00}, make([]int16, 4)); err == nil {
		t.Fatal("expected error for too-small output buffer")
	}
}
