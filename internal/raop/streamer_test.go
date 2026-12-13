package raop

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var testFMTP = []int{96, 352, 0, 16, 40, 10, 14, 2, 255, 0, 0, 44100}

// buildTestALACSilence builds a valid uncompressed ALAC 16-bit stereo silence frame (352 samples)
// or constant amplitude frame for testing streamer decode without noise.
func buildTestALACFrame(sample int16) []byte {
	// Channel=1 (stereo: header bits 001), 4 zeros, 12 zeros, hasSize=0, unused=2 zeros, isNotCompressed=1 -> bit layout:
	// We use the standard bit writer layout verified against alac.Decoder.
	const nSamples = 352
	totalBits := 3 + 4 + 12 + 1 + 2 + 1 + nSamples*2*16
	buf := make([]byte, (totalBits+7)/8)
	bitPos := 0
	writeBits := func(val uint32, n int) {
		for i := n - 1; i >= 0; i-- {
			if (val>>uint(i))&1 != 0 {
				buf[bitPos>>3] |= 1 << uint(7-(bitPos&7))
			}
			bitPos++
		}
	}
	writeBits(1, 3) // channels-1 = 1 (stereo)
	writeBits(0, 4)
	writeBits(0, 12)
	writeBits(0, 1) // hasSize = 0 -> maxSamplesPerFrame (352)
	writeBits(0, 2)
	writeBits(1, 1) // isNotCompressed = 1
	u := uint16(sample)
	for i := 0; i < nSamples; i++ {
		writeBits(uint32(u), 16)
		writeBits(uint32(u), 16)
	}
	return buf
}

func makeTestSetup(aesKey, aesIV []byte) StreamSetup {
	return StreamSetup{
		LocalIP:    net.ParseIP("127.0.0.1"),
		PeerIP:     net.ParseIP("127.0.0.1"),
		Codec:      "wav",
		Drift:      false,
		Latencies:  "100:0",
		AESKey:     aesKey,
		AESIV:      aesIV,
		FMTP:       testFMTP,
		PeerCtrl:   5001,
		PeerTiming: 5002,
	}
}

func encryptALACPayload(key, iv, plain []byte) []byte {
	out := make([]byte, len(plain))
	copy(out, plain)
	aesLen := len(out) &^ (aes.BlockSize - 1)
	if aesLen > 0 {
		blk, _ := aes.NewCipher(key)
		cipher.NewCBCEncrypter(blk, iv).CryptBlocks(out[:aesLen], out[:aesLen])
	}
	return out
}

func TestSeqOrderAndNTPUtilsBoundaries(t *testing.T) {
	if !seqOrder(65534, 65535) || !seqOrder(65535, 0) || !seqOrder(65535, 1) || !seqOrder(65530, 5) {
		t.Fatal("expected wraparound forward seqOrder to be true")
	}
	if seqOrder(0, 65535) || seqOrder(5, 65530) || seqOrder(10, 10) {
		t.Fatal("expected backward/equal seqOrder to be false")
	}

	if ms := ntp2ms(ms2ntp(1234)); ms < 1233 || ms > 1234 {
		t.Fatalf("ms2ntp->ntp2ms(1234) = %d", ms)
	}
	base := ms2ntp(10000)
	earlier := ms2ntp(9980)
	if diff := ntpDiff2ms(earlier, base); diff < -21 || diff > -19 {
		t.Fatalf("signed negative ntpDiff2ms = %d, want ~-20", diff)
	}
}

func TestStreamer_SeqWraparound_ResendNACK_Cooldown_LatePacket(t *testing.T) {
	var clock uint32 = 1000
	var mu sync.Mutex
	var nacks [][2]uint16 // [first, count]

	s, err := newStreamer(makeTestSetup(nil, nil), false)
	if err != nil {
		t.Fatalf("newStreamer: %v", err)
	}
	defer s.Close()
	s.nowMs = func() uint32 { return atomic.LoadUint32(&clock) }
	s.onSendPacket = func(sockIdx int, _ *net.UDPAddr, pkt []byte) {
		if sockIdx == 1 && len(pkt) == 8 && pkt[1] == (0x55|0x80) {
			mu.Lock()
			nacks = append(nacks, [2]uint16{
				binary.BigEndian.Uint16(pkt[4:6]),
				binary.BigEndian.Uint16(pkt[6:8]),
			})
			mu.Unlock()
		}
	}

	silence := buildTestALACFrame(0)
	tone := buildTestALACFrame(1200)

	var playCalls atomic.Int32
	s.setup.OnPlay = func(uint16) { playCalls.Add(1) }

	// Record at seqno=65533, stream across uint16 wraparound: 65533, [missing 65534,65535,0], 1, 2
	s.Record(65533, 0xFFFFF000)
	// Startup silence skip: packet 65533 is silence -> buffered, OnPlay not yet called.
	s.putPacket(65533, 0xFFFFF000, silence)
	if playCalls.Load() != 0 {
		t.Fatal("OnPlay must not fire on initial silence packet")
	}

	// Non-silent packet jumping to seqno=1 triggers Play + NACK for [65534..0] (count=3).
	s.putPacket(1, 0xFFFFF000+4*352, tone)
	if playCalls.Load() != 1 {
		t.Fatalf("playCalls=%d, want 1", playCalls.Load())
	}

	mu.Lock()
	if len(nacks) != 1 || nacks[0] != [2]uint16{65534, 3} {
		mu.Unlock()
		t.Fatalf("wraparound NACK = %v, want [{65534 3}]", nacks)
	}
	nacks = nil
	mu.Unlock()

	// Synchronize streamer to enable getFrame draining and verify 150ms NACK cooldown.
	s.mu.Lock()
	s.synchro.status = rtpSyncFlag | ntpSyncFlag
	s.synchro.rtp = 0xFFFFF000
	s.synchro.time = 1000
	s.silenceCnt = 0

	// 50ms later (< 150ms cooldown): getFrame sees missing 65534..0, must NOT resend yet;
	// furthermore playtime of 65534 is > 1000+50 so wait.
	_ = s.abRead
	atomic.StoreUint32(&clock, 1050)
	_, _ = s.getFrame(clock)
	mu.Lock()
	if len(nacks) != 0 {
		mu.Unlock()
		t.Fatalf("NACK fired before 150ms cooldown: %v", nacks)
	}
	mu.Unlock()

	// Advance past 150ms cooldown (1000 + 160 = 1160): getFrame should re-request missing range.
	// Move synchro.time far ahead so playtime isn't overdue for missing slot yet or only scans.
	s.synchro.time = 1200
	atomic.StoreUint32(&clock, 1160)
	_, _ = s.getFrame(clock)
	mu.Lock()
	if len(nacks) == 0 {
		mu.Unlock()
		t.Fatal("expected NACK after 150ms cooldown expired")
	}
	mu.Unlock()

	// Advance clock well past playtime so abRead drains 65534, 65535, 0 as zero frames (missed).
	s.synchro.time = 1000
	atomic.StoreUint32(&clock, 2000)
	for s.abRead != 1 {
		_, ok := s.getFrame(clock)
		if !ok {
			t.Fatalf("expected missing frame at abRead=%d to drain as silence", s.abRead)
		}
	}
	s.mu.Unlock()

	// Now packet 65535 arrives late (already drained): must be ignored safely.
	beforeIn := s.inFrames
	s.putPacket(65535, 0xFFFFF000+2*352, tone)
	if s.ab[65535%bufferFrames].ready || s.inFrames != beforeIn+1 {
		t.Fatalf("late packet 65535 should not be buffered (ready=%v)", s.ab[65535%bufferFrames].ready)
	}

	// Huge jump (> BUFFER_FRAMES/2) must NOT emit a >1024 NACK storm.
	mu.Lock()
	nacks = nil
	mu.Unlock()
	s.mu.Lock()
	if s.requestResendLocked(10, 1500) {
		s.mu.Unlock()
		t.Fatal("expected gap > bufferFrames/2 to be rejected")
	}
	s.mu.Unlock()
}

func TestStreamer_Overrun_FlushFilter_NTPRejectAndDrift(t *testing.T) {
	var clock uint32 = 5000
	s, err := newStreamer(makeTestSetup(nil, nil), false)
	if err != nil {
		t.Fatalf("newStreamer: %v", err)
	}
	defer s.Close()
	s.nowMs = func() uint32 { return atomic.LoadUint32(&clock) }

	tone := buildTestALACFrame(500)

	// 1. FLUSH while RTP_STREAM drops packets below firstSeqno.
	s.Record(0, 0) // waits for FLUSH
	s.putPacket(10, 10*352, tone)
	s.putPacket(11, 11*352, tone)
	if !s.Flush(15, 15*352, false) {
		// Note: C Flush returns false when RTP_STREAM (state != RTP_PLAY), while setting first_seqno!
	}
	s.putPacket(12, 12*352, tone) // below 15 -> ignored
	s.putPacket(15, 15*352, tone) // >= 15 -> switches RTP_STREAM -> RTP_PLAY
	s.mu.Lock()
	if s.state != rtpPlay || s.abRead != 15 {
		s.mu.Unlock()
		t.Fatalf("after flush accept: state=%d abRead=%d, want rtpPlay abRead=15", s.state, s.abRead)
	}

	// 2. Buffer overrun recovery (bufFill >= 2048 resets abRead to abWrite - (2048 - 64)).
	s.synchro.status = rtpSyncFlag | ntpSyncFlag
	s.synchro.rtp = 15 * 352
	s.synchro.time = 5000
	s.silenceCnt = 0
	s.abWrite = s.abRead + bufferFrames - 1 // bufFill == 2048
	s.ab[s.abRead%bufferFrames].ready = true
	_, _ = s.getFrame(clock) // advances abRead once after clamping
	gotFill := int16(s.abWrite - s.abRead + 1)
	if gotFill >= bufferFrames || gotFill > bufferFrames-64 {
		s.mu.Unlock()
		t.Fatalf("overrun did not recover fill (%d)", gotFill)
	}
	s.mu.Unlock()

	// 3. NTP roundtrip > 100ms discard vs drift insert & drop.
	s.mu.Lock()
	s.synchro.status &^= ntpSyncFlag
	s.mu.Unlock()
	ntpReply := func(ref uint32, remoteNTP uint64) []byte {
		p := make([]byte, 24)
		p[0] = 0x80
		p[1] = 0x53 | 0x80
		binary.BigEndian.PutUint32(p[12:16], ref)
		binary.BigEndian.PutUint32(p[16:20], uint32(remoteNTP>>32))
		binary.BigEndian.PutUint32(p[20:24], uint32(remoteNTP))
		return p
	}
	atomic.StoreUint32(&clock, 5200)
	s.handleUDPPacket(2, ntpReply(5050, ms2ntp(50000)), nil) // 150ms RTT -> discarded
	s.mu.Lock()
	if (s.synchro.status & ntpSyncFlag) != 0 {
		s.mu.Unlock()
		t.Fatal("NTP reply with >100ms roundtrip should be discarded")
	}
	s.mu.Unlock()

	// Valid baseline NTP reply (RTT 10ms).
	atomic.StoreUint32(&clock, 5210)
	s.handleUDPPacket(2, ntpReply(5200, ms2ntp(50000)), nil)

	// Feed 22 consecutive +12ms drift replies -> triggers frame duplicate (abRead--).
	s.mu.Lock()
	beforeRead := s.abRead
	s.ab[beforeRead%bufferFrames].ready = true
	s.ab[beforeRead%bufferFrames].len = s.frameSize * 2
	s.mu.Unlock()
	for i := 1; i <= 22; i++ {
		ref := uint32(5200 + i*100)
		atomic.StoreUint32(&clock, ref+5)
		// Expected remote would be 50000 + 100; supply remote lagging behind by 12ms -> delta > +8ms.
		remoteMs := uint64(50000 + i*100 - 12*i)
		s.handleUDPPacket(2, ntpReply(ref, ms2ntp(remoteMs)), nil)
	}
	s.mu.Lock()
	afterDupRead := s.abRead
	s.mu.Unlock()
	if afterDupRead == beforeRead {
		t.Fatalf("expected positive drift to duplicate frame (abRead=%d stayed at %d)", afterDupRead, beforeRead)
	}

	// Reset drift accumulators and feed 22 consecutive -12ms drift replies -> triggers frame drop (abRead++).
	s.mu.Lock()
	s.timing.gapSum = 0
	s.timing.gapCount = 0
	s.abWrite = s.abRead + 5
	beforeDropRead := s.abRead
	s.mu.Unlock()
	baseRemote := uint64(50000 + 22*100 - 12*22)
	for i := 1; i <= 22; i++ {
		ref := uint32(5200 + (22+i)*100)
		atomic.StoreUint32(&clock, ref+5)
		// Remote clock running faster by 12ms per step -> expected - remote < -8ms -> drop frame.
		remoteMs := baseRemote + uint64(i*112)
		s.handleUDPPacket(2, ntpReply(ref, ms2ntp(remoteMs)), nil)
	}
	s.mu.Lock()
	afterDropRead := s.abRead
	// Verify uint32 RTP timestamp wraparound in getFrame playtime calculation.
	s.synchro.rtp = 0xFFFFF000
	s.synchro.time = clock
	wrapSeq := s.abRead
	s.abWrite = wrapSeq
	s.ab[wrapSeq%bufferFrames].ready = true
	s.ab[wrapSeq%bufferFrames].rtptime = 0x00001000 // +8192 samples (~185ms past synchro.rtp)
	s.ab[wrapSeq%bufferFrames].len = s.frameSize * 2
	// Frame is ready so getFrame returns it immediately, and if not ready before playtime it waits.
	s.ab[wrapSeq%bufferFrames].ready = false
	if _, ok := s.getFrame(clock + 10); ok {
		s.mu.Unlock()
		t.Fatal("expected wrapped future rtptime 0x00001000 to wait at clock+10ms")
	}
	s.mu.Unlock()
	if afterDropRead <= beforeDropRead {
		t.Fatalf("expected negative drift to drop frame (abRead=%d, before=%d)", afterDropRead, beforeDropRead)
	}
}

func TestStreamer_EndToEnd_EncryptedUDPToHTTPWAV(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := []byte("fedcba9876543210")

	var playPort atomic.Uint32
	playCh := make(chan uint16, 1)

	setup := makeTestSetup(key, iv)
	setup.Latencies = "0:0:f"
	setup.PortBase = 24000
	setup.PortRange = 200
	setup.OnPlay = func(port uint16) {
		playPort.Store(uint32(port))
		select {
		case playCh <- port:
		default:
		}
	}

	sess, err := NewStreamSession(setup)
	if err != nil {
		t.Fatalf("NewStreamSession: %v", err)
	}
	defer sess.Close()

	ctrlPort, timingPort, audioPort, httpPort := sess.Ports()
	if ctrlPort < 24000 || timingPort < 24000 || audioPort < 24000 || httpPort == 0 {
		t.Fatalf("unexpected ports ctrl=%d timing=%d audio=%d http=%d", ctrlPort, timingPort, audioPort, httpPort)
	}

	sess.Record(100, 44100)

	// Send NTP reply directly to udpTiming + Sync packet to udpCtrl.
	st := sess.(*streamer)
	now := st.nowMs()
	ntpPkt := make([]byte, 24)
	ntpPkt[0] = 0x80
	ntpPkt[1] = 0x53 | 0x80
	binary.BigEndian.PutUint32(ntpPkt[12:16], now)
	binary.BigEndian.PutUint32(ntpPkt[16:20], uint32(ms2ntp(uint64(now))>>32))
	binary.BigEndian.PutUint32(ntpPkt[20:24], uint32(ms2ntp(uint64(now))))

	syncPkt := make([]byte, 20)
	syncPkt[0] = 0x90
	syncPkt[1] = 0x54 | 0x80
	binary.BigEndian.PutUint32(syncPkt[4:8], 44100)
	binary.BigEndian.PutUint32(syncPkt[8:12], uint32(ms2ntp(uint64(now))>>32))
	binary.BigEndian.PutUint32(syncPkt[12:16], uint32(ms2ntp(uint64(now))))
	binary.BigEndian.PutUint32(syncPkt[16:20], 44100)

	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP sender: %v", err)
	}
	defer sender.Close()

	_, _ = sender.WriteToUDP(ntpPkt, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: int(timingPort)})
	_, _ = sender.WriteToUDP(syncPkt, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: int(ctrlPort)})

	// Send encrypted non-silent ALAC audio packet over UDP.
	encPayload := encryptALACPayload(key, iv, buildTestALACFrame(1234))
	audioPkt := make([]byte, 12+len(encPayload))
	audioPkt[0] = 0x80
	audioPkt[1] = 0x60 | 0x80
	binary.BigEndian.PutUint16(audioPkt[2:4], 100)
	binary.BigEndian.PutUint32(audioPkt[4:8], 44100)
	copy(audioPkt[12:], encPayload)
	_, _ = sender.WriteToUDP(audioPkt, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: int(audioPort)})

	select {
	case p := <-playCh:
		if p != httpPort {
			t.Fatalf("OnPlay port=%d, want %d", p, httpPort)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnPlay")
	}

	// Pull HTTP WAV stream and verify RIFF header + non-zero PCM sample 1234.
	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", httpPort), 2*time.Second)
	if err != nil {
		t.Fatalf("dial HTTP: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET /stream-0.wav HTTP/1.0\r\nHost: localhost\r\n\r\n"))

	br := bufio.NewReader(conn)
	status, hdrs, err := readHTTPRespHeader(br)
	if err != nil {
		t.Fatalf("read HTTP header: %v", err)
	}
	if !strings.HasPrefix(status, "HTTP/1.0 200 OK") || hdrs["content-type"] != "audio/wav" {
		t.Fatalf("unexpected HTTP header status=%q headers=%v", status, hdrs)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	wavFrame := make([]byte, 44+352*4)
	if _, err := io.ReadFull(br, wavFrame); err != nil {
		t.Fatalf("read WAV header+frame: %v", err)
	}
	if string(wavFrame[:4]) != "RIFF" || string(wavFrame[8:12]) != "WAVE" {
		t.Fatalf("invalid WAV header %q", wavFrame[:12])
	}
	s0 := int16(binary.LittleEndian.Uint16(wavFrame[44:46]))
	if s0 != 1234 {
		t.Fatalf("first decoded WAV sample = %d, want 1234", s0)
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
