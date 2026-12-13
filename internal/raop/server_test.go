package raop

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockSession struct {
	mu          sync.Mutex
	recordCalls int
	lastSeq     uint16
	lastRTP     uint32
	flushCalls  int
	closed      bool
}

func (m *mockSession) Ports() (uint16, uint16, uint16, uint16) { return 6001, 6002, 6003, 6004 }
func (m *mockSession) Record(seq uint16, rtp uint32) {
	m.mu.Lock()
	m.recordCalls++
	m.lastSeq = seq
	m.lastRTP = rtp
	m.mu.Unlock()
}
func (m *mockSession) Flush(seq uint16, rtp uint32, silenceOnly bool) bool {
	m.mu.Lock()
	m.flushCalls++
	m.mu.Unlock()
	return !silenceOnly
}
func (m *mockSession) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
}

func sendRTSP(t *testing.T, conn net.Conn, raw string) string {
	t.Helper()
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	var b strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString(line)
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	return b.String()
}

func TestParseVolumeDBBoundaries(t *testing.T) {
	tests := []struct {
		body   string
		want   float64
		wantOK bool
	}{
		{"volume: -144.000000\r\n", 0.0, true},
		{"volume: -200.0\r\n", 0.0, true},
		{"volume: -30.0\r\n", 0.0, true},
		{"volume: -15.0\r\n", 0.5, true},
		{"volume: 0.0\r\n", 1.0, true},
		{"volume: 10.0\r\n", 1.0, true},  // clamped > 1
		{"volume: -40.0\r\n", 0.0, true}, // clamped < 0
		{"notvolume: 1\r\n", 0, false},
	}
	for _, tc := range tests {
		got, ok := ParseVolumeDB(tc.body)
		if ok != tc.wantOK || (ok && math.Abs(got-tc.want) > 1e-6) {
			t.Fatalf("ParseVolumeDB(%q) = (%v,%v) want (%v,%v)", tc.body, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestRTSPServer_LifecycleAndBoundaries(t *testing.T) {
	var mu sync.Mutex
	var events []Event
	var mock *mockSession
	var gotSetup StreamSetup

	srv, err := NewServer(ServerConfig{
		Host:      net.IPv4(127, 0, 0, 1),
		MAC:       [6]byte{0xbb, 0xbb, 1, 2, 3, 4},
		Codec:     "flac",
		Flush:     true,
		Latencies: "1000:2000",
		OnEvent: func(ev Event) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
		SessionFactory: func(setup StreamSetup) (StreamSession, error) {
			mu.Lock()
			gotSetup = setup
			mock = &mockSession{}
			mu.Unlock()
			return mock, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", srv.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// 1. OPTIONS without CSeq must not crash and must include Audio-Jack-Status.
	resp := sendRTSP(t, conn, "OPTIONS * RTSP/1.0\r\nApple-Challenge: AAAAAAAAAAAAAAAA\r\n\r\n")
	if !strings.Contains(resp, "200 OK") || !strings.Contains(resp, "Apple-Response:") || !strings.Contains(resp, "Audio-Jack-Status:") {
		t.Fatalf("unexpected OPTIONS response:\n%s", resp)
	}

	// 2. Unknown method returns 501 Not Implemented.
	resp = sendRTSP(t, conn, "FOOBAR * RTSP/1.0\r\nCSeq: 2\r\n\r\n")
	if !strings.Contains(resp, "501 Not Implemented") || !strings.Contains(resp, "CSeq: 2") {
		t.Fatalf("unexpected unknown method response:\n%s", resp)
	}

	// 3. FLUSH / TEARDOWN before SETUP must not panic.
	resp = sendRTSP(t, conn, "FLUSH * RTSP/1.0\r\nCSeq: 3\r\n\r\n")
	if !strings.Contains(resp, "200 OK") {
		t.Fatalf("unexpected pre-SETUP FLUSH response:\n%s", resp)
	}

	// 4. ANNOUNCE with OAEP key + AES IV + fmtp.
	aesKey := []byte("0123456789abcdef")
	ct, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, &airportPrivKey.PublicKey, aesKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	sdp := fmt.Sprintf("v=0\r\na=rsaaeskey:%s\r\na=aesiv:%s\r\na=fmtp:96 352 0 16 40 10 14 2 255 0 0 44100\r\n",
		EncodeBase64Unpadded(ct), EncodeBase64Unpadded([]byte("fedcba9876543210")))
	announceReq := fmt.Sprintf("ANNOUNCE rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 4\r\nContent-Length: %d\r\n\r\n%s", len(sdp), sdp)
	resp = sendRTSP(t, conn, announceReq)
	if !strings.Contains(resp, "200 OK") {
		t.Fatalf("ANNOUNCE failed:\n%s", resp)
	}

	// 5. SETUP.
	resp = sendRTSP(t, conn, "SETUP rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 5\r\nTransport: RTP/AVP/UDP;unicast;mode=record;control_port=5001;timing_port=5002\r\n\r\n")
	if !strings.Contains(resp, "200 OK") || !strings.Contains(resp, "server_port=6003") || !strings.Contains(resp, "Session: DEADBEEF") {
		t.Fatalf("SETUP failed:\n%s", resp)
	}
	if len(gotSetup.AESKey) != 16 || len(gotSetup.FMTP) != 12 || gotSetup.PeerCtrl != 5001 || gotSetup.PeerTiming != 5002 {
		t.Fatalf("unexpected StreamSetup: %+v", gotSetup)
	}

	// 6. RECORD.
	resp = sendRTSP(t, conn, "RECORD rtsp://127.0.0.1/1 RTSP/1.0\r\nCSeq: 6\r\nRTP-Info: seq=1234;rtptime=567890\r\n\r\n")
	if !strings.Contains(resp, "Audio-Latency: 44100") {
		t.Fatalf("expected Audio-Latency header on RECORD:\n%s", resp)
	}
	if mock.lastSeq != 1234 || mock.lastRTP != 567890 {
		t.Fatalf("unexpected RECORD values: seq=%d rtp=%d", mock.lastSeq, mock.lastRTP)
	}

	// 7. SET_PARAMETER volume + DMAP metadata.
	volBody := "volume: -15.0\r\n"
	resp = sendRTSP(t, conn, fmt.Sprintf("SET_PARAMETER * RTSP/1.0\r\nCSeq: 7\r\nContent-Length: %d\r\n\r\n%s", len(volBody), volBody))
	if !strings.Contains(resp, "200 OK") {
		t.Fatalf("SET_PARAMETER volume failed:\n%s", resp)
	}

	dmapBody := dmapTag("mlit", dmapTag("minm", []byte("Song Title")))
	resp = sendRTSP(t, conn, fmt.Sprintf("SET_PARAMETER * RTSP/1.0\r\nCSeq: 8\r\nContent-Type: application/x-dmap-tagged\r\nContent-Length: %d\r\n\r\n%s", len(dmapBody), string(dmapBody)))
	if !strings.Contains(resp, "200 OK") {
		t.Fatalf("SET_PARAMETER DMAP failed:\n%s", resp)
	}

	// 8. TEARDOWN closes session cleanly.
	resp = sendRTSP(t, conn, "TEARDOWN * RTSP/1.0\r\nCSeq: 9\r\n\r\n")
	if !strings.Contains(resp, "200 OK") {
		t.Fatalf("TEARDOWN failed:\n%s", resp)
	}
	time.Sleep(20 * time.Millisecond)
	mock.mu.Lock()
	closed := mock.closed
	mock.mu.Unlock()
	if !closed {
		t.Fatal("expected StreamSession to be closed on TEARDOWN")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 4 {
		t.Fatalf("expected stream/volume/metadata/stop events, got %+v", events)
	}
}
