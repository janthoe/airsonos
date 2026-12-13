package hap

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"sync"
	"testing"

	"github.com/brutella/hap/tlv8"
)

func testProvider(t *testing.T) (*TransientPairingProvider, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	p, err := NewTransientPairingProvider("AA:BB:CC:DD:EE:FF", priv)
	if err != nil {
		t.Fatalf("NewTransientPairingProvider: %v", err)
	}
	return p, pub
}

func decodeTLVError(t *testing.T, b []byte) (state, errCode byte) {
	t.Helper()
	var out struct {
		Method    byte   `tlv8:"0,optional"`
		PublicKey []byte `tlv8:"3,optional"`
		Proof     []byte `tlv8:"4,optional"`
		State     byte   `tlv8:"6,optional"`
		Error     byte   `tlv8:"7,optional"`
	}
	if err := tlv8.Unmarshal(b, &out); err != nil {
		t.Fatalf("tlv8.Unmarshal error response: %v", err)
	}
	return out.State, out.Error
}

func TestNewTransientPairingProviderValidation(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	if _, err := NewTransientPairingProvider("", priv); err == nil {
		t.Fatal("expected error for empty deviceID")
	}
	if _, err := NewTransientPairingProvider("dev", ed25519.PrivateKey{1, 2, 3}); err == nil {
		t.Fatal("expected error for short private key")
	}

	// Ensure identityKey is defensively cloned.
	privCopy := bytes.Clone(priv)
	p, err := NewTransientPairingProvider("dev", privCopy)
	if err != nil {
		t.Fatalf("NewTransientPairingProvider: %v", err)
	}
	for i := range privCopy {
		privCopy[i] ^= 0xFF
	}
	if !bytes.Equal(p.identityKey, priv) {
		t.Fatal("provider identityKey mutated via caller slice")
	}
}

func TestNilProviderAndSessionErrors(t *testing.T) {
	var nilProvider *TransientPairingProvider
	sess := &PairingSession{}
	if _, err := nilProvider.HandlePairSetup(sess, "4", nil); err == nil {
		t.Fatal("expected error for nil provider on HandlePairSetup")
	}
	if _, err := nilProvider.HandlePairVerify(sess, "4", nil); err == nil {
		t.Fatal("expected error for nil provider on HandlePairVerify")
	}

	p, _ := testProvider(t)
	if _, err := p.HandlePairSetup(nil, "4", nil); err == nil {
		t.Fatal("expected error for nil session on HandlePairSetup")
	}
	if _, err := p.HandlePairVerify(nil, "4", nil); err == nil {
		t.Fatal("expected error for nil session on HandlePairVerify")
	}
}

func TestTLV8FragmentationAndReassembly(t *testing.T) {
	// 384-byte payload (RFC 5054 3072-bit SRP key size) must fragment into
	// 255-byte + 129-byte consecutive TagPublicKey chunks on the wire.
	key := make([]byte, 384)
	for i := range key {
		key[i] = byte(i*7 + 1)
	}

	encoded, err := tlv8.Marshal(pairSetupM2Payload{
		Salt:      bytes.Repeat([]byte{0xAB}, 16),
		PublicKey: key,
		State:     StateM2,
	})
	if err != nil {
		t.Fatalf("tlv8.Marshal: %v", err)
	}

	// Inspect raw wire TLV items to verify >255B fragmentation.
	var chunks [][]byte
	for i := 0; i < len(encoded); {
		tag := encoded[i]
		n := int(encoded[i+1])
		val := encoded[i+2 : i+2+n]
		if tag == TagPublicKey {
			chunks = append(chunks, val)
		}
		i += 2 + n
	}
	if len(chunks) != 2 || len(chunks[0]) != 255 || len(chunks[1]) != 129 {
		t.Fatalf("unexpected fragmentation chunks: count=%d lens=%v", len(chunks), func() []int {
			out := make([]int, len(chunks))
			for i, c := range chunks {
				out[i] = len(c)
			}
			return out
		}())
	}

	var decoded pairSetupInbound
	if err := tlv8.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("tlv8.Unmarshal: %v", err)
	}
	if decoded.State != StateM2 {
		t.Fatalf("State = %d, want %d", decoded.State, StateM2)
	}
	if !bytes.Equal(decoded.PublicKey, key) {
		t.Fatal("reassembled PublicKey mismatch")
	}
}

func TestPairSetupTransientFlagsAndHKP(t *testing.T) {
	p, _ := testProvider(t)

	// Exact 9-byte raw TLV8 body observed from macOS AirPlay/950.7.1
	// (sent with Content-Type: application/x-apple-binary-plist).
	transientM1Body := []byte{
		TagMethod, 0x01, MethodPairSetup,
		TagState, 0x01, StateM1,
		TagFlags, 0x01, byte(FlagTransient),
	}

	// 4-byte little-endian Flags=0x10 variant.
	flags4BM1Body := []byte{
		TagMethod, 0x01, MethodPairSetup,
		TagState, 0x01, StateM1,
		TagFlags, 0x04, byte(FlagTransient), 0x00, 0x00, 0x00,
	}

	// M1 without Flags tag (relies on X-Apple-HKP: 4).
	noFlagsM1Body := []byte{
		TagMethod, 0x01, MethodPairSetup,
		TagState, 0x01, StateM1,
	}

	tests := []struct {
		name      string
		hkp       string
		body      []byte
		wantError bool
	}{
		{name: "HKP4 with 1-byte Flags=0x10", hkp: "4", body: transientM1Body, wantError: false},
		{name: "HKP4 with 4-byte LE Flags=0x10", hkp: "4", body: flags4BM1Body, wantError: false},
		{name: "HKP4 without Flags", hkp: "4", body: noFlagsM1Body, wantError: false},
		{name: "HKP3 with 1-byte Flags=0x10", hkp: "3", body: transientM1Body, wantError: false},
		{name: "HKP3 with 4-byte LE Flags=0x10", hkp: "3", body: flags4BM1Body, wantError: false},
		{name: "HKP empty with 1-byte Flags=0x10", hkp: "", body: transientM1Body, wantError: false},
		{name: "HKP3 without Flags rejected", hkp: "3", body: noFlagsM1Body, wantError: true},
		{name: "HKP empty without Flags rejected", hkp: "", body: noFlagsM1Body, wantError: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := &PairingSession{}
			res, err := p.HandlePairSetup(sess, tc.hkp, tc.body)
			if err != nil {
				t.Fatalf("HandlePairSetup returned error: %v", err)
			}
			if res.Established {
				t.Fatal("M1->M2 should not set Established=true")
			}

			var out pairSetupInbound
			if err := tlv8.Unmarshal(res.ResponseTLV, &out); err != nil {
				t.Fatalf("unmarshal M2: %v", err)
			}
			if out.State != StateM2 {
				t.Fatalf("State = %d, want %d", out.State, StateM2)
			}
			if tc.wantError {
				if out.Error != ErrorAuthentication {
					t.Fatalf("Error = %d, want %d", out.Error, ErrorAuthentication)
				}
				if sess.Transient {
					t.Fatal("sess.Transient should be false on rejected M1")
				}
			} else {
				if out.Error != 0 {
					t.Fatalf("unexpected Error = %d", out.Error)
				}
				if len(out.Salt) != 16 {
					t.Fatalf("Salt length = %d, want 16", len(out.Salt))
				}
				if len(out.PublicKey) == 0 {
					t.Fatal("missing SRP PublicKey B")
				}
				if !sess.Transient {
					t.Fatal("sess.Transient should be true")
				}
			}
		})
	}
}

func TestPairSetupMalformedAndInvalidMethodOrState(t *testing.T) {
	p, _ := testProvider(t)

	// Truncated TLV8 payload -> ErrorUnknown.
	sess := &PairingSession{}
	res, err := p.HandlePairSetup(sess, "4", []byte{TagState, 0x05, 0x01})
	if err != nil {
		t.Fatalf("HandlePairSetup truncated: %v", err)
	}
	state, errCode := decodeTLVError(t, res.ResponseTLV)
	if state != StateM2 || errCode != ErrorUnknown {
		t.Fatalf("truncated TLV8 got state=%d err=%d, want M2/ErrorUnknown", state, errCode)
	}

	// Wrong method in M1 -> ErrorAuthentication.
	badMethod, err := tlv8.Marshal(struct {
		Method byte `tlv8:"0"`
		State  byte `tlv8:"6"`
	}{Method: MethodPairVerify, State: StateM1})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	res, err = p.HandlePairSetup(sess, "4", badMethod)
	if err != nil {
		t.Fatalf("HandlePairSetup bad method: %v", err)
	}
	state, errCode = decodeTLVError(t, res.ResponseTLV)
	if state != StateM2 || errCode != ErrorAuthentication {
		t.Fatalf("bad method got state=%d err=%d, want M2/ErrorAuthentication", state, errCode)
	}

	// Invalid state (e.g. M2 sent to server).
	badState, err := tlv8.Marshal(struct {
		State byte `tlv8:"6"`
	}{State: StateM2})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	res, err = p.HandlePairSetup(sess, "4", badState)
	if err != nil {
		t.Fatalf("HandlePairSetup bad state: %v", err)
	}
	state, errCode = decodeTLVError(t, res.ResponseTLV)
	if state != StateM2 || errCode != ErrorAuthentication {
		t.Fatalf("bad state got state=%d err=%d, want M2/ErrorAuthentication", state, errCode)
	}
}

func TestPairingSessionConcurrentAccess(t *testing.T) {
	p, _ := testProvider(t)
	sess := &PairingSession{}

	setupM1 := []byte{
		TagMethod, 0x01, MethodPairSetup,
		TagState, 0x01, StateM1,
		TagFlags, 0x01, byte(FlagTransient),
	}
	verifyProbe := []byte{
		TagMethod, 0x01, MethodPairSetup,
		TagState, 0x01, StateM1,
		TagPublicKey, 0x20,
	}
	verifyProbe = append(verifyProbe, make([]byte, 32)...)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := p.HandlePairSetup(sess, "4", setupM1); err != nil {
					t.Errorf("HandlePairSetup: %v", err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := p.HandlePairVerify(sess, "6", verifyProbe); err != nil {
					t.Errorf("HandlePairVerify: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}
