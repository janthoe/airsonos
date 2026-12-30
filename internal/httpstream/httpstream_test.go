package httpstream

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestResolveStreamCursorAndRangeParseBoundaries(t *testing.T) {
	if off, ok := parseRangeBytesStart("bytes=0-"); !ok || off != 0 {
		t.Fatalf("bytes=0- = (%d,%v), want (0,true)", off, ok)
	}
	if off, ok := parseRangeBytesStart("BYTES=12345-99999"); !ok || off != 12345 {
		t.Fatalf("BYTES=12345-99999 = (%d,%v), want (12345,true)", off, ok)
	}
	if _, ok := parseRangeBytesStart("items=0-10"); ok {
		t.Fatal("expected non-bytes Range to fail")
	}

	const cacheCap = uint64(CacheSize)

	// Without Range: <= cacheSize replays from 0, > cacheSize starts at live tail.
	if got := resolveStreamCursor(0, false, 1024, cacheCap); got != 0 {
		t.Fatalf("no-range <= cache: got %d, want 0", got)
	}
	if got := resolveStreamCursor(0, false, cacheCap+100, cacheCap); got != cacheCap+100 {
		t.Fatalf("no-range > cache: got %d, want %d", got, cacheCap+100)
	}

	// Range=0 when total=1000 (< cacheSize): starts at 0.
	if got := resolveStreamCursor(0, true, 1000, cacheCap); got != 0 {
		t.Fatalf("range 0 inside cache: got %d, want 0", got)
	}

	// Range evicted past total - cacheSize: clamped to oldest retained byte.
	total := cacheCap + 5000
	if got := resolveStreamCursor(100, true, total, cacheCap); got != 5000 {
		t.Fatalf("evicted range 100: got %d, want 5000", got)
	}

	// Range exactly at oldest boundary and inside cache.
	if got := resolveStreamCursor(5000, true, total, cacheCap); got != 5000 {
		t.Fatalf("range at oldest 5000: got %d, want 5000", got)
	}
	if got := resolveStreamCursor(total-128, true, total, cacheCap); got != total-128 {
		t.Fatalf("range inside cache: got %d, want %d", got, total-128)
	}

	// Range past total: clamped to total.
	if got := resolveStreamCursor(total+999, true, total, cacheCap); got != total {
		t.Fatalf("range past total: got %d, want %d", got, total)
	}
}

func TestHTTPStream_HEAD_Range_Wraparound_Disconnect(t *testing.T) {
	firstCalled := 0
	hs, err := New(net.ParseIP("127.0.0.1"), "audio/flac", nil, func() {
		firstCalled++
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer hs.Close()

	addr := fmt.Sprintf("127.0.0.1:%d", hs.Port())

	// 1. HEAD request returns headers only and must NOT trigger onFirstGET.
	conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial HEAD: %v", err)
	}
	_, _ = conn.Write([]byte("HEAD /stream-0.flac HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	rawHead, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatalf("read HEAD: %v", err)
	}
	headStr := string(rawHead)
	if !strings.Contains(headStr, "HTTP/1.0 200 OK") ||
		!strings.Contains(headStr, "Content-Type: audio/flac") ||
		strings.Contains(headStr, "Content-Length:") {
		t.Fatalf("unexpected HEAD response:\n%s", headStr)
	}
	if firstCalled != 0 {
		t.Fatalf("HEAD triggered onFirstGET (%d)", firstCalled)
	}

	// Write data spanning past the 2 MiB circular cache wraparound boundary.
	chunk1 := bytes.Repeat([]byte("A"), CacheSize-512)
	chunk2 := make([]byte, 2048) // overflows circular buffer by 1536 bytes
	for i := range chunk2 {
		chunk2[i] = byte(i % 251)
	}
	if _, err := hs.Write(chunk1); err != nil {
		t.Fatalf("Write chunk1: %v", err)
	}
	if _, err := hs.Write(chunk2); err != nil {
		t.Fatalf("Write chunk2: %v", err)
	}
	total := hs.TotalBytes()
	wantTotal := uint64(len(chunk1) + len(chunk2))
	if total != wantTotal {
		t.Fatalf("TotalBytes=%d, want %d", total, wantTotal)
	}

	// 2. Range request inside cache spanning circular wraparound boundary.
	// Byte at (total - 2048) is chunk2[0], spanning across CacheSize wrap boundary.
	reqOff := total - 1024
	conn, err = net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial Range inside: %v", err)
	}
	_, _ = fmt.Fprintf(conn, "GET /stream-0.flac HTTP/1.0\r\nRange: bytes=%d-\r\n\r\n", reqOff)
	br := bufio.NewReader(conn)
	status, hdrs, err := readHTTPRespHeader(br)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read Range header: %v", err)
	}
	if !strings.HasPrefix(status, "HTTP/1.0 206 Partial Content") {
		_ = conn.Close()
		t.Fatalf("status=%q, want 206 Partial Content", status)
	}
	wantCR := fmt.Sprintf("bytes %d-%d/*", reqOff, total)
	if hdrs["content-range"] != wantCR {
		_ = conn.Close()
		t.Fatalf("Content-Range=%q, want %q", hdrs["content-range"], wantCR)
	}
	if firstCalled != 1 {
		_ = conn.Close()
		t.Fatalf("first GET callback count=%d, want 1", firstCalled)
	}
	got := make([]byte, 1024)
	if _, err := io.ReadFull(br, got); err != nil {
		_ = conn.Close()
		t.Fatalf("read wrapped bytes: %v", err)
	}
	if !bytes.Equal(got, chunk2[1024:]) {
		_ = conn.Close()
		t.Fatal("circular cache wraparound bytes mismatch")
	}

	// Simulate mid-stream client disconnect without blocking future writes or clients.
	_ = conn.Close()

	// 3. Evicted Range request (bytes=0-) clamps to total - CacheSize.
	conn2, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial Range evicted: %v", err)
	}
	_, _ = conn2.Write([]byte("GET /stream-0.flac HTTP/1.0\r\nRange: bytes=0-\r\n\r\n"))
	br2 := bufio.NewReader(conn2)
	status2, hdrs2, err := readHTTPRespHeader(br2)
	if err != nil {
		_ = conn2.Close()
		t.Fatalf("read evicted header: %v", err)
	}
	if !strings.HasPrefix(status2, "HTTP/1.0 206 Partial Content") {
		_ = conn2.Close()
		t.Fatalf("status2=%q, want 206", status2)
	}
	oldest := total - CacheSize
	wantCR2 := fmt.Sprintf("bytes %d-%d/*", oldest, total)
	if hdrs2["content-range"] != wantCR2 {
		_ = conn2.Close()
		t.Fatalf("evicted Content-Range=%q, want %q", hdrs2["content-range"], wantCR2)
	}

	// Drain the retained 2 MiB replay window first so conn2's cursor reaches
	// total before livePayload evicts oldest bytes from the circular cache.
	replayWant := make([]byte, CacheSize)
	copy(replayWant, chunk1[oldest:])
	copy(replayWant[len(chunk1)-int(oldest):], chunk2)

	replayGot := make([]byte, len(replayWant))
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(br2, replayGot); err != nil {
		_ = conn2.Close()
		t.Fatalf("read evicted replay: %v", err)
	}
	if !bytes.Equal(replayGot, replayWant) {
		_ = conn2.Close()
		t.Fatal("evicted replay payload mismatch")
	}

	// Live write after replay must wake conn2 and stream immediately.
	livePayload := []byte("LIVE_STREAM_CHUNK")
	if _, err := hs.Write(livePayload); err != nil {
		_ = conn2.Close()
		t.Fatalf("live Write: %v", err)
	}
	liveGot := make([]byte, len(livePayload))
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(br2, liveGot); err != nil {
		_ = conn2.Close()
		t.Fatalf("read live write: %v", err)
	}
	_ = conn2.Close()
	if !bytes.Equal(liveGot, livePayload) {
		t.Fatal("live write payload mismatch")
	}
	if firstCalled != 1 {
		t.Fatalf("onFirstGET called %d times, want 1", firstCalled)
	}
}

func readHTTPRespHeader(br *bufio.Reader) (string, map[string]string, error) {
	status, err := br.ReadString('\n')
	if err != nil {
		return "", nil, err
	}
	hdrs := make(map[string]string)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return "", nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if colon := strings.IndexByte(trimmed, ':'); colon > 0 {
			k := strings.ToLower(strings.TrimSpace(trimmed[:colon]))
			v := strings.TrimSpace(trimmed[colon+1:])
			hdrs[k] = v
		}
	}
	return strings.TrimSpace(status), hdrs, nil
}

func TestHTTPStream_SlowReaderBufferOverrun(t *testing.T) {
	t.Run("DeterministicReadChunkOverrun", func(t *testing.T) {
		hs, err := New(net.ParseIP("127.0.0.1"), "audio/wav", nil, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer hs.Close()

		const overrun = 64 * 1024
		filler := bytes.Repeat([]byte("X"), CacheSize)
		tail := bytes.Repeat([]byte("Y"), overrun)
		if _, err := hs.Write(filler); err != nil {
			t.Fatalf("Write filler: %v", err)
		}
		if _, err := hs.Write(tail); err != nil {
			t.Fatalf("Write tail: %v", err)
		}

		dst := make([]byte, httpSendChunk)
		n, nextCursor, skipped, ok := hs.readChunk(0, hs.activeSeq, dst)
		if !ok {
			t.Fatal("readChunk returned ok=false")
		}
		if skipped != overrun {
			t.Fatalf("skipped=%d, want %d", skipped, overrun)
		}
		if nextCursor != overrun+uint64(n) {
			t.Fatalf("nextCursor=%d, want %d", nextCursor, overrun+uint64(n))
		}
		if !bytes.Equal(dst[:n], bytes.Repeat([]byte("X"), n)) {
			t.Fatal("readChunk bytes at oldest boundary mismatch")
		}
	})

	t.Run("LiveSlowReaderNonBlockingWrite", func(t *testing.T) {
		hs, err := New(net.ParseIP("127.0.0.1"), "audio/wav", nil, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer hs.Close()

		addr := fmt.Sprintf("127.0.0.1:%d", hs.Port())
		conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial GET: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		if _, err := conn.Write([]byte("GET /stream.wav HTTP/1.0\r\nHost: localhost\r\n\r\n")); err != nil {
			t.Fatalf("write GET: %v", err)
		}
		br := bufio.NewReader(conn)
		status, _, err := readHTTPRespHeader(br)
		if err != nil || !strings.HasPrefix(status, "HTTP/1.0 200 OK") {
			t.Fatalf("unexpected GET status=%q err=%v", status, err)
		}

		// Push > CacheSize without reading from conn; Write must never stall.
		filler := bytes.Repeat([]byte("X"), CacheSize)
		tail := bytes.Repeat([]byte("Y"), 64*1024)
		writeDone := make(chan error, 1)
		go func() {
			if _, err := hs.Write(filler); err != nil {
				writeDone <- err
				return
			}
			_, err := hs.Write(tail)
			writeDone <- err
		}()
		select {
		case err := <-writeDone:
			if err != nil {
				t.Fatalf("Write failed during slow reader overrun: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Write stalled on slow HTTP reader")
		}

		sentinel := []byte("OVER_LIVE_END")
		if _, err := hs.Write(sentinel); err != nil {
			t.Fatalf("Write sentinel: %v", err)
		}

		// O(N) sliding tail scan for sentinel.
		var window []byte
		tmp := make([]byte, 32*1024)
		totalRead := 0
		for {
			n, err := br.Read(tmp)
			if n > 0 {
				totalRead += n
				window = append(window, tmp[:n]...)
				if bytes.Contains(window, sentinel) {
					break
				}
				if len(window) > len(sentinel)-1 {
					window = append(window[:0], window[len(window)-(len(sentinel)-1):]...)
				}
			}
			if err != nil {
				t.Fatalf("failed reading live sentinel (got %d bytes): %v", totalRead, err)
			}
		}
	})
}
