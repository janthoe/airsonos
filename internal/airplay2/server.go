package airplay2

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"airsonos/internal/airplay2/hap"
	"airsonos/internal/config"
	"airsonos/internal/dmap"
	"airsonos/internal/mdns"
	"airsonos/internal/raop"
)

// AirPlay 2 stream and compression type constants.
const (
	StreamTypeRealtime     = 96
	StreamTypeBuffered     = 103
	DefaultAudioBufferSize = 4 * 1024 * 1024

	CompressionPCM   = 1
	CompressionALAC  = 2
	CompressionAAC   = 3
	CompressionAACLC = 4
)

// EventType identifies AirPlay 2 lifecycle and control events delivered to the Sonos bridge.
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

// Event carries an AirPlay 2 callback notification from the server/streamer to the bridge.
type Event struct {
	Type     EventType
	HTTPPort uint16
	Volume   float64
	Metadata dmap.Metadata
}

// TimingSession represents an active per-session UDP NTP timing responder.
type TimingSession interface {
	Port() uint16
	Close()
}

// TimingFactory constructs a TimingSession during RTSP SETUP Phase 1.
type TimingFactory func(localIP net.IP, portBase, portRange uint16) (TimingSession, error)

// EventChannel represents the encrypted reverse TCP channel for Sonos -> Apple feedback.
type EventChannel interface {
	Port() uint16
	SendPlay() error
	SendPause() error
	SendStop() error
	SendVolume(norm float64) error
	Close()
}

// EventChannelFactory constructs an EventChannel during RTSP SETUP Phase 1.
type EventChannelFactory func(localIP net.IP, portBase, portRange uint16, readKey, writeKey [32]byte) (EventChannel, error)

// StreamConfig holds parameters extracted from RTSP SETUP Phase 2 for starting an AudioSession.
type StreamConfig struct {
	Logger          *slog.Logger
	LocalIP         net.IP
	PeerIP          net.IP
	Type            int
	AudioFormat     uint64
	CompressionType int
	SamplesPerFrame int
	SampleRate      int
	SharedKey       []byte
	PeerCtrlPort    uint16
	Codec           string
	Drift           bool
	Flush           bool
	Latencies       string
	FFmpegPath      string
	PortBase        uint16
	PortRange       uint16
	OnPlay          func(httpPort uint16)
}

// AudioSession represents an active AirPlay 2 audio stream (Type 103 buffered TCP or Type 96 realtime UDP).
type AudioSession interface {
	Type() int
	Ports() (dataPort, controlPort, httpPort uint16)
	AudioBufferSize() uint32
	Record()
	SetRateAnchorTime(rate float64, rtpTime uint32, netSecs, netFrac uint64)
	Flush(seqno uint16, rtptime uint32, silenceOnly bool) bool
	FlushBuffered(untilSeq uint16, untilTS uint32, silenceOnly bool) bool
	Close()
}

// AudioSessionFactory constructs an AudioSession during RTSP SETUP Phase 2.
type AudioSessionFactory func(cfg StreamConfig) (AudioSession, error)

// ServerConfig configures one virtual AirPlay 2 RTSP/HTTP server instance.
type ServerConfig struct {
	Host                net.IP
	MAC                 [6]byte
	Name                string
	UDN                 string
	Model               string
	SourceVers          string
	Features            uint64
	Flags               uint32
	Codec               string
	Drift               bool
	Flush               bool
	Latencies           string
	FFmpegPath          string
	PortBase            uint16
	PortRange           uint16
	Logger              *slog.Logger
	Pairing             hap.PairingProvider
	TimingFactory       TimingFactory
	EventChannelFactory EventChannelFactory
	AudioSessionFactory AudioSessionFactory
	OnEvent             func(Event)
}

type activeSession struct {
	mu     sync.Mutex
	closed bool
	timing TimingSession
	event  EventChannel
	audio  AudioSession
}

func (as *activeSession) close() {
	if as == nil {
		return
	}
	as.mu.Lock()
	if as.closed {
		as.mu.Unlock()
		return
	}
	as.closed = true
	audio := as.audio
	event := as.event
	timing := as.timing
	as.audio = nil
	as.event = nil
	as.timing = nil
	as.mu.Unlock()

	if audio != nil {
		audio.Close()
	}
	if event != nil {
		event.Close()
	}
	if timing != nil {
		timing.Close()
	}
}

func (as *activeSession) setAudio(a AudioSession) {
	as.mu.Lock()
	if as.closed {
		as.mu.Unlock()
		if a != nil {
			a.Close()
		}
		return
	}
	old := as.audio
	as.audio = a
	as.mu.Unlock()

	if old != nil && old != a {
		old.Close()
	}
}

func (as *activeSession) getAudio() AudioSession {
	if as == nil {
		return nil
	}
	as.mu.Lock()
	a := as.audio
	as.mu.Unlock()
	return a
}

func (as *activeSession) clearAudioIfType(streamType int) bool {
	if as == nil {
		return false
	}
	as.mu.Lock()
	a := as.audio
	if a == nil || a.Type() != streamType {
		as.mu.Unlock()
		return false
	}
	as.audio = nil
	as.mu.Unlock()

	a.Close()
	return true
}

type connState struct {
	rawConn      net.Conn
	conn         net.Conn
	br           *bufio.Reader
	peerIP       net.IP
	pairingSess  *hap.PairingSession
	sharedSecret []byte
	encrypted    bool
	ownedSess    *activeSession
}

// Server listens for concurrent AirPlay 2 RTSP/HTTP connections, handles HAP transient
// pairing and encrypted upgrades, and drives audio/timing/event sessions.
type Server struct {
	cfg             ServerConfig
	ln              net.Listener
	port            uint16
	pairing         hap.PairingProvider
	mdnsCfg         mdns.AirPlay2Config
	infoPlist       []byte
	authedInfoPlist []byte
	emptyPlist      []byte
	serverHdr       string
	logger          *slog.Logger

	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu            sync.Mutex
	closed        bool
	conns         map[net.Conn]struct{}
	activeSession *activeSession
	currentVol    float64
}

// NewServer binds the AirPlay 2 TCP listener (respecting PortBase/PortRange) and starts accepting connections.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Host == nil {
		cfg.Host = net.IPv4(127, 0, 0, 1)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Model == "" {
		cfg.Model = mdns.DefaultAirPlay2Model
	}
	if cfg.SourceVers == "" {
		cfg.SourceVers = mdns.DefaultAirPlay2SourceVers
	}
	if cfg.Features == 0 {
		cfg.Features = mdns.DefaultAirPlay2Features
	}
	if cfg.Flags == 0 {
		cfg.Flags = 0x4
	}

	deviceID := config.FormatMAC(cfg.MAC)
	idSeed := cfg.UDN
	if idSeed == "" {
		idSeed = deviceID
	}
	privKey := mdns.DeriveEd25519Key(idSeed)
	pubKey := privKey.Public().(ed25519.PublicKey)
	devUUID := mdns.DeriveUUID(idSeed)

	pairing := cfg.Pairing
	if pairing == nil {
		var err error
		pairing, err = hap.NewTransientPairingProvider(deviceID, privKey)
		if err != nil {
			return nil, fmt.Errorf("airplay2: init transient pairing: %w", err)
		}
	}

	mdnsCfg := mdns.AirPlay2Config{
		MAC:          cfg.MAC,
		Name:         cfg.Name,
		Model:        cfg.Model,
		DeviceUUID:   devUUID,
		PublicKeyHex: hex.EncodeToString(pubKey),
		Features:     cfg.Features,
		Flags:        cfg.Flags,
		SourceVers:   cfg.SourceVers,
	}

	// Clear Bit 26 (MFi SAPv1) in /info so clients fall back to FairPlay /fp-setup
	// instead of MFi /auth-setup while mDNS keeps Bit 26 for the speaker picker icon.
	infoFeatures := cfg.Features &^ mdns.FeatureAudioAES128MFiSAPv1
	infoMDNSCfg := mdnsCfg
	infoMDNSCfg.Features = infoFeatures

	infoBytes, err := BuildInfoPlist(InfoConfig{
		DeviceID:            deviceID,
		Features:            infoFeatures,
		Model:               cfg.Model,
		Name:                cfg.Name,
		PI:                  devUUID,
		PK:                  bytes.Clone(pubKey),
		TxtAirPlay:          mdns.EncodeTXTRecord(mdns.AirPlay2TXT(infoMDNSCfg)),
		SourceVersion:       cfg.SourceVers,
		StatusFlags:         uint64(cfg.Flags),
		OutputLatencyMicros: outputLatencyMicrosFromSpec(cfg.Latencies),
	})
	if err != nil {
		return nil, fmt.Errorf("airplay2: build /info plist: %w", err)
	}

	authedInfoBytes := infoBytes
	if infoFeatures != cfg.Features {
		authedInfoBytes, err = BuildInfoPlist(InfoConfig{
			DeviceID:            deviceID,
			Features:            cfg.Features,
			Model:               cfg.Model,
			Name:                cfg.Name,
			PI:                  devUUID,
			PK:                  bytes.Clone(pubKey),
			TxtAirPlay:          mdns.EncodeTXTRecord(mdns.AirPlay2TXT(mdnsCfg)),
			SourceVersion:       cfg.SourceVers,
			StatusFlags:         uint64(cfg.Flags),
			OutputLatencyMicros: outputLatencyMicrosFromSpec(cfg.Latencies),
		})
		if err != nil {
			return nil, fmt.Errorf("airplay2: build authed /info plist: %w", err)
		}
	}

	ln, port, err := listenInRange(cfg.Host, cfg.PortBase, cfg.PortRange)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:             cfg,
		ln:              ln,
		port:            port,
		pairing:         pairing,
		mdnsCfg:         mdnsCfg,
		infoPlist:       infoBytes,
		authedInfoPlist: authedInfoBytes,
		emptyPlist:      EmptyPlist(),
		serverHdr:       "AirTunes/" + cfg.SourceVers,
		logger:          cfg.Logger,
		cancel:          cancel,
		conns:           make(map[net.Conn]struct{}),
		currentVol:      1.0,
	}

	s.wg.Add(1)
	go s.acceptLoop(ctx)
	return s, nil
}

// Port returns the bound AirPlay 2 RTSP/HTTP TCP port.
func (s *Server) Port() uint16 { return s.port }

// MDNSConfig returns the mDNS advertisement metadata matching this server's /info identity.
func (s *Server) MDNSConfig() mdns.AirPlay2Config { return s.mdnsCfg }

// SetCurrentVolume updates the cached normalized volume [0..1] served by GET_PARAMETER.
func (s *Server) SetCurrentVolume(norm float64) {
	if norm < 0 {
		norm = 0
	} else if norm > 1 {
		norm = 1
	}
	s.mu.Lock()
	s.currentVol = norm
	s.mu.Unlock()
}

// CurrentVolume returns the cached normalized volume [0..1].
func (s *Server) CurrentVolume() float64 {
	s.mu.Lock()
	v := s.currentVol
	s.mu.Unlock()
	return v
}

// EventChannel returns the active streaming session's encrypted EventChannel, or nil if none is active.
func (s *Server) EventChannel() EventChannel {
	s.mu.Lock()
	sess := s.activeSession
	s.mu.Unlock()
	if sess == nil {
		return nil
	}
	sess.mu.Lock()
	ev := sess.event
	sess.mu.Unlock()
	return ev
}

// Close shuts down the listener, all active client connections, and any active streaming session.
func (s *Server) Close() {
	if s == nil {
		return
	}
	s.cancel()
	_ = s.ln.Close()

	s.mu.Lock()
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	sess := s.activeSession
	s.activeSession = nil
	s.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
	if sess != nil {
		sess.close()
	}
	s.wg.Wait()
}

func (s *Server) acceptLoop(ctx context.Context) {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			continue
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.serveConn(ctx, c)
		}(conn)
	}
}

func (s *Server) serveConn(ctx context.Context, rawConn net.Conn) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = rawConn.Close()
		return
	}
	s.conns[rawConn] = struct{}{}
	s.mu.Unlock()

	if ra := rawConn.RemoteAddr(); ra != nil {
		s.logger.Debug("airplay2 TCP connected", "peer", ra.String())
	}

	peerIP := net.IPv4(127, 0, 0, 1)
	if ra, ok := rawConn.RemoteAddr().(*net.TCPAddr); ok && ra.IP != nil {
		if ip4 := ra.IP.To4(); ip4 != nil {
			peerIP = ip4
		} else {
			peerIP = ra.IP
		}
	}

	st := &connState{
		rawConn:     rawConn,
		conn:        rawConn,
		br:          bufio.NewReader(rawConn),
		peerIP:      peerIP,
		pairingSess: &hap.PairingSession{},
	}

	defer func() {
		_ = st.conn.Close()

		var ownedToClose *activeSession
		s.mu.Lock()
		delete(s.conns, rawConn)
		if st.ownedSess != nil && s.activeSession == st.ownedSess {
			ownedToClose = st.ownedSess
			s.activeSession = nil
		}
		s.mu.Unlock()

		if ownedToClose != nil {
			hadAudio := ownedToClose.getAudio() != nil
			ownedToClose.close()
			if hadAudio {
				s.emit(Event{Type: EventStop})
			}
		}
	}()

	for {
		if ctx.Err() != nil {
			return
		}
		req, err := readRequest(st.br)
		if err != nil {
			s.logger.Debug("airplay2 connection closed", "peer", st.peerIP.String(), "encrypted", st.encrypted, "err", err)
			return
		}
		if !s.handleRequest(st, req) {
			return
		}
	}
}

func (s *Server) handleRequest(st *connState, req *rtspRequest) bool {
	path := requestPath(req.Target)
	s.logger.Debug("airplay2 request",
		"method", req.Method,
		"target", req.Target,
		"cseq", req.Headers["cseq"],
		"hkp", req.Headers["x-apple-hkp"],
		"ct", req.Headers["content-type"],
		"encrypted", st.encrypted,
		"bodyLen", len(req.Body),
	)
	var baseHdrs [][2]string
	if cseq := req.Headers["cseq"]; cseq != "" {
		baseHdrs = append(baseHdrs, [2]string{"CSeq", cseq})
	}

	writeResp := func(statusCode int, statusText string, extra [][2]string, body []byte) bool {
		hdrs := make([][2]string, 0, len(baseHdrs)+len(extra))
		hdrs = append(hdrs, baseHdrs...)
		hdrs = append(hdrs, extra...)
		if err := writeResponse(st.conn, req.Proto, s.serverHdr, statusCode, statusText, hdrs, body); err != nil {
			s.logger.Debug("airplay2 response write failed", "method", req.Method, "target", req.Target, "status", statusCode, "encrypted", st.encrypted, "err", err)
			return false
		}
		return true
	}

	switch {
	case req.Method == "OPTIONS":
		hdrs := [][2]string{
			{"Public", "ANNOUNCE, SETUP, RECORD, PAUSE, FLUSH, FLUSHBUFFERED, TEARDOWN, OPTIONS, GET_PARAMETER, SET_PARAMETER, POST, GET"},
		}
		hdrs = s.maybeAppendAppleResponse(st, req, hdrs)
		return writeResp(200, "OK", hdrs, nil)

	case req.Method == "GET" && path == "/info":
		hdrs := [][2]string{{"Content-Type", "application/x-apple-binary-plist"}}
		hdrs = s.maybeAppendAppleResponse(st, req, hdrs)
		body := s.infoPlist
		if st.encrypted && len(s.authedInfoPlist) > 0 {
			body = s.authedInfoPlist
		}
		return writeResp(200, "OK", hdrs, body)

	case req.Method == "GET" && path == "/stream.xml":
		return writeResp(200, "OK", nil, nil)

	case req.Method == "POST" && path == "/pair-setup":
		return s.handlePairing(st, req, path, s.pairing.HandlePairSetup, writeResp)

	case req.Method == "POST" && path == "/pair-verify":
		return s.handlePairing(st, req, path, s.pairing.HandlePairVerify, writeResp)

	case req.Method == "POST" && path == "/fp-setup":
		resp, ok := handleFairPlaySetup(req.Body)
		if !ok {
			s.logger.Warn("received unsupported FairPlay /fp-setup request", "len", len(req.Body), "encrypted", st.encrypted)
			return writeResp(501, "Not Implemented", nil, nil)
		}
		s.logger.Debug("airplay2 handled FairPlay /fp-setup", "reqLen", len(req.Body), "respLen", len(resp), "encrypted", st.encrypted)
		return writeResp(200, "OK", [][2]string{{"Content-Type", "application/octet-stream"}}, resp)

	case req.Method == "POST" && path == "/audioMode":
		return writeResp(200, "OK", nil, nil)

	case req.Method == "SETPEERS":
		return writeResp(200, "OK", nil, nil)

	case req.Method == "POST" && path == "/auth-setup":
		s.logger.Warn("received /auth-setup request", "len", len(req.Body), "encrypted", st.encrypted)
		return writeResp(501, "Not Implemented", nil, nil)

	case req.Method == "POST" && (path == "/feedback" || path == "/command"):
		return writeResp(200, "OK", [][2]string{{"Content-Type", "application/x-apple-binary-plist"}}, s.emptyPlist)

	case req.Method == "SETUP":
		return s.handleSetup(st, req, writeResp)

	case req.Method == "RECORD":
		audio := st.ownedSess.getAudio()
		if audio != nil {
			audio.Record()
		}
		var hdrs [][2]string
		if rtpMs := parseRTPLatencyMs(s.cfg.Latencies); rtpMs > 0 {
			samples := (uint64(rtpMs) * 44100) / 1000
			hdrs = append(hdrs, [2]string{"Audio-Latency", strconv.FormatUint(samples, 10)})
		}
		var httpPort uint16
		if audio != nil {
			_, _, httpPort = audio.Ports()
		}
		ok := writeResp(200, "OK", hdrs, nil)
		s.emit(Event{Type: EventStream, HTTPPort: httpPort})
		return ok

	case req.Method == "SETRATEANCHORTIME":
		p, err := ParseRateAnchorTime(req.Body)
		if err != nil {
			s.logger.Warn("SETRATEANCHORTIME plist decode failed", "err", err)
			return writeResp(400, "Bad Request", nil, nil)
		}
		audio := st.ownedSess.getAudio()
		var httpPort uint16
		if audio != nil {
			audio.SetRateAnchorTime(p.Rate, p.RTPTime, p.NetworkTimeSecs, p.NetworkTimeFrac)
			_, _, httpPort = audio.Ports()
		}
		s.logger.Debug("AirPlay 2 SETRATEANCHORTIME", "rate", p.Rate, "rtpTime", p.RTPTime, "httpPort", httpPort)
		ok := writeResp(200, "OK", nil, nil)
		if p.Rate == 0 {
			s.emit(Event{Type: EventPause})
		} else {
			s.emit(Event{Type: EventStream, HTTPPort: httpPort})
		}
		return ok

	case req.Method == "FLUSH":
		seqno, rtptime := parseRTPInfo(req.Headers["rtp-info"])
		audio := st.ownedSess.getAudio()
		flushed := false
		if audio != nil {
			flushed = audio.Flush(seqno, rtptime, !s.cfg.Flush)
		}
		ok := writeResp(200, "OK", nil, nil)
		if flushed {
			s.emit(Event{Type: EventFlush})
		}
		return ok

	case req.Method == "FLUSHBUFFERED":
		p, err := ParseFlushBuffered(req.Body)
		if err != nil {
			s.logger.Warn("FLUSHBUFFERED plist decode failed", "err", err)
			return writeResp(400, "Bad Request", nil, nil)
		}
		audio := st.ownedSess.getAudio()
		flushed := false
		if audio != nil {
			flushed = audio.FlushBuffered(p.FlushUntilSeq, p.FlushUntilTS, !s.cfg.Flush)
		}
		ok := writeResp(200, "OK", nil, nil)
		if flushed {
			s.emit(Event{Type: EventFlush})
		}
		return ok

	case req.Method == "TEARDOWN":
		return s.handleTeardown(st, req, writeResp)

	case req.Method == "GET_PARAMETER":
		bodyStr := strings.ToLower(string(req.Body))
		if strings.Contains(bodyStr, "volume") {
			respBody := fmt.Sprintf("volume: %s\r\n", FormatVolumeDB(s.CurrentVolume()))
			return writeResp(200, "OK", [][2]string{{"Content-Type", "text/parameters"}}, []byte(respBody))
		}
		return writeResp(200, "OK", nil, nil)

	case req.Method == "SET_PARAMETER":
		s.handleSetParameter(req)
		return writeResp(200, "OK", nil, nil)

	default:
		return writeResp(501, "Not Implemented", nil, nil)
	}
}

func (s *Server) handlePairing(
	st *connState,
	req *rtspRequest,
	path string,
	handle func(*hap.PairingSession, string, []byte) (hap.PairingResult, error),
	writeResp func(int, string, [][2]string, []byte) bool,
) bool {
	res, err := handle(st.pairingSess, req.Headers["x-apple-hkp"], req.Body)
	if err != nil {
		s.logger.Warn("pairing error", "path", path, "err", err)
		return writeResp(400, "Bad Request", nil, nil)
	}
	s.logger.Debug("airplay2 pairing step", "path", path, "hkp", req.Headers["x-apple-hkp"], "established", res.Established, "respLen", len(res.ResponseTLV), "secretLen", len(res.SharedSecret))
	if !writeResp(200, "OK", [][2]string{{"Content-Type", "application/octet-stream"}}, res.ResponseTLV) {
		return false
	}
	if res.Established && !st.encrypted {
		return s.upgradeConn(st, res.SharedSecret)
	}
	return true
}

func (s *Server) upgradeConn(st *connState, sharedSecret []byte) bool {
	readKey, writeKey, err := hap.DeriveControlKeys(sharedSecret)
	if err != nil {
		s.logger.Warn("derive HAP control keys failed", "err", err)
		return false
	}
	encConn, err := hap.NewEncryptedConn(st.rawConn, readKey, writeKey)
	if err != nil {
		s.logger.Warn("init HAP encrypted conn failed", "err", err)
		return false
	}
	st.conn = encConn
	st.br = bufio.NewReader(encConn)
	st.sharedSecret = bytes.Clone(sharedSecret)
	st.encrypted = true
	s.logger.Debug("AirPlay 2 control channel upgraded to ChaCha20-Poly1305", "peer", st.peerIP.String())
	return true
}

func (s *Server) handleSetup(st *connState, req *rtspRequest, writeResp func(int, string, [][2]string, []byte) bool) bool {
	var setup SetupRequest
	if len(req.Body) > 0 {
		if err := UnmarshalBinaryPlist(req.Body, &setup); err != nil {
			s.logger.Warn("SETUP plist decode failed", "err", err)
			return writeResp(400, "Bad Request", nil, nil)
		}
	}
	if len(setup.Streams) == 0 {
		return s.handleSetupPhase1(st, setup, writeResp)
	}
	return s.handleSetupPhase2(st, setup, writeResp)
}

func (s *Server) handleSetupPhase1(st *connState, setup SetupRequest, writeResp func(int, string, [][2]string, []byte) bool) bool {
	// Phase 1 SETUP: accept PTP (single-room local pacing, no nqptp/UDP 319-320), None, or NTP.
	var (
		timingSess     TimingSession
		timingPeerInfo *TimingPeerInfo
	)
	isPTP := strings.EqualFold(setup.TimingProtocol, "PTP")
	isNone := strings.EqualFold(setup.TimingProtocol, "None")

	if isPTP {
		var localIP string
		if st.rawConn != nil {
			if addr, ok := st.rawConn.LocalAddr().(*net.TCPAddr); ok && addr != nil && addr.IP != nil {
				localIP = addr.IP.String()
			}
		}
		hostIP := ""
		if s.cfg.Host != nil {
			hostIP = s.cfg.Host.String()
		}
		if localIP == "" {
			localIP = hostIP
		}
		var addrs []string
		if localIP != "" {
			addrs = append(addrs, localIP)
		}
		if hostIP != "" && hostIP != localIP {
			addrs = append(addrs, hostIP)
		}
		timingPeerInfo = &TimingPeerInfo{
			Addresses: addrs,
			ID:        localIP,
		}
	} else if !isNone && s.cfg.TimingFactory != nil {
		var err error
		timingSess, err = s.cfg.TimingFactory(s.cfg.Host, s.cfg.PortBase, s.cfg.PortRange)
		if err != nil {
			s.logger.Error("failed to initialize NTP timing session", "err", err)
			return writeResp(500, "Internal Server Error", nil, nil)
		}
	}

	var evCh EventChannel
	if s.cfg.EventChannelFactory != nil && len(st.sharedSecret) > 0 {
		rKey, wKey, err := hap.DeriveEventKeys(st.sharedSecret)
		if err != nil {
			if timingSess != nil {
				timingSess.Close()
			}
			s.logger.Error("failed to derive event channel keys", "err", err)
			return writeResp(500, "Internal Server Error", nil, nil)
		}
		evCh, err = s.cfg.EventChannelFactory(s.cfg.Host, s.cfg.PortBase, s.cfg.PortRange, rKey, wKey)
		if err != nil {
			if timingSess != nil {
				timingSess.Close()
			}
			s.logger.Error("failed to initialize event channel", "err", err)
			return writeResp(500, "Internal Server Error", nil, nil)
		}
	}

	newSess := &activeSession{
		timing: timingSess,
		event:  evCh,
	}
	s.claimSession(st, newSess)

	var resp SetupPhase1Response
	if timingSess != nil {
		resp.TimingPort = timingSess.Port()
	}
	if timingPeerInfo != nil {
		resp.TimingPeerInfo = timingPeerInfo
	}
	if evCh != nil {
		resp.EventPort = evCh.Port()
	}
	body, err := MarshalBinaryPlist(resp)
	if err != nil {
		return writeResp(500, "Internal Server Error", nil, nil)
	}
	s.logger.Debug("AirPlay 2 SETUP Phase 1",
		"timingProtocol", setup.TimingProtocol,
		"eventPort", resp.EventPort,
		"timingPort", resp.TimingPort,
	)
	return writeResp(200, "OK", [][2]string{
		{"Content-Type", "application/x-apple-binary-plist"},
		{"Session", "1"},
	}, body)
}

func (s *Server) handleSetupPhase2(st *connState, setup SetupRequest, writeResp func(int, string, [][2]string, []byte) bool) bool {
	// Phase 2 SETUP: instantiate audio stream (103 buffered or 96 realtime).
	streamReq := setup.Streams[0]
	if streamReq.Type != StreamTypeBuffered && streamReq.Type != StreamTypeRealtime {
		s.logger.Warn("unsupported AirPlay 2 stream type", "type", streamReq.Type)
		return writeResp(461, "Unsupported Transport", nil, nil)
	}

	if st.ownedSess == nil {
		s.claimSession(st, &activeSession{})
	}
	if s.cfg.AudioSessionFactory == nil {
		return writeResp(500, "Internal Server Error", nil, nil)
	}

	sharedKey := streamReq.SharedKey
	if len(sharedKey) == 0 && len(setup.SharedKey) > 0 {
		sharedKey = setup.SharedKey
	}

	audioSess, err := s.cfg.AudioSessionFactory(StreamConfig{
		Logger:          s.logger,
		LocalIP:         s.cfg.Host,
		PeerIP:          st.peerIP,
		Type:            streamReq.Type,
		AudioFormat:     streamReq.AudioFormat,
		CompressionType: streamReq.CompressionType,
		SamplesPerFrame: streamReq.SamplesPerFrame,
		SampleRate:      streamReq.SampleRate,
		SharedKey:       bytes.Clone(sharedKey),
		PeerCtrlPort:    streamReq.ControlPort,
		Codec:           s.cfg.Codec,
		Drift:           s.cfg.Drift,
		Flush:           s.cfg.Flush,
		Latencies:       s.cfg.Latencies,
		FFmpegPath:      s.cfg.FFmpegPath,
		PortBase:        s.cfg.PortBase,
		PortRange:       s.cfg.PortRange,
		OnPlay: func(httpPort uint16) {
			s.emit(Event{Type: EventPlay, HTTPPort: httpPort})
		},
	})
	if err != nil || audioSess == nil {
		s.logger.Error("failed to initialize audio session", "type", streamReq.Type, "err", err)
		return writeResp(500, "Internal Server Error", nil, nil)
	}

	st.ownedSess.setAudio(audioSess)

	dataPort, ctrlPort, httpPort := audioSess.Ports()
	streamResp := SetupStreamResponse{
		Type:        streamReq.Type,
		AudioFormat: streamReq.AudioFormat,
		DataPort:    dataPort,
	}
	if streamReq.Type == StreamTypeBuffered {
		bufSz := audioSess.AudioBufferSize()
		if bufSz == 0 {
			bufSz = DefaultAudioBufferSize
		}
		streamResp.AudioBufferSize = bufSz
	} else if streamReq.Type == StreamTypeRealtime {
		streamResp.ControlPort = ctrlPort
	}
	s.logger.Debug("AirPlay 2 SETUP Phase 2",
		"type", streamReq.Type,
		"ct", streamReq.CompressionType,
		"spf", streamReq.SamplesPerFrame,
		"sr", streamReq.SampleRate,
		"dataPort", dataPort,
		"ctrlPort", ctrlPort,
		"httpPort", httpPort,
		"shkLen", len(sharedKey),
	)

	body, err := MarshalBinaryPlist(SetupPhase2Response{
		Streams: []SetupStreamResponse{streamResp},
	})
	if err != nil {
		return writeResp(500, "Internal Server Error", nil, nil)
	}
	return writeResp(200, "OK", [][2]string{
		{"Content-Type", "application/x-apple-binary-plist"},
		{"Session", "1"},
	}, body)
}

func (s *Server) claimSession(st *connState, newSess *activeSession) {
	prevOwned := st.ownedSess
	st.ownedSess = newSess

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		newSess.close()
		return
	}
	prevActive := s.activeSession
	s.activeSession = newSess
	s.mu.Unlock()

	var preempted *activeSession
	if prevActive != nil && prevActive != newSess {
		preempted = prevActive
	} else if prevOwned != nil && prevOwned != newSess {
		preempted = prevOwned
	}
	if preempted != nil {
		hadAudio := preempted.getAudio() != nil
		preempted.close()
		if hadAudio {
			s.emit(Event{Type: EventStop})
		}
	}
}

func (s *Server) handleTeardown(st *connState, req *rtspRequest, writeResp func(int, string, [][2]string, []byte) bool) bool {
	if len(req.Body) > 0 {
		var td TeardownRequest
		if err := UnmarshalBinaryPlist(req.Body, &td); err == nil && len(td.Streams) > 0 {
			stoppedAny := false
			for _, ts := range td.Streams {
				if st.ownedSess.clearAudioIfType(ts.Type) {
					stoppedAny = true
				}
			}
			ok := writeResp(200, "OK", nil, nil)
			if stoppedAny {
				s.emit(Event{Type: EventFlush})
			}
			return ok
		}
	}

	owned := st.ownedSess
	st.ownedSess = nil
	if owned != nil {
		s.mu.Lock()
		if s.activeSession == owned {
			s.activeSession = nil
		}
		s.mu.Unlock()
		owned.close()
	}

	ok := writeResp(200, "OK", nil, nil)
	s.emit(Event{Type: EventStop})
	return ok
}

func (s *Server) handleSetParameter(req *rtspRequest) {
	ct := strings.ToLower(req.Headers["content-type"])
	if strings.HasPrefix(ct, "image/") {
		return
	}

	bodyStr := string(req.Body)
	if strings.Contains(strings.ToLower(bodyStr), "volume:") {
		if vol, ok := ParseVolumeDB(bodyStr); ok {
			s.SetCurrentVolume(vol)
			s.emit(Event{Type: EventVolume, Volume: vol})
		}
		return
	}

	if ct == "application/x-dmap-tagged" && len(req.Body) > 0 {
		meta := dmap.Parse(req.Body)
		s.emit(Event{Type: EventMetadata, Metadata: meta})
	}
}

func (s *Server) maybeAppendAppleResponse(st *connState, req *rtspRequest, hdrs [][2]string) [][2]string {
	ch := req.Headers["apple-challenge"]
	if ch == "" {
		return hdrs
	}
	var localIP4 net.IP
	if la, ok := st.rawConn.LocalAddr().(*net.TCPAddr); ok && la.IP != nil {
		localIP4 = la.IP.To4()
	}
	if localIP4 == nil && s.cfg.Host != nil {
		localIP4 = s.cfg.Host.To4()
	}
	if localIP4 == nil {
		return hdrs
	}
	resp, err := raop.SignAppleChallenge(ch, localIP4, s.cfg.MAC)
	if err != nil {
		s.logger.Warn("airplay2 Apple-Challenge sign failed", "err", err)
		return hdrs
	}
	s.logger.Debug("airplay2 signed Apple-Challenge", "localIP", localIP4.String())
	return append(hdrs, [2]string{"Apple-Response", resp})
}

func (s *Server) emit(ev Event) {
	if s.cfg.OnEvent != nil {
		s.cfg.OnEvent(ev)
	}
}

func requestPath(target string) string {
	if strings.HasPrefix(target, "/") {
		if i := strings.IndexByte(target, '?'); i >= 0 {
			return target[:i]
		}
		return target
	}
	if u, err := url.Parse(target); err == nil && u.Path != "" {
		return u.Path
	}
	return target
}

func listenInRange(host net.IP, base, rangeLen uint16) (net.Listener, uint16, error) {
	listenTCP := func(port string) (net.Listener, error) {
		if host != nil && host.IsLoopback() {
			return net.Listen("tcp4", net.JoinHostPort(host.String(), port))
		}
		return net.Listen("tcp", ":"+port)
	}

	if base == 0 {
		ln, err := listenTCP("0")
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
		ln, err := listenTCP(strconv.Itoa(p))
		if err == nil {
			return ln, uint16(p), nil
		}
		lastErr = err
	}
	return nil, 0, fmt.Errorf("failed to bind RTSP listener in %d:%d: %w", base, rangeLen, lastErr)
}
