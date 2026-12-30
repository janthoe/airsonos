package httpstream

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"

	"airsonos/internal/telemetry"
)

const (
	// CacheSize matches C raop_streamer.c CACHE_SIZE (2 MiB circular replay buffer).
	CacheSize     = 2 * 1024 * 1024
	httpSendChunk = 16384
)

// Stream serves an embedded HTTP/1.0 continuous audio stream backed by a 2 MiB circular replay cache.
type Stream struct {
	ln         net.Listener
	port       uint16
	mimeType   string
	logger     *slog.Logger
	onFirstGET func()

	mu         sync.Mutex
	cond       *sync.Cond
	cache      []byte
	total      uint64
	gotFirst   bool
	closed     bool
	activeSeq  uint64
	activeConn net.Conn
	activeDone chan struct{}
	wg         sync.WaitGroup
}

// New binds a TCP4 HTTP stream listener on bindIP (ephemeral port) and starts serving GET/HEAD requests.
func New(bindIP net.IP, mimeType string, logger *slog.Logger, onFirstGET func()) (*Stream, error) {
	ipStr := "0.0.0.0"
	if bindIP != nil {
		ipStr = bindIP.String()
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(ipStr, "0"))
	if err != nil {
		return nil, fmt.Errorf("httpstream listen: %w", err)
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	if logger == nil {
		logger = slog.Default()
	}
	s := &Stream{
		ln:         ln,
		port:       uint16(tcpAddr.Port),
		mimeType:   mimeType,
		logger:     logger,
		onFirstGET: onFirstGET,
		cache:      make([]byte, CacheSize),
	}
	s.cond = sync.NewCond(&s.mu)
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// Port returns the bound TCP port.
func (s *Stream) Port() uint16 {
	return s.port
}

// Write appends encoded stream bytes to the 2 MiB circular replay cache and wakes active HTTP consumers.
func (s *Stream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errors.New("http stream closed")
	}

	capLen := uint64(len(s.cache))
	data := p
	if uint64(len(data)) >= capLen {
		// Keep only the most recent window when a single write exceeds cache capacity.
		skip := uint64(len(data)) - capLen
		s.total += skip
		data = data[skip:]
	}

	pos := int(s.total % capLen)
	first := len(data)
	if pos+first > len(s.cache) {
		first = len(s.cache) - pos
	}
	copy(s.cache[pos:], data[:first])
	if first < len(data) {
		copy(s.cache[0:], data[first:])
	}
	s.total += uint64(len(data))
	s.cond.Broadcast()
	telemetry.AddStreamBytesWritten(len(p))
	return len(p), nil
}

// TotalBytes returns the total byte count pushed into the stream so far.
func (s *Stream) TotalBytes() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// ResetCache clears cached stream bytes (e.g. on RTSP FLUSH when restarting headers/audio).
func (s *Stream) ResetCache() {
	s.mu.Lock()
	conn := s.activeConn
	s.activeConn = nil
	s.activeSeq++
	s.total = 0
	s.gotFirst = false
	s.cond.Broadcast()
	s.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
}

// Close stops the HTTP listener, closes any active consumer connection, and waits for goroutines.
func (s *Stream) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conn := s.activeConn
	s.activeConn = nil
	s.cond.Broadcast()
	s.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	_ = s.ln.Close()
	s.wg.Wait()
}

func (s *Stream) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if !closed {
				s.logger.Debug("http accept error", "err", err)
			}
			return
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.serveConn(c)
		}(conn)
	}
}

func (s *Stream) serveConn(conn net.Conn) {
	defer conn.Close()

	method, reqOffset, hasRange, ok := readHTTPRequestHeaders(conn)
	if !ok {
		return
	}

	if method == "HEAD" {
		telemetry.ObserveStreamRequest("HEAD", "200")
		hdr := formatHTTPResponseHeaders(false, 0, 0, s.mimeType)
		_, _ = conn.Write([]byte(hdr))
		return
	}
	if method != "GET" {
		telemetry.ObserveStreamRequest(method, "405")
		_, _ = conn.Write([]byte("HTTP/1.0 405 Method Not Allowed\r\nConnection: close\r\n\r\n"))
		return
	}

	if hasRange {
		telemetry.IncStreamRangeRequest()
	}

	telemetry.IncStreamActiveConn()
	defer telemetry.DecStreamActiveConn()

	// Replace any previously connected GET consumer cleanly.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	prevConn := s.activeConn
	prevDone := s.activeDone
	s.activeSeq++
	mySeq := s.activeSeq
	myDone := make(chan struct{})
	s.activeConn = conn
	s.activeDone = myDone
	s.cond.Broadcast()
	s.mu.Unlock()

	if prevConn != nil {
		_ = prevConn.Close()
		if prevDone != nil {
			<-prevDone
		}
	}

	defer func() {
		s.mu.Lock()
		if s.activeSeq == mySeq {
			s.activeConn = nil
			s.activeDone = nil
		}
		s.mu.Unlock()
		close(myDone)
	}()

	s.mu.Lock()
	firstGET := !s.gotFirst
	if firstGET {
		s.gotFirst = true
	}
	total := s.total
	cursor := resolveStreamCursor(reqOffset, hasRange, total, uint64(len(s.cache)))
	sendPartial := hasRange && total > 0
	s.mu.Unlock()

	s.logger.Debug("httpstream GET connected",
		"peer", conn.RemoteAddr(),
		"range", hasRange,
		"reqOffset", reqOffset,
		"cursor", cursor,
		"total", total,
	)

	if firstGET && s.onFirstGET != nil {
		s.onFirstGET()
	}

	statusCode := "200"
	if sendPartial {
		statusCode = "206"
	}
	telemetry.ObserveStreamRequest("GET", statusCode)

	hdr := formatHTTPResponseHeaders(sendPartial, cursor, total, s.mimeType)
	if _, err := conn.Write([]byte(hdr)); err != nil {
		s.logger.Debug("httpstream response header write failed", "peer", conn.RemoteAddr(), "err", err)
		return
	}

	buf := make([]byte, httpSendChunk)
	for {
		n, nextCursor, skipped, ok := s.readChunk(cursor, mySeq, buf)
		if skipped > 0 {
			s.logger.Warn("httpstream buffer overrun; skipped bytes",
				"peer", conn.RemoteAddr(),
				"skipped", skipped,
				"cursor", nextCursor-uint64(n),
			)
		}
		if !ok {
			return
		}
		cursor = nextCursor
		if n > 0 {
			written, err := conn.Write(buf[:n])
			telemetry.AddStreamBytesSent(written)
			if err != nil {
				s.logger.Debug("httpstream consumer disconnected", "peer", conn.RemoteAddr(), "cursor", cursor, "err", err)
				return
			}
		}
	}
}

func (s *Stream) readChunk(cursor uint64, seq uint64, dst []byte) (int, uint64, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for cursor >= s.total {
		if s.closed || s.activeSeq != seq {
			return 0, cursor, 0, false
		}
		s.cond.Wait()
	}
	if s.closed || s.activeSeq != seq {
		return 0, cursor, 0, false
	}

	var skipped uint64
	capLen := uint64(len(s.cache))
	if s.total > capLen {
		oldest := s.total - capLen
		if cursor < oldest {
			// Slow HTTP reader fell behind >2 MiB cache; advance to oldest available byte.
			skipped = oldest - cursor
			cursor = oldest
			telemetry.IncStreamBufferOverrun()
		}
	}

	avail := s.total - cursor
	if avail > uint64(len(dst)) {
		avail = uint64(len(dst))
	}
	pos := int(cursor % capLen)
	first := int(avail)
	if pos+first > len(s.cache) {
		first = len(s.cache) - pos
	}
	copy(dst, s.cache[pos:pos+first])
	if first < int(avail) {
		copy(dst[first:], s.cache[0:int(avail)-first])
	}
	return int(avail), cursor + avail, skipped, true
}

// resolveStreamCursor computes the starting byte offset for a GET request.
// With Range: bytes=<reqOffset>-, clamps reqOffset into [oldestCached, total].
// Without Range: replays from 0 when total <= cacheSize, or starts at live tail when evicted.
func resolveStreamCursor(reqOffset uint64, hasRange bool, total, cacheSize uint64) uint64 {
	if !hasRange {
		if total > 0 && total <= cacheSize {
			return 0
		}
		return total
	}
	oldest := uint64(0)
	if total > cacheSize {
		oldest = total - cacheSize
	}
	if reqOffset < oldest {
		return oldest
	}
	if reqOffset > total {
		return total
	}
	return reqOffset
}

func readHTTPRequestHeaders(conn net.Conn) (method string, rangeOffset uint64, hasRange bool, ok bool) {
	br := bufio.NewReaderSize(conn, 4096)
	reqLine, err := br.ReadString('\n')
	if err != nil {
		return "", 0, false, false
	}
	parts := strings.Fields(strings.TrimSpace(reqLine))
	if len(parts) < 2 {
		return "", 0, false, false
	}
	method = strings.ToUpper(parts[0])

	for {
		line, err := br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", 0, false, false
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if colon := strings.IndexByte(trimmed, ':'); colon > 0 {
			k := strings.TrimSpace(trimmed[:colon])
			v := strings.TrimSpace(trimmed[colon+1:])
			if strings.EqualFold(k, "Range") {
				if off, valid := parseRangeBytesStart(v); valid {
					rangeOffset = off
					hasRange = true
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return method, rangeOffset, hasRange, true
}

func parseRangeBytesStart(val string) (uint64, bool) {
	v := strings.TrimSpace(val)
	if len(v) < 6 || !strings.EqualFold(v[:6], "bytes=") {
		return 0, false
	}
	rest := v[6:]
	if comma := strings.IndexByte(rest, ','); comma >= 0 {
		rest = rest[:comma]
	}
	if dash := strings.IndexByte(rest, '-'); dash >= 0 {
		rest = rest[:dash]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func formatHTTPResponseHeaders(partial bool, offset, total uint64, mimeType string) string {
	var b strings.Builder
	if partial {
		b.WriteString("HTTP/1.0 206 Partial Content\r\n")
		fmt.Fprintf(&b, "Content-Range: bytes %d-%d/*\r\n", offset, total)
	} else {
		b.WriteString("HTTP/1.0 200 OK\r\n")
	}
	b.WriteString("Server: AirSonos\r\n")
	fmt.Fprintf(&b, "Content-Type: %s\r\n", mimeType)
	b.WriteString("Connection: close\r\n\r\n")
	return b.String()
}
