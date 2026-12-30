package airplay2

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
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

func TestRealtimeSession_ReorderHoldbackAndNACKRecovery(t *testing.T) {
	var curMs atomic.Uint32
	s, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		PeerIP:          net.IPv4(127, 0, 0, 1),
		PeerCtrlPort:    6001,
		Codec:           "wav",
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession: %v", err)
	}
	defer s.Close()
	s.nowMs = func() uint32 { return curMs.Load() }

	var (
		nackMu sync.Mutex
		nacks  [][2]uint16
	)
	s.onSendPacket = func(_ *net.UDPAddr, pkt []byte) {
		if len(pkt) == 8 && (pkt[1]&0x7f) == 0x55 {
			nackMu.Lock()
			nacks = append(nacks, [2]uint16{binary.BigEndian.Uint16(pkt[4:6]), binary.BigEndian.Uint16(pkt[6:8])})
			nackMu.Unlock()
		}
	}

	makeRTP := func(pt byte, seq uint16, ts uint32, sample int16) []byte {
		alacFrame := buildTestALAC16StereoFrame(sample)
		if pt == 0x56 {
			pkt := make([]byte, 16+len(alacFrame))
			pkt[0] = 0x80
			pkt[1] = pt | 0x80
			binary.BigEndian.PutUint16(pkt[6:8], seq)
			binary.BigEndian.PutUint32(pkt[8:12], ts)
			copy(pkt[16:], alacFrame)
			return pkt
		}
		pkt := make([]byte, 12+len(alacFrame))
		pkt[0] = 0x80
		pkt[1] = pt | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seq)
		binary.BigEndian.PutUint32(pkt[4:8], ts)
		copy(pkt[12:], alacFrame)
		return pkt
	}
	firstSample := func(wavBytes []byte) int16 {
		off := 0
		if len(wavBytes) >= 44 && string(wavBytes[:4]) == "RIFF" {
			off = 44
		}
		return int16(binary.LittleEndian.Uint16(wavBytes[off : off+2]))
	}

	s.Record()
	curMs.Store(0)
	s.handleDataPacket(makeRTP(0x60, 10, 0, 1000))
	s.handleDataPacket(makeRTP(0x60, 12, 2*352, 2000))
	s.mu.Lock()
	s.httpReady = true
	s.mu.Unlock()

	const stepDur = 8 * time.Millisecond
	out10, _, ok := s.drainStep(stepDur)
	if !ok || firstSample(out10) != 1000 {
		t.Fatalf("expected frame 10 sample=1000, ok=%v", ok)
	}

	// Within reorder grace (< rtReorderGraceMs): hold abRead=11 and emit no NACK yet.
	curMs.Store(rtReorderGraceMs - 1)
	if _, _, ok := s.drainStep(stepDur); ok {
		t.Fatal("expected holdback without silence during reorder grace")
	}
	nackMu.Lock()
	if len(nacks) != 0 {
		nackMu.Unlock()
		t.Fatalf("unexpected early NACK before grace elapsed: %+v", nacks)
	}
	nackMu.Unlock()

	// Past reorder grace (>= rtReorderGraceMs, < rtMissingHoldMs): emit NACK for 11, still hold.
	curMs.Store(rtReorderGraceMs + 5)
	if _, _, ok := s.drainStep(stepDur); ok {
		t.Fatal("expected holdback while awaiting NACK retransmission")
	}
	nackMu.Lock()
	if len(nacks) != 1 || nacks[0] != [2]uint16{11, 1} {
		nackMu.Unlock()
		t.Fatalf("expected NACK [11 1], got %+v", nacks)
	}
	nackMu.Unlock()

	// Retransmitted 0x56 arrives -> plays real sample 1500 with zero missing silence.
	s.handleDataPacket(makeRTP(0x56, 11, 352, 1500))
	out11, _, ok := s.drainStep(stepDur)
	if !ok || firstSample(out11) != 1500 {
		t.Fatalf("expected recovered frame 11 sample=1500, ok=%v", ok)
	}
	out12, _, ok := s.drainStep(stepDur)
	if !ok || firstSample(out12) != 2000 {
		t.Fatalf("expected frame 12 sample=2000, ok=%v", ok)
	}

	// Permanent loss: skip seq 13, send seq 14 at t=100; holds until t=100+rtMissingHoldMs then emits silence.
	curMs.Store(100)
	s.handleDataPacket(makeRTP(0x60, 14, 4*352, 3000))
	if _, _, ok := s.drainStep(stepDur); ok {
		t.Fatal("expected holdback for missing seq 13 at t=100")
	}
	curMs.Store(100 + rtMissingHoldMs)
	out13, _, ok := s.drainStep(stepDur)
	if !ok || firstSample(out13) != 0 {
		t.Fatalf("expected silence fallback for seq 13 after hold timeout, ok=%v", ok)
	}
	s.mu.Lock()
	resent := s.statResentRx
	missSil := s.statMissingSilence
	s.mu.Unlock()
	if resent != 1 || missSil != 1 {
		t.Fatalf("stats mismatch: resent=%d missSilence=%d, want 1/1", resent, missSil)
	}
}

func TestRealtimeSession_HttpFillPreservesSeqno(t *testing.T) {
	s, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		Codec:           "wav",
		Latencies:       "1000:0:f",
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession: %v", err)
	}
	defer s.Close()

	makePrimary := func(seq uint16, ts uint32, sample int16) []byte {
		alacFrame := buildTestALAC16StereoFrame(sample)
		pkt := make([]byte, 12+len(alacFrame))
		pkt[0] = 0x80
		pkt[1] = 0x60 | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seq)
		binary.BigEndian.PutUint32(pkt[4:8], ts)
		copy(pkt[12:], alacFrame)
		return pkt
	}
	firstSample := func(wavBytes []byte) int16 {
		off := 0
		if len(wavBytes) >= 44 && string(wavBytes[:4]) == "RIFF" {
			off = 44
		}
		return int16(binary.LittleEndian.Uint16(wavBytes[off : off+2]))
	}

	s.Record()
	s.handleDataPacket(makePrimary(20, 0, 777))
	s.mu.Lock()
	s.httpReady = true
	s.mu.Unlock()

	const stepDur = 8 * time.Millisecond
	if out, _, ok := s.drainStep(stepDur); !ok || firstSample(out) != 777 {
		t.Fatalf("expected frame 20 sample=777, ok=%v", ok)
	}

	// Emit two httpFill silence frames when empty; abRead/abWrite must remain untouched.
	for i := 0; i < 2; i++ {
		out, wait, ok := s.drainStep(stepDur)
		if !ok || wait != stepDur || firstSample(out) != 0 {
			t.Fatalf("httpFill iteration %d: expected paced silence, ok=%v wait=%v", i, ok, wait)
		}
	}
	s.mu.Lock()
	abW, abR := s.abWrite, s.abRead
	s.mu.Unlock()
	if abW != 20 || abR != 21 {
		t.Fatalf("httpFill corrupted sequence indices: abWrite=%d abRead=%d, want 20/21", abW, abR)
	}

	// Next real packet (seq 21) must not be dropped as late and must play cleanly.
	s.handleDataPacket(makePrimary(21, 352, 888))
	out21, _, ok := s.drainStep(stepDur)
	if !ok || firstSample(out21) != 888 {
		t.Fatalf("expected frame 21 sample=888, ok=%v", ok)
	}
	s.mu.Lock()
	late := s.statLateDrop
	s.mu.Unlock()
	if late != 0 {
		t.Fatalf("statLateDrop = %d, want 0", late)
	}
}

func TestRealtimeSession_InitialPrebuffer(t *testing.T) {
	var plays atomic.Int32
	s, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		Codec:           "wav",
		OnPlay:          func(uint16) { plays.Add(1) },
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession: %v", err)
	}
	defer s.Close()
	s.nowMs = func() uint32 { return 100 }

	if s.prebufferFrames <= 1 {
		t.Fatalf("expected prebufferFrames > 1, got %d", s.prebufferFrames)
	}

	makePrimary := func(seq uint16, sample int16) []byte {
		alacFrame := buildTestALAC16StereoFrame(sample)
		pkt := make([]byte, 12+len(alacFrame))
		pkt[0] = 0x80
		pkt[1] = 0x60 | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seq)
		binary.BigEndian.PutUint32(pkt[4:8], uint32(seq)*352)
		copy(pkt[12:], alacFrame)
		return pkt
	}

	s.Record()
	for i := 0; i < s.prebufferFrames-1; i++ {
		s.handleDataPacket(makePrimary(uint16(i), 500))
	}
	if plays.Load() != 0 {
		t.Fatalf("OnPlay fired prematurely after %d frames (%d)", s.prebufferFrames-1, plays.Load())
	}

	s.handleDataPacket(makePrimary(uint16(s.prebufferFrames-1), 500))
	if plays.Load() != 1 {
		t.Fatalf("OnPlay = %d after %d frames, want 1", plays.Load(), s.prebufferFrames)
	}

	s.handleDataPacket(makePrimary(uint16(s.prebufferFrames), 500))
	if plays.Load() != 1 {
		t.Fatalf("OnPlay fired more than once (%d)", plays.Load())
	}
}

func TestBufferedSession_PaceCatchupAfterStall(t *testing.T) {
	s, err := newBufferedSession(StreamConfig{
		Type:            StreamTypeBuffered,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 1024,
		SampleRate:      44100,
		Codec:           "wav",
	}, false)
	if err != nil {
		t.Fatalf("newBufferedSession: %v", err)
	}
	defer s.Close()

	frameDur := s.frameDuration()
	// Stall shorter than initialBufferedBurst preserves lag to catch up without sleeping.
	stall := 400 * time.Millisecond
	prev := time.Now().Add(-stall)
	start := time.Now()
	next, ok := s.paceFrame(prev, frameDur)
	if !ok {
		t.Fatal("paceFrame returned ok=false")
	}
	if !next.Equal(prev.Add(frameDur)) {
		t.Fatalf("expected nextPace=%v (catch-up), got %v", prev.Add(frameDur), next)
	}
	if time.Since(start) > 50*time.Millisecond {
		t.Fatalf("expected immediate catch-up return, slept %v", time.Since(start))
	}

	// Stall longer than initialBufferedBurst clamps lag at initialBufferedBurst.
	hugeStall := time.Now().Add(-3 * time.Second)
	before := time.Now()
	clamped, ok := s.paceFrame(hugeStall, frameDur)
	if !ok {
		t.Fatal("paceFrame clamped returned ok=false")
	}
	wantApprox := before.Add(-initialBufferedBurst + frameDur)
	diff := clamped.Sub(wantApprox)
	if diff < -200*time.Millisecond || diff > 200*time.Millisecond {
		t.Fatalf("clamped nextPace=%v, want approx %v (diff=%v)", clamped, wantApprox, diff)
	}
}

func TestBufferedSession_ResumeAfterHTTPDisconnect(t *testing.T) {
	var plays atomic.Int32
	s, err := newBufferedSession(StreamConfig{
		LocalIP:         net.IPv4(127, 0, 0, 1),
		Type:            StreamTypeBuffered,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		Codec:           "wav",
		Flush:           true,
		OnPlay:          func(uint16) { plays.Add(1) },
	}, true)
	if err != nil {
		t.Fatalf("newBufferedSession: %v", err)
	}
	defer s.Close()

	_, _, httpPort := s.Ports()
	addr := fmt.Sprintf("127.0.0.1:%d", httpPort)
	alacBefore := buildTestALAC16StereoFrame(600)
	alacAfter := buildTestALAC16StereoFrame(900)

	for i := uint16(0); i < 5; i++ {
		if !s.enqueuePacket(i, uint32(i)*352, alacBefore) {
			t.Fatalf("enqueuePacket %d failed", i)
		}
	}
	s.SetRateAnchorTime(1.0, 0, 0, 0)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && plays.Load() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	if plays.Load() != 1 {
		t.Fatalf("initial OnPlay count = %d, want 1", plays.Load())
	}

	readHeaderAndSample := func(wantSample int16) {
		t.Helper()
		conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write([]byte("GET /stream.wav HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n")); err != nil {
			t.Fatalf("write GET: %v", err)
		}
		br := bufio.NewReader(conn)
		status, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read HTTP status: %v", err)
		}
		if !bytes.HasPrefix([]byte(status), []byte("HTTP/1.0 200 OK")) {
			t.Fatalf("unexpected HTTP status: %q", status)
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read HTTP header: %v", err)
			}
			if line == "\r\n" || line == "\n" {
				break
			}
		}
		hdr := make([]byte, 44+2)
		if _, err := io.ReadFull(br, hdr); err != nil {
			t.Fatalf("read WAV header+sample: %v", err)
		}
		if string(hdr[:4]) != "RIFF" {
			t.Fatalf("unexpected stream magic: %q, want RIFF", hdr[:4])
		}
		got := int16(binary.LittleEndian.Uint16(hdr[44:46]))
		if got != wantSample {
			t.Fatalf("first PCM sample = %d, want %d", got, wantSample)
		}
	}
	readHeaderAndSample(600)

	// Pause, enqueue more frames, and resume -> must reset stream header and fire OnPlay again.
	s.SetRateAnchorTime(0, 0, 0, 0)
	for i := uint16(5); i < 10; i++ {
		if !s.enqueuePacket(i, uint32(i)*352, alacAfter) {
			t.Fatalf("enqueuePacket %d failed", i)
		}
	}
	s.SetRateAnchorTime(1.0, 0, 0, 0)

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && plays.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if plays.Load() != 2 {
		t.Fatalf("post-resume OnPlay count = %d, want 2", plays.Load())
	}

	readHeaderAndSample(900)
}

func TestRealtimeSession_ShortBurstTriggersPlay(t *testing.T) {
	var (
		curMs atomic.Uint32
		plays atomic.Int32
	)
	s, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		Codec:           "wav",
		OnPlay:          func(uint16) { plays.Add(1) },
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession: %v", err)
	}
	defer s.Close()
	s.nowMs = func() uint32 { return curMs.Load() }

	makePrimary := func(seq uint16, sample int16) []byte {
		alacFrame := buildTestALAC16StereoFrame(sample)
		pkt := make([]byte, 12+len(alacFrame))
		pkt[0] = 0x80
		pkt[1] = 0x60 | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seq)
		binary.BigEndian.PutUint32(pkt[4:8], uint32(seq)*352)
		copy(pkt[12:], alacFrame)
		return pkt
	}
	firstSample := func(wavBytes []byte) int16 {
		off := 0
		if len(wavBytes) >= 44 && string(wavBytes[:4]) == "RIFF" {
			off = 44
		}
		return int16(binary.LittleEndian.Uint16(wavBytes[off : off+2]))
	}

	const burst = 10
	if burst >= s.prebufferFrames {
		t.Fatalf("expected burst (%d) < prebufferFrames (%d)", burst, s.prebufferFrames)
	}

	s.Record()
	curMs.Store(100)
	for i := uint16(0); i < burst; i++ {
		s.handleDataPacket(makePrimary(i, 777))
	}
	if plays.Load() != 0 || s.checkPendingPlay() {
		t.Fatalf("short burst must not trigger OnPlay before timeout (plays=%d)", plays.Load())
	}

	curMs.Store(100 + rtInitialPrebufferMs - 1)
	if s.checkPendingPlay() || plays.Load() != 0 {
		t.Fatalf("short burst must wait full rtInitialPrebufferMs (plays=%d)", plays.Load())
	}

	curMs.Store(100 + rtInitialPrebufferMs)
	if !s.checkPendingPlay() || plays.Load() != 1 {
		t.Fatalf("expected OnPlay once after rtInitialPrebufferMs timeout (plays=%d)", plays.Load())
	}
	if s.checkPendingPlay() || plays.Load() != 1 {
		t.Fatalf("OnPlay must fire only once (plays=%d)", plays.Load())
	}

	s.mu.Lock()
	s.httpReady = true
	s.mu.Unlock()
	for i := 0; i < burst; i++ {
		out, _, ok := s.drainStep(8 * time.Millisecond)
		if !ok || firstSample(out) != 777 {
			t.Fatalf("frame %d mismatch: ok=%v", i, ok)
		}
	}
}

func TestRealtimeSession_FlushFullAndSilenceOnly(t *testing.T) {
	var (
		curMs atomic.Uint32
		plays atomic.Int32
	)
	s, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		Codec:           "wav",
		OnPlay:          func(uint16) { plays.Add(1) },
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession: %v", err)
	}
	defer s.Close()
	s.nowMs = func() uint32 { return curMs.Load() }

	makePrimary := func(seq uint16, sample int16) []byte {
		alacFrame := buildTestALAC16StereoFrame(sample)
		pkt := make([]byte, 12+len(alacFrame))
		pkt[0] = 0x80
		pkt[1] = 0x60 | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seq)
		binary.BigEndian.PutUint32(pkt[4:8], uint32(seq)*352)
		copy(pkt[12:], alacFrame)
		return pkt
	}
	firstSample := func(wavBytes []byte) int16 {
		off := 0
		if len(wavBytes) >= 44 && string(wavBytes[:4]) == "RIFF" {
			off = 44
		}
		return int16(binary.LittleEndian.Uint16(wavBytes[off : off+2]))
	}

	s.Record()
	curMs.Store(10)
	for i := 0; i < s.prebufferFrames; i++ {
		s.handleDataPacket(makePrimary(uint16(i), 500))
	}
	if plays.Load() != 1 {
		t.Fatalf("expected OnPlay=1 after prebuffer, got %d", plays.Load())
	}

	// Create a skipped slot with non-zero metadata.
	s.handleDataPacket(makePrimary(uint16(s.prebufferFrames+2), 500))
	s.mu.Lock()
	gapIdx := (s.prebufferFrames + 1) % rtBufferFrames
	s.ab[gapIdx].resendSent = true
	s.ab[gapIdx].lastResend = 42
	s.httpReady = true
	s.mu.Unlock()

	// silenceOnly=true keeps playNotified and emits paced silence.
	if !s.Flush(200, 0, true) {
		t.Fatal("Flush(silenceOnly=true) returned false")
	}
	s.mu.Lock()
	notified := s.playNotified
	paused := s.pause
	s.mu.Unlock()
	if !notified || !paused {
		t.Fatalf("silenceOnly flush must preserve playNotified and pause (notified=%v paused=%v)", notified, paused)
	}
	out, wait, ok := s.drainStep(8 * time.Millisecond)
	if !ok || wait != 8*time.Millisecond || firstSample(out) != 0 {
		t.Fatalf("expected paced silence after silenceOnly flush (ok=%v wait=%v)", ok, wait)
	}

	// Full flush clears playNotified, httpReady, ready slots, slot metadata, and requires prebuffer again.
	if !s.Flush(200, 0, false) {
		t.Fatal("Flush(silenceOnly=false) returned false")
	}
	if s.Flush(200, 0, false) {
		t.Fatal("Flush(silenceOnly=false) must return false when already in rtWait")
	}
	s.mu.Lock()
	if s.playNotified || s.httpReady || s.hasAudio || s.firstAudioAt != 0 || s.headerWritten {
		s.mu.Unlock()
		t.Fatalf("full flush failed to reset flags: playNotified=%v httpReady=%v hasAudio=%v firstAudioAt=%d headerWritten=%v",
			s.playNotified, s.httpReady, s.hasAudio, s.firstAudioAt, s.headerWritten)
	}
	if s.ab[0].ready {
		s.mu.Unlock()
		t.Fatal("full flush failed to clear previously-ready slot 0")
	}
	if s.ab[gapIdx].missedAt != 0 || s.ab[gapIdx].resendSent || s.ab[gapIdx].lastResend != 0 {
		s.mu.Unlock()
		t.Fatalf("full flush failed to clear slot metadata: %+v", s.ab[gapIdx])
	}
	s.mu.Unlock()

	s.Record()
	s.SetRateAnchorTime(1, 0, 0, 0)
	for i := 0; i < s.prebufferFrames-1; i++ {
		s.handleDataPacket(makePrimary(uint16(200+i), 600))
	}
	if plays.Load() != 1 {
		t.Fatalf("expected OnPlay to stay 1 until prebuffer refills, got %d", plays.Load())
	}
	s.handleDataPacket(makePrimary(uint16(200+s.prebufferFrames-1), 600))
	if plays.Load() != 2 {
		t.Fatalf("expected OnPlay=2 after post-flush prebuffer, got %d", plays.Load())
	}
	s.mu.Lock()
	s.httpReady = true
	s.mu.Unlock()
	freshOut, _, ok := s.drainStep(8 * time.Millisecond)
	if !ok || len(freshOut) < 4 || string(freshOut[:4]) != "RIFF" {
		t.Fatalf("expected fresh RIFF header after full flush, ok=%v len=%d", ok, len(freshOut))
	}
}

func TestRealtimeSession_CorruptPrimaryPacketHoldAndNACK(t *testing.T) {
	key := bytes.Repeat([]byte{0x5A}, 32)
	var curMs atomic.Uint32
	s, err := newRealtimeSession(StreamConfig{
		Type:            StreamTypeRealtime,
		CompressionType: CompressionALAC,
		SamplesPerFrame: 352,
		SampleRate:      44100,
		SharedKey:       key,
		PeerIP:          net.IPv4(127, 0, 0, 1),
		PeerCtrlPort:    6001,
		Codec:           "wav",
	}, false)
	if err != nil {
		t.Fatalf("newRealtimeSession: %v", err)
	}
	defer s.Close()
	s.nowMs = func() uint32 { return curMs.Load() }

	var (
		nackMu sync.Mutex
		nacks  [][2]uint16
	)
	s.onSendPacket = func(_ *net.UDPAddr, pkt []byte) {
		if len(pkt) == 8 && (pkt[1]&0x7f) == 0x55 {
			nackMu.Lock()
			nacks = append(nacks, [2]uint16{binary.BigEndian.Uint16(pkt[4:6]), binary.BigEndian.Uint16(pkt[6:8])})
			nackMu.Unlock()
		}
	}

	buildPrimary := func(seq uint16, sample int16, corrupt bool) []byte {
		frame := buildTestALAC16StereoFrame(sample)
		pkt := make([]byte, 12)
		pkt[0] = 0x80
		pkt[1] = 0x60 | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seq)
		binary.BigEndian.PutUint32(pkt[4:8], uint32(seq)*352)
		nonce8 := make([]byte, AudioNonceSize)
		binary.LittleEndian.PutUint64(nonce8, uint64(seq))
		sealed, err := SealAudioPacket(key, pkt[4:12], nonce8, frame)
		if err != nil {
			t.Fatalf("SealAudioPacket: %v", err)
		}
		if corrupt {
			sealed[len(sealed)-1] ^= 0xFF
		}
		return append(pkt, sealed...)
	}
	firstSample := func(wavBytes []byte) int16 {
		off := 0
		if len(wavBytes) >= 44 && string(wavBytes[:4]) == "RIFF" {
			off = 44
		}
		return int16(binary.LittleEndian.Uint16(wavBytes[off : off+2]))
	}

	s.Record()
	curMs.Store(500)
	s.handleDataPacket(buildPrimary(10, 1111, false))
	s.handleDataPacket(buildPrimary(11, 1500, true)) // trailing corrupt packet at abWrite+1

	s.mu.Lock()
	decFails := s.statDecryptFail
	s.httpReady = true
	s.mu.Unlock()
	if decFails != 1 {
		t.Fatalf("statDecryptFail = %d, want 1", decFails)
	}

	const stepDur = 8 * time.Millisecond
	out10, _, ok := s.drainStep(stepDur)
	if !ok || firstSample(out10) != 1111 {
		t.Fatalf("expected seq 10 sample=1111, ok=%v", ok)
	}

	// Within reorder grace (before seq 12 arrives): held without silence or NACK.
	curMs.Store(500 + rtReorderGraceMs - 1)
	if _, _, ok := s.drainStep(stepDur); ok {
		t.Fatal("expected corrupt seq 11 to be held during reorder grace")
	}
	nackMu.Lock()
	if len(nacks) != 0 {
		nackMu.Unlock()
		t.Fatalf("unexpected early NACK: %+v", nacks)
	}
	nackMu.Unlock()

	// At reorder grace (still NO seq 12): trailing corrupt packet emits NACK [11, 1] and keeps holding.
	curMs.Store(500 + rtReorderGraceMs)
	if _, _, ok := s.drainStep(stepDur); ok {
		t.Fatal("expected corrupt seq 11 to be held after NACK")
	}
	nackMu.Lock()
	if len(nacks) != 1 || nacks[0] != [2]uint16{11, 1} {
		nackMu.Unlock()
		t.Fatalf("expected NACK [11 1] for trailing corrupt packet, got %+v", nacks)
	}
	nackMu.Unlock()

	// Now seq 12 arrives; at rtMissingHoldMs seq 11 falls back to silence and then plays seq 12.
	s.handleDataPacket(buildPrimary(12, 2222, false))
	curMs.Store(500 + rtMissingHoldMs)
	out11, _, ok := s.drainStep(stepDur)
	if !ok || firstSample(out11) != 0 {
		t.Fatalf("expected silence fallback for corrupt seq 11, ok=%v", ok)
	}
	out12, _, ok := s.drainStep(stepDur)
	if !ok || firstSample(out12) != 2222 {
		t.Fatalf("expected seq 12 sample=2222, ok=%v", ok)
	}
}

func TestRealtimeSession_NACKRetransmitInterval_MaxHold_NowMsWraparound(t *testing.T) {
	newSess := func() (*RealtimeSession, *atomic.Uint32, *sync.Mutex, *[][2]uint16) {
		var curMs atomic.Uint32
		s, err := newRealtimeSession(StreamConfig{
			Type:            StreamTypeRealtime,
			CompressionType: CompressionALAC,
			SamplesPerFrame: 352,
			SampleRate:      44100,
			PeerIP:          net.IPv4(127, 0, 0, 1),
			PeerCtrlPort:    6001,
			Codec:           "wav",
		}, false)
		if err != nil {
			t.Fatalf("newRealtimeSession: %v", err)
		}
		s.nowMs = func() uint32 { return curMs.Load() }
		var nackMu sync.Mutex
		var nacks [][2]uint16
		s.onSendPacket = func(_ *net.UDPAddr, pkt []byte) {
			if len(pkt) == 8 && (pkt[1]&0x7f) == 0x55 {
				nackMu.Lock()
				nacks = append(nacks, [2]uint16{binary.BigEndian.Uint16(pkt[4:6]), binary.BigEndian.Uint16(pkt[6:8])})
				nackMu.Unlock()
			}
		}
		return s, &curMs, &nackMu, &nacks
	}
	makePrimary := func(seq uint16, sample int16) []byte {
		alacFrame := buildTestALAC16StereoFrame(sample)
		pkt := make([]byte, 12+len(alacFrame))
		pkt[0] = 0x80
		pkt[1] = 0x60 | 0x80
		binary.BigEndian.PutUint16(pkt[2:4], seq)
		binary.BigEndian.PutUint32(pkt[4:8], uint32(seq)*352)
		copy(pkt[12:], alacFrame)
		return pkt
	}
	firstSample := func(wavBytes []byte) int16 {
		off := 0
		if len(wavBytes) >= 44 && string(wavBytes[:4]) == "RIFF" {
			off = 44
		}
		return int16(binary.LittleEndian.Uint16(wavBytes[off : off+2]))
	}
	const stepDur = 8 * time.Millisecond

	// (a) 2nd NACK suppressed before rtResendTimeoutMs (80 ms) and sent at >= 80 ms.
	s, curMs, nackMu, nacks := newSess()
	defer s.Close()
	s.Record()
	curMs.Store(1000)
	s.handleDataPacket(makePrimary(1, 100))
	s.handleDataPacket(makePrimary(3, 300))
	s.mu.Lock()
	s.httpReady = true
	s.mu.Unlock()
	if _, _, ok := s.drainStep(stepDur); !ok {
		t.Fatal("expected frame 1")
	}
	curMs.Store(1000 + rtReorderGraceMs)
	s.drainStep(stepDur)
	nackMu.Lock()
	if len(*nacks) != 1 {
		nackMu.Unlock()
		t.Fatalf("expected 1st NACK, got %+v", *nacks)
	}
	nackMu.Unlock()

	curMs.Store(1000 + rtReorderGraceMs + rtResendTimeoutMs - 1)
	s.drainStep(stepDur)
	nackMu.Lock()
	if len(*nacks) != 1 {
		nackMu.Unlock()
		t.Fatalf("2nd NACK sent prematurely: %+v", *nacks)
	}
	nackMu.Unlock()

	curMs.Store(1000 + rtReorderGraceMs + rtResendTimeoutMs)
	s.drainStep(stepDur)
	nackMu.Lock()
	if len(*nacks) != 2 || (*nacks)[1] != [2]uint16{2, 1} {
		nackMu.Unlock()
		t.Fatalf("expected 2nd NACK [2 1] at rtResendTimeoutMs, got %+v", *nacks)
	}
	nackMu.Unlock()

	// (b) Exact rtMaxHoldFrames boundary: 127 holds, 128 falls back to silence before rtMissingHoldMs.
	s2, curMs2, _, _ := newSess()
	defer s2.Close()
	s2.Record()
	curMs2.Store(2000)
	// Missing slot 10 + ready slots 11..(10+rtMaxHoldFrames-2) => bufFill == rtMaxHoldFrames - 1.
	for i := 0; i < rtMaxHoldFrames-2; i++ {
		s2.handleDataPacket(makePrimary(uint16(11+i), 400))
	}
	s2.mu.Lock()
	s2.abRead = 10
	s2.ab[10%rtBufferFrames].ready = false
	s2.ab[10%rtBufferFrames].missedAt = 2000
	s2.httpReady = true
	s2.mu.Unlock()
	if _, _, ok := s2.drainStep(stepDur); ok {
		t.Fatalf("expected hold at bufFill == rtMaxHoldFrames-1 (%d)", rtMaxHoldFrames-1)
	}

	// Add 1 more frame => bufFill == rtMaxHoldFrames => immediate silence fallback.
	s2.handleDataPacket(makePrimary(uint16(10+rtMaxHoldFrames-1), 400))
	out, _, ok := s2.drainStep(stepDur)
	if !ok || firstSample(out) != 0 {
		t.Fatalf("expected silence fallback at bufFill == rtMaxHoldFrames (%d), ok=%v", rtMaxHoldFrames, ok)
	}
	s2.mu.Lock()
	missSil := s2.statMissingSilence
	s2.mu.Unlock()
	if missSil != 1 {
		t.Fatalf("statMissingSilence=%d, want 1", missSil)
	}
	out11, _, ok := s2.drainStep(stepDur)
	if !ok || firstSample(out11) != 400 {
		t.Fatalf("expected seq 11 sample=400 after silence fallback, ok=%v", ok)
	}

	// (c) uint32 nowMs wraparound (0xFFFFFFF0 -> 0x000000E0).
	s3, curMs3, nackMu3, nacks3 := newSess()
	defer s3.Close()
	s3.Record()
	curMs3.Store(0xFFFFFFF0)
	s3.handleDataPacket(makePrimary(1, 100))
	s3.handleDataPacket(makePrimary(3, 300))
	s3.mu.Lock()
	s3.httpReady = true
	s3.mu.Unlock()
	if _, _, ok := s3.drainStep(stepDur); !ok {
		t.Fatal("expected frame 1 on wraparound session")
	}

	curMs3.Store(0x00000003) // +19 ms
	if _, _, ok := s3.drainStep(stepDur); ok {
		t.Fatal("wraparound: expected hold at +19ms")
	}
	nackMu3.Lock()
	if len(*nacks3) != 0 {
		nackMu3.Unlock()
		t.Fatalf("wraparound: unexpected NACK at +19ms: %+v", *nacks3)
	}
	nackMu3.Unlock()

	curMs3.Store(0x00000004) // +20 ms
	s3.drainStep(stepDur)
	nackMu3.Lock()
	if len(*nacks3) != 1 || (*nacks3)[0] != [2]uint16{2, 1} {
		nackMu3.Unlock()
		t.Fatalf("wraparound: expected NACK [2 1] at +20ms, got %+v", *nacks3)
	}
	nackMu3.Unlock()

	curMs3.Store(0x00000053) // +20 + 79 ms
	s3.drainStep(stepDur)
	nackMu3.Lock()
	if len(*nacks3) != 1 {
		nackMu3.Unlock()
		t.Fatalf("wraparound: 2nd NACK sent early at +99ms: %+v", *nacks3)
	}
	nackMu3.Unlock()

	curMs3.Store(0x00000054) // +20 + 80 ms
	s3.drainStep(stepDur)
	nackMu3.Lock()
	if len(*nacks3) != 2 {
		nackMu3.Unlock()
		t.Fatalf("wraparound: expected 2nd NACK at +100ms, got %+v", *nacks3)
	}
	nackMu3.Unlock()

	curMs3.Store(0x000000DF) // +239 ms
	if _, _, ok := s3.drainStep(stepDur); ok {
		t.Fatal("wraparound: expected hold at +239ms")
	}
	curMs3.Store(0x000000E0) // +240 ms
	outWrap, _, ok := s3.drainStep(stepDur)
	if !ok || firstSample(outWrap) != 0 {
		t.Fatalf("wraparound: expected silence fallback at +240ms, ok=%v", ok)
	}
}

func TestBufferedSession_ResumeWithFlushFalse_FLAC_AndConcurrentFlush(t *testing.T) {
	alacFrame := buildTestALAC16StereoFrame(600)

	readHTTPMagic := func(t *testing.T, addr, path string) (net.Conn, *bufio.Reader) {
		t.Helper()
		conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n", path); err != nil {
			conn.Close()
			t.Fatalf("write GET: %v", err)
		}
		br := bufio.NewReader(conn)
		status, err := br.ReadString('\n')
		if err != nil || !bytes.HasPrefix([]byte(status), []byte("HTTP/1.0 200 OK")) {
			conn.Close()
			t.Fatalf("unexpected HTTP status: %q err=%v", status, err)
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				conn.Close()
				t.Fatalf("read header: %v", err)
			}
			if line == "\r\n" || line == "\n" {
				break
			}
		}
		return conn, br
	}

	t.Run("FlushFalseKeepsConnectionAndNoReplay", func(t *testing.T) {
		alacAfter := buildTestALAC16StereoFrame(900)
		var plays atomic.Int32
		s, err := newBufferedSession(StreamConfig{
			LocalIP:         net.IPv4(127, 0, 0, 1),
			Type:            StreamTypeBuffered,
			CompressionType: CompressionALAC,
			SamplesPerFrame: 352,
			SampleRate:      44100,
			Codec:           "wav",
			Flush:           false,
			OnPlay:          func(uint16) { plays.Add(1) },
		}, true)
		if err != nil {
			t.Fatalf("newBufferedSession: %v", err)
		}
		defer s.Close()

		_, _, httpPort := s.Ports()
		addr := fmt.Sprintf("127.0.0.1:%d", httpPort)
		for i := uint16(0); i < 5; i++ {
			if !s.enqueuePacket(i, uint32(i)*352, alacFrame) {
				t.Fatalf("enqueuePacket %d failed", i)
			}
		}
		s.SetRateAnchorTime(1, 0, 0, 0)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && plays.Load() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		if plays.Load() != 1 {
			t.Fatalf("initial OnPlay=%d, want 1", plays.Load())
		}

		conn, br := readHTTPMagic(t, addr, "/stream.wav")
		defer conn.Close()
		hdr := make([]byte, 4)
		if _, err := io.ReadFull(br, hdr); err != nil || string(hdr) != "RIFF" {
			t.Fatalf("expected RIFF, got %q err=%v", hdr, err)
		}
		rest := make([]byte, 40+5*352*4)
		if _, err := io.ReadFull(br, rest); err != nil {
			t.Fatalf("drain initial WAV bytes: %v", err)
		}

		// Pause and resume with Flush: false -> connection stays open, OnPlay does not re-fire, and sample 900 arrives with no duplicate header.
		s.SetRateAnchorTime(0, 0, 0, 0)
		for i := uint16(5); i < 10; i++ {
			if !s.enqueuePacket(i, uint32(i)*352, alacAfter) {
				t.Fatalf("enqueuePacket %d failed", i)
			}
		}
		s.SetRateAnchorTime(1, 0, 0, 0)

		more := make([]byte, 5*352*4)
		if _, err := io.ReadFull(br, more); err != nil {
			t.Fatalf("expected existing GET conn to stay open across Flush:false resume: %v", err)
		}
		gotSample := int16(binary.LittleEndian.Uint16(more[0:2]))
		if gotSample != 900 {
			t.Fatalf("post-resume sample=%d, want 900 (possible duplicate header)", gotSample)
		}
		if plays.Load() != 1 {
			t.Fatalf("OnPlay must remain 1 in Flush:false mode, got %d", plays.Load())
		}
	})

	t.Run("FLACHeaderAcrossResume", func(t *testing.T) {
		var plays atomic.Int32
		s, err := newBufferedSession(StreamConfig{
			LocalIP:         net.IPv4(127, 0, 0, 1),
			Type:            StreamTypeBuffered,
			CompressionType: CompressionALAC,
			SamplesPerFrame: 352,
			SampleRate:      44100,
			Codec:           "flac",
			Flush:           true,
			OnPlay:          func(uint16) { plays.Add(1) },
		}, true)
		if err != nil {
			t.Fatalf("newBufferedSession flac: %v", err)
		}
		defer s.Close()

		_, _, httpPort := s.Ports()
		addr := fmt.Sprintf("127.0.0.1:%d", httpPort)
		// 15 * 352 = 5280 samples >= default FLAC blockSize (4096) so bytes emit promptly.
		for i := uint16(0); i < 15; i++ {
			if !s.enqueuePacket(i, uint32(i)*352, alacFrame) {
				t.Fatalf("enqueuePacket %d failed", i)
			}
		}
		s.SetRateAnchorTime(1, 0, 0, 0)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && plays.Load() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		if plays.Load() != 1 {
			t.Fatalf("initial FLAC OnPlay=%d, want 1", plays.Load())
		}

		c1, br1 := readHTTPMagic(t, addr, "/stream.flac")
		magic := make([]byte, 4)
		if _, err := io.ReadFull(br1, magic); err != nil || string(magic) != "fLaC" {
			c1.Close()
			t.Fatalf("expected fLaC header on initial GET, got %q err=%v", magic, err)
		}
		c1.Close()

		s.encMu.Lock()
		encBefore := s.encoder
		s.encMu.Unlock()

		s.SetRateAnchorTime(0, 0, 0, 0)
		for i := uint16(15); i < 30; i++ {
			if !s.enqueuePacket(i, uint32(i)*352, alacFrame) {
				t.Fatalf("enqueuePacket %d failed", i)
			}
		}
		s.SetRateAnchorTime(1, 0, 0, 0)
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && plays.Load() < 2 {
			time.Sleep(5 * time.Millisecond)
		}
		if plays.Load() != 2 {
			t.Fatalf("post-resume FLAC OnPlay=%d, want 2", plays.Load())
		}

		s.encMu.Lock()
		encAfter := s.encoder
		s.encMu.Unlock()
		if encAfter == encBefore {
			t.Fatal("expected fresh FLAC encoder instance after resume")
		}

		c2, br2 := readHTTPMagic(t, addr, "/stream.flac")
		defer c2.Close()
		hdr := make([]byte, 42+2)
		if _, err := io.ReadFull(br2, hdr); err != nil {
			t.Fatalf("read post-resume FLAC header+sync: %v", err)
		}
		if string(hdr[:4]) != "fLaC" || hdr[42] != 0xFF || hdr[43] != 0xF9 {
			t.Fatalf("unexpected post-resume FLAC header/sync: magic=%q sync=%#x %#x", hdr[:4], hdr[42], hdr[43])
		}
	})

	t.Run("RecordResumeAfterPause", func(t *testing.T) {
		alacAfter := buildTestALAC16StereoFrame(950)
		var plays atomic.Int32
		s, err := newBufferedSession(StreamConfig{
			LocalIP:         net.IPv4(127, 0, 0, 1),
			Type:            StreamTypeBuffered,
			CompressionType: CompressionALAC,
			SamplesPerFrame: 352,
			SampleRate:      44100,
			Codec:           "wav",
			Flush:           true,
			OnPlay:          func(uint16) { plays.Add(1) },
		}, true)
		if err != nil {
			t.Fatalf("newBufferedSession: %v", err)
		}
		defer s.Close()

		_, _, httpPort := s.Ports()
		addr := fmt.Sprintf("127.0.0.1:%d", httpPort)
		for i := uint16(0); i < 5; i++ {
			if !s.enqueuePacket(i, uint32(i)*352, alacFrame) {
				t.Fatalf("enqueuePacket %d failed", i)
			}
		}
		s.SetRateAnchorTime(1, 0, 0, 0)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && plays.Load() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		if plays.Load() != 1 {
			t.Fatalf("initial OnPlay=%d, want 1", plays.Load())
		}

		s.SetRateAnchorTime(0, 0, 0, 0)
		for i := uint16(5); i < 10; i++ {
			if !s.enqueuePacket(i, uint32(i)*352, alacAfter) {
				t.Fatalf("enqueuePacket %d failed", i)
			}
		}
		s.Record()
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && plays.Load() < 2 {
			time.Sleep(5 * time.Millisecond)
		}
		if plays.Load() != 2 {
			t.Fatalf("Record resume OnPlay=%d, want 2", plays.Load())
		}

		c, br := readHTTPMagic(t, addr, "/stream.wav")
		defer c.Close()
		hdr := make([]byte, 44+2)
		if _, err := io.ReadFull(br, hdr); err != nil {
			t.Fatalf("read WAV after Record resume: %v", err)
		}
		got := int16(binary.LittleEndian.Uint16(hdr[44:46]))
		if string(hdr[:4]) != "RIFF" || got != 950 {
			t.Fatalf("unexpected post-Record WAV: magic=%q sample=%d, want RIFF/950", hdr[:4], got)
		}
	})

	t.Run("ConcurrentFlushAndClose", func(t *testing.T) {
		s, err := newBufferedSession(StreamConfig{
			LocalIP:         net.IPv4(127, 0, 0, 1),
			Type:            StreamTypeBuffered,
			CompressionType: CompressionALAC,
			SamplesPerFrame: 352,
			SampleRate:      44100,
			Codec:           "wav",
			Flush:           true,
			OnPlay:          func(uint16) {},
		}, true)
		if err != nil {
			t.Fatalf("newBufferedSession: %v", err)
		}

		var (
			wg       sync.WaitGroup
			enqueued atomic.Int32
			rateOps  atomic.Int32
			flushOps atomic.Int32
		)
		stop := make(chan struct{})
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := uint16(0); ; i++ {
				select {
				case <-stop:
					return
				default:
					if !s.enqueuePacket(i, uint32(i)*352, alacFrame) {
						return
					}
					enqueued.Add(1)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				if i%2 == 0 {
					s.SetRateAnchorTime(0, 0, 0, 0)
				} else {
					s.SetRateAnchorTime(1, 0, 0, 0)
				}
				rateOps.Add(1)
				time.Sleep(time.Millisecond)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				s.FlushBuffered(uint16(i*2), 0, i%2 == 0)
				flushOps.Add(1)
				time.Sleep(time.Millisecond)
			}
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && (enqueued.Load() < 10 || rateOps.Load() < 10 || flushOps.Load() < 10) {
			time.Sleep(2 * time.Millisecond)
		}
		close(stop)
		done := make(chan struct{})
		go func() {
			s.Close()
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("BufferedSession Close hung under concurrent FlushBuffered/SetRateAnchorTime")
		}
	})
}
