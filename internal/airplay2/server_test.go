package airplay2

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"airsonos/internal/airplay2/hap"
	"airsonos/internal/mdns"

	"github.com/brutella/hap/tlv8"
	"github.com/tadglines/go-pkgs/crypto/srp"
	"howett.net/plist"
)

type stubTiming struct {
	port   uint16
	mu     sync.Mutex
	closed bool
}

func (t *stubTiming) Port() uint16 { return t.port }
func (t *stubTiming) Close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
}
func (t *stubTiming) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

type stubEventChannel struct {
	port   uint16
	mu     sync.Mutex
	closed bool
}

func (e *stubEventChannel) Port() uint16             { return e.port }
func (e *stubEventChannel) SendPlay() error          { return nil }
func (e *stubEventChannel) SendPause() error         { return nil }
func (e *stubEventChannel) SendStop() error          { return nil }
func (e *stubEventChannel) SendVolume(float64) error { return nil }
func (e *stubEventChannel) Close() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
}
func (e *stubEventChannel) isClosed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

type stubAudioSession struct {
	cfg StreamConfig

	mu          sync.Mutex
	recorded    bool
	rateHistory []float64
	flushCalls  int
	closed      bool
}

func (a *stubAudioSession) Type() int { return a.cfg.Type }
func (a *stubAudioSession) Ports() (uint16, uint16, uint16) {
	if a.cfg.Type == StreamTypeRealtime {
		return 6100, 6101, 6102
	}
	return 7100, 0, 7102
}
func (a *stubAudioSession) AudioBufferSize() uint32 { return DefaultAudioBufferSize }
func (a *stubAudioSession) Record() {
	a.mu.Lock()
	a.recorded = true
	a.mu.Unlock()
}
func (a *stubAudioSession) SetRateAnchorTime(rate float64, _ uint32, _, _ uint64) {
	a.mu.Lock()
	a.rateHistory = append(a.rateHistory, rate)
	a.mu.Unlock()
}
func (a *stubAudioSession) Flush(_ uint16, _ uint32, _ bool) bool {
	a.mu.Lock()
	a.flushCalls++
	a.mu.Unlock()
	return true
}
func (a *stubAudioSession) FlushBuffered(_ uint16, _ uint32, _ bool) bool {
	a.mu.Lock()
	a.flushCalls++
	a.mu.Unlock()
	return true
}
func (a *stubAudioSession) Close() {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
}
func (a *stubAudioSession) isClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

// clientSRPContext creates an RFC 5054 3072-bit SHA-512 SRP-6a client matching Apple HAP.
func clientSRP(t *testing.T, salt []byte) *srp.ClientSession {
	t.Helper()
	kdf := func(s, pin []byte) []byte {
		d := sha512.New()
		d.Write([]byte("Pair-Setup"))
		d.Write([]byte(":"))
		d.Write(pin)
		inner := d.Sum(nil)

		d.Reset()
		d.Write(s)
		d.Write(inner)
		return d.Sum(nil)
	}
	ctx, err := srp.NewSRP("rfc5054.3072", sha512.New, kdf)
	if err != nil {
		t.Fatalf("srp.NewSRP: %v", err)
	}
	return ctx.NewClientSession([]byte("Pair-Setup"), []byte("3939"))
}

type rawTestResp struct {
	Proto      string
	StatusCode int
	Headers    map[string]string
	Body       []byte
}

func sendTestReq(t *testing.T, rw io.ReadWriter, br *bufio.Reader, method, target, proto string, hdrs [][2]string, body []byte) rawTestResp {
	t.Helper()
	var req bytes.Buffer
	fmt.Fprintf(&req, "%s %s %s\r\n", method, target, proto)
	hasCL := false
	for _, h := range hdrs {
		if strings.EqualFold(h[0], "Content-Length") {
			hasCL = true
		}
		fmt.Fprintf(&req, "%s: %s\r\n", h[0], h[1])
	}
	if !hasCL && len(body) > 0 {
		fmt.Fprintf(&req, "Content-Length: %d\r\n", len(body))
	}
	req.WriteString("\r\n")
	if len(body) > 0 {
		req.Write(body)
	}
	if _, err := rw.Write(req.Bytes()); err != nil {
		t.Fatalf("write %s %s: %v", method, target, err)
	}

	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status %s %s: %v", method, target, err)
	}
	parts := strings.Fields(strings.TrimSpace(statusLine))
	if len(parts) < 2 {
		t.Fatalf("malformed status line %q", statusLine)
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil {
		t.Fatalf("bad status code %q: %v", parts[1], err)
	}
	respHdrs := make(map[string]string)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read header %s %s: %v", method, target, err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			respHdrs[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	var respBody []byte
	if clStr := respHdrs["content-length"]; clStr != "" {
		if cl, err := strconv.Atoi(clStr); err == nil && cl > 0 {
			respBody = make([]byte, cl)
			if _, err := io.ReadFull(br, respBody); err != nil {
				t.Fatalf("read body %s %s: %v", method, target, err)
			}
		}
	}
	return rawTestResp{
		Proto:      parts[0],
		StatusCode: code,
		Headers:    respHdrs,
		Body:       respBody,
	}
}

func doTransientPair(t *testing.T, raw net.Conn) (net.Conn, *bufio.Reader) {
	t.Helper()
	br := bufio.NewReader(raw)

	// Exact 9-byte raw TLV8 body sent with Content-Type: application/x-apple-binary-plist (Phase 0 quirk).
	m1 := []byte{
		hap.TagMethod, 0x01, hap.MethodPairSetup,
		hap.TagState, 0x01, hap.StateM1,
		hap.TagFlags, 0x01, byte(hap.FlagTransient),
	}
	r2 := sendTestReq(t, raw, br, "POST", "/pair-setup", "RTSP/1.0", [][2]string{
		{"CSeq", "3"},
		{"Content-Type", "application/x-apple-binary-plist"},
		{"X-Apple-HKP", "4"},
	}, m1)
	if r2.StatusCode != 200 {
		t.Fatalf("pair-setup M1 status = %d", r2.StatusCode)
	}
	var m2 struct {
		Salt      []byte `tlv8:"2,optional"`
		PublicKey []byte `tlv8:"3,optional"`
		State     byte   `tlv8:"6,optional"`
		Error     byte   `tlv8:"7,optional"`
	}
	if err := tlv8.Unmarshal(r2.Body, &m2); err != nil || m2.State != hap.StateM2 || m2.Error != 0 {
		t.Fatalf("unexpected M2: err=%v state=%d tlvErr=%d", err, m2.State, m2.Error)
	}

	cs := clientSRP(t, m2.Salt)
	srpKey, err := cs.ComputeKey(m2.Salt, m2.PublicKey)
	if err != nil {
		t.Fatalf("client ComputeKey: %v", err)
	}
	proofM1 := cs.ComputeAuthenticator()
	m3Body, err := tlv8.Marshal(struct {
		PublicKey []byte `tlv8:"3"`
		Proof     []byte `tlv8:"4"`
		State     byte   `tlv8:"6"`
	}{
		PublicKey: cs.GetA(),
		Proof:     proofM1,
		State:     hap.StateM3,
	})
	if err != nil {
		t.Fatalf("marshal M3: %v", err)
	}
	r4 := sendTestReq(t, raw, br, "POST", "/pair-setup", "RTSP/1.0", [][2]string{
		{"CSeq", "4"},
		{"Content-Type", "application/x-apple-binary-plist"},
		{"X-Apple-HKP", "4"},
	}, m3Body)
	if r4.StatusCode != 200 {
		t.Fatalf("pair-setup M3 status = %d", r4.StatusCode)
	}
	var m4 struct {
		Proof []byte `tlv8:"4,optional"`
		State byte   `tlv8:"6,optional"`
		Error byte   `tlv8:"7,optional"`
	}
	if err := tlv8.Unmarshal(r4.Body, &m4); err != nil || m4.State != hap.StateM4 || m4.Error != 0 {
		t.Fatalf("unexpected M4: err=%v state=%d tlvErr=%d", err, m4.State, m4.Error)
	}
	if !cs.VerifyServerAuthenticator(m4.Proof) {
		t.Fatal("client failed to verify server SRP M4 proof")
	}

	// DeriveControlKeys returns (serverRead, serverWrite); swap for client side.
	srvRead, srvWrite, err := hap.DeriveControlKeys(srpKey)
	if err != nil {
		t.Fatalf("DeriveControlKeys: %v", err)
	}
	encClient, err := hap.NewEncryptedConn(raw, srvWrite, srvRead)
	if err != nil {
		t.Fatalf("NewEncryptedConn: %v", err)
	}
	return encClient, bufio.NewReader(encClient)
}

func newTestServer(t *testing.T, onEvent func(Event), timingFn TimingFactory, eventFn EventChannelFactory, audioFn AudioSessionFactory) *Server {
	t.Helper()
	mac := [6]byte{0xbb, 0xbb, 0x11, 0x22, 0x33, 0x44}
	srv, err := NewServer(ServerConfig{
		Host:                net.IPv4(127, 0, 0, 1),
		MAC:                 mac,
		Name:                "Office+",
		UDN:                 "uuid:RINCON_TEST_AP2",
		Codec:               "flac",
		Flush:               true,
		Latencies:           "1000:2000",
		Pairing:             nil,
		TimingFactory:       timingFn,
		EventChannelFactory: eventFn,
		AudioSessionFactory: audioFn,
		OnEvent:             onEvent,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestBuildInfoPlist(t *testing.T) {
	udn := "uuid:RINCON_INFO_TEST"
	priv := mdns.DeriveEd25519Key(udn)
	pub := []byte(priv.Public().(ed25519.PublicKey))
	txtBlob := mdns.EncodeTXTRecord(mdns.AirPlay2TXT(mdns.AirPlay2Config{
		MAC:          [6]byte{0xbb, 0xbb, 0x11, 0x22, 0x33, 0x44},
		Name:         "Living Room+",
		DeviceUUID:   mdns.DeriveUUID(udn),
		PublicKeyHex: fmt.Sprintf("%x", pub),
	}))
	b, err := BuildInfoPlist(InfoConfig{
		DeviceID:   "bb:bb:11:22:33:44",
		Name:       "Living Room+",
		PI:         mdns.DeriveUUID(udn),
		PK:         pub,
		TxtAirPlay: txtBlob,
	})
	if err != nil {
		t.Fatalf("BuildInfoPlist: %v", err)
	}

	var parsed map[string]any
	if _, err := plist.Unmarshal(b, &parsed); err != nil {
		t.Fatalf("plist.Unmarshal: %v", err)
	}
	if devID, _ := parsed["deviceID"].(string); devID != "bb:bb:11:22:33:44" {
		t.Fatalf("deviceID = %q, want %q (keys=%v)", devID, "bb:bb:11:22:33:44", parsed)
	}
	if _, hasLower := parsed["deviceid"]; hasLower {
		t.Fatal("unexpected lowercase deviceid key in /info plist")
	}
	ft, ok := parsed["features"].(uint64)
	if !ok {
		t.Fatalf("features missing or wrong type: %T", parsed["features"])
	}
	if ft&mdns.FeatureBufferedAudio == 0 {
		t.Fatal("expected Bit 40 (BufferedAudio) ON in /info features")
	}
	if ft&mdns.FeaturePTP == 0 {
		t.Fatal("expected Bit 41 (PTP) ON in /info features")
	}
	if fex, _ := parsed["featuresEx"].(string); fex != mdns.FormatFeaturesEx(ft) {
		t.Fatalf("featuresEx = %q, want %q", fex, mdns.FormatFeaturesEx(ft))
	}
	if pk, _ := parsed["pk"].([]byte); len(pk) != 32 {
		t.Fatalf("pk len = %d, want 32", len(pk))
	}
	if txtOut, _ := parsed["txtAirPlay"].([]byte); !bytes.Equal(txtOut, txtBlob) {
		t.Fatalf("txtAirPlay mismatch: got %d bytes, want %d", len(txtOut), len(txtBlob))
	}
	if sf, _ := parsed["supportedFormats"].(map[string]any); sf == nil || sf["audioStream"] != uint64(0x40000) || sf["bufferStream"] != uint64(0x440000) {
		t.Fatalf("unexpected supportedFormats: %+v", parsed["supportedFormats"])
	}
	if vv, _ := parsed["vv"].(uint64); vv != 1 {
		t.Fatalf("vv = %v (%T), want 1", parsed["vv"], parsed["vv"])
	}
	if vct, _ := parsed["volumeControlType"].(uint64); vct != 3 {
		t.Fatalf("volumeControlType = %v (%T), want 3", parsed["volumeControlType"], parsed["volumeControlType"])
	}
	if keep, _ := parsed["keepAliveLowPower"].(bool); !keep {
		t.Fatal("expected keepAliveLowPower=true")
	}
	if statsBody, _ := parsed["keepAliveSendStatsAsBody"].(bool); statsBody {
		t.Fatal("expected keepAliveSendStatsAsBody=false")
	}
	if fmts, _ := parsed["audioFormats"].([]any); len(fmts) != 2 {
		t.Fatalf("audioFormats len = %d, want 2", len(fmts))
	}
	if lats, _ := parsed["audioLatencies"].([]any); len(lats) != 2 {
		t.Fatalf("audioLatencies len = %d, want 2", len(lats))
	}
}

func TestServer_FullTransientHandshakeAndSetup(t *testing.T) {
	var (
		evMu   sync.Mutex
		events []Event
	)
	recordEv := func(ev Event) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
	}

	timingCalls := 0
	timing := &stubTiming{port: 5501}
	var lastEvCh *stubEventChannel
	var lastAudio *stubAudioSession

	srv := newTestServer(t, recordEv,
		func(net.IP, uint16, uint16) (TimingSession, error) {
			timingCalls++
			return timing, nil
		},
		func(net.IP, uint16, uint16, [32]byte, [32]byte) (EventChannel, error) {
			lastEvCh = &stubEventChannel{port: 5502}
			return lastEvCh, nil
		},
		func(cfg StreamConfig) (AudioSession, error) {
			lastAudio = &stubAudioSession{cfg: cfg}
			return lastAudio, nil
		},
	)

	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		srv.serveConn(ctx, serverConn)
	}()
	defer clientConn.Close()

	br := bufio.NewReader(clientConn)

	// 1. GET /info with {"qualifier":["txtAirPlay"]}
	infoReqBody, _ := MarshalBinaryPlist(map[string]any{"qualifier": []string{"txtAirPlay"}})
	infoResp := sendTestReq(t, clientConn, br, "GET", "/info", "RTSP/1.0", [][2]string{
		{"CSeq", "0"},
		{"Content-Type", "application/x-apple-binary-plist"},
	}, infoReqBody)
	if infoResp.StatusCode != 200 || infoResp.Headers["cseq"] != "0" {
		t.Fatalf("GET /info failed: %+v", infoResp)
	}
	var infoOut map[string]any
	if err := UnmarshalBinaryPlist(infoResp.Body, &infoOut); err != nil || infoOut["name"] != "Office+" {
		t.Fatalf("invalid /info plist: err=%v out=%v", err, infoOut)
	}
	if srv.MDNSConfig().Features&mdns.FeatureAudioAES128MFiSAPv1 == 0 {
		t.Fatalf("expected mDNS features to keep Bit 26 (speaker icon) ON, got 0x%X", srv.MDNSConfig().Features)
	}
	if txtOut, _ := infoOut["txtAirPlay"].([]byte); len(txtOut) == 0 {
		t.Fatalf("expected non-empty txtAirPlay in /info response")
	}
	if preFeat, ok := infoOut["features"].(uint64); !ok || preFeat&mdns.FeatureAudioAES128MFiSAPv1 != 0 {
		t.Fatalf("expected pre-auth /info to clear Bit 26, got %v (ok=%v)", infoOut["features"], ok)
	}

	// 2. Unpaired POST /pair-verify probes (X-Apple-HKP: 6 and 3) -> 200 + M2 Error=Authentication.
	pvM1, err := tlv8.Marshal(struct {
		PublicKey []byte `tlv8:"3"`
		State     byte   `tlv8:"6"`
	}{
		PublicKey: bytes.Repeat([]byte{0x55}, 32),
		State:     hap.StateM1,
	})
	if err != nil {
		t.Fatalf("marshal pair-verify M1: %v", err)
	}
	for i, hkp := range []string{"6", "3"} {
		pvResp := sendTestReq(t, clientConn, br, "POST", "/pair-verify", "RTSP/1.0", [][2]string{
			{"CSeq", strconv.Itoa(i + 1)},
			{"Content-Type", "application/octet-stream"},
			{"X-Apple-HKP", hkp},
		}, pvM1)
		if pvResp.StatusCode != 200 {
			t.Fatalf("unpaired pair-verify HKP=%s status=%d", hkp, pvResp.StatusCode)
		}
		var out struct {
			State byte `tlv8:"6,optional"`
			Error byte `tlv8:"7,optional"`
		}
		if err := tlv8.Unmarshal(pvResp.Body, &out); err != nil || out.State != hap.StateM2 || out.Error != hap.ErrorAuthentication {
			t.Fatalf("unpaired pair-verify HKP=%s unexpected TLV: err=%v state=%d tlvErr=%d", hkp, err, out.State, out.Error)
		}
	}

	// 3. Transient POST /pair-setup M1-M4 + transparent ChaCha20-Poly1305 upgrade.
	encConn, encBR := doTransientPair(t, clientConn)
	defer encConn.Close()

	// 3b. Encrypted post-auth GET /info restores Bit 26 so macOS keeps the speaker icon.
	authedInfoResp := sendTestReq(t, encConn, encBR, "GET", "/info", "RTSP/1.0", [][2]string{
		{"CSeq", "4"},
	}, nil)
	if authedInfoResp.StatusCode != 200 {
		t.Fatalf("encrypted GET /info failed: %+v", authedInfoResp)
	}
	var authedOut map[string]any
	if err := UnmarshalBinaryPlist(authedInfoResp.Body, &authedOut); err != nil {
		t.Fatalf("invalid encrypted /info plist: %v", err)
	}
	if postFeat, ok := authedOut["features"].(uint64); !ok || postFeat&mdns.FeatureAudioAES128MFiSAPv1 == 0 {
		t.Fatalf("expected post-auth /info to restore Bit 26, got %v (ok=%v)", authedOut["features"], ok)
	}

	// 4. Encrypted SETUP Phase 1: PTP accepted with eventPort, timingPort=0, and timingPeerInfo (no NTP socket);
	// NTP SETUP right after preempts session and returns eventPort + timingPort.
	ptpBody, _ := MarshalBinaryPlist(SetupRequest{TimingProtocol: "PTP"})
	ptpResp := sendTestReq(t, encConn, encBR, "SETUP", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{
		{"CSeq", "5"},
		{"Content-Type", "application/x-apple-binary-plist"},
	}, ptpBody)
	if ptpResp.StatusCode != 200 {
		t.Fatalf("PTP SETUP status = %d, want 200", ptpResp.StatusCode)
	}
	var ptpOut SetupPhase1Response
	if err := UnmarshalBinaryPlist(ptpResp.Body, &ptpOut); err != nil {
		t.Fatalf("unmarshal PTP Phase 1 response: %v", err)
	}
	if ptpOut.EventPort != 5502 || ptpOut.TimingPort != 0 {
		t.Fatalf("PTP Phase 1 ports = %+v, want event=5502 timing=0", ptpOut)
	}
	if ptpOut.TimingPeerInfo == nil || ptpOut.TimingPeerInfo.ID == "" || len(ptpOut.TimingPeerInfo.Addresses) == 0 {
		t.Fatalf("expected non-empty timingPeerInfo in PTP Phase 1 response, got %+v", ptpOut.TimingPeerInfo)
	}
	if timingCalls != 0 {
		t.Fatalf("expected TimingFactory not to be called for PTP Phase 1, got %d calls", timingCalls)
	}
	ptpEvCh := lastEvCh

	ntpBody, _ := MarshalBinaryPlist(SetupRequest{TimingProtocol: "NTP"})
	ntpResp := sendTestReq(t, encConn, encBR, "SETUP", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{
		{"CSeq", "6"},
		{"Content-Type", "application/x-apple-binary-plist"},
	}, ntpBody)
	if ntpResp.StatusCode != 200 {
		t.Fatalf("NTP SETUP Phase 1 status = %d", ntpResp.StatusCode)
	}
	if timingCalls != 1 {
		t.Fatalf("expected TimingFactory called once for NTP Phase 1, got %d calls", timingCalls)
	}
	if !ptpEvCh.isClosed() {
		t.Fatal("expected superseded PTP event channel to be closed on NTP Phase 1")
	}
	evCh := lastEvCh
	var p1Out SetupPhase1Response
	if err := UnmarshalBinaryPlist(ntpResp.Body, &p1Out); err != nil {
		t.Fatalf("unmarshal Phase 1 response: %v", err)
	}
	if p1Out.EventPort != 5502 || p1Out.TimingPort != 5501 {
		t.Fatalf("Phase 1 ports = %+v, want event=5502 timing=5501", p1Out)
	}
	if srv.EventChannel() != evCh {
		t.Fatal("expected Server.EventChannel() to return active event channel")
	}

	// 5. Encrypted SETUP Phase 2 (Type 103 AAC-LC).
	shk := bytes.Repeat([]byte{0x42}, 32)
	s2Body, _ := MarshalBinaryPlist(SetupRequest{
		Streams: []SetupStreamRequest{{
			Type:            StreamTypeBuffered,
			AudioFormat:     0x01000000,
			CompressionType: CompressionAACLC,
			SamplesPerFrame: 1024,
			SampleRate:      44100,
			SharedKey:       shk,
		}},
	})
	s2Resp := sendTestReq(t, encConn, encBR, "SETUP", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{
		{"CSeq", "7"},
		{"Content-Type", "application/x-apple-binary-plist"},
	}, s2Body)
	if s2Resp.StatusCode != 200 {
		t.Fatalf("SETUP Phase 2 (103) status = %d", s2Resp.StatusCode)
	}
	var p2Out SetupPhase2Response
	if err := UnmarshalBinaryPlist(s2Resp.Body, &p2Out); err != nil || len(p2Out.Streams) != 1 {
		t.Fatalf("unmarshal Phase 2 response: err=%v out=%+v", err, p2Out)
	}
	if p2Out.Streams[0].DataPort != 7100 || p2Out.Streams[0].AudioBufferSize != DefaultAudioBufferSize {
		t.Fatalf("unexpected buffered stream response: %+v", p2Out.Streams[0])
	}
	if lastAudio == nil || !bytes.Equal(lastAudio.cfg.SharedKey, shk) || lastAudio.cfg.CompressionType != CompressionAACLC {
		t.Fatalf("unexpected StreamConfig: %+v", lastAudio.cfg)
	}
	firstBuffered := lastAudio

	// 6. RECORD, SETRATEANCHORTIME, FLUSHBUFFERED, SET_PARAMETER, GET_PARAMETER, /feedback, /fp-setup.
	recResp := sendTestReq(t, encConn, encBR, "RECORD", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{{"CSeq", "8"}}, nil)
	if recResp.StatusCode != 200 || recResp.Headers["audio-latency"] != "44100" {
		t.Fatalf("RECORD failed: %+v", recResp)
	}
	if !firstBuffered.recorded {
		t.Fatal("expected audio.Record() to be called")
	}

	ratBody, _ := MarshalBinaryPlist(RateAnchorTimeRequest{Rate: 1, RTPTime: 44100, NetworkTimeSecs: 10, NetworkTimeFrac: 20})
	if r := sendTestReq(t, encConn, encBR, "SETRATEANCHORTIME", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{{"CSeq", "9"}}, ratBody); r.StatusCode != 200 {
		t.Fatalf("SETRATEANCHORTIME status = %d", r.StatusCode)
	}
	ratPause, _ := MarshalBinaryPlist(RateAnchorTimeRequest{Rate: 0})
	if r := sendTestReq(t, encConn, encBR, "SETRATEANCHORTIME", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{{"CSeq", "10"}}, ratPause); r.StatusCode != 200 {
		t.Fatalf("SETRATEANCHORTIME pause status = %d", r.StatusCode)
	}

	fbBody, _ := MarshalBinaryPlist(FlushBufferedRequest{FlushUntilSeq: 120, FlushUntilTS: 88200})
	if r := sendTestReq(t, encConn, encBR, "FLUSHBUFFERED", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{{"CSeq", "11"}}, fbBody); r.StatusCode != 200 {
		t.Fatalf("FLUSHBUFFERED status = %d", r.StatusCode)
	}

	// SET_PARAMETER volume & GET_PARAMETER volume
	if r := sendTestReq(t, encConn, encBR, "SET_PARAMETER", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{
		{"CSeq", "12"},
		{"Content-Type", "text/parameters"},
	}, []byte("volume: -15.0\r\n")); r.StatusCode != 200 {
		t.Fatalf("SET_PARAMETER volume status = %d", r.StatusCode)
	}
	gpResp := sendTestReq(t, encConn, encBR, "GET_PARAMETER", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{
		{"CSeq", "13"},
		{"Content-Type", "text/parameters"},
	}, []byte("volume\r\n"))
	if gpResp.StatusCode != 200 || !strings.Contains(string(gpResp.Body), "volume: -15.000000") {
		t.Fatalf("GET_PARAMETER volume = %q (status=%d)", gpResp.Body, gpResp.StatusCode)
	}

	// SET_PARAMETER DMAP metadata
	dmapBody := func(tag, val string) []byte {
		b := make([]byte, 8+len(val))
		copy(b[0:4], tag)
		binary.BigEndian.PutUint32(b[4:8], uint32(len(val)))
		copy(b[8:], val)
		return b
	}("minm", "Test Song")
	if r := sendTestReq(t, encConn, encBR, "SET_PARAMETER", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{
		{"CSeq", "14"},
		{"Content-Type", "application/x-dmap-tagged"},
	}, dmapBody); r.StatusCode != 200 {
		t.Fatalf("SET_PARAMETER DMAP status = %d", r.StatusCode)
	}

	// POST /feedback -> 200 empty plist; POST /fp-setup -> 501 without closing connection
	if r := sendTestReq(t, encConn, encBR, "POST", "/feedback", "RTSP/1.0", [][2]string{{"CSeq", "15"}}, nil); r.StatusCode != 200 {
		t.Fatalf("POST /feedback status = %d", r.StatusCode)
	}
	if r := sendTestReq(t, encConn, encBR, "POST", "/fp-setup", "RTSP/1.0", [][2]string{{"CSeq", "16"}}, []byte{1, 2, 3}); r.StatusCode != 501 {
		t.Fatalf("POST /fp-setup status = %d, want 501", r.StatusCode)
	}

	// 7. Partial TEARDOWN of type 103 keeps Phase 1 timing & event channel alive, then SETUP type 96 succeeds.
	tdPartial, _ := MarshalBinaryPlist(TeardownRequest{Streams: []TeardownStreamRequest{{Type: StreamTypeBuffered}}})
	if r := sendTestReq(t, encConn, encBR, "TEARDOWN", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{{"CSeq", "17"}}, tdPartial); r.StatusCode != 200 {
		t.Fatalf("partial TEARDOWN status = %d", r.StatusCode)
	}
	if !firstBuffered.isClosed() {
		t.Fatal("partial TEARDOWN should close buffered audio session")
	}
	if timing.isClosed() || evCh.isClosed() {
		t.Fatal("partial TEARDOWN must keep Phase 1 timing and event channel open")
	}

	// Re-SETUP type 96 realtime on the same session.
	s96Body, _ := MarshalBinaryPlist(SetupRequest{
		Streams: []SetupStreamRequest{{
			Type:            StreamTypeRealtime,
			CompressionType: CompressionALAC,
			SamplesPerFrame: 352,
			SampleRate:      44100,
			SharedKey:       shk,
			ControlPort:     5999,
		}},
	})
	s96Resp := sendTestReq(t, encConn, encBR, "SETUP", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{{"CSeq", "18"}}, s96Body)
	if s96Resp.StatusCode != 200 {
		t.Fatalf("SETUP Phase 2 (96) status = %d", s96Resp.StatusCode)
	}
	var p96Out SetupPhase2Response
	if err := UnmarshalBinaryPlist(s96Resp.Body, &p96Out); err != nil || p96Out.Streams[0].ControlPort != 6101 {
		t.Fatalf("unexpected realtime SETUP response: err=%v out=%+v", err, p96Out)
	}
	secondRealtime := lastAudio

	// 8. Full TEARDOWN closes audio + event + timing and emits EventStop.
	if r := sendTestReq(t, encConn, encBR, "TEARDOWN", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{{"CSeq", "19"}}, nil); r.StatusCode != 200 {
		t.Fatalf("full TEARDOWN status = %d", r.StatusCode)
	}
	if !secondRealtime.isClosed() || !timing.isClosed() || !evCh.isClosed() {
		t.Fatal("full TEARDOWN did not close audio, timing, and event sessions")
	}

	// handleTeardown writes the 200 OK response before emitting EventStop, so
	// poll briefly until the callback delivers all expected events.
	deadline := time.Now().Add(time.Second)
	var seenMeta, seenVol, seenStop bool
	var snapshot []Event
	for {
		seenMeta, seenVol, seenStop = false, false, false
		evMu.Lock()
		for _, e := range events {
			if e.Type == EventMetadata && e.Metadata.Title == "Test Song" {
				seenMeta = true
			}
			if e.Type == EventVolume && e.Volume > 0.49 && e.Volume < 0.51 {
				seenVol = true
			}
			if e.Type == EventStop {
				seenStop = true
			}
		}
		if seenMeta && seenVol && seenStop {
			evMu.Unlock()
			break
		}
		snapshot = append(snapshot[:0], events...)
		evMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("missing expected events: meta=%v vol=%v stop=%v all=%+v", seenMeta, seenVol, seenStop, snapshot)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServer_ConcurrentInfoProbeAndPreemption(t *testing.T) {
	var (
		mu       sync.Mutex
		timings  []*stubTiming
		eventsCh []*stubEventChannel
		audios   []*stubAudioSession
		stops    int
	)
	srv := newTestServer(t,
		func(ev Event) {
			if ev.Type == EventStop {
				mu.Lock()
				stops++
				mu.Unlock()
			}
		},
		func(net.IP, uint16, uint16) (TimingSession, error) {
			mu.Lock()
			defer mu.Unlock()
			st := &stubTiming{port: uint16(5000 + len(timings))}
			timings = append(timings, st)
			return st, nil
		},
		func(net.IP, uint16, uint16, [32]byte, [32]byte) (EventChannel, error) {
			mu.Lock()
			defer mu.Unlock()
			ec := &stubEventChannel{port: uint16(6000 + len(eventsCh))}
			eventsCh = append(eventsCh, ec)
			return ec, nil
		},
		func(cfg StreamConfig) (AudioSession, error) {
			mu.Lock()
			defer mu.Unlock()
			as := &stubAudioSession{cfg: cfg}
			audios = append(audios, as)
			return as, nil
		},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spawnPipe := func() net.Conn {
		c, s := net.Pipe()
		srv.wg.Add(1)
		go func() {
			defer srv.wg.Done()
			srv.serveConn(ctx, s)
		}()
		return c
	}

	// Client 1 establishes full stream.
	c1Raw := spawnPipe()
	defer c1Raw.Close()
	c1, br1 := doTransientPair(t, c1Raw)
	defer c1.Close()

	p1, _ := MarshalBinaryPlist(SetupRequest{TimingProtocol: "NTP"})
	if r := sendTestReq(t, c1, br1, "SETUP", "/1", "RTSP/1.0", [][2]string{{"CSeq", "1"}}, p1); r.StatusCode != 200 {
		t.Fatalf("c1 SETUP 1 status = %d", r.StatusCode)
	}
	p2, _ := MarshalBinaryPlist(SetupRequest{Streams: []SetupStreamRequest{{Type: StreamTypeBuffered, CompressionType: CompressionAACLC}}})
	if r := sendTestReq(t, c1, br1, "SETUP", "/1", "RTSP/1.0", [][2]string{{"CSeq", "2"}}, p2); r.StatusCode != 200 {
		t.Fatalf("c1 SETUP 2 status = %d", r.StatusCode)
	}

	// Client 2 opens a concurrent pre-flight /info probe -> must NOT disturb Client 1.
	c2Probe := spawnPipe()
	probeBR := bufio.NewReader(c2Probe)
	rInfo := sendTestReq(t, c2Probe, probeBR, "GET", "/info", "RTSP/1.0", [][2]string{{"CSeq", "0"}}, nil)
	if rInfo.StatusCode != 200 {
		t.Fatalf("concurrent /info failed: %d", rInfo.StatusCode)
	}
	_ = c2Probe.Close()

	if timings[0].isClosed() || eventsCh[0].isClosed() || audios[0].isClosed() {
		t.Fatal("concurrent /info probe closed Client 1 active session")
	}

	// Client 3 connects, pairs, and sends SETUP Phase 1 -> preempts Client 1 cleanly.
	c3Raw := spawnPipe()
	defer c3Raw.Close()
	c3, br3 := doTransientPair(t, c3Raw)
	defer c3.Close()
	if r := sendTestReq(t, c3, br3, "SETUP", "/2", "RTSP/1.0", [][2]string{{"CSeq", "1"}}, p1); r.StatusCode != 200 {
		t.Fatalf("c3 SETUP 1 status = %d", r.StatusCode)
	}

	if !timings[0].isClosed() || !eventsCh[0].isClosed() || !audios[0].isClosed() {
		t.Fatal("Client 3 SETUP did not preempt and close Client 1 session")
	}
	if timings[1].isClosed() || eventsCh[1].isClosed() {
		t.Fatal("Client 3 session should remain open")
	}
	mu.Lock()
	gotStops := stops
	mu.Unlock()
	if gotStops < 1 {
		t.Fatalf("expected EventStop when preempting active audio session, got %d", gotStops)
	}

	// Closing Client 1's now-displaced connection must NOT close Client 3's active session.
	_ = c1.Close()
	time.Sleep(20 * time.Millisecond)
	if timings[1].isClosed() || eventsCh[1].isClosed() {
		t.Fatal("displaced Client 1 disconnect closed Client 3 active session")
	}
}

func TestServer_TCPListenAndClose(t *testing.T) {
	srv := newTestServer(t, nil, nil, nil, nil)
	if srv.Port() == 0 {
		t.Fatal("expected non-zero bound TCP port")
	}
	cfg := srv.MDNSConfig()
	if cfg.DeviceUUID == "" || len(cfg.PublicKeyHex) != 64 {
		t.Fatalf("unexpected MDNSConfig: %+v", cfg)
	}
	if cfg.Features&mdns.FeatureBufferedAudio == 0 || cfg.Features&mdns.FeaturePTP == 0 {
		t.Fatalf("unexpected MDNS features: %#x", cfg.Features)
	}
	srv.Close()
	// Idempotent second Close must not panic.
	srv.Close()
}

func TestFairPlaySetupAndAuxEndpoints(t *testing.T) {
	srv := newTestServer(t, nil,
		func(net.IP, uint16, uint16) (TimingSession, error) {
			return &stubTiming{port: 5000}, nil
		},
		func(net.IP, uint16, uint16, [32]byte, [32]byte) (EventChannel, error) {
			return &stubEventChannel{port: 6000}, nil
		},
		func(cfg StreamConfig) (AudioSession, error) {
			return &stubAudioSession{cfg: cfg}, nil
		},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, s := net.Pipe()
	defer c.Close()
	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		srv.serveConn(ctx, s)
	}()

	encConn, encBR := doTransientPair(t, c)
	defer encConn.Close()

	// Stage 1: all 4 modes (0..3) return 142-byte FPLY payloads.
	for mode := byte(0); mode < 4; mode++ {
		req1 := make([]byte, 16)
		copy(req1[:5], []byte{'F', 'P', 'L', 'Y', 3})
		req1[14] = mode
		r := sendTestReq(t, encConn, encBR, "POST", "/fp-setup", "RTSP/1.0", [][2]string{{"CSeq", strconv.Itoa(10 + int(mode))}}, req1)
		if r.StatusCode != 200 {
			t.Fatalf("Stage 1 mode %d status = %d, want 200", mode, r.StatusCode)
		}
		if ct := r.Headers["content-type"]; ct != "application/octet-stream" {
			t.Fatalf("Stage 1 mode %d content-type = %q, want application/octet-stream", mode, ct)
		}
		if len(r.Body) != 142 || !bytes.Equal(r.Body[:4], []byte("FPLY")) {
			t.Fatalf("Stage 1 mode %d body len=%d prefix=%q", mode, len(r.Body), r.Body[:4])
		}
	}

	// Stage 1 invalid mode -> 501 Not Implemented.
	badReq := make([]byte, 16)
	copy(badReq[:5], []byte{'F', 'P', 'L', 'Y', 3})
	badReq[14] = 4
	if r := sendTestReq(t, encConn, encBR, "POST", "/fp-setup", "RTSP/1.0", [][2]string{{"CSeq", "14"}}, badReq); r.StatusCode != 501 {
		t.Fatalf("Stage 1 mode 4 status = %d, want 501", r.StatusCode)
	}

	// Stage 2: 164-byte request returns 32-byte header + trailing 20 bytes.
	req2 := make([]byte, 164)
	copy(req2[:5], []byte{'F', 'P', 'L', 'Y', 3})
	for i := 0; i < 20; i++ {
		req2[144+i] = byte(0xA0 + i)
	}
	r2 := sendTestReq(t, encConn, encBR, "POST", "/fp-setup", "RTSP/1.0", [][2]string{{"CSeq", "15"}}, req2)
	if r2.StatusCode != 200 || len(r2.Body) != 32 {
		t.Fatalf("Stage 2 status=%d bodyLen=%d, want 200 and 32", r2.StatusCode, len(r2.Body))
	}
	if !bytes.Equal(r2.Body[:12], fpStage2Header[:]) || !bytes.Equal(r2.Body[12:], req2[144:164]) {
		t.Fatalf("Stage 2 body mismatch: %x", r2.Body)
	}

	// POST /audioMode and SETPEERS -> 200 OK.
	if r := sendTestReq(t, encConn, encBR, "POST", "/audioMode", "RTSP/1.0", [][2]string{{"CSeq", "16"}}, EmptyPlist()); r.StatusCode != 200 {
		t.Fatalf("POST /audioMode status = %d, want 200", r.StatusCode)
	}
	if r := sendTestReq(t, encConn, encBR, "SETPEERS", "rtsp://127.0.0.1/1", "RTSP/1.0", [][2]string{{"CSeq", "17"}}, EmptyPlist()); r.StatusCode != 200 {
		t.Fatalf("SETPEERS status = %d, want 200", r.StatusCode)
	}

	// SETUP Phase 2 echoes AudioFormat.
	p1, _ := MarshalBinaryPlist(SetupRequest{TimingProtocol: "NTP"})
	if r := sendTestReq(t, encConn, encBR, "SETUP", "/1", "RTSP/1.0", [][2]string{{"CSeq", "18"}}, p1); r.StatusCode != 200 {
		t.Fatalf("SETUP Phase 1 status = %d", r.StatusCode)
	}
	const wantAudioFormat uint64 = 0x400000
	p2, _ := MarshalBinaryPlist(SetupRequest{
		Streams: []SetupStreamRequest{{
			Type:            StreamTypeBuffered,
			CompressionType: CompressionAACLC,
			AudioFormat:     wantAudioFormat,
		}},
	})
	s2 := sendTestReq(t, encConn, encBR, "SETUP", "/1", "RTSP/1.0", [][2]string{{"CSeq", "19"}}, p2)
	if s2.StatusCode != 200 {
		t.Fatalf("SETUP Phase 2 status = %d", s2.StatusCode)
	}
	var out2 SetupPhase2Response
	if err := UnmarshalBinaryPlist(s2.Body, &out2); err != nil || len(out2.Streams) != 1 || out2.Streams[0].AudioFormat != wantAudioFormat {
		t.Fatalf("SETUP Phase 2 AudioFormat mismatch: err=%v out=%+v", err, out2)
	}
}

func TestParseRateAnchorTimeAndFlushBuffered(t *testing.T) {
	// Integer rate = uint64(1)
	b1, err := MarshalBinaryPlist(map[string]any{
		"rate":            uint64(1),
		"rtpTime":         uint64(44100),
		"networkTimeSecs": uint64(1700000000),
		"networkTimeFrac": uint64(12345),
	})
	if err != nil {
		t.Fatalf("MarshalBinaryPlist int1: %v", err)
	}
	got1, err := ParseRateAnchorTime(b1)
	if err != nil {
		t.Fatalf("ParseRateAnchorTime uint64(1): %v", err)
	}
	if got1.Rate != 1.0 || got1.RTPTime != 44100 || got1.NetworkTimeSecs != 1700000000 || got1.NetworkTimeFrac != 12345 {
		t.Fatalf("got1 = %+v", got1)
	}

	// Integer rate = int64(0)
	b0, err := MarshalBinaryPlist(map[string]any{
		"rate": int64(0),
	})
	if err != nil {
		t.Fatalf("MarshalBinaryPlist int0: %v", err)
	}
	got0, err := ParseRateAnchorTime(b0)
	if err != nil {
		t.Fatalf("ParseRateAnchorTime int64(0): %v", err)
	}
	if got0.Rate != 0 {
		t.Fatalf("got0.Rate = %v, want 0", got0.Rate)
	}

	// Float rate = float64(1.0)
	bf, err := MarshalBinaryPlist(map[string]any{
		"rate":    float64(1.0),
		"rtpTime": uint64(88200),
	})
	if err != nil {
		t.Fatalf("MarshalBinaryPlist float: %v", err)
	}
	gotf, err := ParseRateAnchorTime(bf)
	if err != nil {
		t.Fatalf("ParseRateAnchorTime float64(1.0): %v", err)
	}
	if gotf.Rate != 1.0 || gotf.RTPTime != 88200 {
		t.Fatalf("gotf = %+v", gotf)
	}

	// 23-bit flushUntilSeq in FLUSHBUFFERED
	bfb, err := MarshalBinaryPlist(map[string]any{
		"flushFromSeq":  uint64(0x10001),
		"flushFromTS":   uint64(1000),
		"flushUntilSeq": uint64(0x12345),
		"flushUntilTS":  uint64(2000),
	})
	if err != nil {
		t.Fatalf("MarshalBinaryPlist flushBuffered: %v", err)
	}
	gotFB, err := ParseFlushBuffered(bfb)
	if err != nil {
		t.Fatalf("ParseFlushBuffered: %v", err)
	}
	if gotFB.FlushFromSeq != 0x0001 || gotFB.FlushUntilSeq != 0x2345 || gotFB.FlushFromTS != 1000 || gotFB.FlushUntilTS != 2000 {
		t.Fatalf("gotFB = %+v", gotFB)
	}

	// Empty body returns zero value without error.
	if rEmpty, err := ParseRateAnchorTime(nil); err != nil || rEmpty != (RateAnchorTimeRequest{}) {
		t.Fatalf("ParseRateAnchorTime(nil) = (%+v, %v)", rEmpty, err)
	}
	if fEmpty, err := ParseFlushBuffered(nil); err != nil || fEmpty != (FlushBufferedRequest{}) {
		t.Fatalf("ParseFlushBuffered(nil) = (%+v, %v)", fEmpty, err)
	}
}
