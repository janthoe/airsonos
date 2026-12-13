package raop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"airsonos/internal/codec"
	"airsonos/internal/codec/alac"
	"airsonos/internal/codec/flac"
	"airsonos/internal/codec/wav"
	"airsonos/internal/config"
	"airsonos/internal/httpstream"
)

const (
	bufferFrames    = 2048
	maxRTPPacket    = 2048
	resendTimeoutMs = 150
	gapThresholdMs  = 8
	gapCountLimit   = 20

	rtpSyncFlag uint8 = 0x01
	ntpSyncFlag uint8 = 0x02

	rtpWait   = 0
	rtpStream = 1
	rtpPlay   = 2
)

type audioFrame struct {
	ready      bool
	missed     bool
	rtptime    uint32
	lastResend uint32
	data       []int16
	len        int
}

type streamer struct {
	setup     StreamSetup
	logger    *slog.Logger
	codecName string
	blockSize int
	alacDec   *alac.Decoder
	frameSize int

	udpData    *net.UDPConn
	udpCtrl    *net.UDPConn
	udpTiming  *net.UDPConn
	audioPort  uint16
	ctrlPort   uint16
	timingPort uint16
	http       *httpstream.Stream

	startTime time.Time
	nowMs     func() uint32
	// Optional hook used in unit tests to capture outgoing UDP control/timing packets.
	onSendPacket func(sockIdx int, addr *net.UDPAddr, pkt []byte)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu sync.Mutex

	ab         [bufferFrames]audioFrame
	silencePCM []int16
	abWrite    uint16
	abRead     uint16
	firstSeqno int32
	state      int
	pause      bool
	silence    bool
	silenceCnt int
	skip       int

	rtpLatency uint32 // samples
	httpDelay  int    // frames
	httpFill   bool
	httpReady  bool

	synchro struct {
		rtp    uint32
		time   uint32
		status uint8
		first  bool
	}

	timing struct {
		local    uint32
		remote   uint64
		count    int
		gapSum   int64
		gapCount int
	}

	encoder       codec.StreamEncoder
	headerWritten bool
	encodeBuf     bytes.Buffer
	decryptBuf    []byte

	inFrames     uint32
	outFrames    uint32
	resentFrames uint32
	silentFrames uint32
	filledFrames uint32
}

// NewStreamSession initializes the UDP RTP receivers, jitter ring buffer, ALAC decoder,
// stream encoder, and HTTP audio server for an AirPlay 1 RTSP SETUP session.
func NewStreamSession(setup StreamSetup) (StreamSession, error) {
	s, err := newStreamer(setup, true)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func newStreamer(setup StreamSetup, bindSockets bool) (*streamer, error) {
	codecName, blockSize, err := codec.ParseSpec(setup.Codec)
	if err != nil {
		return nil, err
	}
	alacDec, err := alac.NewDecoder(setup.FMTP)
	if err != nil {
		return nil, err
	}
	frameSize := alacDec.MaxSamplesPerFrame()

	rtpMs, httpMs, httpFill, err := config.ParseLatency(setup.Latencies)
	if err != nil {
		return nil, fmt.Errorf("parse latencies %q: %w", setup.Latencies, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	s := &streamer{
		setup:      setup,
		logger:     slog.Default(),
		codecName:  codecName,
		blockSize:  blockSize,
		alacDec:    alacDec,
		frameSize:  frameSize,
		startTime:  start,
		ctx:        ctx,
		cancel:     cancel,
		firstSeqno: -1,
		state:      rtpWait,
		silence:    true,
		httpFill:   httpFill,
		silencePCM: make([]int16, frameSize*2),
		decryptBuf: make([]byte, maxRTPPacket),
	}
	s.nowMs = func() uint32 {
		return uint32(time.Since(s.startTime).Milliseconds())
	}
	if rtpMs > 0 {
		s.rtpLatency = uint32((int64(rtpMs) * 44100) / 1000)
	}
	if httpMs > 0 {
		s.httpDelay = (httpMs * 44100) / (1000 * frameSize)
	}

	for i := range s.ab {
		s.ab[i].data = make([]int16, frameSize*2)
	}

	if bindSockets {
		s.udpData, s.audioPort, err = listenUDPPortRange(setup.LocalIP, setup.PortBase, setup.PortRange)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("bind audio UDP: %w", err)
		}
		s.udpCtrl, s.ctrlPort, err = listenUDPPortRange(setup.LocalIP, setup.PortBase, setup.PortRange)
		if err != nil {
			_ = s.udpData.Close()
			cancel()
			return nil, fmt.Errorf("bind control UDP: %w", err)
		}
		s.udpTiming, s.timingPort, err = listenUDPPortRange(setup.LocalIP, setup.PortBase, setup.PortRange)
		if err != nil {
			_ = s.udpData.Close()
			_ = s.udpCtrl.Close()
			cancel()
			return nil, fmt.Errorf("bind timing UDP: %w", err)
		}

		enc, err := s.newEncoder()
		if err != nil {
			s.closeSockets()
			cancel()
			return nil, err
		}
		s.http, err = httpstream.New(setup.LocalIP, enc.MimeType(), s.logger, s.onFirstHTTPGET)
		if err != nil {
			s.closeSockets()
			cancel()
			return nil, err
		}

		s.wg.Add(4)
		go s.udpReadLoop(0, s.udpData)
		go s.udpReadLoop(1, s.udpCtrl)
		go s.udpReadLoop(2, s.udpTiming)
		go s.drainLoop()
	}

	return s, nil
}

func (s *streamer) newEncoder() (codec.StreamEncoder, error) {
	if s.codecName == "wav" {
		return wav.New(), nil
	}
	return flac.New(s.blockSize)
}

func (s *streamer) closeSockets() {
	if s.udpData != nil {
		_ = s.udpData.Close()
	}
	if s.udpCtrl != nil {
		_ = s.udpCtrl.Close()
	}
	if s.udpTiming != nil {
		_ = s.udpTiming.Close()
	}
	if s.http != nil {
		s.http.Close()
	}
}

func (s *streamer) Ports() (ctrlPort, timingPort, audioPort, httpPort uint16) {
	var hp uint16
	if s.http != nil {
		hp = s.http.Port()
	}
	return s.ctrlPort, s.timingPort, s.audioPort, hp
}

func (s *streamer) Record(seqno uint16, rtptime uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seqno != 0 || rtptime != 0 {
		s.firstSeqno = int32(seqno)
	} else {
		s.firstSeqno = -1
	}
	s.state = rtpWait
}

func (s *streamer) Flush(seqno uint16, rtptime uint32, silenceOnly bool) bool {
	s.mu.Lock()
	s.firstSeqno = int32(seqno)
	flushed := true
	needResetHTTP := false

	if silenceOnly {
		s.pause = true
	} else if s.state == rtpPlay {
		for i := range s.ab {
			s.ab[i].ready = false
			s.ab[i].missed = false
		}
		s.state = rtpWait
		s.synchro.first = false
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

func (s *streamer) Close() {
	s.cancel()
	s.closeSockets()
	s.wg.Wait()
}

func (s *streamer) onFirstHTTPGET() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpReady = true
	if s.http != nil && s.http.TotalBytes() == 0 {
		bufFill := int(int16(s.abWrite - s.abRead + 1))
		if bufFill >= 0 && s.httpDelay > 0 {
			delay := s.httpDelay
			if bufFill < delay {
				s.silenceCnt = delay - bufFill
			} else {
				s.silenceCnt = 0
			}
		} else {
			s.silenceCnt = 0
		}
	}
}

func (s *streamer) udpReadLoop(idx int, conn *net.UDPConn) {
	defer s.wg.Done()
	buf := make([]byte, maxRTPPacket)
	for {
		n, peer, err := conn.ReadFromUDP(buf)
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		s.handleUDPPacket(idx, buf[:n], peer)
	}
}

func (s *streamer) handleUDPPacket(sockIdx int, pkt []byte, peer *net.UDPAddr) {
	if len(pkt) < 4 {
		return
	}
	ptype := pkt[1] &^ 0x80

	if ptype == 0x56 {
		// Resent audio wraps the original RTP audio packet after 4 bytes.
		if len(pkt) < 4 {
			return
		}
		pkt = pkt[4:]
		if len(pkt) < 4 {
			return
		}
		s.mu.Lock()
		s.resentFrames++
		s.mu.Unlock()
		ptype = 0x60
	}

	switch ptype {
	case 0x60:
		if len(pkt) < 12 {
			return
		}
		seqno := binary.BigEndian.Uint16(pkt[2:4])
		rtptime := binary.BigEndian.Uint32(pkt[4:8])
		s.putPacket(seqno, rtptime, pkt[12:])

	case 0x54:
		if len(pkt) < 20 {
			return
		}
		rtpNowLatency := binary.BigEndian.Uint32(pkt[4:8])
		rtpRemoteNTP := (uint64(binary.BigEndian.Uint32(pkt[8:12])) << 32) | uint64(binary.BigEndian.Uint32(pkt[12:16]))
		rtpNow := binary.BigEndian.Uint32(pkt[16:20])

		s.mu.Lock()
		if s.rtpLatency == 0 {
			s.rtpLatency = rtpNow - rtpNowLatency
		}
		s.synchro.rtp = rtpNow - s.rtpLatency
		s.synchro.status |= rtpSyncFlag
		if pkt[0]&0x10 != 0 {
			s.synchro.first = true
		}
		if (s.synchro.status & ntpSyncFlag) != 0 {
			s.synchro.time = s.timing.local + uint32(ntpDiff2ms(rtpRemoteNTP, s.timing.remote))
		}
		shouldReqTiming := s.timing.count == 0
		if shouldReqTiming {
			s.timing.count = 3
		} else {
			s.timing.count--
		}
		s.mu.Unlock()

		if shouldReqTiming {
			s.requestTiming(peer)
		}

	case 0x53:
		if len(pkt) < 24 {
			return
		}
		now := s.nowMs()
		ref := binary.BigEndian.Uint32(pkt[12:16])
		remote := (uint64(binary.BigEndian.Uint32(pkt[16:20])) << 32) | uint64(binary.BigEndian.Uint32(pkt[20:24]))
		if now-ref > 100 {
			return
		}

		s.mu.Lock()
		expected := s.timing.remote + ms2ntp(uint64(ref-s.timing.local))
		wasSynced := (s.synchro.status & ntpSyncFlag) != 0

		s.timing.remote = remote
		s.timing.local = ref

		if !s.setup.Drift && wasSynced {
			delta := ntpDiff2ms(expected, remote)
			s.timing.gapSum += delta

			if s.timing.gapSum > gapThresholdMs {
				s.timing.gapCount++
				if s.timing.gapCount > gapCountLimit {
					// Duplicate previous frame to absorb positive sender drift.
					prev := s.ab[s.abRead%bufferFrames]
					s.abRead--
					dup := &s.ab[s.abRead%bufferFrames]
					dup.ready = true
					dup.missed = false
					dup.len = prev.len
					copy(dup.data, prev.data[:prev.len])
					dup.rtptime = prev.rtptime - uint32(s.frameSize)
					s.timing.gapSum -= gapThresholdMs
				}
			} else if s.timing.gapSum < -gapThresholdMs {
				s.timing.gapCount++
				if s.timing.gapCount > gapCountLimit {
					if seqOrder(s.abRead, s.abWrite) {
						s.ab[s.abRead%bufferFrames].ready = false
						s.abRead++
					} else {
						s.skip++
					}
					s.timing.gapSum += gapThresholdMs
				}
			} else {
				s.timing.gapCount = 0
			}
		}

		s.synchro.time = s.timing.local
		s.synchro.status |= ntpSyncFlag
		s.mu.Unlock()
	}
	_ = sockIdx
}

func (s *streamer) putPacket(seqno uint16, rtptime uint32, payload []byte) {
	var playPort uint16
	var triggerPlay bool

	s.mu.Lock()
	if s.firstSeqno != -1 {
		if seqOrder(seqno, uint16(s.firstSeqno)) {
			s.mu.Unlock()
			return
		}
		if !s.pause && s.state == rtpPlay && !seqOrder(s.abRead, uint16(s.firstSeqno)) {
			s.firstSeqno = -1
		}
	}

	if s.state == rtpWait {
		s.abWrite = seqno - 1
		s.abRead = s.abWrite + 1
		s.skip = 0
		s.silence = true
		s.synchro.first = false
		s.resentFrames = 0
		s.silentFrames = 0
		s.headerWritten = false
		if s.firstSeqno != -1 {
			s.state = rtpPlay
			s.firstSeqno = -1
			enc, err := s.newEncoder()
			if err == nil {
				s.encoder = enc
			}
		} else {
			s.state = rtpStream
		}
	} else if s.state == rtpStream && s.firstSeqno != -1 && seqOrder(uint16(s.firstSeqno), seqno+1) {
		for seqOrder(s.abRead, uint16(s.firstSeqno)) {
			s.ab[s.abRead%bufferFrames].ready = false
			s.abRead++
		}
		for !s.ab[s.abRead%bufferFrames].ready && s.abRead != s.abWrite+1 && seqOrder(s.abRead, seqno) {
			s.abRead++
		}
		if seqOrder(s.abWrite, s.abRead-1) {
			s.abWrite = s.abRead - 1
		}
		s.state = rtpPlay
		s.firstSeqno = -1
		enc, err := s.newEncoder()
		if err == nil {
			s.encoder = enc
		}
	}

	if s.pause && (s.firstSeqno == -1 || seqOrder(uint16(s.firstSeqno), seqno)) {
		s.pause = false
	}

	var slot *audioFrame
	if seqno == s.abWrite+1 {
		s.abWrite = seqno
		slot = &s.ab[seqno%bufferFrames]
	} else if seqOrder(s.abWrite, seqno) {
		// Newer packet than expected: clamp excessive jump and NACK missing range.
		if s.rtpLatency > 0 {
			maxGap := uint16(s.rtpLatency / uint32(s.frameSize))
			if seqOrder(maxGap, seqno-s.abWrite-1) {
				s.abWrite = seqno - maxGap
			}
		}
		if s.httpDelay > 0 && seqOrder(uint16(s.httpDelay), seqno-s.abRead) {
			newRead := seqno - uint16(s.httpDelay) + 1
			for i := s.abRead; seqOrder(i, newRead); i++ {
				s.ab[i%bufferFrames].ready = false
			}
			s.abRead = newRead
		}
		if s.state == rtpPlay && s.requestResendLocked(s.abWrite+1, seqno-1) {
			now := s.nowMs()
			for i := s.abWrite + 1; seqOrder(i, seqno); i++ {
				f := &s.ab[i%bufferFrames]
				f.rtptime = rtptime - uint32(seqno-i)*uint32(s.frameSize)
				f.lastResend = now
			}
		}
		s.abWrite = seqno
		slot = &s.ab[seqno%bufferFrames]
	} else if seqOrder(s.abRead, seqno+1) {
		// Recovered packet inside un-drained window.
		slot = &s.ab[seqno%bufferFrames]
	} else {
		// Already drained/expired packet.
		slot = nil
	}

	s.inFrames++

	if slot != nil && len(payload) > 0 && len(payload) <= maxRTPPacket {
		plain := payload
		if len(s.setup.AESKey) > 0 && len(s.setup.AESIV) == 16 {
			n, err := DecryptAudioPacket(s.setup.AESKey, s.setup.AESIV, payload, s.decryptBuf)
			if err == nil {
				plain = s.decryptBuf[:n]
			}
		}
		outLen, err := s.alacDec.DecodeFrame(plain, slot.data)
		if err == nil {
			slot.len = outLen
			slot.ready = true
			slot.missed = false
			slot.rtptime = rtptime

			isSilence := s.silence && isAllZeroPCM(slot.data[:outLen])
			if isSilence && int16(s.abWrite-s.abRead) > 1 {
				s.ab[s.abRead%bufferFrames].ready = false
				s.abRead++
			}
			if s.state == rtpPlay && s.silence && !isSilence {
				s.silence = false
				triggerPlay = true
				if s.http != nil {
					playPort = s.http.Port()
				}
			}
		}
	}
	s.mu.Unlock()

	if triggerPlay && s.setup.OnPlay != nil {
		s.setup.OnPlay(playPort)
	}
}

func (s *streamer) getFrame(now uint32) ([]int16, bool) {
	if s.state != rtpPlay || s.synchro.status != (rtpSyncFlag|ntpSyncFlag) {
		return nil, false
	}

	if s.silenceCnt > 0 {
		s.silenceCnt--
		return s.silencePCM, true
	}
	if s.pause {
		return s.silencePCM, true
	}

	for s.skip > 0 && seqOrder(s.abRead, s.abWrite) {
		s.ab[s.abRead%bufferFrames].ready = false
		s.abRead++
		s.skip--
	}

	bufFill := int(int16(s.abWrite - s.abRead + 1))
	if bufFill >= bufferFrames {
		s.abRead = s.abWrite - (bufferFrames - 64)
		bufFill = int(int16(s.abWrite - s.abRead + 1))
	}

	curFrame := &s.ab[s.abRead%bufferFrames]

	// Scan up to 64 sampled steps in un-drained window to re-request missing packets.
	step := bufFill / 64
	if step < 1 {
		step = 1
	}
	var firstMissing uint16
	hasMissing := false
	for i := 0; seqOrder(s.abRead+uint16(i), s.abWrite); i += step {
		seq := s.abRead + uint16(i)
		f := &s.ab[seq%bufferFrames]
		if hasMissing && (f.ready || now-f.lastResend <= resendTimeoutMs) {
			if !s.requestResendLocked(firstMissing, seq-1) {
				break
			}
			hasMissing = false
			i += step - 1
		} else if !f.ready && now-f.lastResend > resendTimeoutMs {
			if !hasMissing {
				firstMissing = seq
				hasMissing = true
			}
			f.lastResend = now
		}
	}

	if hasMissing && seqOrder(s.abRead, s.abWrite) {
		_ = s.requestResendLocked(firstMissing, s.abWrite-1)
	}

	if bufFill == 0 {
		prev := s.ab[(s.abRead-1)%bufferFrames]
		curFrame.rtptime = prev.rtptime + uint32(s.frameSize)
	}

	playtime := s.synchro.time + uint32((int64(int32(curFrame.rtptime-s.synchro.rtp))*1000)/44100)
	if !curFrame.ready && (int32(now-playtime) < 0 || (bufFill == 0 && !s.httpFill)) {
		return nil, false
	}

	var pcm []int16
	if hasMissing && seqOrder(s.abRead, s.abWrite) {
		_ = s.requestResendLocked(firstMissing, s.abWrite-1)
	}

	if bufFill == 0 {
		s.abWrite++
		s.filledFrames++
		curFrame.ready = false
		clear(curFrame.data[:s.frameSize*2])
		pcm = curFrame.data[:s.frameSize*2]
	} else if !curFrame.ready {
		s.silentFrames++
		curFrame.missed = true
		clear(curFrame.data[:s.frameSize*2])
		pcm = curFrame.data[:s.frameSize*2]
	} else {
		pcm = curFrame.data[:curFrame.len]
		curFrame.ready = false
	}

	s.outFrames++
	s.abRead++
	return pcm, true
}

func (s *streamer) drainLoop() {
	defer s.wg.Done()
	frameDur := time.Duration(s.frameSize) * time.Second / 44100
	idleSleep := frameDur * 2
	if idleSleep < 5*time.Millisecond {
		idleSleep = 5 * time.Millisecond
	}

	for {
		if s.ctx.Err() != nil {
			return
		}

		var encoded []byte
		waitDur := idleSleep

		s.mu.Lock()
		if s.httpReady {
			pcm, ok := s.getFrame(s.nowMs())
			if ok {
				if s.encoder == nil {
					if enc, err := s.newEncoder(); err == nil {
						s.encoder = enc
					}
				}
				if s.encoder != nil {
					s.encodeBuf.Reset()
					if !s.headerWritten {
						_ = s.encoder.WriteHeader(&s.encodeBuf)
						s.headerWritten = true
					}
					_ = s.encoder.Encode(pcm, &s.encodeBuf)
					encoded = append(encoded[:0], s.encodeBuf.Bytes()...)
				}
				if s.pause {
					waitDur = frameDur
				} else {
					waitDur = 0
				}
			}
		}
		s.mu.Unlock()

		if len(encoded) > 0 && s.http != nil {
			_, _ = s.http.Write(encoded)
		}

		if waitDur > 0 {
			t := time.NewTimer(waitDur)
			select {
			case <-s.ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}
}

func (s *streamer) requestTiming(peer *net.UDPAddr) {
	if peer == nil && s.setup.PeerIP == nil {
		return
	}
	targetIP := s.setup.PeerIP
	if targetIP == nil && peer != nil {
		targetIP = peer.IP
	}
	if targetIP == nil || s.setup.PeerTiming == 0 {
		return
	}
	dst := &net.UDPAddr{IP: targetIP, Port: int(s.setup.PeerTiming)}
	pkt := make([]byte, 32)
	pkt[0] = 0x80
	pkt[1] = 0x52 | 0x80
	binary.BigEndian.PutUint16(pkt[2:4], 7)
	binary.BigEndian.PutUint32(pkt[28:32], s.nowMs())
	if s.onSendPacket != nil {
		s.onSendPacket(2, dst, pkt)
	}
	if s.udpTiming != nil {
		_, _ = s.udpTiming.WriteToUDP(pkt, dst)
	}
}

func (s *streamer) requestResendLocked(first, last uint16) bool {
	if seqOrder(last, first) || uint16(last-first) > bufferFrames/2 {
		return false
	}
	if s.setup.PeerIP == nil || s.setup.PeerCtrl == 0 {
		return true
	}
	dst := &net.UDPAddr{IP: s.setup.PeerIP, Port: int(s.setup.PeerCtrl)}
	pkt := make([]byte, 8)
	pkt[0] = 0x80
	pkt[1] = 0x55 | 0x80
	binary.BigEndian.PutUint16(pkt[2:4], 1)
	binary.BigEndian.PutUint16(pkt[4:6], first)
	binary.BigEndian.PutUint16(pkt[6:8], last-first+1)
	if s.onSendPacket != nil {
		s.onSendPacket(1, dst, pkt)
	}
	if s.udpCtrl != nil {
		_, _ = s.udpCtrl.WriteToUDP(pkt, dst)
	}
	return true
}

func seqOrder(a, b uint16) bool {
	return int16(b-a) > 0
}

func ntp2ms(ntp uint64) uint64 {
	return ((ntp >> 10) * 1000) >> 22
}

func ntpDiff2ms(expected, remote uint64) int64 {
	diff := int64(expected - remote)
	return ((diff >> 10) * 1000) >> 22
}

func ms2ntp(ms uint64) uint64 {
	return ((ms << 22) / 1000) << 10
}

func isAllZeroPCM(pcm []int16) bool {
	for _, v := range pcm {
		if v != 0 {
			return false
		}
	}
	return true
}

func listenUDPPortRange(ip net.IP, base, portRange uint16) (*net.UDPConn, uint16, error) {
	ip4 := net.IPv4zero
	if ip != nil {
		if v := ip.To4(); v != nil {
			ip4 = v
		}
	}
	if base == 0 || portRange == 0 {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip4, Port: 0})
		if err != nil {
			return nil, 0, err
		}
		return conn, uint16(conn.LocalAddr().(*net.UDPAddr).Port), nil
	}

	maxPort := int(base) + int(portRange) - 1
	if maxPort > 65535 {
		maxPort = 65535
	}
	var lastErr error
	for p := int(base); p <= maxPort; p++ {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip4, Port: p})
		if err == nil {
			return conn, uint16(p), nil
		}
		lastErr = err
	}
	return nil, 0, fmt.Errorf("no free UDP port in %d..%d: %w", base, maxPort, lastErr)
}
