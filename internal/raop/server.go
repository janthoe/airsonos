package raop

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	rtspIdleTimeout = 30 * time.Second
	rtspReadPoll    = 100 * time.Millisecond
)

// EventType identifies RAOP lifecycle/control events delivered to the Sonos bridge.
type EventType int

const (
	EventStream EventType = iota
	EventPlay
	EventFlush
	EventPause
	EventStop
	EventVolume
	EventMetadata
)

// Event carries a RAOP callback notification from the server/streamer to the bridge.
type Event struct {
	Type     EventType
	HTTPPort uint16
	Volume   float64
	Metadata Metadata
}

// StreamSetup holds parameters extracted from RTSP ANNOUNCE and SETUP for starting a StreamSession.
type StreamSetup struct {
	LocalIP    net.IP
	PeerIP     net.IP
	Codec      string
	Drift      bool
	Latencies  string
	AESKey     []byte
	AESIV      []byte
	FMTP       []int
	PeerCtrl   uint16
	PeerTiming uint16
	PortBase   uint16
	PortRange  uint16
	OnPlay     func(httpPort uint16)
}

// StreamSession represents the active UDP RTP + HTTP pull streaming session started on RTSP SETUP.
type StreamSession interface {
	Ports() (ctrlPort, timingPort, audioPort, httpPort uint16)
	Record(seqno uint16, rtptime uint32)
	Flush(seqno uint16, rtptime uint32, silenceOnly bool) bool
	Close()
}

// SessionFactory constructs a StreamSession on RTSP SETUP.
type SessionFactory func(setup StreamSetup) (StreamSession, error)

// ServerConfig configures one virtual AirPlay 1 RTSP server instance.
type ServerConfig struct {
	Host           net.IP
	MAC            [6]byte
	Codec          string
	Drift          bool
	Flush          bool
	Latencies      string
	PortBase       uint16
	PortRange      uint16
	Logger         *slog.Logger
	OnEvent        func(Event)
	SessionFactory SessionFactory
}

// Server listens for AirPlay 1 RTSP connections and drives StreamSession + DACP feedback.
type Server struct {
	cfg        ServerConfig
	ln         net.Listener
	port       uint16
	dacp       *DACPClient
	logger     *slog.Logger
	cancel     context.CancelFunc
	done       chan struct{}
	mu         sync.Mutex
	session    StreamSession
	httpPort   uint16
	aesKey     []byte
	aesIV      []byte
	fmtp       []int
	meta       Metadata
	dacpCancel context.CancelFunc
}

// NewServer binds the RTSP TCP listener (respecting PortBase/PortRange) and starts accepting connections.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Host == nil {
		cfg.Host = net.IPv4(127, 0, 0, 1)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ln, port, err := listenInRange(cfg.Host, cfg.PortBase, cfg.PortRange)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:    cfg,
		ln:     ln,
		port:   port,
		dacp:   NewDACPClient(),
		logger: cfg.Logger,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go s.acceptLoop(ctx)
	return s, nil
}

// Port returns the bound RTSP TCP port.
func (s *Server) Port() uint16 { return s.port }

// DACP returns the DACP client used to send remote control notifications back to AirPlay.
func (s *Server) DACP() *DACPClient { return s.dacp }

// Close shuts down the RTSP server and any active StreamSession.
func (s *Server) Close() {
	if s == nil {
		return
	}
	s.cancel()
	_ = s.ln.Close()
	<-s.done
	s.closeSession()
}

func (s *Server) closeSession() {
	s.mu.Lock()
	sess := s.session
	s.session = nil
	s.httpPort = 0
	s.aesKey = nil
	s.aesIV = nil
	s.fmtp = nil
	if s.dacpCancel != nil {
		s.dacpCancel()
		s.dacpCancel = nil
	}
	s.mu.Unlock()
	s.dacp.Clear()
	if sess != nil {
		sess.Close()
	}
}

func listenInRange(host net.IP, base, rangeLen uint16) (net.Listener, uint16, error) {
	if base == 0 {
		ln, err := net.Listen("tcp4", net.JoinHostPort(host.String(), "0"))
		if err != nil {
			return nil, 0, err
		}
		return ln, uint16(ln.Addr().(*net.TCPAddr).Port), nil
	}
	if rangeLen == 0 {
		rangeLen = 1
	}
	offset := rand.Intn(int(rangeLen))
	var lastErr error
	for count := 0; count < int(rangeLen); count++ {
		p := int(base) + ((offset + count) % int(rangeLen))
		if p > 65535 {
			continue
		}
		ln, err := net.Listen("tcp4", net.JoinHostPort(host.String(), strconv.Itoa(p)))
		if err == nil {
			return ln, uint16(p), nil
		}
		lastErr = err
	}
	return nil, 0, fmt.Errorf("failed to bind RTSP listener in %d:%d: %w", base, rangeLen, lastErr)
}

func (s *Server) acceptLoop(ctx context.Context) {
	defer close(s.done)

	type accepted struct {
		conn net.Conn
		err  error
	}
	incoming := make(chan accepted, 1)
	go func() {
		for {
			c, err := s.ln.Accept()
			select {
			case incoming <- accepted{c, err}:
			case <-ctx.Done():
				if c != nil {
					_ = c.Close()
				}
				return
			}
			if err != nil {
				return
			}
		}
	}()

	var active net.Conn
	var activeReader *bufio.Reader
	var lastRx time.Time

	closeActive := func() {
		if active != nil {
			_ = active.Close()
			active = nil
			activeReader = nil
		}
	}
	defer closeActive()

	for {
		if active == nil {
			select {
			case <-ctx.Done():
				return
			case a := <-incoming:
				if a.err != nil {
					if ctx.Err() != nil {
						return
					}
					continue
				}
				active = a.conn
				activeReader = bufio.NewReader(active)
				lastRx = time.Now()
			}
		}

		// Poll active connection while watching for displacing incoming connections.
		_ = active.SetReadDeadline(time.Now().Add(rtspReadPoll))
		peerIP := net.IPv4(127, 0, 0, 1)
		if ra, ok := active.RemoteAddr().(*net.TCPAddr); ok && ra.IP != nil {
			if ip4 := ra.IP.To4(); ip4 != nil {
				peerIP = ip4
			}
		}

		req, err := readRTSPRequest(activeReader)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				// Displace idle RTSP client if a new one arrives after 30s idle.
				select {
				case a := <-incoming:
					if a.err == nil && time.Since(lastRx) > rtspIdleTimeout {
						s.logger.Warn("RTSP connection idle, displacing with new client")
						closeActive()
						active = a.conn
						activeReader = bufio.NewReader(active)
						lastRx = time.Now()
					} else if a.conn != nil {
						_ = a.conn.Close()
					}
				case <-ctx.Done():
					return
				default:
				}
				if ctx.Err() != nil {
					return
				}
				continue
			}
			closeActive()
			continue
		}

		lastRx = time.Now()
		respBytes := s.handleRequest(ctx, peerIP, req)
		if _, werr := active.Write(respBytes); werr != nil {
			closeActive()
		}
	}
}

type rtspRequest struct {
	Method  string
	Headers map[string]string
	Body    []byte
}

func readRTSPRequest(r *bufio.Reader) (*rtspRequest, error) {
	startLine, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	startLine = strings.TrimSpace(startLine)
	if startLine == "" {
		return nil, io.EOF
	}
	parts := strings.Fields(startLine)
	if len(parts) < 2 {
		return nil, fmt.Errorf("malformed RTSP request line %q", startLine)
	}

	req := &rtspRequest{
		Method:  strings.ToUpper(parts[0]),
		Headers: make(map[string]string),
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		req.Headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}

	if clStr := req.Headers["content-length"]; clStr != "" {
		if cl, err := strconv.Atoi(clStr); err == nil && cl > 0 {
			if cl > 2*1024*1024 {
				return nil, fmt.Errorf("RTSP content-length too large: %d", cl)
			}
			body := make([]byte, cl)
			if _, err := io.ReadFull(r, body); err != nil {
				return nil, err
			}
			req.Body = body
		}
	}

	return req, nil
}

func (s *Server) handleRequest(ctx context.Context, peerIP net.IP, req *rtspRequest) []byte {
	respHdr := make([][2]string, 0, 6)
	statusLine := "RTSP/1.0 200 OK"

	if ch := req.Headers["apple-challenge"]; ch != "" {
		if ans, err := SignAppleChallenge(ch, s.cfg.Host, s.cfg.MAC); err == nil {
			respHdr = append(respHdr, [2]string{"Apple-Response", ans})
		} else {
			s.logger.Warn("Apple-Challenge sign failed", "err", err)
		}
	}

	switch req.Method {
	case "OPTIONS":
		respHdr = append(respHdr, [2]string{"Public", "ANNOUNCE, SETUP, RECORD, PAUSE, FLUSH, TEARDOWN, OPTIONS, GET_PARAMETER, SET_PARAMETER"})

	case "ANNOUNCE":
		s.handleAnnounce(ctx, req)

	case "SETUP":
		tr, sessID, ok := s.handleSetup(peerIP, req)
		if !ok {
			statusLine = "RTSP/1.0 500 Internal Error"
		} else {
			respHdr = append(respHdr, [2]string{"Transport", tr}, [2]string{"Session", sessID})
		}

	case "RECORD":
		s.handleRecord(req, &respHdr)

	case "FLUSH":
		s.handleFlush(req)

	case "TEARDOWN":
		s.emit(Event{Type: EventStop})
		s.closeSession()

	case "SET_PARAMETER":
		s.handleSetParameter(req)

	case "GET_PARAMETER":
		// Keepalive / empty parameter query.

	default:
		statusLine = "RTSP/1.0 501 Not Implemented"
	}

	respHdr = append(respHdr, [2]string{"Audio-Jack-Status", "connected; type=analog"})
	if cseq := req.Headers["cseq"]; cseq != "" {
		respHdr = append(respHdr, [2]string{"CSeq", cseq})
	}

	var b strings.Builder
	b.WriteString(statusLine)
	b.WriteString("\r\n")
	for _, h := range respHdr {
		b.WriteString(h[0])
		b.WriteString(": ")
		b.WriteString(h[1])
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	return []byte(b.String())
}

func (s *Server) handleAnnounce(ctx context.Context, req *rtspRequest) {
	body := string(req.Body)
	var aesKey, aesIV []byte
	var fmtp []int

	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "a=") {
			continue
		}
		kv := line[2:]
		k, v, ok := strings.Cut(kv, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "rsaaeskey":
			if dec, err := DecryptAESKey(strings.TrimSpace(v)); err == nil {
				aesKey = dec
			} else {
				s.logger.Warn("rsaaeskey decrypt failed", "err", err)
			}
		case "aesiv":
			if dec, err := DecodeBase64(strings.TrimSpace(v)); err == nil {
				aesIV = dec
			}
		case "fmtp":
			fields := strings.Fields(v)
			for _, f := range fields {
				if n, err := strconv.Atoi(f); err == nil {
					fmtp = append(fmtp, n)
				}
			}
		}
	}

	s.mu.Lock()
	s.aesKey = aesKey
	s.aesIV = aesIV
	s.fmtp = fmtp
	if s.dacpCancel != nil {
		s.dacpCancel()
	}
	dacpCtx, dacpCancel := context.WithCancel(ctx)
	s.dacpCancel = dacpCancel
	s.mu.Unlock()

	dacpID := req.Headers["dacp-id"]
	activeRemote := req.Headers["active-remote"]
	if dacpID != "" {
		s.dacp.SetTarget(dacpID, activeRemote)
		go s.dacp.Resolve(dacpCtx)
	}
}

func (s *Server) handleSetup(peerIP net.IP, req *rtspRequest) (string, string, bool) {
	transport := req.Headers["transport"]
	if transport == "" {
		return "", "", false
	}
	tPort := parseTransportPort(transport, "timing_port")
	cPort := parseTransportPort(transport, "control_port")
	if tPort == 0 || cPort == 0 {
		return "", "", false
	}

	s.mu.Lock()
	oldSess := s.session
	s.session = nil
	aesKey := s.aesKey
	aesIV := s.aesIV
	fmtp := append([]int(nil), s.fmtp...)
	s.mu.Unlock()
	if oldSess != nil {
		oldSess.Close()
	}

	if s.cfg.SessionFactory == nil {
		return "", "", false
	}

	sess, err := s.cfg.SessionFactory(StreamSetup{
		LocalIP:    s.cfg.Host,
		PeerIP:     peerIP,
		Codec:      s.cfg.Codec,
		Drift:      s.cfg.Drift,
		Latencies:  s.cfg.Latencies,
		AESKey:     aesKey,
		AESIV:      aesIV,
		FMTP:       fmtp,
		PeerCtrl:   cPort,
		PeerTiming: tPort,
		PortBase:   s.cfg.PortBase,
		PortRange:  s.cfg.PortRange,
		OnPlay: func(httpPort uint16) {
			s.emit(Event{Type: EventPlay, HTTPPort: httpPort})
		},
	})
	if err != nil || sess == nil {
		s.logger.Error("failed to initialize stream session", "err", err)
		return "", "", false
	}

	lCtrl, lTiming, lAudio, lHTTP := sess.Ports()
	if lCtrl == 0 || lTiming == 0 || lAudio == 0 || lHTTP == 0 {
		sess.Close()
		return "", "", false
	}

	s.mu.Lock()
	s.session = sess
	s.httpPort = lHTTP
	s.mu.Unlock()

	respTr := fmt.Sprintf("RTP/AVP/UDP;unicast;mode=record;control_port=%d;timing_port=%d;server_port=%d", lCtrl, lTiming, lAudio)
	return respTr, "DEADBEEF", true
}

func (s *Server) handleRecord(req *rtspRequest, respHdr *[][2]string) {
	if rtpMs := parseRTPLatencyMs(s.cfg.Latencies); rtpMs > 0 {
		samples := (uint64(rtpMs) * 44100) / 1000
		*respHdr = append(*respHdr, [2]string{"Audio-Latency", strconv.FormatUint(samples, 10)})
	}
	seqno, rtptime := parseRTPInfo(req.Headers["rtp-info"])

	s.mu.Lock()
	sess := s.session
	hPort := s.httpPort
	s.mu.Unlock()

	if sess != nil {
		sess.Record(seqno, rtptime)
	}
	s.emit(Event{Type: EventStream, HTTPPort: hPort})
}

func (s *Server) handleFlush(req *rtspRequest) {
	seqno, rtptime := parseRTPInfo(req.Headers["rtp-info"])

	s.mu.Lock()
	sess := s.session
	s.mu.Unlock()

	if sess != nil {
		if sess.Flush(seqno, rtptime, !s.cfg.Flush) {
			s.emit(Event{Type: EventFlush})
		}
	}
}

func (s *Server) handleSetParameter(req *rtspRequest) {
	ct := strings.ToLower(req.Headers["content-type"])
	bodyStr := string(req.Body)

	if strings.Contains(strings.ToLower(bodyStr), "volume:") {
		if vol, ok := ParseVolumeDB(bodyStr); ok {
			s.emit(Event{Type: EventVolume, Volume: vol})
		}
		return
	}

	if ct == "application/x-dmap-tagged" && len(req.Body) > 0 {
		meta := ParseDMAP(req.Body)
		s.mu.Lock()
		s.meta = meta
		s.mu.Unlock()
		s.emit(Event{Type: EventMetadata, Metadata: meta})
	}
}

func (s *Server) emit(ev Event) {
	if s.cfg.OnEvent != nil {
		s.cfg.OnEvent(ev)
	}
}

// ParseVolumeDB maps an AirPlay "volume: <dB>" payload to normalized [0.0..1.0].
// -144.0 (muted) maps to 0.0; [-30.0..0.0] maps linearly via 1 + db/30, clamped to [0, 1].
func ParseVolumeDB(body string) (float64, bool) {
	for _, line := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "volume") {
			continue
		}
		db, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		if db <= -144.0 {
			return 0, true
		}
		norm := 1.0 + db/30.0
		if norm < 0 {
			norm = 0
		} else if norm > 1 {
			norm = 1
		}
		return norm, true
	}
	return 0, false
}

func parseTransportPort(transport, key string) uint16 {
	for _, part := range strings.Split(transport, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), key) {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err == nil && n > 0 && n <= 65535 {
				return uint16(n)
			}
		}
	}
	return 0
}

func parseRTPInfo(hdr string) (seqno uint16, rtptime uint32) {
	for _, part := range strings.Split(hdr, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "seq":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				seqno = uint16(n)
			}
		case "rtptime":
			if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 32); err == nil {
				rtptime = uint32(n)
			}
		}
	}
	return seqno, rtptime
}

func parseRTPLatencyMs(lat string) int {
	first, _, _ := strings.Cut(strings.TrimSpace(lat), ":")
	n, err := strconv.Atoi(first)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
