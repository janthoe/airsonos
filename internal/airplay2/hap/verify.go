package hap

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"

	"github.com/brutella/hap/tlv8"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

const (
	pairVerifyEncryptSalt = "Pair-Verify-Encrypt-Salt"
	pairVerifyEncryptInfo = "Pair-Verify-Encrypt-Info"
)

var (
	pvMsg02Nonce = []byte("\x00\x00\x00\x00PV-Msg02")
	pvMsg03Nonce = []byte("\x00\x00\x00\x00PV-Msg03")
)

type verifySession struct {
	sharedSecret []byte
	verifyKey    [32]byte
}

type pairVerifyInbound struct {
	Method        byte   `tlv8:"0,optional"`
	Identifier    string `tlv8:"1,optional"`
	PublicKey     []byte `tlv8:"3,optional"`
	EncryptedData []byte `tlv8:"5,optional"`
	State         byte   `tlv8:"6,optional"`
	Signature     []byte `tlv8:"10,optional"`
	Flags         uint32 `tlv8:"19,optional"`
}

type pairVerifyM2Payload struct {
	PublicKey     []byte `tlv8:"3"`
	EncryptedData []byte `tlv8:"5"`
	State         byte   `tlv8:"6"`
}

type pairVerifyM4Payload struct {
	State byte `tlv8:"6"`
}

type pairVerifySubTLVOutbound struct {
	Identifier string `tlv8:"1"`
	Signature  []byte `tlv8:"10"`
}

type pairVerifySubTLVInbound struct {
	Identifier string `tlv8:"1,optional"`
	Signature  []byte `tlv8:"10,optional"`
}

// HandlePairVerify processes a POST /pair-verify TLV8 message (always parsed as
// TLV8 regardless of HTTP/RTSP Content-Type).
func (p *TransientPairingProvider) HandlePairVerify(sess *PairingSession, hkp string, body []byte) (PairingResult, error) {
	if p == nil {
		return PairingResult{}, errors.New("hap: nil TransientPairingProvider")
	}
	if sess == nil {
		return PairingResult{}, errors.New("hap: nil PairingSession")
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	var req pairVerifyInbound
	if err := tlv8.Unmarshal(body, &req); err != nil {
		sess.verifySess = nil
		return tlvErrorResult(StateM2, ErrorUnknown)
	}

	switch req.State {
	case StateM1:
		sess.verifySess = nil

		if req.Method != MethodPairSetup && req.Method != MethodPairVerify {
			return tlvErrorResult(StateM2, ErrorAuthentication)
		}

		// Unpaired probe handling (e.g., X-Apple-HKP: 6 or 3 before fallback to
		// transient pair-setup with X-Apple-HKP: 4).
		if !sess.PairSetupDone && hkp != "" && hkp != "4" {
			return tlvErrorResult(StateM2, ErrorAuthentication)
		}

		if len(req.PublicKey) != 32 {
			return tlvErrorResult(StateM2, ErrorAuthentication)
		}
		clientPub, err := ecdh.X25519().NewPublicKey(req.PublicKey)
		if err != nil {
			return tlvErrorResult(StateM2, ErrorAuthentication)
		}

		serverPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return PairingResult{}, fmt.Errorf("hap: generate X25519 key: %w", err)
		}
		sharedSecret, err := serverPriv.ECDH(clientPub)
		if err != nil {
			return tlvErrorResult(StateM2, ErrorAuthentication)
		}

		var verifyKey [32]byte
		kdf := hkdf.New(sha512.New, sharedSecret, []byte(pairVerifyEncryptSalt), []byte(pairVerifyEncryptInfo))
		if _, err := io.ReadFull(kdf, verifyKey[:]); err != nil {
			return PairingResult{}, fmt.Errorf("hap: derive verify key: %w", err)
		}

		serverPubBytes := serverPriv.PublicKey().Bytes()
		clientPubBytes := clientPub.Bytes()
		material := make([]byte, 0, len(serverPubBytes)+len(p.deviceID)+len(clientPubBytes))
		material = append(material, serverPubBytes...)
		material = append(material, p.deviceID...)
		material = append(material, clientPubBytes...)
		sig := ed25519.Sign(p.identityKey, material)

		subTLV, err := tlv8.Marshal(pairVerifySubTLVOutbound{
			Identifier: p.deviceID,
			Signature:  sig,
		})
		if err != nil {
			return PairingResult{}, fmt.Errorf("hap: marshal pair-verify M2 sub-TLV: %w", err)
		}

		aead, err := chacha20poly1305.New(verifyKey[:])
		if err != nil {
			return PairingResult{}, fmt.Errorf("hap: init ChaCha20-Poly1305: %w", err)
		}
		encrypted := aead.Seal(nil, pvMsg02Nonce, subTLV, nil)

		resp, err := tlv8.Marshal(pairVerifyM2Payload{
			PublicKey:     serverPubBytes,
			EncryptedData: encrypted,
			State:         StateM2,
		})
		if err != nil {
			return PairingResult{}, fmt.Errorf("hap: marshal pair-verify M2: %w", err)
		}

		sess.verifySess = &verifySession{
			sharedSecret: sharedSecret,
			verifyKey:    verifyKey,
		}
		return PairingResult{
			ResponseTLV: resp,
			Established: false,
		}, nil

	case StateM3:
		vSess := sess.verifySess
		sess.verifySess = nil
		if vSess == nil || len(req.EncryptedData) <= chacha20poly1305.Overhead {
			return tlvErrorResult(StateM4, ErrorAuthentication)
		}

		aead, err := chacha20poly1305.New(vSess.verifyKey[:])
		if err != nil {
			return PairingResult{}, fmt.Errorf("hap: init ChaCha20-Poly1305: %w", err)
		}
		plain, err := aead.Open(nil, pvMsg03Nonce, req.EncryptedData, nil)
		if err != nil {
			return tlvErrorResult(StateM4, ErrorAuthentication)
		}

		var sub pairVerifySubTLVInbound
		if err := tlv8.Unmarshal(plain, &sub); err != nil {
			return tlvErrorResult(StateM4, ErrorAuthentication)
		}
		if sub.Identifier == "" || len(sub.Signature) == 0 {
			return tlvErrorResult(StateM4, ErrorAuthentication)
		}

		resp, err := tlv8.Marshal(pairVerifyM4Payload{
			State: StateM4,
		})
		if err != nil {
			return PairingResult{}, fmt.Errorf("hap: marshal pair-verify M4: %w", err)
		}

		return PairingResult{
			ResponseTLV:  resp,
			Established:  true,
			SharedSecret: bytes.Clone(vSess.sharedSecret),
		}, nil

	default:
		sess.verifySess = nil
		return tlvErrorResult(StateM2, ErrorAuthentication)
	}
}
