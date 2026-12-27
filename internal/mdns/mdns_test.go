package mdns

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/brutella/dnssd"
)

type mockServiceHandle struct {
	srv dnssd.Service
}

func (m *mockServiceHandle) UpdateText(text map[string]string, r dnssd.Responder) {
	m.srv.Text = text
}

func (m *mockServiceHandle) Service() dnssd.Service {
	return m.srv
}

type mockResponder struct {
	mu       sync.Mutex
	addCalls int
	failOn   int // 1-based Add call number to fail on (0 = never fail)
	addErr   error
	active   map[*mockServiceHandle]dnssd.Service
	removed  []*mockServiceHandle
}

func newMockResponder() *mockResponder {
	return &mockResponder{
		active: make(map[*mockServiceHandle]dnssd.Service),
	}
}

func (m *mockResponder) Add(srv dnssd.Service) (dnssd.ServiceHandle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addCalls++
	if m.failOn > 0 && m.addCalls == m.failOn {
		err := m.addErr
		if err == nil {
			err = errors.New("mock add failure")
		}
		return nil, err
	}
	h := &mockServiceHandle{srv: srv}
	m.active[h] = srv
	return h, nil
}

func (m *mockResponder) Remove(srv dnssd.ServiceHandle) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := srv.(*mockServiceHandle); ok {
		delete(m.active, h)
		m.removed = append(m.removed, h)
	}
}

func (m *mockResponder) Respond(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func (m *mockResponder) Debug(ctx context.Context, fn dnssd.ReadFunc) {}

func (m *mockResponder) snapshot() (active []dnssd.Service, addCalls int, removedCount int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.active {
		active = append(active, s)
	}
	return active, m.addCalls, len(m.removed)
}

func TestFormatRAOPInstanceBoundaries(t *testing.T) {
	mac := [6]byte{0xbb, 0xbb, 0xfd, 0x53, 0x11, 0x70}

	short := FormatRAOPInstance(mac, "Office+")
	if short != "BBBBFD531170@Office+" {
		t.Fatalf("got %q", short)
	}

	// Exactly 63 bytes: 13 prefix ("BBBBFD531170@") + 50 ASCII chars.
	exact50 := strings.Repeat("A", 50)
	gotExact := FormatRAOPInstance(mac, exact50)
	if len(gotExact) != 63 {
		t.Fatalf("len=%d want 63", len(gotExact))
	}

	// Over 63 bytes with multi-byte UTF-8 runes: must truncate <= 63 without breaking UTF-8.
	longUTF8 := strings.Repeat("ä", 40) // 80 bytes
	gotTrunc := FormatRAOPInstance(mac, longUTF8)
	if len(gotTrunc) > 63 {
		t.Fatalf("len=%d exceeds 63", len(gotTrunc))
	}
	if !utf8.ValidString(gotTrunc) {
		t.Fatalf("truncated string is invalid UTF-8: %q", gotTrunc)
	}
}

func TestRAOPTXT(t *testing.T) {
	txt := RAOPTXT("")
	if txt["am"] != "airsonos" || txt["tp"] != "UDP" || txt["sr"] != "44100" || txt["ss"] != "16" || txt["ch"] != "2" {
		t.Fatalf("unexpected TXT records: %+v", txt)
	}
	custom := RAOPTXT("sonos")
	if custom["am"] != "sonos" {
		t.Fatalf("expected custom model, got %q", custom["am"])
	}
}

func TestAirPlay2FeaturesAndFormatting(t *testing.T) {
	if DefaultAirPlay2Features&FeatureBufferedAudio == 0 {
		t.Fatalf("expected FeatureBufferedAudio (bit 40) to be ON")
	}
	if DefaultAirPlay2Features&FeaturePTP == 0 {
		t.Fatalf("expected FeaturePTP (bit 41) to be ON")
	}
	if DefaultAirPlay2Features&FeatureFairPlayAuth4 == 0 {
		t.Fatalf("expected FeatureFairPlayAuth4 (bit 14) to be ON")
	}
	if DefaultAirPlay2Features&FeatureAudioAES128MFiSAPv1 == 0 {
		t.Fatalf("expected FeatureAudioAES128MFiSAPv1 (bit 26) to be ON")
	}
	if DefaultAirPlay2Features&FeatureAuthRSA != 0 {
		t.Fatalf("expected FeatureAuthRSA (bit 23) to be OFF")
	}
	const wantMask uint64 = 0x0001C340445E4A00
	if DefaultAirPlay2Features != wantMask {
		t.Fatalf("DefaultAirPlay2Features = 0x%016X, want 0x%016X", DefaultAirPlay2Features, wantMask)
	}
	if got := FormatFeatures(DefaultAirPlay2Features); got != "0x445E4A00,0x1C340" {
		t.Fatalf("FormatFeatures(DefaultAirPlay2Features) = %q, want %q", got, "0x445E4A00,0x1C340")
	}
	if got := FormatFeatures(0); got != "0x0,0x0" {
		t.Fatalf("FormatFeatures(0) = %q, want 0x0,0x0", got)
	}
	if got := FormatFeatures(0x123456789ABCDEF0); got != "0x9ABCDEF0,0x12345678" {
		t.Fatalf("FormatFeatures(0x123456789ABCDEF0) = %q", got)
	}
}

func TestTruncateInstanceName(t *testing.T) {
	if got := TruncateInstanceName("Kitchen", 0); got != "" {
		t.Fatalf("maxLen=0: got %q, want empty", got)
	}
	if got := TruncateInstanceName("Kitchen", -5); got != "" {
		t.Fatalf("maxLen<0: got %q, want empty", got)
	}
	if got := TruncateInstanceName("Kitchen", 63); got != "Kitchen" {
		t.Fatalf("short string changed: %q", got)
	}

	exact63 := strings.Repeat("a", 63)
	if got := TruncateInstanceName(exact63, 63); got != exact63 {
		t.Fatalf("exact 63 bytes changed: len=%d", len(got))
	}

	// 4-byte emoji runes: 16 * 4 = 64 bytes -> must truncate to 15 * 4 = 60 bytes.
	emojis := strings.Repeat("🔊", 16)
	gotEmoji := TruncateInstanceName(emojis, MaxInstanceLen)
	if len(gotEmoji) != 60 || !utf8.ValidString(gotEmoji) {
		t.Fatalf("emoji truncation got len=%d valid=%v (%q)", len(gotEmoji), utf8.ValidString(gotEmoji), gotEmoji)
	}

	// Mixed ASCII + accented + emoji across boundary.
	mixed := strings.Repeat("Café🎵", 12) // ("Café" = 5B, "🎵" = 4B -> 9B * 12 = 108B)
	gotMixed := TruncateInstanceName(mixed, MaxInstanceLen)
	if len(gotMixed) > MaxInstanceLen || !utf8.ValidString(gotMixed) {
		t.Fatalf("mixed truncation invalid: len=%d valid=%v", len(gotMixed), utf8.ValidString(gotMixed))
	}
	if len(gotMixed) != 63 {
		t.Fatalf("expected 63 bytes (7 * 9B), got %d", len(gotMixed))
	}

	if got := TruncateInstanceName("🔊", 3); got != "" {
		t.Fatalf("expected empty when first rune exceeds maxLen, got %q", got)
	}
}

func TestAirPlay2TXTAndRAOPTXT(t *testing.T) {
	mac := [6]byte{0xbb, 0xbb, 0xfd, 0x53, 0x11, 0x70}
	key := DeriveEd25519Key("RINCON_TEST123")
	pubHex := hex.EncodeToString(key.Public().(ed25519.PublicKey))
	uuid := DeriveUUID("RINCON_TEST123")

	cfg := AirPlay2Config{
		MAC:          mac,
		Name:         "Living Room",
		DeviceUUID:   uuid,
		PublicKeyHex: pubHex,
	}

	ap := AirPlay2TXT(cfg)
	wantAP := map[string]string{
		"acl":       "0",
		"deviceid":  "bb:bb:fd:53:11:70",
		"features":  "0x445E4A00,0x1C340",
		"fex":       FormatFeaturesEx(DefaultAirPlay2Features),
		"flags":     "0x0",
		"gcgl":      "0",
		"gid":       uuid,
		"igl":       "0",
		"model":     "airsonos",
		"pi":        uuid,
		"pk":        pubHex,
		"protovers": "1.1",
		"psi":       uuid,
		"srcvers":   "366.0",
		"vv":        "1",
	}
	if len(ap) != len(wantAP) {
		t.Fatalf("AirPlay2TXT key count = %d, want %d (%+v)", len(ap), len(wantAP), ap)
	}
	for k, v := range wantAP {
		if ap[k] != v {
			t.Errorf("AirPlay2TXT[%q] = %q, want %q", k, ap[k], v)
		}
	}

	raop := AirPlay2RAOPTXT(cfg)
	wantRAOP := map[string]string{
		"am": "airsonos",
		"ch": "2",
		"cn": "0,1",
		"da": "true",
		"et": "0,1",
		"ft": "0x445E4A00,0x1C340",
		"md": "0,1,2",
		"pk": pubHex,
		"sf": "0x0",
		"sr": "44100",
		"ss": "16",
		"tp": "UDP",
		"vn": "65537",
		"vs": "366.0",
		"vv": "1",
	}
	if len(raop) != len(wantRAOP) {
		t.Fatalf("AirPlay2RAOPTXT key count = %d, want %d (%+v)", len(raop), len(wantRAOP), raop)
	}
	for k, v := range wantRAOP {
		if raop[k] != v {
			t.Errorf("AirPlay2RAOPTXT[%q] = %q, want %q", k, raop[k], v)
		}
	}

	// Custom overrides
	custom := AirPlay2Config{
		MAC:          mac,
		Model:        "SonosOne",
		DeviceUUID:   uuid,
		PublicKeyHex: pubHex,
		Features:     FeatureAudio | FeatureBufferedAudio,
		Flags:        0x44,
		SourceVers:   "377.1",
	}
	apCustom := AirPlay2TXT(custom)
	if apCustom["model"] != "SonosOne" || apCustom["srcvers"] != "377.1" || apCustom["flags"] != "0x44" || apCustom["features"] != FormatFeatures(custom.Features) {
		t.Fatalf("unexpected custom AirPlay2TXT: %+v", apCustom)
	}
	raopCustom := AirPlay2RAOPTXT(custom)
	if raopCustom["am"] != "SonosOne" || raopCustom["vs"] != "377.1" || raopCustom["sf"] != "0x44" || raopCustom["ft"] != FormatFeatures(custom.Features) {
		t.Fatalf("unexpected custom AirPlay2RAOPTXT: %+v", raopCustom)
	}
}

func TestFormatFeaturesExAndEncodeTXTRecord(t *testing.T) {
	fex := FormatFeaturesEx(DefaultAirPlay2Features)
	if strings.Contains(fex, "=") {
		t.Fatalf("FormatFeaturesEx(%#x) = %q must not contain padding", DefaultAirPlay2Features, fex)
	}
	raw, err := base64.RawStdEncoding.DecodeString(fex)
	if err != nil {
		t.Fatalf("base64 decode %q: %v", fex, err)
	}
	if len(raw) != 8 {
		t.Fatalf("decoded length = %d, want 8", len(raw))
	}
	if got := binary.LittleEndian.Uint64(raw); got != DefaultAirPlay2Features {
		t.Fatalf("decoded LE uint64 = %#016x, want %#016x", got, DefaultAirPlay2Features)
	}

	tooLong := strings.Repeat("x", 254) // "long=" + 254 = 259 > 255
	wire := EncodeTXTRecord(map[string]string{
		"zeta":  "last",
		"alpha": "1",
		"long":  tooLong,
		"mid":   "two",
	})
	want := []byte{
		7, 'a', 'l', 'p', 'h', 'a', '=', '1',
		7, 'm', 'i', 'd', '=', 't', 'w', 'o',
		9, 'z', 'e', 't', 'a', '=', 'l', 'a', 's', 't',
	}
	if !bytes.Equal(wire, want) {
		t.Fatalf("EncodeTXTRecord = %x, want %x", wire, want)
	}
}

func TestDeriveIdentityDeterminism(t *testing.T) {
	udn1 := "uuid:RINCON_000E5879012301400"
	udn2 := "uuid:RINCON_000E5879045601400"

	k1a := DeriveEd25519Key(udn1)
	k1b := DeriveEd25519Key(udn1)
	k2 := DeriveEd25519Key(udn2)

	if len(k1a) != ed25519.PrivateKeySize {
		t.Fatalf("unexpected key size %d", len(k1a))
	}
	if !k1a.Equal(k1b) {
		t.Fatalf("DeriveEd25519Key not deterministic for same UDN")
	}
	if k1a.Equal(k2) {
		t.Fatalf("DeriveEd25519Key collided for distinct UDNs")
	}

	pub := k1a.Public().(ed25519.PublicKey)
	msg := []byte("airplay2-identity-check")
	sig := ed25519.Sign(k1a, msg)
	if !ed25519.Verify(pub, msg, sig) {
		t.Fatalf("derived Ed25519 keypair failed sign/verify")
	}

	u1a := DeriveUUID(udn1)
	u1b := DeriveUUID(udn1)
	u2 := DeriveUUID(udn2)
	if u1a != u1b {
		t.Fatalf("DeriveUUID not deterministic: %q != %q", u1a, u1b)
	}
	if u1a == u2 {
		t.Fatalf("DeriveUUID collided for distinct UDNs: %q", u1a)
	}

	uuidV5Regex := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !uuidV5Regex.MatchString(u1a) {
		t.Fatalf("DeriveUUID(%q) = %q does not match RFC 4122 v5 lowercase format", udn1, u1a)
	}
	if !uuidV5Regex.MatchString(u2) {
		t.Fatalf("DeriveUUID(%q) = %q does not match RFC 4122 v5 lowercase format", udn2, u2)
	}
}

func TestRegisterAirPlay2SuccessAndUnregister(t *testing.T) {
	mr := newMockResponder()
	pub := &Publisher{responder: mr, ifaceName: "en0"}

	key := DeriveEd25519Key("RINCON_ABC")
	pubHex := hex.EncodeToString(key.Public().(ed25519.PublicKey))
	cfg := AirPlay2Config{
		MAC:          [6]byte{0xbb, 0xbb, 0x11, 0x22, 0x33, 0x44},
		Name:         strings.Repeat("🎵LivingRoom", 10), // >63 bytes UTF-8
		DeviceUUID:   DeriveUUID("RINCON_ABC"),
		PublicKeyHex: pubHex,
	}

	dh, err := pub.RegisterAirPlay2(cfg, 7000)
	if err != nil {
		t.Fatalf("RegisterAirPlay2 failed: %v", err)
	}

	active, addCalls, removedCount := mr.snapshot()
	if addCalls != 2 || len(active) != 2 || removedCount != 0 {
		t.Fatalf("unexpected state after register: active=%d addCalls=%d removed=%d", len(active), addCalls, removedCount)
	}

	var apSrv, raopSrv *dnssd.Service
	for i := range active {
		s := active[i]
		switch s.Type {
		case AirPlayServiceType:
			apSrv = &s
		case RAOPServiceType:
			raopSrv = &s
		}
	}
	if apSrv == nil || raopSrv == nil {
		t.Fatalf("missing expected services: ap=%v raop=%v", apSrv != nil, raopSrv != nil)
	}
	if apSrv.Port != 7000 || raopSrv.Port != 7000 {
		t.Fatalf("ports mismatch: ap=%d raop=%d", apSrv.Port, raopSrv.Port)
	}
	if apSrv.Domain != "local" || raopSrv.Domain != "local" {
		t.Fatalf("domains mismatch: ap=%q raop=%q", apSrv.Domain, raopSrv.Domain)
	}
	wantHost := FormatAirPlayHost(cfg.MAC)
	if apSrv.Host != wantHost || raopSrv.Host != wantHost {
		t.Fatalf("host mismatch: ap=%q raop=%q want=%q", apSrv.Host, raopSrv.Host, wantHost)
	}
	wantIfaces := serviceIfaces("en0")
	if !slices.Equal(apSrv.Ifaces, wantIfaces) || !slices.Equal(raopSrv.Ifaces, wantIfaces) {
		t.Fatalf("ifaces mismatch: ap=%v raop=%v want=%v", apSrv.Ifaces, raopSrv.Ifaces, wantIfaces)
	}
	if len(apSrv.Name) > MaxInstanceLen || !utf8.ValidString(apSrv.Name) {
		t.Fatalf("invalid _airplay._tcp instance name: len=%d %q", len(apSrv.Name), apSrv.Name)
	}
	if len(raopSrv.Name) > MaxInstanceLen || !utf8.ValidString(raopSrv.Name) || !strings.HasPrefix(raopSrv.Name, "BBBB11223344@") {
		t.Fatalf("invalid _raop._tcp instance name: %q", raopSrv.Name)
	}
	if apSrv.Text["pk"] != pubHex || raopSrv.Text["pk"] != pubHex {
		t.Fatalf("pk mismatch between _airplay._tcp (%q) and _raop._tcp (%q)", apSrv.Text["pk"], raopSrv.Text["pk"])
	}

	// Idempotent & concurrent Unregister
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dh.Unregister()
		}()
	}
	wg.Wait()

	active, _, removedCount = mr.snapshot()
	if len(active) != 0 || removedCount != 2 {
		t.Fatalf("after concurrent Unregister: active=%d removed=%d, want 0 and 2", len(active), removedCount)
	}

	// Nil-safe Unregister calls
	var nilDual *DualHandle
	nilDual.Unregister()
	var nilHandle *Handle
	nilHandle.Unregister()
	(&Handle{}).Unregister()
}

func TestRegisterAirPlay2ValidationAndRollback(t *testing.T) {
	cfg := AirPlay2Config{
		MAC:          [6]byte{0xbb, 0xbb, 0x01, 0x02, 0x03, 0x04},
		Name:         "Bedroom",
		DeviceUUID:   DeriveUUID("RINCON_BED"),
		PublicKeyHex: strings.Repeat("a", 64),
	}

	// Nil publisher
	if _, err := (*Publisher)(nil).RegisterAirPlay2(cfg, 7000); err == nil {
		t.Fatalf("expected error on nil Publisher")
	}
	// Nil responder
	if _, err := (&Publisher{}).RegisterAirPlay2(cfg, 7000); err == nil {
		t.Fatalf("expected error on nil responder")
	}
	// Port 0 rejected without calling responder.Add
	mr0 := newMockResponder()
	pub0 := &Publisher{responder: mr0}
	if _, err := pub0.RegisterAirPlay2(cfg, 0); err == nil {
		t.Fatalf("expected error on port 0")
	}
	if _, adds, _ := mr0.snapshot(); adds != 0 {
		t.Fatalf("expected 0 Add calls on port 0, got %d", adds)
	}

	// Empty name rejected by dnssd.NewService cleanly
	mrEmpty := newMockResponder()
	pubEmpty := &Publisher{responder: mrEmpty}
	emptyCfg := cfg
	emptyCfg.Name = ""
	if _, err := pubEmpty.RegisterAirPlay2(emptyCfg, 7000); err == nil {
		t.Fatalf("expected error for empty instance name")
	}
	if active, adds, removed := mrEmpty.snapshot(); len(active) != 0 || adds != 0 || removed != 0 {
		t.Fatalf("unexpected responder state on empty name: active=%d adds=%d removed=%d", len(active), adds, removed)
	}

	// Failure on 1st Add
	mrFail1 := newMockResponder()
	mrFail1.failOn = 1
	pubFail1 := &Publisher{responder: mrFail1}
	if _, err := pubFail1.RegisterAirPlay2(cfg, 7000); err == nil {
		t.Fatalf("expected error when 1st Add fails")
	}
	if active, adds, removed := mrFail1.snapshot(); len(active) != 0 || adds != 1 || removed != 0 {
		t.Fatalf("unexpected state on 1st Add fail: active=%d adds=%d removed=%d", len(active), adds, removed)
	}

	// Failure on 2nd Add -> atomic rollback removes 1st service
	mrFail2 := newMockResponder()
	mrFail2.failOn = 2
	pubFail2 := &Publisher{responder: mrFail2}
	if _, err := pubFail2.RegisterAirPlay2(cfg, 7000); err == nil {
		t.Fatalf("expected error when 2nd Add fails")
	}
	if active, adds, removed := mrFail2.snapshot(); len(active) != 0 || adds != 2 || removed != 1 {
		t.Fatalf("atomic rollback failed: active=%d adds=%d removed=%d (want 0, 2, 1)", len(active), adds, removed)
	}
}

func TestHandleConcurrentUnregisterRace(t *testing.T) {
	mr := newMockResponder()
	pub := &Publisher{responder: mr}

	h, err := pub.RegisterRAOP([6]byte{0xbb, 0xbb, 0xaa, 0xbb, 0xcc, 0xdd}, "Office", "airsonos", 5000)
	if err != nil {
		t.Fatalf("RegisterRAOP failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.Unregister()
		}()
	}
	wg.Wait()

	active, _, removed := mr.snapshot()
	if len(active) != 0 || removed != 1 {
		t.Fatalf("expected 0 active and 1 removed, got active=%d removed=%d", len(active), removed)
	}
}

func TestFormatAirPlayHost(t *testing.T) {
	mac := [6]byte{0xbb, 0xbb, 0xfd, 0x53, 0x11, 0x70}
	if got, want := FormatAirPlayHost(mac), "airsonos-bbbbfd531170"; got != want {
		t.Fatalf("FormatAirPlayHost() = %q, want %q", got, want)
	}
}

func TestAirPlay2IdentityForIcon(t *testing.T) {
	nonBit26 := DefaultAirPlay2Features &^ FeatureAudioAES128MFiSAPv1
	tests := []struct {
		name      string
		icon      string
		baseModel string
		wantFeat  uint64
		wantModel string
	}{
		{"empty defaults to speaker", "", "Sonos Play:3", DefaultAirPlay2Features, "Sonos Play:3"},
		{"speaker keeps bit 26 and model", "speaker", "One SL", DefaultAirPlay2Features, "One SL"},
		{"speaker mixed case and whitespace", "  Speaker ", "", DefaultAirPlay2Features, DefaultAirPlay2Model},
		{"homepod clears bit 26 and overrides model", "homepod", "Sonos Play:3", nonBit26, HomePodAirPlay2Model},
		{"homepod mixed case and whitespace", " HomePod ", "", nonBit26, HomePodAirPlay2Model},
		{"airplay clears bit 26 and keeps model", "airplay", "Sonos Play:3", nonBit26, "Sonos Play:3"},
		{"airplay empty base model", "AIRPLAY", "", nonBit26, DefaultAirPlay2Model},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotFeat, gotModel := AirPlay2IdentityForIcon(tc.icon, tc.baseModel)
			if gotFeat != tc.wantFeat || gotModel != tc.wantModel {
				t.Fatalf("AirPlay2IdentityForIcon(%q, %q) = (0x%X, %q), want (0x%X, %q)",
					tc.icon, tc.baseModel, gotFeat, gotModel, tc.wantFeat, tc.wantModel)
			}
		})
	}
}
