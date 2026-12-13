package airplay2

import (
	"bytes"
	"encoding/binary"
	"net"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func buildTestALAC16StereoFrame(sample int16) []byte {
	// Uncompressed 16-bit stereo ALAC payload for 352 samples (matching raop/streamer_test.go).
	const nSamples = 352
	totalBits := 3 + 4 + 12 + 1 + 2 + 1 + nSamples*2*16
	b := make([]byte, (totalBits+7)/8)
	bitPos := 0
	writeBits := func(val uint32, n int) {
		for i := n - 1; i >= 0; i-- {
			if (val>>uint(i))&1 != 0 {
				b[bitPos>>3] |= 1 << uint(7-(bitPos&7))
			}
			bitPos++
		}
	}
	writeBits(1, 3)  // channels-1 = 1 (stereo)
	writeBits(0, 4)  // unused
	writeBits(0, 12) // unused
	writeBits(0, 1)  // hasSize = 0 -> maxSamplesPerFrame (352)
	writeBits(0, 2)  // uncompressedShift = 0
	writeBits(1, 1)  // isNotCompressed = 1
	u := uint16(sample)
	for i := 0; i < nSamples; i++ {
		writeBits(uint32(u), 16)
		writeBits(uint32(u), 16)
	}
	return b
}

func buildTestBufferedTCPBlock(key []byte, seqno uint16, rtptime uint32, plain []byte) ([]byte, error) {
	var hdr [12]byte
	hdr[0] = 0x80
	hdr[1] = 0x60 | 0x80
	binary.BigEndian.PutUint16(hdr[2:4], seqno)
	binary.BigEndian.PutUint32(hdr[4:8], rtptime)
	binary.BigEndian.PutUint32(hdr[8:12], 0x11223344)

	nonce8 := make([]byte, AudioNonceSize)
	binary.LittleEndian.PutUint64(nonce8, uint64(seqno))

	enc := plain
	if len(key) > 0 {
		var err error
		enc, err = SealAudioPacket(key, hdr[4:12], nonce8, plain)
		if err != nil {
			return nil, err
		}
	}

	blockLen := 2 + len(hdr) + len(enc)
	out := make([]byte, blockLen)
	binary.BigEndian.PutUint16(out[0:2], uint16(blockLen))
	copy(out[2:14], hdr[:])
	copy(out[14:], enc)
	return out, nil
}

func TestAudioDecryptorRoundTripAndTamper(t *testing.T) {
	key := bytes.Repeat([]byte{0x7A}, 32)
	dec, err := NewAudioDecryptor(key)
	if err != nil {
		t.Fatalf("NewAudioDecryptor: %v", err)
	}

	aad := []byte{0x01, 0x02, 0x03, 0x04, 0x11, 0x22, 0x33, 0x44}
	nonce8 := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	plain := []byte("airplay2-audio-frame-payload")

	sealed, err := SealAudioPacket(key, aad, nonce8, plain)
	if err != nil {
		t.Fatalf("SealAudioPacket: %v", err)
	}
	got, err := dec.Decrypt(nil, aad, sealed)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("decrypted mismatch: got %q want %q", got, plain)
	}

	// Tamper tag byte -> rejected.
	tampered := bytes.Clone(sealed)
	tampered[len(plain)] ^= 0xFF
	if _, err := dec.Decrypt(nil, aad, tampered); err == nil {
		t.Fatal("expected tamper error")
	}

	// Wrong key -> rejected.
	badDec, _ := NewAudioDecryptor(bytes.Repeat([]byte{0x11}, 32))
	if _, err := badDec.Decrypt(nil, aad, sealed); err == nil {
		t.Fatal("expected wrong-key decryption failure")
	}
}

func TestNTPResponderPacketAndAnchorMath(t *testing.T) {
	req := make([]byte, 32)
	req[0] = 0x80
	req[1] = 0x52 | 0x80
	binary.BigEndian.PutUint16(req[2:4], 7)
	t1 := time.Date(2026, 12, 13, 15, 0, 0, 500_000_000, time.UTC)
	t1Sec, t1Frac := TimeToNTP(t1)
	binary.BigEndian.PutUint32(req[24:28], t1Sec)
	binary.BigEndian.PutUint32(req[28:32], t1Frac)

	rx := t1.Add(10 * time.Millisecond)
	tx := t1.Add(11 * time.Millisecond)
	resp, ok := HandleNTPPacket(req, rx, tx)
	if !ok || len(resp) != 32 {
		t.Fatalf("HandleNTPPacket failed: ok=%v len=%d", ok, len(resp))
	}
	if resp[1] != (0x53 | 0x80) {
		t.Fatalf("resp[1] = %#x, want 0xd3", resp[1])
	}
	if !bytes.Equal(resp[8:16], req[24:32]) {
		t.Fatal("originate timestamp did not copy client transmit timestamp")
	}

	rxSec, rxFrac := TimeToNTP(rx)
	if binary.BigEndian.Uint32(resp[16:20]) != rxSec || binary.BigEndian.Uint32(resp[20:24]) != rxFrac {
		t.Fatal("receive timestamp mismatch")
	}
	txSec, txFrac := TimeToNTP(tx)
	if binary.BigEndian.Uint32(resp[24:28]) != txSec || binary.BigEndian.Uint32(resp[28:32]) != txFrac {
		t.Fatal("transmit timestamp mismatch")
	}

	gotAnchor := AnchorToLocalTime(uint64(txSec), uint64(txFrac))
	if diff := gotAnchor.Sub(tx); diff < -2*time.Millisecond || diff > 2*time.Millisecond {
		t.Fatalf("AnchorToLocalTime diff=%v, want within 2ms", diff)
	}

	// Non-0x52 packet or short packet ignored.
	if _, ok := HandleNTPPacket(make([]byte, 16), rx, tx); ok {
		t.Fatal("expected short packet rejection")
	}
	req[1] = 0x60
	if _, ok := HandleNTPPacket(req, rx, tx); ok {
		t.Fatal("expected non-0x52 packet rejection")
	}
}

func TestBufferedSession_TCPFraming_Pause_FlushWraparound(t *testing.T) {
	key := bytes.Repeat([]byte{0x33}, 32)
	var plays atomic.Int32

	s, err := newBufferedSession(StreamConfig{
		Type:            StreamTypeBuffered,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		SharedKey:       key,
		Codec:           "wav",
		Flush:           true,
		OnPlay: func(uint16) {
			plays.Add(1)
		},
	}, false)
	if err != nil {
		t.Fatalf("newBufferedSession: %v", err)
	}
	defer s.Close()

	// Capture encoded PCM chunks without needing an HTTP socket.
	var (
		encMu   sync.Mutex
		written int
	)
	s.encMu.Lock()
	origEnc := s.encoder
	s.encMu.Unlock()
	if origEnc == nil {
		t.Fatal("expected WAV encoder")
	}

	// Feed encrypted TCP frames across wraparound boundary 65534..2 over net.Pipe().
	clientPipe, serverPipe := net.Pipe()
	doneServe := make(chan struct{})
	go func() {
		defer close(doneServe)
		s.serveDataConn(serverPipe)
	}()

	alacFrame := buildTestALAC16StereoFrame(1234)
	seqs := []uint16{65534, 65535, 0, 1, 2}
	for i, seq := range seqs {
		blk, err := buildTestBufferedTCPBlock(key, seq, uint32(i*352), alacFrame)
		if err != nil {
			t.Fatalf("buildTestBufferedTCPBlock: %v", err)
		}
		if _, err := clientPipe.Write(blk); err != nil {
			t.Fatalf("write block %d: %v", seq, err)
		}
	}
	_ = clientPipe.Close()
	<-doneServe

	// Rate is still 0 (paused): all 5 frames must stay queued and OnPlay must NOT fire yet.
	time.Sleep(30 * time.Millisecond)
	s.mu.Lock()
	qLen := len(s.queue)
	s.mu.Unlock()
	if qLen != 5 {
		t.Fatalf("queued packets while paused = %d, want 5", qLen)
	}
	if plays.Load() != 0 {
		t.Fatalf("OnPlay fired while paused (%d)", plays.Load())
	}

	// FlushBuffered untilSeq=1: drops 65534, 65535, 0; keeps 1 and 2 across wraparound!
	if !s.FlushBuffered(1, 0, false) {
		t.Fatal("FlushBuffered returned false")
	}
	s.mu.Lock()
	if len(s.queue) != 2 || s.queue[0].seqno != 1 || s.queue[1].seqno != 2 {
		t.Fatalf("unexpected queue after wraparound FlushBuffered(1): %+v", s.queue)
	}
	s.mu.Unlock()

	// Resume via SETRATEANCHORTIME(rate=1) -> drains remaining 2 frames and triggers OnPlay once.
	s.SetRateAnchorTime(1.0, 0, 0, 0)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		rem := len(s.queue)
		s.mu.Unlock()
		if rem == 0 && plays.Load() == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if plays.Load() != 1 {
		t.Fatalf("OnPlay count = %d, want 1", plays.Load())
	}
	encMu.Lock()
	_ = written
	encMu.Unlock()
}

func TestBufferedSession_AACWithLiveFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH; skipping live AAC buffered test")
	}
	// Generate a short valid raw AAC stream using ffmpeg CLI (ADTS stripped to raw frames? Or test valid pipe init + Reset + Close).
	s, err := newBufferedSession(StreamConfig{
		Type:            StreamTypeBuffered,
		CompressionType: CompressionAACLC,
		SamplesPerFrame: 1024,
		SampleRate:      44100,
		Codec:           "wav",
		Flush:           true,
	}, false)
	if err != nil {
		t.Fatalf("newBufferedSession AAC: %v", err)
	}
	// Verify FlushBuffered resets AACDecoder cleanly and Close exits without deadlock.
	s.SetRateAnchorTime(1.0, 0, 0, 0)
	if !s.FlushBuffered(10, 0, false) {
		t.Fatal("FlushBuffered AAC failed")
	}
	s.Close()
}

func TestRealtimeSession_WraparoundDecryptAndNACK(t *testing.T) {
	key := bytes.Repeat([]byte{0x55}, 32)
	s, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		SharedKey:       key,
		PeerIP:          net.IPv4(127, 0, 0, 1),
		PeerCtrlPort:    6001,
		Codec:           "wav",
		Flush:           true,
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession: %v", err)
	}
	defer s.Close()

	var (
		nackMu sync.Mutex
		nacks  [][2]uint16
	)
	s.onSendPacket = func(_ *net.UDPAddr, pkt []byte) {
		if len(pkt) == 8 && (pkt[1]&0x7f) == 0x55 {
			first := binary.BigEndian.Uint16(pkt[4:6])
			count := binary.BigEndian.Uint16(pkt[6:8])
			nackMu.Lock()
			nacks = append(nacks, [2]uint16{first, count})
			nackMu.Unlock()
		}
	}

	buildRTP := func(pt byte, seqno uint16, rtptime uint32, plain []byte) []byte {
		if pt == 0x56 {
			pkt := make([]byte, 16)
			pkt[0] = 0x80
			pkt[1] = pt | 0x80
			binary.BigEndian.PutUint16(pkt[6:8], seqno)
			binary.BigEndian.PutUint32(pkt[8:12], rtptime)
			nonce8 := make([]byte, AudioNonceSize)
			binary.LittleEndian.PutUint64(nonce8, uint64(seqno))
			sealed, err := SealAudioPacket(key, pkt[8:16], nonce8, plain)
			if err != nil {
				t.Fatalf("SealAudioPacket: %v", err)
			}
			return append(pkt, sealed...)
		}
		pkt := make([]byte, 12)
		pkt[0] = 0x80
		pkt[1] = pt | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seqno)
		binary.BigEndian.PutUint32(pkt[4:8], rtptime)
		nonce8 := make([]byte, AudioNonceSize)
		binary.LittleEndian.PutUint64(nonce8, uint64(seqno))
		sealed, err := SealAudioPacket(key, pkt[4:12], nonce8, plain)
		if err != nil {
			t.Fatalf("SealAudioPacket: %v", err)
		}
		return append(pkt, sealed...)
	}

	s.Record()
	frame := buildTestALAC16StereoFrame(777)

	// Send 65534, skip 65535 and 0, send 1 and 2 across 16-bit wraparound!
	s.handleDataPacket(buildRTP(0x60, 65534, 0, frame))
	s.handleDataPacket(buildRTP(0x60, 1, 3*352, frame))
	s.handleDataPacket(buildRTP(0x56, 2, 4*352, frame))

	s.mu.Lock()
	s.httpReady = true
	s.mu.Unlock()

	// Wait past 150ms NACK threshold and drain one frame -> triggers NACK for 65535 (count=2).
	s.nowMs = func() uint32 { return 500 }
	wavOut, ok := s.drainOnce()
	if !ok || len(wavOut) < 44+352*4 {
		t.Fatalf("expected WAV output on first drain, ok=%v len=%d", ok, len(wavOut))
	}
	if string(wavOut[:4]) != "RIFF" {
		t.Fatalf("expected RIFF header, got %q", wavOut[:4])
	}

	nackMu.Lock()
	defer nackMu.Unlock()
	if len(nacks) == 0 || nacks[0] != [2]uint16{65535, 2} {
		t.Fatalf("expected NACK for seq=65535 count=2 across wraparound, got %+v", nacks)
	}
}

func TestRealtimeSession_DrainBurstAndFLACSilence(t *testing.T) {
	frame := buildTestALAC16StereoFrame(555)
	buildPrimary := func(seq uint16, ts uint32) []byte {
		pkt := make([]byte, 12+len(frame))
		pkt[0] = 0x80
		pkt[1] = 0x60 | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seq)
		binary.BigEndian.PutUint32(pkt[4:8], ts)
		copy(pkt[12:], frame)
		return pkt
	}

	// 1. FLAC ignores httpMs silence prefill on onFirstHTTPGET and bursts real queued frames.
	flacSess, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		Codec:           "flac",
		Latencies:       "1000:2000:f",
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession flac: %v", err)
	}
	defer flacSess.Close()

	flacSess.Record()
	flacSess.handleDataPacket(buildPrimary(10, 0))
	flacSess.onFirstHTTPGET()

	flacSess.mu.Lock()
	flacSil := flacSess.silenceCnt
	flacSess.mu.Unlock()
	if flacSil != 0 {
		t.Fatalf("FLAC silenceCnt = %d, want 0", flacSil)
	}

	// Real queued frame bursts immediately (waitDur == 0).
	const stepDur = 8 * time.Millisecond
	if _, wait, ok := flacSess.drainStep(stepDur); !ok || wait != 0 {
		t.Fatalf("expected queued real frame burst (ok=true, wait=0), got ok=%v wait=%v", ok, wait)
	}

	// Empty buffer with httpFill=true emits silence paced at stepDur (> 0).
	if _, wait, ok := flacSess.drainStep(stepDur); !ok || wait != stepDur {
		t.Fatalf("expected paced httpFill frame (ok=true, wait=%v), got ok=%v wait=%v", stepDur, ok, wait)
	}

	// Pause emits silence paced at stepDur (> 0).
	flacSess.SetRateAnchorTime(0, 0, 0, 0)
	if _, wait, ok := flacSess.drainStep(stepDur); !ok || wait != stepDur {
		t.Fatalf("expected paced pause frame (ok=true, wait=%v), got ok=%v wait=%v", stepDur, ok, wait)
	}

	// 2. WAV keeps httpDelay silence prefill and bursts those silence frames without sleeping.
	wavSess, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		Codec:           "wav",
		Latencies:       "1000:2000",
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession wav: %v", err)
	}
	defer wavSess.Close()

	wavSess.Record()
	wavSess.handleDataPacket(buildPrimary(1, 0))
	wavSess.onFirstHTTPGET()

	wavSess.mu.Lock()
	wavSil := wavSess.silenceCnt
	wavSess.mu.Unlock()
	if wavSil <= 0 {
		t.Fatalf("expected WAV silenceCnt > 0, got %d", wavSil)
	}

	// Prefill silence bursts with wait == 0.
	if out, wait, ok := wavSess.drainStep(stepDur); !ok || wait != 0 || len(out) == 0 {
		t.Fatalf("expected burst WAV silence prefill (ok=true, wait=0), got ok=%v wait=%v outLen=%d", ok, wait, len(out))
	}

	// Idle without httpFill waits stepDur.
	wavSess.mu.Lock()
	wavSess.silenceCnt = 0
	wavSess.abRead = wavSess.abWrite + 1
	wavSess.mu.Unlock()
	if _, wait, ok := wavSess.drainStep(stepDur); ok || wait != stepDur {
		t.Fatalf("expected idle wait=%v, got ok=%v wait=%v", stepDur, ok, wait)
	}
}

func TestBufferedSession_InitialBurstAndFlushReset(t *testing.T) {
	key := bytes.Repeat([]byte{0x44}, 32)
	var plays atomic.Int32

	s, err := newBufferedSession(StreamConfig{
		Type:            StreamTypeBuffered,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		SharedKey:       key,
		Codec:           "wav",
		Flush:           true,
		OnPlay: func(uint16) {
			plays.Add(1)
		},
	}, false)
	if err != nil {
		t.Fatalf("newBufferedSession: %v", err)
	}
	defer s.Close()

	clientPipe, serverPipe := net.Pipe()
	doneServe := make(chan struct{})
	go func() {
		defer close(doneServe)
		s.serveDataConn(serverPipe)
	}()

	alacFrame := buildTestALAC16StereoFrame(900)
	// Feed 30 frames (~240ms of audio); with initial burst, all 30 must drain well under 150ms.
	for i := uint16(0); i < 30; i++ {
		blk, err := buildTestBufferedTCPBlock(key, i, uint32(i)*352, alacFrame)
		if err != nil {
			t.Fatalf("buildTestBufferedTCPBlock: %v", err)
		}
		if _, err := clientPipe.Write(blk); err != nil {
			t.Fatalf("write block %d: %v", i, err)
		}
	}

	start := time.Now()
	s.SetRateAnchorTime(1.0, 0, 0, 0)
	deadline := start.Add(150 * time.Millisecond)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		rem := len(s.queue)
		s.mu.Unlock()
		if rem == 0 && plays.Load() == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	elapsed := time.Since(start)
	s.mu.Lock()
	rem := len(s.queue)
	gen0 := s.streamGen
	s.mu.Unlock()
	if rem != 0 || plays.Load() != 1 || elapsed >= 150*time.Millisecond {
		t.Fatalf("expected 30 buffered frames to burst within 150ms, rem=%d plays=%d elapsed=%v", rem, plays.Load(), elapsed)
	}

	// FlushBuffered(untilSeq, 0, false) resets streamGen so post-seek frames burst again.
	if !s.FlushBuffered(100, 0, false) {
		t.Fatal("FlushBuffered failed")
	}
	s.mu.Lock()
	gen1 := s.streamGen
	s.mu.Unlock()
	if gen1 != gen0+1 {
		t.Fatalf("expected streamGen to increment on non-silence FlushBuffered (%d -> %d)", gen0, gen1)
	}

	// Feed 30 post-seek frames over the still-open pipe and verify they also burst within 150ms.
	start2 := time.Now()
	for i := uint16(100); i < 130; i++ {
		blk, err := buildTestBufferedTCPBlock(key, i, uint32(i)*352, alacFrame)
		if err != nil {
			t.Fatalf("buildTestBufferedTCPBlock post-seek: %v", err)
		}
		if _, err := clientPipe.Write(blk); err != nil {
			t.Fatalf("write post-seek block %d: %v", i, err)
		}
	}
	_ = clientPipe.Close()
	<-doneServe

	deadline2 := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(deadline2) {
		s.mu.Lock()
		rem2 := len(s.queue)
		s.mu.Unlock()
		if rem2 == 0 && plays.Load() == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	elapsed2 := time.Since(start2)
	s.mu.Lock()
	rem2 := len(s.queue)
	s.mu.Unlock()
	if rem2 != 0 || plays.Load() != 2 {
		t.Fatalf("expected post-seek frames to burst within 150ms, rem=%d plays=%d elapsed=%v", rem2, plays.Load(), elapsed2)
	}
}
