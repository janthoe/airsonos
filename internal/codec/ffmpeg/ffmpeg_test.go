package ffmpeg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func findLiveFFmpeg(t *testing.T) string {
	t.Helper()
	if p, err := CheckBinary(""); err == nil {
		return p
	}
	if p, err := CheckBinary("/opt/homebrew/bin/ffmpeg"); err == nil {
		return p
	}
	t.Skip("ffmpeg with AAC-LC support not installed; skipping live ffmpeg test")
	return ""
}

func writeExecutableScript(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatalf("write mock script %s: %v", name, err)
	}
	return p
}

// generateTestAACFrames uses the real ffmpeg binary to encode a 440 Hz sine wave into ADTS,
// then strips each 7-byte ADTS header to produce raw AAC-LC Access Units matching AirPlay 2.
func generateTestAACFrames(t *testing.T, ffmpegPath string, sampleRate, channels int, durationSec float64) [][]byte {
	t.Helper()

	totalSamples := int(float64(sampleRate) * durationSec)
	pcm := make([]byte, totalSamples*channels*2)
	for i := 0; i < totalSamples; i++ {
		val := int16(12000 * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)))
		for ch := 0; ch < channels; ch++ {
			off := (i*channels + ch) * 2
			binary.LittleEndian.PutUint16(pcm[off:off+2], uint16(val))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		ctx,
		ffmpegPath,
		"-hide_banner",
		"-loglevel", "error",
		"-f", "s16le",
		"-ar", intToStr(sampleRate),
		"-ac", intToStr(channels),
		"-i", "pipe:0",
		"-c:a", "aac",
		"-b:a", "128k",
		"-f", "adts",
		"pipe:1",
	)
	cmd.Stdin = bytes.NewReader(pcm)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		t.Fatalf("encode test AAC frames: %v (stderr: %s)", err, stderr.String())
	}

	raw := stdout.Bytes()
	var frames [][]byte
	for len(raw) >= 7 {
		if raw[0] != 0xFF || (raw[1]&0xF0) != 0xF0 {
			t.Fatalf("invalid ADTS syncword in encoded test stream: %02x %02x", raw[0], raw[1])
		}
		hdrLen := 7
		if (raw[1] & 0x01) == 0 {
			hdrLen = 9 // protection_absent == 0 includes 2-byte CRC
		}
		frameLen := (int(raw[3]&0x03) << 11) | (int(raw[4]) << 3) | (int(raw[5]&0xE0) >> 5)
		if frameLen <= hdrLen || frameLen > len(raw) {
			t.Fatalf("invalid ADTS frame length %d (remaining %d)", frameLen, len(raw))
		}
		payload := make([]byte, frameLen-hdrLen)
		copy(payload, raw[hdrLen:frameLen])
		frames = append(frames, payload)
		raw = raw[frameLen:]
	}
	if len(frames) == 0 {
		t.Fatal("ffmpeg produced zero AAC frames")
	}
	return frames
}

func intToStr(v int) string {
	switch v {
	case 1:
		return "1"
	case 2:
		return "2"
	case 44100:
		return "44100"
	case 48000:
		return "48000"
	default:
		panic("unexpected test int")
	}
}

func TestCheckBinaryMissing(t *testing.T) {
	_, err := CheckBinary("/nonexistent/path/to/ffmpeg")
	if err == nil {
		t.Fatal("expected error for missing ffmpeg binary, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "--ffmpeg") || !strings.Contains(msg, "-p airplay1") {
		t.Fatalf("expected user-facing guidance in error, got: %q", msg)
	}
}

func TestCheckBinaryMockValidation(t *testing.T) {
	t.Run("non-zero exit includes stderr", func(t *testing.T) {
		script := writeExecutableScript(t, "ffmpeg-fail", "#!/bin/sh\necho 'mock fatal error' >&2\nexit 2\n")
		_, err := CheckBinary(script)
		if err == nil {
			t.Fatal("expected error on non-zero exit")
		}
		if !strings.Contains(err.Error(), "mock fatal error") {
			t.Fatalf("expected stderr in error, got: %v", err)
		}
	})

	t.Run("rejects loose substring aac_latm without aac/aac_fixed/aac_at", func(t *testing.T) {
		script := writeExecutableScript(t, "ffmpeg-latm-only", "#!/bin/sh\nprintf 'Decoders:\\n A....D aac_latm             AAC LATM\\n'\n")
		_, err := CheckBinary(script)
		if err == nil {
			t.Fatal("expected error when only aac_latm is present")
		}
	})

	t.Run("accepts exact aac_fixed token", func(t *testing.T) {
		script := writeExecutableScript(t, "ffmpeg-fixed", "#!/bin/sh\nprintf 'Decoders:\\n A....D aac_fixed            AAC fixed\\n'\n")
		resolved, err := CheckBinary(script)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resolved != script {
			t.Fatalf("resolved path = %q, want %q", resolved, script)
		}
	})

	t.Run("accepts exact aac_at token", func(t *testing.T) {
		script := writeExecutableScript(t, "ffmpeg-at", "#!/bin/sh\nprintf 'Decoders:\\n A....D aac_at               AAC AudioToolbox\\n'\n")
		resolved, err := CheckBinary(script)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resolved != script {
			t.Fatalf("resolved path = %q, want %q", resolved, script)
		}
	})
}

func TestCheckBinaryLive(t *testing.T) {
	p := findLiveFFmpeg(t)
	resolved, err := CheckBinary(p)
	if err != nil {
		t.Fatalf("CheckBinary(%q) failed: %v", p, err)
	}
	if resolved == "" {
		t.Fatal("resolved path is empty")
	}
}

func TestBuildADTSHeader(t *testing.T) {
	cases := []struct {
		name       string
		sampleRate int
		channels   int
		frameLen   int
		wantFreq   byte
	}{
		{"44.1kHz stereo", 44100, 2, 100, 4},
		{"44.1kHz mono", 44100, 1, 256, 4},
		{"48kHz stereo", 48000, 2, 512, 3},
		{"48kHz mono", 48000, 1, 1, 3},
		{"96kHz stereo max frame", 96000, 2, 8184, 0},
		{"7350Hz mono", 7350, 1, 64, 12},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hdr, err := BuildADTSHeader(tc.sampleRate, tc.channels, tc.frameLen)
			if err != nil {
				t.Fatalf("BuildADTSHeader(%d, %d, %d) failed: %v", tc.sampleRate, tc.channels, tc.frameLen, err)
			}

			// Syncword 0xFFF, ID=0, Layer=00, protection_absent=1
			if hdr[0] != 0xFF || hdr[1] != 0xF1 {
				t.Fatalf("header[0:2] = %02x %02x, want ff f1", hdr[0], hdr[1])
			}
			profile := (hdr[2] >> 6) & 0x03
			if profile != 1 {
				t.Fatalf("profile = %d, want 1 (AAC-LC)", profile)
			}
			freqIdx := (hdr[2] >> 2) & 0x0F
			if freqIdx != tc.wantFreq {
				t.Fatalf("freqIdx = %d, want %d", freqIdx, tc.wantFreq)
			}
			chCfg := ((hdr[2] & 0x01) << 2) | ((hdr[3] >> 6) & 0x03)
			if int(chCfg) != tc.channels {
				t.Fatalf("channels = %d, want %d", chCfg, tc.channels)
			}
			gotLen := (int(hdr[3]&0x03) << 11) | (int(hdr[4]) << 3) | (int(hdr[5]&0xE0) >> 5)
			if gotLen != 7+tc.frameLen {
				t.Fatalf("frame length = %d, want %d", gotLen, 7+tc.frameLen)
			}
			fullness := (int(hdr[5]&0x1F) << 6) | (int(hdr[6]&0xFC) >> 2)
			if fullness != 0x7FF {
				t.Fatalf("buffer fullness = 0x%x, want 0x7FF", fullness)
			}
			blocks := hdr[6] & 0x03
			if blocks != 0 {
				t.Fatalf("raw data blocks = %d, want 0", blocks)
			}
		})
	}

	invalidCases := []struct {
		name       string
		sampleRate int
		channels   int
		frameLen   int
	}{
		{"zero frameLen", 44100, 2, 0},
		{"negative frameLen", 44100, 2, -5},
		{"oversized frameLen", 44100, 2, 8185},
		{"zero channels", 44100, 0, 100},
		{"three channels", 44100, 3, 100},
		{"unsupported sample rate", 44000, 2, 100},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			if _, err := BuildADTSHeader(tc.sampleRate, tc.channels, tc.frameLen); err == nil {
				t.Fatalf("expected error for (%d, %d, %d)", tc.sampleRate, tc.channels, tc.frameLen)
			}
		})
	}
}

func TestRingBuffer(t *testing.T) {
	rb := newRingBuffer(8)
	if got := rb.String(); got != "" {
		t.Fatalf("empty ringBuffer = %q, want empty", got)
	}
	_, _ = rb.Write([]byte("abcd"))
	if got := rb.String(); got != "abcd" {
		t.Fatalf("got %q, want %q", got, "abcd")
	}
	_, _ = rb.Write([]byte("efgh"))
	if got := rb.String(); got != "abcdefgh" {
		t.Fatalf("got %q, want %q", got, "abcdefgh")
	}
	_, _ = rb.Write([]byte("ijk"))
	if got := rb.String(); got != "defghijk" {
		t.Fatalf("got %q, want %q", got, "defghijk")
	}
	_, _ = rb.Write([]byte("0123456789"))
	if got := rb.String(); got != "23456789" {
		t.Fatalf("got %q, want %q", got, "23456789")
	}
}

func TestAACDecoderValidationAndClosedState(t *testing.T) {
	if _, err := NewAACDecoder("ffmpeg", 12345, 2, nil); err == nil {
		t.Fatal("expected error for invalid sample rate")
	}
	if _, err := NewAACDecoder("ffmpeg", 44100, 3, nil); err == nil {
		t.Fatal("expected error for invalid channels")
	}

	dec, err := NewAACDecoder("/nonexistent/ffmpeg", 44100, 2, nil)
	if err != nil {
		t.Fatalf("NewAACDecoder failed: %v", err)
	}

	// Validation happens before spawning subprocess.
	if err := dec.WriteFrame(nil); err == nil {
		t.Fatal("expected error for empty payload")
	}
	if err := dec.WriteFrame(make([]byte, 8185)); err == nil {
		t.Fatal("expected error for oversized payload")
	}

	if err := dec.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if !errors.Is(dec.WriteFrame([]byte{0x01}), ErrDecoderClosed) {
		t.Fatalf("expected ErrDecoderClosed from WriteFrame after Close")
	}
	if !errors.Is(dec.Reset(), ErrDecoderClosed) {
		t.Fatalf("expected ErrDecoderClosed from Reset after Close")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := dec.ReadPCM(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadPCM after Close = %v, want io.EOF", err)
	}
}

func TestAACDecoderUnexpectedExitAndStderrCap(t *testing.T) {
	script := writeExecutableScript(t, "ffmpeg-crash", `#!/bin/sh
head -c 7 >/dev/null 2>&1 || true
i=0
while [ "$i" -lt 200 ]; do
  printf '0123456789abcdef0123456789abcdef' >&2
  i=$((i + 1))
done
printf 'TAIL_DIAGNOSTIC_MARKER\n' >&2
exit 3
`)

	dec, err := NewAACDecoder(script, 44100, 2, nil)
	if err != nil {
		t.Fatalf("NewAACDecoder failed: %v", err)
	}
	defer func() { _ = dec.Close() }()

	if err := dec.WriteFrame([]byte{0xde, 0xad, 0xbe, 0xef}); err != nil {
		// Depending on timing, small write may succeed before exit or fail on EPIPE.
		t.Logf("WriteFrame returned (acceptable on immediate crash): %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, readErr := dec.ReadPCM(ctx)
	if readErr == nil || errors.Is(readErr, io.EOF) || errors.Is(readErr, context.DeadlineExceeded) {
		t.Fatalf("expected non-EOF subprocess error from ReadPCM, got: %v", readErr)
	}
	if !strings.Contains(readErr.Error(), "TAIL_DIAGNOSTIC_MARKER") {
		t.Fatalf("expected stderr tail in error, got: %v", readErr)
	}
	stderr := dec.Stderr()
	if len(stderr) > MaxStderrBytes {
		t.Fatalf("Stderr length = %d, exceeds MaxStderrBytes %d", len(stderr), MaxStderrBytes)
	}
	if !strings.Contains(stderr, "TAIL_DIAGNOSTIC_MARKER") {
		t.Fatalf("expected TAIL_DIAGNOSTIC_MARKER in Stderr(), got tail: %q", stderr)
	}
}

func TestAACDecoderSIGKILLFallbackOnHungProcess(t *testing.T) {
	// Script ignores stdin EOF and sleeps until SIGKILL.
	script := writeExecutableScript(t, "ffmpeg-hang", `#!/bin/sh
trap '' TERM INT
sleep 30
`)

	dec, err := NewAACDecoder(script, 44100, 2, nil)
	if err != nil {
		t.Fatalf("NewAACDecoder failed: %v", err)
	}
	dec.resetTimeout = 50 * time.Millisecond

	if err := dec.WriteFrame([]byte{0x01, 0x02, 0x03}); err != nil {
		t.Fatalf("WriteFrame failed: %v", err)
	}

	start := time.Now()
	if err := dec.Reset(); err != nil {
		t.Fatalf("Reset failed: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Reset took %v; expected bounded ~50ms SIGKILL fallback", elapsed)
	}

	// Ensure Err() did NOT receive an error from intentional Reset().
	select {
	case err := <-dec.Err():
		t.Fatalf("unexpected error on Err() after Reset(): %v", err)
	default:
	}

	if err := dec.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestAACDecoderLiveDecodeStereoAndMono(t *testing.T) {
	ffmpegPath := findLiveFFmpeg(t)

	for _, tc := range []struct {
		name       string
		sampleRate int
		channels   int
	}{
		{"44100_stereo", 44100, 2},
		{"48000_mono", 48000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := generateTestAACFrames(t, ffmpegPath, tc.sampleRate, tc.channels, 0.5)

			dec, err := NewAACDecoder(ffmpegPath, tc.sampleRate, tc.channels, nil)
			if err != nil {
				t.Fatalf("NewAACDecoder failed: %v", err)
			}

			var wg sync.WaitGroup
			var mu sync.Mutex
			var decoded [][]int16
			var readErr error
			gotFirst := make(chan struct{})
			var firstOnce sync.Once
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				for {
					pcm, err := dec.ReadPCM(ctx)
					if errors.Is(err, io.EOF) {
						return
					}
					if err != nil {
						mu.Lock()
						readErr = err
						mu.Unlock()
						return
					}
					mu.Lock()
					decoded = append(decoded, pcm)
					mu.Unlock()
					firstOnce.Do(func() { close(gotFirst) })
				}
			}()

			for i, f := range frames {
				if err := dec.WriteFrame(f); err != nil {
					t.Fatalf("WriteFrame[%d] failed: %v (stderr: %s)", i, err, dec.Stderr())
				}
			}

			select {
			case <-gotFirst:
			case <-time.After(3 * time.Second):
			}
			// Give ffmpeg a brief moment to emit remaining buffered frames before Close stops stdout.
			time.Sleep(50 * time.Millisecond)

			if err := dec.Close(); err != nil {
				t.Fatalf("Close failed: %v", err)
			}
			wg.Wait()

			if readErr != nil {
				t.Fatalf("ReadPCM failed: %v (stderr: %s)", readErr, dec.Stderr())
			}
			if len(decoded) == 0 {
				t.Fatalf("decoded 0 PCM frames (stderr: %s)", dec.Stderr())
			}

			wantFrameSamples := 1024 * tc.channels
			var peak int16
			for _, frame := range decoded {
				if len(frame) != wantFrameSamples {
					t.Fatalf("decoded frame samples = %d, want %d", len(frame), wantFrameSamples)
				}
				for _, s := range frame {
					if s < 0 {
						s = -s
					}
					if s > peak {
						peak = s
					}
				}
			}
			if peak < 1000 {
				t.Fatalf("decoded PCM peak %d is too low; expected 440Hz sine signal", peak)
			}

			select {
			case err := <-dec.Err():
				t.Fatalf("unexpected error on Err() after clean Close(): %v", err)
			default:
			}
		})
	}
}

func TestAACDecoderRapidResetWriteCloseRace(t *testing.T) {
	ffmpegPath := findLiveFFmpeg(t)
	frames := generateTestAACFrames(t, ffmpegPath, 44100, 2, 0.5)

	dec, err := NewAACDecoder(ffmpegPath, 44100, 2, nil)
	if err != nil {
		t.Fatalf("NewAACDecoder failed: %v", err)
	}

	for iter := 0; iter < 10; iter++ {
		for i := 0; i < len(frames) && i < 6; i++ {
			if err := dec.WriteFrame(frames[i]); err != nil {
				t.Fatalf("iter %d WriteFrame[%d] failed: %v", iter, i, err)
			}
		}
		if err := dec.Reset(); err != nil {
			t.Fatalf("iter %d Reset failed: %v", iter, err)
		}
		if len(dec.PCMChan()) != 0 {
			t.Fatalf("iter %d PCMChan not drained after Reset: len=%d", iter, len(dec.PCMChan()))
		}
	}

	// Verify fresh decode works after rapid Reset loop.
	for _, f := range frames {
		if err := dec.WriteFrame(f); err != nil {
			t.Fatalf("post-reset WriteFrame failed: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pcm, err := dec.ReadPCM(ctx)
	if err != nil {
		t.Fatalf("post-reset ReadPCM failed: %v (stderr: %s)", err, dec.Stderr())
	}
	if len(pcm) != 2048 {
		t.Fatalf("post-reset PCM frame len = %d, want 2048", len(pcm))
	}

	if err := dec.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestAACDecoderConcurrentStressRace(t *testing.T) {
	ffmpegPath := findLiveFFmpeg(t)
	frames := generateTestAACFrames(t, ffmpegPath, 44100, 2, 0.2)

	dec, err := NewAACDecoder(ffmpegPath, 44100, 2, nil)
	if err != nil {
		t.Fatalf("NewAACDecoder failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	var wg sync.WaitGroup

	// Concurrent writers
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				select {
				case <-ctx.Done():
					return
				default:
				}
				err := dec.WriteFrame(frames[i%len(frames)])
				if errors.Is(err, ErrDecoderClosed) {
					return
				}
				_ = dec.Stderr()
				time.Sleep(2 * time.Millisecond)
			}
		}(w)
	}

	// Concurrent reader
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			_, err := dec.ReadPCM(ctx)
			if err != nil {
				return
			}
		}
	}()

	// Concurrent resetter
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			time.Sleep(15 * time.Millisecond)
			if err := dec.Reset(); errors.Is(err, ErrDecoderClosed) {
				return
			}
		}
	}()

	time.Sleep(90 * time.Millisecond)

	// Concurrent Close calls
	var closeWG sync.WaitGroup
	for c := 0; c < 3; c++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			_ = dec.Close()
		}()
	}
	closeWG.Wait()
	wg.Wait()
}

// Regression test: CheckBinary documents a 3s timeout on `-hide_banner -decoders`,
// but without cmd.WaitDelay, a hung wrapper script whose child inherits stdout/stderr
// blocks CombinedOutput() until the grandchild exits instead of timing out at ~3s.
func TestCheckBinaryTimeoutWithChildInheritingPipes(t *testing.T) {
	script := writeExecutableScript(t, "ffmpeg-hung-wrapper", "#!/bin/sh\nsleep 6\n")

	start := time.Now()
	_, err := CheckBinary(script)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error for hung ffmpeg wrapper")
	}
	if elapsed > 4500*time.Millisecond {
		t.Fatalf("CheckBinary took %v, expected <= 4.5s (3s context timeout + WaitDelay)", elapsed)
	}
}
