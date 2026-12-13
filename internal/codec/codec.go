package codec

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

// StreamEncoder encodes 44.1 kHz 16-bit stereo interleaved PCM ([]int16 L, R, L, R...)
// into a continuous audio byte stream for Sonos HTTP pull playback.
type StreamEncoder interface {
	Name() string
	Ext() string
	MimeType() string
	ProtocolInfo() string
	WriteHeader(w io.Writer) error
	Encode(pcm []int16, w io.Writer) error
	Flush(w io.Writer) error
}

// ParseSpec parses a codec spec such as "wav", "flac", or "flac:5/1152"
// and returns the normalized codec name and optional blockSize (for flac).
func ParseSpec(spec string) (name string, blockSize int, err error) {
	spec = strings.TrimSpace(strings.ToLower(spec))
	if spec == "" {
		return "flac", 4096, nil
	}

	blockSize = 4096
	if base, blkStr, hasSlash := strings.Cut(spec, "/"); hasSlash {
		n, err := strconv.Atoi(blkStr)
		if err != nil || n < 1152 || n > 16384 {
			return "", 0, fmt.Errorf("invalid flac blocksize %q (must be 1152..16384)", blkStr)
		}
		blockSize = n
		spec = base
	}

	if base, _, hasColon := strings.Cut(spec, ":"); hasColon {
		spec = base
	}

	switch spec {
	case "flac", "flc":
		return "flac", blockSize, nil
	case "wav":
		return "wav", 0, nil
	default:
		return "", 0, fmt.Errorf("unsupported codec %q (supported: flac, wav)", spec)
	}
}
