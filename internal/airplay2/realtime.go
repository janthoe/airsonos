package airplay2

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"airsonos/internal/codec"
	"airsonos/internal/codec/alac"
	"airsonos/internal/config"
	"airsonos/internal/httpstream"
)

const (
	rtBufferFrames       = 2048
	rtMaxPacket          = 4096
	rtReorderGraceMs     = 20
	rtResendTimeoutMs    = 80
	rtMissingHoldMs      = 240
	rtMaxHoldFrames      = 128
	rtInitialPrebufferMs = 350
	rtWait               = 0
	rtPlay               = 1
)

type rtAudioFrame struct {
	ready      bool
	rtptime    uint32
	missedAt   uint32
	lastResend uint32
	resendSent bool
	data       []int16
	len        int
}

// RealtimeSession implements AirPlay 2 Type 96 realtime UDP audio reception with
// ChaCha20-Poly1305 decryption, modular 16-bit sequence ring buffering, 0x55 NACK
// retransmission, ALAC/PCM decoding, and HTTP pull streaming to Sonos.
type RealtimeSession struct {
	cfg        StreamConfig
	logger     *slog.Logger
	codecName  string
	blockSize  int
	sampleRate int
	frameSize  int

	udpData   *net.UDPConn
	udpCtrl   *net.UDPConn
	dataPort  uint16
	ctrlPort  uint16
	http      *httpstream.Stream
	decryptor *AudioDecryptor
	alacDec   *alac.Decoder

	startTime    time.Time
	nowMs        func() uint32
	onSendPacket func(addr *net.UDPAddr, pkt []byte)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wakeCh chan struct{}

	mu              sync.Mutex
	ab              [rtBufferFrames]rtAudioFrame
	silencePCM      []int16
	abWrite         uint16
	abRead          uint16
	firstSeqno      int32
	state           int
	pause           bool
	silence         bool
	httpReady       bool
	httpDelay       int
	httpFill        bool
	prebufferFrames int
	playNotified    bool
	hasAudio        bool
	firstAudioAt    uint32
	silenceCnt      int
	encoder         codec.StreamEncoder
	headerWritten   bool
	encodeBuf       bytes.Buffer
	decryptBuf      []byte

	statRx             uint64
	statDecryptFail    uint64
	statDecodeFail     uint64
	statDecoded        uint64
	statLateDrop       uint64
	statMissingSilence uint64
	statResendReq      uint64
	statResentRx       uint64
	loggedFirst        bool
	loggedDecryptErr   bool
	loggedDecodeErr    bool
}

type realtimePacketLog struct {
	first       bool
	firstLen    int
	hasDecrypt  bool
	decryptErr  string
	decryptLen  int
	decodeErr   string
	decodeLen   int
	stats       bool
	rx          uint64
	decFail     uint64
	decodeFail  uint64
	decoded     uint64
	lateDrop    uint64
	missSilence uint64
	nacks       uint64
	resent      uint64
}

// NewAudioSession constructs the AudioSession matching cfg.Type (103 buffered or 96 realtime).
func NewAudioSession(cfg StreamConfig) (AudioSession, error) {
	switch cfg.Type {
	case StreamTypeBuffered:
		return NewBufferedSession(cfg)
	case StreamTypeRealtime:
		return NewRealtimeSession(cfg)
	default:
		return nil, fmt.Errorf("airplay2: unsupported stream type %d", cfg.Type)
	}
}

// NewRealtimeSession initializes UDP sockets, ring buffer, ALAC/PCM decoder, and HTTP pull server.
func NewRealtimeSession(cfg StreamConfig) (*RealtimeSession, error) {
	return newRealtimeSession(cfg, true)
}

func newRealtimeSession(cfg StreamConfig, bindSockets bool) (*RealtimeSession, error) {
	codecName, blockSize, err := codec.ParseSpec(cfg.Codec)
	if err != nil {
		return nil, err
	}

	sampleRate := cfg.SampleRate
	if sampleRate <= 0 {
		sampleRate = defaultSampleRate
	}
	spf := cfg.SamplesPerFrame
	if spf <= 0 {
		spf = 352
	}

	var decryptor *AudioDecryptor
	if len(cfg.SharedKey) > 0 {
		decryptor, err = NewAudioDecryptor(cfg.SharedKey)
		if err != nil {
			return nil, err
		}
	}

	var alacDec *alac.Decoder
	switch cfg.CompressionType {
	case CompressionALAC, 0:
		alacDec, err = alac.NewDecoder([]int{96, spf, 0, 16, 40, 10, 14, 2, 255, 0, 0, sampleRate})
		if err != nil {
			return nil, err
		}
	case CompressionPCM:
		// Direct 16-bit interleaved stereo PCM pass-through.
	default:
		return nil, fmt.Errorf("airplay2: unsupported realtime compression type %d", cfg.CompressionType)
	}

	_, httpMs, httpFill, err := config.ParseLatency(cfg.Latencies)
	if err != nil {
		return nil, fmt.Errorf("parse latencies %q: %w", cfg.Latencies, err)
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	s := &RealtimeSession{
		cfg:        cfg,
		logger:     logger,
		codecName:  codecName,
		blockSize:  blockSize,
		sampleRate: sampleRate,
		frameSize:  spf,
		decryptor:  decryptor,
		alacDec:    alacDec,
		startTime:  start,
		ctx:        ctx,
		cancel:     cancel,
		wakeCh:     make(chan struct{}, 1),
		firstSeqno: -1,
		state:      rtWait,
		silence:    true,
		httpFill:   httpFill,
		silencePCM: make([]int16, spf*2),
		decryptBuf: make([]byte, rtMaxPacket),
	}
	s.nowMs = func() uint32 {
		return uint32(time.Since(s.startTime).Milliseconds())
	}
	s.prebufferFrames = max(1, (rtInitialPrebufferMs*sampleRate)/(1000*spf))
	if httpMs > 0 {
		s.httpDelay = (httpMs * sampleRate) / (1000 * spf)
	}
	for i := range s.ab {
		s.ab[i].data = make([]int16, spf*2)
	}

	if bindSockets {
		ip := cfg.LocalIP
		if ip == nil {
			ip = net.IPv4(127, 0, 0, 1)
		}
		s.udpData, s.dataPort, err = listenUDPPortRange(ip, cfg.PortBase, cfg.PortRange)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("airplay2: bind realtime data UDP: %w", err)
		}
		s.udpCtrl, s.ctrlPort, err = listenUDPPortRange(ip, cfg.PortBase, cfg.PortRange)
		if err != nil {
			_ = s.udpData.Close()
			cancel()
			return nil, fmt.Errorf("airplay2: bind realtime ctrl UDP: %w", err)
		}
		_ = s.udpData.SetReadBuffer(1 << 20)
		_ = s.udpCtrl.SetReadBuffer(256 << 10)
		enc, err := newStreamEncoder(s.codecName, s.blockSize)
		if err != nil {
			s.closeSockets()
			cancel()
			return nil, err
		}
		s.http, err = httpstream.New(ip, enc.MimeType(), s.logger, s.onFirstHTTPGET)
		if err != nil {
			s.closeSockets()
			cancel()
			return nil, err
		}

		s.wg.Add(3)
		go s.udpReadLoop(s.udpData)
		go s.udpReadLoop(s.udpCtrl)
		go s.drainLoop()
	}

	return s, nil
}

func (s *RealtimeSession) closeSockets() {
	if s.udpData != nil {
		_ = s.udpData.Close()
	}
	if s.udpCtrl != nil {
		_ = s.udpCtrl.Close()
	}
	if s.http != nil {
		s.http.Close()
	}
}

// Type returns StreamTypeRealtime (96).
func (s *RealtimeSession) Type() int { return StreamTypeRealtime }

// Ports returns the realtime UDP dataPort, UDP controlPort, and Sonos HTTP pull port.
func (s *RealtimeSession) Ports() (dataPort, controlPort, httpPort uint16) {
	var hp uint16
	if s.http != nil {
		hp = s.http.Port()
	}
	return s.dataPort, s.ctrlPort, hp
}

// AudioBufferSize returns 0 for realtime UDP streams.
func (s *RealtimeSession) AudioBufferSize() uint32 { return 0 }

// Record prepares the ring buffer for incoming realtime packets.
func (s *RealtimeSession) Record() {
	s.mu.Lock()
	s.firstSeqno = -1
	s.state = rtWait
	s.hasAudio = false
	s.firstAudioAt = 0
	s.mu.Unlock()
}

// SetRateAnchorTime updates pause/play rate for realtime playback.
func (s *RealtimeSession) SetRateAnchorTime(rate float64, _ uint32, _, _ uint64) {
	s.mu.Lock()
	s.pause = rate == 0
	s.mu.Unlock()
}

// Flush resets ring buffer or enters pause silence depending on silenceOnly.
func (s *RealtimeSession) Flush(seqno uint16, _ uint32, silenceOnly bool) bool {
	s.mu.Lock()
	s.firstSeqno = int32(seqno)
	flushed := true
	needResetHTTP := false

	if silenceOnly {
		s.pause = true
	} else if s.state == rtPlay {
		for i := range s.ab {
			s.ab[i].ready = false
			s.ab[i].missedAt = 0
			s.ab[i].resendSent = false
			s.ab[i].lastResend = 0
		}
		s.state = rtWait
		s.silence = true
		s.playNotified = false
		s.hasAudio = false
		s.firstAudioAt = 0
		s.httpReady = false
		s.abRead = s.abWrite + 1
		s.encoder = nil
		s.headerWritten = false
		needResetHTTP = s.http != nil
	} else {
		flushed = false
	}
	s.mu.Unlock()

	if needResetHTTP {
		s.http.ResetCache()
	}
	return flushed
}

// FlushBuffered delegates to Flush for realtime streams.
func (s *RealtimeSession) FlushBuffered(untilSeq uint16, untilTS uint32, silenceOnly bool) bool {
	return s.Flush(untilSeq, untilTS, silenceOnly)
}

// Close closes UDP sockets, waits for loops, and shuts down the HTTP stream.
func (s *RealtimeSession) Close() {
	if s == nil {
		return
	}
	s.cancel()
	s.closeSockets()
	s.wg.Wait()
}

func (s *RealtimeSession) wakeDrain() {
	if s.wakeCh == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *RealtimeSession) onFirstHTTPGET() {
	s.mu.Lock()
	s.httpReady = true
	totalBytes := uint64(0)
	if s.http != nil {
		totalBytes = s.http.TotalBytes()
	}
	// FLAC compresses digital silence into ~18-byte frames that do not fill
	// Sonos's byte-based HTTP prebuffer and would only prepend silent delay.
	if totalBytes == 0 && s.httpDelay > 0 && s.codecName != "flac" {
		bufFill := int(int16(s.abWrite - s.abRead + 1))
		if bufFill >= 0 && bufFill < s.httpDelay {
			s.silenceCnt = s.httpDelay - bufFill
		} else {
			s.silenceCnt = 0
		}
	} else {
		s.silenceCnt = 0
	}
	s.mu.Unlock()
	s.wakeDrain()
}

func (s *RealtimeSession) udpReadLoop(conn *net.UDPConn) {
	defer s.wg.Done()
	buf := make([]byte, rtMaxPacket)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			continue
		}
		if n > 0 {
			s.handleDataPacket(buf[:n])
		}
	}
}

func (s *RealtimeSession) handleDataPacket(pkt []byte) {
	if len(pkt) < 2 {
		return
	}
	ptype := pkt[1] & 0x7f
	switch ptype {
	case 0x56: // Retransmitted RTP audio (+4 byte header)
		if len(pkt) < 16 {
			return
		}
		seqno := binary.BigEndian.Uint16(pkt[6:8])
		rtptime := binary.BigEndian.Uint32(pkt[8:12])
		s.putPacket(seqno, rtptime, pkt[8:16], pkt[16:], true)
	case 0x60: // Primary RTP audio
		if len(pkt) < 12 {
			return
		}
		seqno := binary.BigEndian.Uint16(pkt[2:4])
		rtptime := binary.BigEndian.Uint32(pkt[4:8])
		s.putPacket(seqno, rtptime, pkt[4:12], pkt[12:], false)
	}
}

func (s *RealtimeSession) putPacket(seqno uint16, rtptime uint32, aad, payload []byte, isResent bool) {
	var (
		playPort    uint16
		triggerPlay bool
		decodedSlot bool
		logEv       realtimePacketLog
	)

	s.mu.Lock()
	now := s.nowMs()
	if isResent {
		s.statResentRx++
	}
	if s.firstSeqno != -1 {
		if seqOrder(seqno, uint16(s.firstSeqno)) {
			s.mu.Unlock()
			return
		}
		if !s.pause && s.state == rtPlay && !seqOrder(s.abRead, uint16(s.firstSeqno)) {
			s.firstSeqno = -1
		}
	}

	if s.state == rtWait {
		s.abWrite = seqno - 1
		s.abRead = s.abWrite + 1
		s.silence = true
		s.playNotified = false
		s.hasAudio = false
		s.firstAudioAt = 0
		s.headerWritten = false
		s.state = rtPlay
		s.firstSeqno = -1
		if enc, err := newStreamEncoder(s.codecName, s.blockSize); err == nil {
			s.encoder = enc
		}
	}

	var slot *rtAudioFrame
	if seqOrder(s.abWrite, seqno) {
		for i := s.abWrite + 1; seqOrder(i, seqno); i++ {
			f := &s.ab[i%rtBufferFrames]
			f.ready = false
			f.missedAt = now
			f.resendSent = false
			f.lastResend = 0
		}
		slot = &s.ab[seqno%rtBufferFrames]
		slot.ready = false
		slot.missedAt = now
		slot.resendSent = false
		slot.lastResend = 0
		s.abWrite = seqno
	} else if !seqOrder(seqno, s.abRead) {
		slot = &s.ab[seqno%rtBufferFrames]
	} else {
		s.statLateDrop++
	}

	if slot != nil && len(payload) > 0 && len(payload) <= rtMaxPacket {
		s.statRx++
		if !s.loggedFirst {
			s.loggedFirst = true
			logEv.first = true
			logEv.firstLen = len(payload)
			logEv.hasDecrypt = s.decryptor != nil
		}

		plain := payload
		decryptedOK := true
		if s.decryptor != nil {
			dec, err := s.decryptor.Decrypt(s.decryptBuf[:0], aad, payload)
			if err != nil {
				decryptedOK = false
				s.statDecryptFail++
				if !s.loggedDecryptErr {
					s.loggedDecryptErr = true
					logEv.decryptErr = err.Error()
					logEv.decryptLen = len(payload)
				}
			} else {
				s.decryptBuf = dec
				plain = dec
			}
		}

		if decryptedOK {
			outLen := 0
			var decErr error
			switch s.cfg.CompressionType {
			case CompressionPCM:
				nSamples := len(plain) / 2
				if nSamples <= len(slot.data) {
					outLen = decodePCM16LE(slot.data, plain)
				} else {
					decErr = fmt.Errorf("pcm frame exceeds slot (%d > %d)", nSamples, len(slot.data))
				}
			default:
				outLen, decErr = s.alacDec.DecodeFrame(plain, slot.data)
			}

			if decErr == nil && outLen > 0 {
				s.statDecoded++
				slot.len = outLen
				slot.ready = true
				slot.resendSent = false
				slot.rtptime = rtptime
				decodedSlot = true

				isSilence := s.silence && isAllZeroPCM(slot.data[:outLen])
				if isSilence && int16(s.abWrite-s.abRead) > 1 {
					s.ab[s.abRead%rtBufferFrames].ready = false
					s.abRead++
				}
				if s.state == rtPlay && s.silence && !isSilence {
					s.silence = false
					s.hasAudio = true
					s.firstAudioAt = now
				}
				if port, ok := s.maybeTriggerPlayLocked(now); ok {
					triggerPlay = true
					playPort = port
				}
			} else {
				s.statDecodeFail++
				if !s.loggedDecodeErr {
					s.loggedDecodeErr = true
					logEv.decodeLen = len(plain)
					if decErr != nil {
						logEv.decodeErr = decErr.Error()
					} else {
						logEv.decodeErr = "decoded 0 samples"
					}
				}
			}
		}

		if s.statRx%500 == 0 {
			logEv.stats = true
			logEv.rx = s.statRx
			logEv.decFail = s.statDecryptFail
			logEv.decodeFail = s.statDecodeFail
			logEv.decoded = s.statDecoded
			logEv.lateDrop = s.statLateDrop
			logEv.missSilence = s.statMissingSilence
			logEv.nacks = s.statResendReq
			logEv.resent = s.statResentRx
		}
	}
	s.mu.Unlock()

	s.logPacketEvents(logEv)
	if decodedSlot {
		s.wakeDrain()
	}
	if triggerPlay && s.cfg.OnPlay != nil {
		s.cfg.OnPlay(playPort)
	}
}

func (s *RealtimeSession) logPacketEvents(ev realtimePacketLog) {
	if ev.first {
		s.logger.Debug("airplay2 realtime first packet",
			"payloadLen", ev.firstLen,
			"hasDecryptor", ev.hasDecrypt,
			"ct", s.cfg.CompressionType,
		)
	}
	if ev.decryptErr != "" {
		s.logger.Debug("airplay2 realtime decrypt failed", "err", ev.decryptErr, "payloadLen", ev.decryptLen)
	}
	if ev.decodeErr != "" {
		s.logger.Debug("airplay2 realtime decode failed", "err", ev.decodeErr, "plainLen", ev.decodeLen)
	}
	if ev.stats {
		s.logger.Debug("airplay2 realtime stats",
			"rx", ev.rx,
			"decryptFail", ev.decFail,
			"decodeFail", ev.decodeFail,
			"decoded", ev.decoded,
			"lateDrop", ev.lateDrop,
			"missSilence", ev.missSilence,
			"nacks", ev.nacks,
			"resent", ev.resent,
		)
	}
}

func (s *RealtimeSession) maybeTriggerPlayLocked(now uint32) (uint16, bool) {
	if s.state != rtPlay || s.silence || s.playNotified || !s.hasAudio {
		return 0, false
	}
	bufFill := int(int16(s.abWrite - s.abRead + 1))
	if bufFill < s.prebufferFrames && now-s.firstAudioAt < rtInitialPrebufferMs {
		return 0, false
	}
	s.playNotified = true
	var playPort uint16
	if s.http != nil {
		playPort = s.http.Port()
	}
	return playPort, true
}

func (s *RealtimeSession) scanResendLocked(now uint32, bufFill int) {
	step := bufFill / 64
	if step < 1 {
		step = 1
	}
	var firstMissing uint16
	hasMissing := false
	for i := 0; i < bufFill && !seqOrder(s.abWrite, s.abRead+uint16(i)); i += step {
		seq := s.abRead + uint16(i)
		f := &s.ab[seq%rtBufferFrames]
		eligible := !f.ready && ((!f.resendSent && now-f.missedAt >= rtReorderGraceMs) || (f.resendSent && now-f.lastResend >= rtResendTimeoutMs))
		if hasMissing && !eligible {
			if !s.requestResendLocked(firstMissing, seq-1) {
				break
			}
			hasMissing = false
			i += step - 1
		} else if eligible {
			if !hasMissing {
				firstMissing = seq
				hasMissing = true
			}
			f.resendSent = true
			f.lastResend = now
		}
	}
	if hasMissing {
		_ = s.requestResendLocked(firstMissing, s.abWrite)
	}
}

func (s *RealtimeSession) checkPendingPlay() bool {
	s.mu.Lock()
	var (
		playPort    uint16
		triggerPlay bool
	)
	if s.state == rtPlay {
		now := s.nowMs()
		if !s.httpReady {
			bufFill := int(int16(s.abWrite - s.abRead + 1))
			if bufFill >= rtBufferFrames {
				s.abRead = s.abWrite - (rtBufferFrames - 64)
				bufFill = int(int16(s.abWrite - s.abRead + 1))
			}
			if bufFill > 0 {
				s.scanResendLocked(now, bufFill)
			}
		}
		playPort, triggerPlay = s.maybeTriggerPlayLocked(now)
	}
	s.mu.Unlock()

	if triggerPlay && s.cfg.OnPlay != nil {
		s.cfg.OnPlay(playPort)
	}
	return triggerPlay
}

func (s *RealtimeSession) getFrameLocked(now uint32) (pcm []int16, ok bool, paced bool) {
	if s.state != rtPlay {
		return nil, false, false
	}
	if s.silenceCnt > 0 {
		s.silenceCnt--
		return s.silencePCM, true, false
	}
	if s.pause {
		return s.silencePCM, true, true
	}

	bufFill := int(int16(s.abWrite - s.abRead + 1))
	if bufFill >= rtBufferFrames {
		s.abRead = s.abWrite - (rtBufferFrames - 64)
		bufFill = int(int16(s.abWrite - s.abRead + 1))
	}

	curFrame := &s.ab[s.abRead%rtBufferFrames]

	if bufFill > 0 {
		s.scanResendLocked(now, bufFill)
	}

	if bufFill <= 0 && !s.httpFill {
		return nil, false, false
	}

	if bufFill <= 0 {
		return s.silencePCM, true, true
	}
	if !curFrame.ready {
		if bufFill < rtMaxHoldFrames && now-curFrame.missedAt < rtMissingHoldMs {
			return nil, false, false
		}
		s.statMissingSilence++
		clear(curFrame.data[:s.frameSize*2])
		pcm = curFrame.data[:s.frameSize*2]
	} else {
		pcm = curFrame.data[:curFrame.len]
		curFrame.ready = false
	}
	s.abRead++
	return pcm, true, false
}

func (s *RealtimeSession) drainStep(frameDur time.Duration) ([]byte, time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.httpReady {
		return nil, frameDur, false
	}
	pcm, ok, paced := s.getFrameLocked(s.nowMs())
	if !ok {
		return nil, frameDur, false
	}
	if s.encoder == nil {
		if enc, err := newStreamEncoder(s.codecName, s.blockSize); err == nil {
			s.encoder = enc
		}
	}
	if s.encoder == nil {
		return nil, frameDur, false
	}
	s.encodeBuf.Reset()
	if !s.headerWritten {
		_ = s.encoder.WriteHeader(&s.encodeBuf)
		s.headerWritten = true
	}
	_ = s.encoder.Encode(pcm, &s.encodeBuf)
	encoded := append([]byte(nil), s.encodeBuf.Bytes()...)
	if paced {
		return encoded, frameDur, true
	}
	return encoded, 0, true
}

func (s *RealtimeSession) drainOnce() ([]byte, bool) {
	encoded, _, ok := s.drainStep(0)
	return encoded, ok
}

func (s *RealtimeSession) drainLoop() {
	defer s.wg.Done()
	frameDur := time.Duration(s.frameSize) * time.Second / time.Duration(s.sampleRate)
	if frameDur < 5*time.Millisecond {
		frameDur = 5 * time.Millisecond
	}

	for {
		if s.ctx.Err() != nil {
			return
		}
		s.checkPendingPlay()
		encoded, waitDur, _ := s.drainStep(frameDur)
		if len(encoded) > 0 && s.http != nil {
			_, _ = s.http.Write(encoded)
		}
		if waitDur <= 0 {
			continue
		}
		t := time.NewTimer(waitDur)
		select {
		case <-s.ctx.Done():
			t.Stop()
			return
		case <-s.wakeCh:
			t.Stop()
		case <-t.C:
		}
	}
}

func (s *RealtimeSession) requestResendLocked(first, last uint16) bool {
	if seqOrder(last, first) || uint16(last-first) > rtBufferFrames/2 {
		return false
	}
	var dst *net.UDPAddr
	if s.cfg.PeerIP != nil && s.cfg.PeerCtrlPort != 0 {
		dst = &net.UDPAddr{IP: s.cfg.PeerIP, Port: int(s.cfg.PeerCtrlPort)}
	}
	if dst == nil && s.onSendPacket == nil {
		return true
	}
	s.statResendReq++
	pkt := make([]byte, 8)
	pkt[0] = 0x80
	pkt[1] = 0x55 | 0x80
	binary.BigEndian.PutUint16(pkt[2:4], 1)
	binary.BigEndian.PutUint16(pkt[4:6], first)
	binary.BigEndian.PutUint16(pkt[6:8], last-first+1)
	if s.onSendPacket != nil {
		s.onSendPacket(dst, pkt)
	}
	if s.udpCtrl != nil && dst != nil {
		_, _ = s.udpCtrl.WriteToUDP(pkt, dst)
	}
	return true
}

func seqOrder(a, b uint16) bool {
	return int16(b-a) > 0
}
