package hap

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"io"
	"testing"

	"github.com/brutella/hap/tlv8"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

func runPairVerifyExchange(t *testing.T, p *TransientPairingProvider, serverPub ed25519.PublicKey, deviceID string, sess *PairingSession, hkp string, method byte) {
	t.Helper()

	clientCurvePriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey X25519: %v", err)
	}
	clientCurvePub := clientCurvePriv.PublicKey().Bytes()

	_, clientEdPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey Ed25519: %v", err)
	}

	m1Body, err := tlv8.Marshal(struct {
		Method    byte   `tlv8:"0"`
		PublicKey []byte `tlv8:"3"`
		State     byte   `tlv8:"6"`
	}{
		Method:    method,
		PublicKey: clientCurvePub,
		State:     StateM1,
	})
	if err != nil {
		t.Fatalf("marshal M1: %v", err)
	}

	m2Res, err := p.HandlePairVerify(sess, hkp, m1Body)
	if err != nil {
		t.Fatalf("HandlePairVerify M1: %v", err)
	}
	if m2Res.Established {
		t.Fatal("M2 must not set Established=true")
	}

	var m2 pairVerifyInbound
	if err := tlv8.Unmarshal(m2Res.ResponseTLV, &m2); err != nil {
		t.Fatalf("unmarshal M2: %v", err)
	}
	if m2.State != StateM2 || len(m2.PublicKey) != 32 || len(m2.EncryptedData) <= chacha20poly1305.Overhead {
		t.Fatalf("unexpected M2 payload: state=%d pubLen=%d encLen=%d", m2.State, len(m2.PublicKey), len(m2.EncryptedData))
	}

	serverCurvePub, err := ecdh.X25519().NewPublicKey(m2.PublicKey)
	if err != nil {
		t.Fatalf("NewPublicKey server curve pub: %v", err)
	}
	clientSharedSecret, err := clientCurvePriv.ECDH(serverCurvePub)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}

	var verifyKey [32]byte
	kdf := hkdf.New(sha512.New, clientSharedSecret, []byte(pairVerifyEncryptSalt), []byte(pairVerifyEncryptInfo))
	if _, err := io.ReadFull(kdf, verifyKey[:]); err != nil {
		t.Fatalf("hkdf: %v", err)
	}

	aead, err := chacha20poly1305.New(verifyKey[:])
	if err != nil {
		t.Fatalf("chacha20poly1305.New: %v", err)
	}

	m2Plain, err := aead.Open(nil, pvMsg02Nonce, m2.EncryptedData, nil)
	if err != nil {
		t.Fatalf("decrypt M2 sub-TLV: %v", err)
	}

	var m2Sub pairVerifySubTLVInbound
	if err := tlv8.Unmarshal(m2Plain, &m2Sub); err != nil {
		t.Fatalf("unmarshal M2 sub-TLV: %v", err)
	}
	if m2Sub.Identifier != deviceID {
		t.Fatalf("M2 Identifier = %q, want %q", m2Sub.Identifier, deviceID)
	}

	// Verify server's Ed25519 signature over serverCurvePub || deviceID || clientCurvePub.
	serverMaterial := make([]byte, 0, 32+len(deviceID)+32)
	serverMaterial = append(serverMaterial, m2.PublicKey...)
	serverMaterial = append(serverMaterial, deviceID...)
	serverMaterial = append(serverMaterial, clientCurvePub...)
	if !ed25519.Verify(serverPub, serverMaterial, m2Sub.Signature) {
		t.Fatal("M2 Ed25519 signature verification failed")
	}

	// Build M3 encrypted sub-TLV.
	clientID := "client-uuid"
	clientMaterial := make([]byte, 0, 32+len(clientID)+32)
	clientMaterial = append(clientMaterial, clientCurvePub...)
	clientMaterial = append(clientMaterial, clientID...)
	clientMaterial = append(clientMaterial, m2.PublicKey...)
	clientSig := ed25519.Sign(clientEdPriv, clientMaterial)

	m3Sub, err := tlv8.Marshal(pairVerifySubTLVOutbound{
		Identifier: clientID,
		Signature:  clientSig,
	})
	if err != nil {
		t.Fatalf("marshal M3 sub-TLV: %v", err)
	}
	m3Enc := aead.Seal(nil, pvMsg03Nonce, m3Sub, nil)

	m3Body, err := tlv8.Marshal(struct {
		EncryptedData []byte `tlv8:"5"`
		State         byte   `tlv8:"6"`
	}{
		EncryptedData: m3Enc,
		State:         StateM3,
	})
	if err != nil {
		t.Fatalf("marshal M3: %v", err)
	}

	m4Res, err := p.HandlePairVerify(sess, hkp, m3Body)
	if err != nil {
		t.Fatalf("HandlePairVerify M3: %v", err)
	}
	if !m4Res.Established {
		t.Fatal("expected Established=true after M4")
	}
	if len(m4Res.SharedSecret) != 32 || !bytes.Equal(m4Res.SharedSecret, clientSharedSecret) {
		t.Fatal("server X25519 SharedSecret mismatch")
	}

	var m4 pairVerifyInbound
	if err := tlv8.Unmarshal(m4Res.ResponseTLV, &m4); err != nil {
		t.Fatalf("unmarshal M4: %v", err)
	}
	if m4.State != StateM4 {
		t.Fatalf("M4 State = %d, want %d", m4.State, StateM4)
	}
}

func TestPairVerifyUnpairedProbes(t *testing.T) {
	p, _ := testProvider(t)
	curvePriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	m1Body, err := tlv8.Marshal(struct {
		Method    byte   `tlv8:"0"`
		PublicKey []byte `tlv8:"3"`
		State     byte   `tlv8:"6"`
	}{
		Method:    MethodPairSetup,
		PublicKey: curvePriv.PublicKey().Bytes(),
		State:     StateM1,
	})
	if err != nil {
		t.Fatalf("marshal M1: %v", err)
	}

	for _, hkp := range []string{"6", "3"} {
		sess := &PairingSession{} // PairSetupDone == false
		res, err := p.HandlePairVerify(sess, hkp, m1Body)
		if err != nil {
			t.Fatalf("hkp=%s HandlePairVerify: %v", hkp, err)
		}
		if res.Established {
			t.Fatalf("hkp=%s unpaired probe must not establish", hkp)
		}
		state, errCode := decodeTLVError(t, res.ResponseTLV)
		if state != StateM2 || errCode != ErrorAuthentication {
			t.Fatalf("hkp=%s got state=%d err=%d, want M2/ErrorAuthentication", hkp, state, errCode)
		}
	}
}

func TestPairVerifyFullM1ToM4(t *testing.T) {
	p, pub := testProvider(t)
	const devID = "AA:BB:CC:DD:EE:FF"

	t.Run("HKP4 MethodPairSetup(0x00)", func(t *testing.T) {
		sess := &PairingSession{}
		runPairVerifyExchange(t, p, pub, devID, sess, "4", MethodPairSetup)
	})

	t.Run("empty HKP MethodPairVerify(0x02)", func(t *testing.T) {
		sess := &PairingSession{}
		runPairVerifyExchange(t, p, pub, devID, sess, "", MethodPairVerify)
	})

	t.Run("after pair-setup M4, HKP3 succeeds", func(t *testing.T) {
		sess := &PairingSession{}
		m4Res, _, err := runSRPClientM1ToM4(t, p, sess, "4", "3939")
		if err != nil || !m4Res.Established {
			t.Fatalf("pair-setup failed: err=%v established=%v", err, m4Res.Established)
		}
		runPairVerifyExchange(t, p, pub, devID, sess, "3", MethodPairSetup)
	})
}

func TestPairVerifyErrorAndTamperRejection(t *testing.T) {
	p, _ := testProvider(t)

	t.Run("tampered M3 ciphertext rejected and verify state cleared", func(t *testing.T) {
		sess := &PairingSession{}
		clientCurvePriv, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		m1Body, _ := tlv8.Marshal(struct {
			Method    byte   `tlv8:"0"`
			PublicKey []byte `tlv8:"3"`
			State     byte   `tlv8:"6"`
		}{
			Method:    MethodPairSetup,
			PublicKey: clientCurvePriv.PublicKey().Bytes(),
			State:     StateM1,
		})
		m2Res, err := p.HandlePairVerify(sess, "4", m1Body)
		if err != nil {
			t.Fatalf("M1: %v", err)
		}
		var m2 pairVerifyInbound
		if err := tlv8.Unmarshal(m2Res.ResponseTLV, &m2); err != nil {
			t.Fatalf("unmarshal M2: %v", err)
		}

		serverCurvePub, _ := ecdh.X25519().NewPublicKey(m2.PublicKey)
		sharedSecret, _ := clientCurvePriv.ECDH(serverCurvePub)
		var verifyKey [32]byte
		kdf := hkdf.New(sha512.New, sharedSecret, []byte(pairVerifyEncryptSalt), []byte(pairVerifyEncryptInfo))
		_, _ = io.ReadFull(kdf, verifyKey[:])
		aead, _ := chacha20poly1305.New(verifyKey[:])

		sub, _ := tlv8.Marshal(pairVerifySubTLVOutbound{
			Identifier: "client",
			Signature:  bytes.Repeat([]byte{0x42}, 64),
		})
		validEnc := aead.Seal(nil, pvMsg03Nonce, sub, nil)
		tamperedEnc := bytes.Clone(validEnc)
		tamperedEnc[0] ^= 0x01

		m3Tampered, _ := tlv8.Marshal(struct {
			EncryptedData []byte `tlv8:"5"`
			State         byte   `tlv8:"6"`
		}{EncryptedData: tamperedEnc, State: StateM3})

		res, err := p.HandlePairVerify(sess, "4", m3Tampered)
		if err != nil {
			t.Fatalf("HandlePairVerify tampered M3: %v", err)
		}
		if res.Established {
			t.Fatal("tampered M3 must not establish")
		}
		state, errCode := decodeTLVError(t, res.ResponseTLV)
		if state != StateM4 || errCode != ErrorAuthentication {
			t.Fatalf("tampered M3 got state=%d err=%d, want M4/ErrorAuthentication", state, errCode)
		}

		// Verify state must have been cleared so a subsequent valid M3 fails.
		m3Valid, _ := tlv8.Marshal(struct {
			EncryptedData []byte `tlv8:"5"`
			State         byte   `tlv8:"6"`
		}{EncryptedData: validEnc, State: StateM3})
		res2, err := p.HandlePairVerify(sess, "4", m3Valid)
		if err != nil {
			t.Fatalf("HandlePairVerify replay after error: %v", err)
		}
		state2, errCode2 := decodeTLVError(t, res2.ResponseTLV)
		if state2 != StateM4 || errCode2 != ErrorAuthentication {
			t.Fatalf("replay got state=%d err=%d, want M4/ErrorAuthentication", state2, errCode2)
		}
	})

	t.Run("empty sub-TLV identifier or signature rejected", func(t *testing.T) {
		sess := &PairingSession{}
		clientCurvePriv, _ := ecdh.X25519().GenerateKey(rand.Reader)
		m1Body, _ := tlv8.Marshal(struct {
			Method    byte   `tlv8:"0"`
			PublicKey []byte `tlv8:"3"`
			State     byte   `tlv8:"6"`
		}{
			Method:    MethodPairSetup,
			PublicKey: clientCurvePriv.PublicKey().Bytes(),
			State:     StateM1,
		})
		m2Res, _ := p.HandlePairVerify(sess, "4", m1Body)
		var m2 pairVerifyInbound
		_ = tlv8.Unmarshal(m2Res.ResponseTLV, &m2)

		serverCurvePub, _ := ecdh.X25519().NewPublicKey(m2.PublicKey)
		sharedSecret, _ := clientCurvePriv.ECDH(serverCurvePub)
		var verifyKey [32]byte
		kdf := hkdf.New(sha512.New, sharedSecret, []byte(pairVerifyEncryptSalt), []byte(pairVerifyEncryptInfo))
		_, _ = io.ReadFull(kdf, verifyKey[:])
		aead, _ := chacha20poly1305.New(verifyKey[:])

		subEmpty, _ := tlv8.Marshal(pairVerifySubTLVOutbound{
			Identifier: "",
			Signature:  nil,
		})
		enc := aead.Seal(nil, pvMsg03Nonce, subEmpty, nil)
		m3Body, _ := tlv8.Marshal(struct {
			EncryptedData []byte `tlv8:"5"`
			State         byte   `tlv8:"6"`
		}{EncryptedData: enc, State: StateM3})

		res, err := p.HandlePairVerify(sess, "4", m3Body)
		if err != nil {
			t.Fatalf("HandlePairVerify empty sub-TLV: %v", err)
		}
		state, errCode := decodeTLVError(t, res.ResponseTLV)
		if state != StateM4 || errCode != ErrorAuthentication {
			t.Fatalf("empty sub-TLV got state=%d err=%d, want M4/ErrorAuthentication", state, errCode)
		}
	})

	t.Run("invalid M1 key length, method, malformed TLV8, and M3 without M1", func(t *testing.T) {
		sess := &PairingSession{}

		// Malformed TLV8 -> ErrorUnknown.
		res, err := p.HandlePairVerify(sess, "4", []byte{TagState, 0x04, 0x01})
		if err != nil {
			t.Fatalf("malformed TLV8: %v", err)
		}
		if st, ec := decodeTLVError(t, res.ResponseTLV); st != StateM2 || ec != ErrorUnknown {
			t.Fatalf("malformed got %d/%d, want M2/ErrorUnknown", st, ec)
		}

		// Invalid public key length (31 bytes).
		badKeyBody, _ := tlv8.Marshal(struct {
			Method    byte   `tlv8:"0"`
			PublicKey []byte `tlv8:"3"`
			State     byte   `tlv8:"6"`
		}{Method: MethodPairSetup, PublicKey: make([]byte, 31), State: StateM1})
		res, err = p.HandlePairVerify(sess, "4", badKeyBody)
		if err != nil {
			t.Fatalf("bad key len: %v", err)
		}
		if st, ec := decodeTLVError(t, res.ResponseTLV); st != StateM2 || ec != ErrorAuthentication {
			t.Fatalf("bad key len got %d/%d, want M2/ErrorAuthentication", st, ec)
		}

		// Invalid method.
		badMethodBody, _ := tlv8.Marshal(struct {
			Method    byte   `tlv8:"0"`
			PublicKey []byte `tlv8:"3"`
			State     byte   `tlv8:"6"`
		}{Method: 0x05, PublicKey: make([]byte, 32), State: StateM1})
		res, err = p.HandlePairVerify(sess, "4", badMethodBody)
		if err != nil {
			t.Fatalf("bad method: %v", err)
		}
		if st, ec := decodeTLVError(t, res.ResponseTLV); st != StateM2 || ec != ErrorAuthentication {
			t.Fatalf("bad method got %d/%d, want M2/ErrorAuthentication", st, ec)
		}

		// M3 without M1.
		m3NoSess, _ := tlv8.Marshal(struct {
			EncryptedData []byte `tlv8:"5"`
			State         byte   `tlv8:"6"`
		}{EncryptedData: make([]byte, 32), State: StateM3})
		res, err = p.HandlePairVerify(sess, "4", m3NoSess)
		if err != nil {
			t.Fatalf("M3 without M1: %v", err)
		}
		if st, ec := decodeTLVError(t, res.ResponseTLV); st != StateM4 || ec != ErrorAuthentication {
			t.Fatalf("M3 without M1 got %d/%d, want M4/ErrorAuthentication", st, ec)
		}
	})
}
