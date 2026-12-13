package hap

import (
	"bytes"
	"crypto/sha512"
	"testing"

	"github.com/brutella/hap/tlv8"
	"github.com/tadglines/go-pkgs/crypto/srp"
)

func runSRPClientM1ToM4(t *testing.T, p *TransientPairingProvider, sess *PairingSession, hkp, pin string) (PairingResult, *srp.ClientSession, error) {
	t.Helper()

	m1Body, err := tlv8.Marshal(struct {
		Method byte   `tlv8:"0"`
		State  byte   `tlv8:"6"`
		Flags  uint32 `tlv8:"19"`
	}{
		Method: MethodPairSetup,
		State:  StateM1,
		Flags:  FlagTransient,
	})
	if err != nil {
		t.Fatalf("marshal M1: %v", err)
	}

	m2Res, err := p.HandlePairSetup(sess, hkp, m1Body)
	if err != nil {
		return PairingResult{}, nil, err
	}
	var m2 pairSetupInbound
	if err := tlv8.Unmarshal(m2Res.ResponseTLV, &m2); err != nil {
		t.Fatalf("unmarshal M2: %v", err)
	}
	if m2.State != StateM2 || m2.Error != 0 {
		t.Fatalf("unexpected M2: state=%d err=%d", m2.State, m2.Error)
	}

	srpCtx, err := srp.NewSRP(srpGroupName, sha512.New, keyDerivativeFuncRFC2945(sha512.New, []byte(srpUsername)))
	if err != nil {
		t.Fatalf("NewSRP: %v", err)
	}
	srpCtx.SaltLength = srpSaltLength

	clientSess := srpCtx.NewClientSession([]byte(srpUsername), []byte(pin))
	if _, err := clientSess.ComputeKey(m2.Salt, m2.PublicKey); err != nil {
		t.Fatalf("client ComputeKey: %v", err)
	}
	clientProof := clientSess.ComputeAuthenticator()

	m3Body, err := tlv8.Marshal(struct {
		PublicKey []byte `tlv8:"3"`
		Proof     []byte `tlv8:"4"`
		State     byte   `tlv8:"6"`
	}{
		PublicKey: clientSess.GetA(),
		Proof:     clientProof,
		State:     StateM3,
	})
	if err != nil {
		t.Fatalf("marshal M3: %v", err)
	}

	m4Res, err := p.HandlePairSetup(sess, hkp, m3Body)
	return m4Res, clientSess, err
}

func TestPairSetupSRPFullExchangePIN3939(t *testing.T) {
	p, _ := testProvider(t)
	sess := &PairingSession{}

	m4Res, clientSess, err := runSRPClientM1ToM4(t, p, sess, "4", "3939")
	if err != nil {
		t.Fatalf("HandlePairSetup M3->M4: %v", err)
	}
	if !m4Res.Established {
		t.Fatal("expected Established=true after transient M4")
	}
	if len(m4Res.SharedSecret) != 64 {
		t.Fatalf("SharedSecret length = %d, want 64", len(m4Res.SharedSecret))
	}
	if !bytes.Equal(m4Res.SharedSecret, clientSess.GetKey()) {
		t.Fatal("server SharedSecret does not match client SRP key")
	}
	if !sess.PairSetupDone || !sess.Transient {
		t.Fatalf("unexpected session state: PairSetupDone=%v Transient=%v", sess.PairSetupDone, sess.Transient)
	}

	var m4 pairSetupInbound
	if err := tlv8.Unmarshal(m4Res.ResponseTLV, &m4); err != nil {
		t.Fatalf("unmarshal M4: %v", err)
	}
	if m4.State != StateM4 || m4.Error != 0 {
		t.Fatalf("M4 state=%d err=%d, want StateM4/0", m4.State, m4.Error)
	}
	if !clientSess.VerifyServerAuthenticator(m4.Proof) {
		t.Fatal("client failed to verify server SRP proof M2")
	}

	// Ensure outbound M4 does not contain unexpected zero-value tags (e.g. TagMethod=0x00 or TagError=0x07).
	if m4.Method != 0 || len(m4.Salt) != 0 || len(m4.PublicKey) != 0 {
		t.Fatal("M4 payload contained unexpected fields")
	}
}

func TestPairSetupSRPWrongProofAndInvalidA(t *testing.T) {
	p, _ := testProvider(t)

	t.Run("wrong PIN proof rejected with ErrorAuthentication", func(t *testing.T) {
		sess := &PairingSession{}
		m4Res, _, err := runSRPClientM1ToM4(t, p, sess, "4", "0000")
		if err != nil {
			t.Fatalf("HandlePairSetup returned Go error: %v", err)
		}
		if m4Res.Established {
			t.Fatal("wrong PIN must not establish session")
		}
		if len(m4Res.SharedSecret) != 0 {
			t.Fatal("wrong PIN must not return SharedSecret")
		}
		if sess.PairSetupDone {
			t.Fatal("PairSetupDone must remain false")
		}
		state, errCode := decodeTLVError(t, m4Res.ResponseTLV)
		if state != StateM4 || errCode != ErrorAuthentication {
			t.Fatalf("got state=%d err=%d, want M4/ErrorAuthentication", state, errCode)
		}

		// SRP state must be cleared so a subsequent M3 cannot reuse it.
		m3Retry, _ := tlv8.Marshal(struct {
			PublicKey []byte `tlv8:"3"`
			Proof     []byte `tlv8:"4"`
			State     byte   `tlv8:"6"`
		}{
			PublicKey: bytes.Repeat([]byte{0x02}, 384),
			Proof:     bytes.Repeat([]byte{0x03}, 64),
			State:     StateM3,
		})
		res2, err := p.HandlePairSetup(sess, "4", m3Retry)
		if err != nil {
			t.Fatalf("retry M3 Go error: %v", err)
		}
		state2, errCode2 := decodeTLVError(t, res2.ResponseTLV)
		if state2 != StateM4 || errCode2 != ErrorAuthentication {
			t.Fatalf("retry M3 got state=%d err=%d, want M4/ErrorAuthentication", state2, errCode2)
		}
	})

	t.Run("invalid client public key A=0 rejected", func(t *testing.T) {
		sess := &PairingSession{}
		m1Body, _ := tlv8.Marshal(struct {
			Method byte   `tlv8:"0"`
			State  byte   `tlv8:"6"`
			Flags  uint32 `tlv8:"19"`
		}{Method: MethodPairSetup, State: StateM1, Flags: FlagTransient})
		if _, err := p.HandlePairSetup(sess, "4", m1Body); err != nil {
			t.Fatalf("M1: %v", err)
		}

		m3BadA, _ := tlv8.Marshal(struct {
			PublicKey []byte `tlv8:"3"`
			Proof     []byte `tlv8:"4"`
			State     byte   `tlv8:"6"`
		}{
			PublicKey: make([]byte, 384), // A == 0 (invalid mod N)
			Proof:     make([]byte, 64),
			State:     StateM3,
		})
		res, err := p.HandlePairSetup(sess, "4", m3BadA)
		if err != nil {
			t.Fatalf("M3 bad A: %v", err)
		}
		if res.Established {
			t.Fatal("A=0 must not establish session")
		}
		state, errCode := decodeTLVError(t, res.ResponseTLV)
		if state != StateM4 || errCode != ErrorAuthentication {
			t.Fatalf("got state=%d err=%d, want M4/ErrorAuthentication", state, errCode)
		}
	})

	t.Run("M3 without prior M1 rejected", func(t *testing.T) {
		sess := &PairingSession{}
		m3Body, _ := tlv8.Marshal(struct {
			PublicKey []byte `tlv8:"3"`
			Proof     []byte `tlv8:"4"`
			State     byte   `tlv8:"6"`
		}{
			PublicKey: bytes.Repeat([]byte{0x02}, 384),
			Proof:     bytes.Repeat([]byte{0x03}, 64),
			State:     StateM3,
		})
		res, err := p.HandlePairSetup(sess, "4", m3Body)
		if err != nil {
			t.Fatalf("M3 without M1: %v", err)
		}
		state, errCode := decodeTLVError(t, res.ResponseTLV)
		if state != StateM4 || errCode != ErrorAuthentication {
			t.Fatalf("got state=%d err=%d, want M4/ErrorAuthentication", state, errCode)
		}
	})
}
