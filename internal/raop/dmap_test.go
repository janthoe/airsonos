package raop

import (
	"encoding/binary"
	"testing"
)

func dmapTag(code string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	copy(out[0:4], code)
	binary.BigEndian.PutUint32(out[4:8], uint32(len(payload)))
	copy(out[8:], payload)
	return out
}

func TestParseDMAPBoundaries(t *testing.T) {
	// Empty and truncated < 8 byte payloads must not panic.
	if got := ParseDMAP(nil); got != (Metadata{}) {
		t.Fatalf("expected empty metadata, got %+v", got)
	}
	if got := ParseDMAP([]byte("minm\x00\x00")); got != (Metadata{}) {
		t.Fatalf("expected empty metadata on truncated header, got %+v", got)
	}

	// Declared length exceeding remaining buffer stops safely.
	overflow := []byte{'m', 'i', 'n', 'm', 0, 0, 0, 100, 'a', 'b'}
	if got := ParseDMAP(overflow); got != (Metadata{}) {
		t.Fatalf("expected empty metadata on length overflow, got %+v", got)
	}

	// Nested containers + UTF-8 multi-byte + partial fields.
	inner := append(dmapTag("minm", []byte("Café Track")), dmapTag("asar", []byte("Björk"))...)
	nested := dmapTag("mlit", append(inner, dmapTag("asal", []byte("Homogenic"))...))
	got := ParseDMAP(nested)
	if got.Title != "Café Track" || got.Artist != "Björk" || got.Album != "Homogenic" {
		t.Fatalf("unexpected DMAP parse: %+v", got)
	}

	// Partial field only (only artist).
	partial := dmapTag("asar", []byte("Miles Davis"))
	gotPartial := ParseDMAP(partial)
	if gotPartial.Artist != "Miles Davis" || gotPartial.Title != "" || gotPartial.Album != "" {
		t.Fatalf("unexpected partial DMAP parse: %+v", gotPartial)
	}
}
