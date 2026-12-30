package airplay2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"airsonos/internal/codec"
	"airsonos/internal/codec/alac"
	"airsonos/internal/codec/ffmpeg"
	"airsonos/internal/codec/flac"
	"airsonos/internal/codec/wav"
	"airsonos/internal/httpstream"
)

const (
	maxBufferedPackets   = 512
	defaultSampleRate    = 44100
	initialBufferedBurst = 1500 * time.Millisecond
)

type bufferedPacket struct {
	seqno   uint16
	rtptime uint32
	payload []byte
}

// BufferedSession implements AirPlay 2 Type 103 buffered TCP audio reception,
// ChaCha20-Poly1305 decryption, bounded jitter queuing, 44.1 kHz pacing,
// AAC-LC (ffmpeg) / ALAC / PCM decoding, and HTTP pull streaming to Sonos.
type BufferedSession struct {
	cfg        StreamConfig
	logger     *slog.Logger
	codecName  string
	blockSize  int
	sampleRate int
	spf        int

	ln        net.Listener
	dataPort  uint16
	http      *httpstream.Stream
	decryptor *AudioDecryptor
	alacDec   *alac.Decoder
	aacDec    *ffmpeg.AACDecoder

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	flushMu sync.Mutex

	mu             sync.Mutex
	notEmpty       *sync.Cond
	notFull        *sync.Cond
	encodeDone     *sync.Cond
	queue          []bufferedPacket
	rate           float64
	streamGen      uint64
	playNotified   bool
	flushing       bool
	inEncode       bool
	resetPace      bool
	closed         bool
	activeDataConn net.Conn

	encMu         sync.Mutex
	encoder       codec.StreamEncoder
	headerWritten bool
	encodeBuf     bytes.Buffer
}

// NewBufferedSession binds the TCP audio listener and HTTP pull stream for Type 103 buffered playback.
func NewBufferedSession(cfg StreamConfig) (*BufferedSession, error) {
	return newBufferedSession(cfg, true)
}

func newBufferedSession(cfg StreamConfig, bindNetwork bool) (*BufferedSession, error) {
	codecName, blockSize, err := codec.ParseSpec(cfg.Codec)
	if err != nil {
		return nil, err
	}

	sampleRate := cfg.SampleRate
	if sampleRate <= 0 {
		sampleRate = defaultSampleRate
	}
	isAAC := cfg.CompressionType == CompressionAAC || cfg.CompressionType == CompressionAACLC ||
		(cfg.CompressionType == 0 && (cfg.AudioFormat&(0x400000|0x800000)) != 0)
	spf := cfg.SamplesPerFrame
	if spf <= 0 {
		if isAAC {
			spf = 1024
		} else {
			spf = 352
		}
	}

	var decryptor *AudioDecryptor
	if len(cfg.SharedKey) > 0 {
		decryptor, err = NewAudioDecryptor(cfg.SharedKey)
		if err != nil {
			return nil, err
		}
	}

	var (
		alacDec *alac.Decoder
		aacDec  *ffmpeg.AACDecoder
	)
	switch {
	case isAAC:
		aacDec, err = ffmpeg.NewAACDecoder(cfg.FFmpegPath, sampleRate, 2, nil)
		if err != nil {
			return nil, err
		}
	case cfg.CompressionType == CompressionALAC || cfg.CompressionType == 0:
		alacDec, err = alac.NewDecoder([]int{96, spf, 0, 16, 40, 10, 14, 2, 255, 0, 0, sampleRate})
		if err != nil {
			return nil, err
		}
	case cfg.CompressionType == CompressionPCM:
		// Direct 16-bit interleaved stereo PCM pass-through.
	default:
		return nil, fmt.Errorf("airplay2: unsupported buffered compression type %d", cfg.CompressionType)
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &BufferedSession{
		cfg:        cfg,
		logger:     logger,
		codecName:  codecName,
		blockSize:  blockSize,
		sampleRate: sampleRate,
		spf:        spf,
		decryptor:  decryptor,
		alacDec:    alacDec,
		aacDec:     aacDec,
		ctx:        ctx,
		cancel:     cancel,
	}
	s.notEmpty = sync.NewCond(&s.mu)
	s.notFull = sync.NewCond(&s.mu)
	s.encodeDone = sync.NewCond(&s.mu)

	enc, err := newStreamEncoder(s.codecName, s.blockSize)
	if err != nil {
		if aacDec != nil {
			aacDec.Close()
		}
		cancel()
		return nil, err
	}
	s.encoder = enc

	if bindNetwork {
		ip := cfg.LocalIP
		if ip == nil {
			ip = net.IPv4(127, 0, 0, 1)
		}
		ln, port, err := listenInRange(ip, cfg.PortBase, cfg.PortRange)
		if err != nil {
			if aacDec != nil {
				aacDec.Close()
			}
			cancel()
			return nil, fmt.Errorf("airplay2: bind buffered TCP: %w", err)
		}
		s.ln = ln
		s.dataPort = port

		s.http, err = httpstream.New(ip, enc.MimeType(), s.logger, nil)
		if err != nil {
			_ = ln.Close()
			if aacDec != nil {
				aacDec.Close()
			}
			cancel()
			return nil, err
		}

		s.wg.Add(1)
		go s.acceptLoop()
	}

	if s.aacDec != nil {
		s.wg.Add(2)
		go s.aacFeedLoop()
		go s.aacDrainLoop()
	} else {
		s.wg.Add(1)
		go s.directDrainLoop()
	}

	return s, nil
}

func newStreamEncoder(codecName string, blockSize int) (codec.StreamEncoder, error) {
	if codecName == "wav" {
		return wav.New(), nil
	}
	return flac.New(blockSize)
}

func decodePCM16LE(dst []int16, src []byte) int {
	n := len(src) / 2
	for i := 0; i < n; i++ {
		dst[i] = int16(binary.LittleEndian.Uint16(src[i*2 : i*2+2]))
	}
	return n
}

// Type returns StreamTypeBuffered (103).
func (s *BufferedSession) Type() int { return StreamTypeBuffered }

// Ports returns the buffered TCP dataPort, controlPort (0), and Sonos HTTP pull port.
func (s *BufferedSession) Ports() (dataPort, controlPort, httpPort uint16) {
	var hp uint16
	if s.http != nil {
		hp = s.http.Port()
	}
	return s.dataPort, 0, hp
}

// AudioBufferSize returns the advertised buffered TCP buffer size.
func (s *BufferedSession) AudioBufferSize() uint32 {
	return DefaultAudioBufferSize
}

// Record marks the session ready to play and starts pacing if rate is still 0.
func (s *BufferedSession) Record() {
	s.mu.Lock()
	paused := s.rate == 0
	s.mu.Unlock()
	if paused {
		s.SetRateAnchorTime(1, 0, 0, 0)
	}
}

// SetRateAnchorTime updates playback rate (0 = paused, >0 = playing) and wakes the pacer.
// When resuming after a pause in flush mode with an already-notified stream, it holds flushing
// across decoder reset, encoder/header reset, and HTTP cache reset so Sonos reconnects cleanly
// without dropping resume frames.
func (s *BufferedSession) SetRateAnchorTime(rate float64, _ uint32, _, _ uint64) {
	if rate == 0 {
		s.mu.Lock()
		s.rate = 0
		s.resetPace = true
		s.notEmpty.Broadcast()
		s.mu.Unlock()
		return
	}

	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	needReinit := s.rate == 0 && s.playNotified && s.cfg.Flush && s.http != nil
	if !needReinit {
		s.rate = rate
		s.notEmpty.Broadcast()
		s.mu.Unlock()
		return
	}
	// Keep s.rate paused and s.flushing set atomically until reset completes so no
	// resume packets can be popped and wiped by ResetCache.
	s.rate = 0
	s.flushing = true
	s.streamGen++
	s.mu.Unlock()

	if s.aacDec != nil {
		_ = s.aacDec.Reset()
	}

	s.mu.Lock()
	for s.inEncode && !s.closed {
		s.encodeDone.Wait()
	}
	if s.closed {
		s.flushing = false
		s.notEmpty.Broadcast()
		s.notFull.Broadcast()
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	s.encMu.Lock()
	s.headerWritten = false
	if enc, err := newStreamEncoder(s.codecName, s.blockSize); err == nil {
		s.encoder = enc
	}
	s.encMu.Unlock()

	s.http.ResetCache()

	s.mu.Lock()
	if !s.closed {
		s.playNotified = false
		s.streamGen++
		s.rate = rate
	}
	s.flushing = false
	s.notEmpty.Broadcast()
	s.notFull.Broadcast()
	s.mu.Unlock()
}

// Flush delegates RTSP FLUSH to FlushBuffered.
func (s *BufferedSession) Flush(seqno uint16, _ uint32, silenceOnly bool) bool {
	return s.FlushBuffered(seqno, 0, silenceOnly)
}

// FlushBuffered drops queued packets earlier than untilSeq (wrap-safe), resets the
// AAC decoder subprocess cleanly outside locks, and resets the HTTP stream cache when !silenceOnly.
func (s *BufferedSession) FlushBuffered(untilSeq uint16, _ uint32, silenceOnly bool) bool {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	kept := s.queue[:0]
	for _, pkt := range s.queue {
		if int16(pkt.seqno-untilSeq) >= 0 {
			kept = append(kept, pkt)
		}
	}
	s.queue = kept
	s.flushing = true
	if !silenceOnly {
		s.streamGen++
	}
	s.notFull.Broadcast()
	s.mu.Unlock()

	if s.aacDec != nil {
		_ = s.aacDec.Reset()
	}

	s.mu.Lock()
	for s.inEncode && !s.closed {
		s.encodeDone.Wait()
	}
	if s.closed {
		s.flushing = false
		s.notEmpty.Broadcast()
		s.notFull.Broadcast()
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()

	if !silenceOnly {
		s.encMu.Lock()
		s.headerWritten = false
		if enc, err := newStreamEncoder(s.codecName, s.blockSize); err == nil {
			s.encoder = enc
		}
		s.encMu.Unlock()
		if s.http != nil {
			s.http.ResetCache()
		}
	}

	s.mu.Lock()
	if s.closed {
		s.flushing = false
		s.notEmpty.Broadcast()
		s.notFull.Broadcast()
		s.mu.Unlock()
		return false
	}
	if !silenceOnly {
		s.playNotified = false
	}
	s.flushing = false
	s.notEmpty.Broadcast()
	s.notFull.Broadcast()
	s.mu.Unlock()
	return true
}

// Close stops the listener, active data connection, pacer goroutines, ffmpeg subprocess, and HTTP stream.
func (s *BufferedSession) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	ln := s.ln
	conn := s.activeDataConn
	s.activeDataConn = nil
	s.notEmpty.Broadcast()
	s.notFull.Broadcast()
	s.encodeDone.Broadcast()
	s.mu.Unlock()

	s.cancel()
	if ln != nil {
		_ = ln.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
	if s.aacDec != nil {
		s.aacDec.Close()
	}
	s.wg.Wait()
	if s.http != nil {
		s.http.Close()
	}
}

func (s *BufferedSession) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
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
		s.serveDataConn(conn)
	}
}

// serveDataConn reads 2-byte big-endian framed AirPlay 2 buffered audio blocks from conn.
func (s *BufferedSession) serveDataConn(conn net.Conn) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	prev := s.activeDataConn
	s.activeDataConn = conn
	s.mu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}

	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		if s.activeDataConn == conn {
			s.activeDataConn = nil
		}
		s.mu.Unlock()
	}()

	s.logger.Debug("airplay2 buffered TCP connected", "peer", conn.RemoteAddr())

	var lenBuf [2]byte
	var frameBuf []byte
	var decryptBuf []byte
	loggedFirst := false

	for {
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return
		}
		blockLen := int(binary.BigEndian.Uint16(lenBuf[:]))
		if blockLen < 14 {
			return
		}
		payloadLen := blockLen - 2
		if cap(frameBuf) < payloadLen {
			frameBuf = make([]byte, payloadLen)
		} else {
			frameBuf = frameBuf[:payloadLen]
		}
		if _, err := io.ReadFull(conn, frameBuf); err != nil {
			return
		}

		hdr := frameBuf[:12]
		seqno := binary.BigEndian.Uint16(hdr[2:4])
		rtptime := binary.BigEndian.Uint32(hdr[4:8])
		ssrc := binary.BigEndian.Uint32(hdr[8:12])
		aad := hdr[4:12]
		encAudio := frameBuf[12:]

		plain := encAudio
		if s.decryptor != nil {
			var err error
			decryptBuf, err = s.decryptor.Decrypt(decryptBuf[:0], aad, encAudio)
			if err != nil {
				s.logger.Debug("buffered audio decrypt failed", "seqno", seqno, "err", err)
				continue
			}
			plain = decryptBuf
		}
		if !loggedFirst {
			loggedFirst = true
			s.logger.Debug("airplay2 buffered first packet", "seqno", seqno, "rtptime", rtptime, "ssrc", ssrc, "plainLen", len(plain))
		}

		if !s.enqueuePacket(seqno, rtptime, plain) {
			return
		}
	}
}

func (s *BufferedSession) enqueuePacket(seqno uint16, rtptime uint32, payload []byte) bool {
	pkt := bufferedPacket{
		seqno:   seqno,
		rtptime: rtptime,
		payload: bytes.Clone(payload),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.queue) >= maxBufferedPackets && !s.closed {
		s.notFull.Wait()
	}
	if s.closed {
		return false
	}
	s.queue = append(s.queue, pkt)
	s.notEmpty.Signal()
	return true
}

func (s *BufferedSession) popPacket() (bufferedPacket, uint64, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.closed && (s.flushing || s.rate == 0 || len(s.queue) == 0) {
		s.notEmpty.Wait()
	}
	if s.closed {
		return bufferedPacket{}, 0, false, false
	}
	pkt := s.queue[0]
	copy(s.queue, s.queue[1:])
	s.queue[len(s.queue)-1] = bufferedPacket{}
	s.queue = s.queue[:len(s.queue)-1]
	gen := s.streamGen
	resetPace := s.resetPace
	s.resetPace = false
	s.notFull.Signal()
	return pkt, gen, resetPace, true
}

func (s *BufferedSession) frameDuration() time.Duration {
	return time.Duration(s.spf) * time.Second / time.Duration(s.sampleRate)
}

func (s *BufferedSession) paceFrame(nextPace time.Time, frameDur time.Duration) (time.Time, bool) {
	now := time.Now()
	if nextPace.IsZero() {
		nextPace = now.Add(frameDur)
	} else if now.Sub(nextPace) > initialBufferedBurst {
		nextPace = now.Add(-initialBufferedBurst + frameDur)
	} else {
		nextPace = nextPace.Add(frameDur)
	}
	if wait := time.Until(nextPace); wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			t.Stop()
			return nextPace, false
		case <-t.C:
		}
	}
	return nextPace, true
}

func (s *BufferedSession) aacFeedLoop() {
	defer s.wg.Done()
	frameDur := s.frameDuration()
	var (
		nextPace time.Time
		burstRem time.Duration
		lastGen  uint64
		genInit  bool
	)

	for {
		pkt, gen, resetPace, ok := s.popPacket()
		if !ok {
			return
		}
		if !genInit || gen != lastGen {
			genInit = true
			lastGen = gen
			burstRem = initialBufferedBurst
			nextPace = time.Time{}
		} else if resetPace {
			nextPace = time.Time{}
		}
		if err := s.aacDec.WriteFrame(pkt.payload); err != nil {
			if errors.Is(err, ffmpeg.ErrDecoderClosed) {
				return
			}
			if errors.Is(err, ffmpeg.ErrDecoderReset) {
				nextPace = time.Time{}
				continue
			}
			s.logger.Debug("ffmpeg write AAC frame failed", "err", err)
			continue
		}

		if burstRem > 0 {
			burstRem -= frameDur
			continue
		}
		if nextPace, ok = s.paceFrame(nextPace, frameDur); !ok {
			return
		}
	}
}

func (s *BufferedSession) aacDrainLoop() {
	defer s.wg.Done()
	for pcm := range s.aacDec.PCMChan() {
		if s.ctx.Err() != nil {
			return
		}
		s.encodeAndWritePCM(pcm)
	}
}

func (s *BufferedSession) directDrainLoop() {
	defer s.wg.Done()
	frameDur := s.frameDuration()
	pcmBuf := make([]int16, s.spf*2)
	var (
		nextPace time.Time
		burstRem time.Duration
		lastGen  uint64
		genInit  bool
	)

	for {
		pkt, gen, resetPace, ok := s.popPacket()
		if !ok {
			return
		}
		if !genInit || gen != lastGen {
			genInit = true
			lastGen = gen
			burstRem = initialBufferedBurst
			nextPace = time.Time{}
		} else if resetPace {
			nextPace = time.Time{}
		}

		var pcm []int16
		switch s.cfg.CompressionType {
		case CompressionPCM:
			nSamples := len(pkt.payload) / 2
			if cap(pcmBuf) < nSamples {
				pcmBuf = make([]int16, nSamples)
			} else {
				pcmBuf = pcmBuf[:nSamples]
			}
			decodePCM16LE(pcmBuf, pkt.payload)
			pcm = pcmBuf
		default:
			if s.alacDec == nil {
				continue
			}
			n, err := s.alacDec.DecodeFrame(pkt.payload, pcmBuf)
			if err != nil {
				s.logger.Debug("buffered ALAC decode failed", "seqno", pkt.seqno, "err", err)
				continue
			}
			pcm = pcmBuf[:n]
		}

		s.encodeAndWritePCM(pcm)

		if burstRem > 0 {
			burstRem -= frameDur
			continue
		}
		if nextPace, ok = s.paceFrame(nextPace, frameDur); !ok {
			return
		}
	}
}

func (s *BufferedSession) encodeAndWritePCM(pcm []int16) {
	if len(pcm) == 0 {
		return
	}

	silent := isAllZeroPCM(pcm)

	var (
		triggerPlay bool
		playPort    uint16
	)
	s.mu.Lock()
	if s.closed || s.flushing {
		s.mu.Unlock()
		return
	}
	if !s.playNotified && !silent {
		s.playNotified = true
		triggerPlay = true
		if s.http != nil {
			playPort = s.http.Port()
		}
	} else if !s.playNotified && silent {
		// Skip leading digital silence before stream start (matches RAOP semantics).
		s.mu.Unlock()
		return
	}
	s.inEncode = true
	gen := s.streamGen
	s.mu.Unlock()

	s.encMu.Lock()
	s.encodeBuf.Reset()
	if s.encoder != nil {
		if !s.headerWritten {
			_ = s.encoder.WriteHeader(&s.encodeBuf)
			s.headerWritten = true
		}
		_ = s.encoder.Encode(pcm, &s.encodeBuf)
	}
	encoded := append([]byte(nil), s.encodeBuf.Bytes()...)
	s.encMu.Unlock()

	if len(encoded) > 0 && s.http != nil {
		_, _ = s.http.Write(encoded)
	}

	s.mu.Lock()
	s.inEncode = false
	if s.closed || s.flushing || s.streamGen != gen {
		triggerPlay = false
	}
	s.encodeDone.Broadcast()
	s.mu.Unlock()

	if triggerPlay {
		s.logger.Debug("airplay2 buffered triggering Sonos play", "httpPort", playPort, "pcmSamples", len(pcm))
		if s.cfg.OnPlay != nil {
			s.cfg.OnPlay(playPort)
		}
	}
}

func isAllZeroPCM(pcm []int16) bool {
	for _, v := range pcm {
		if v != 0 {
			return false
		}
	}
	return true
}
