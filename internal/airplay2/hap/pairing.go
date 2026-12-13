package hap

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"sync"

	"github.com/brutella/hap/tlv8"
)

// HAP TLV8 tag constants.
const (
	TagMethod        byte = 0x00
	TagIdentifier    byte = 0x01
	TagSalt          byte = 0x02
	TagPublicKey     byte = 0x03
	TagProof         byte = 0x04
	TagEncryptedData byte = 0x05
	TagState         byte = 0x06
	TagError         byte = 0x07
	TagRetryDelay    byte = 0x08
	TagCertificate   byte = 0x09
	TagSignature     byte = 0x0A
	TagPermissions   byte = 0x0B
	TagFragmentData  byte = 0x0D
	TagFragmentLast  byte = 0x0E
	TagFlags         byte = 0x13
)

// HAP pairing state values.
const (
	StateM1 byte = 0x01
	StateM2 byte = 0x02
	StateM3 byte = 0x03
	StateM4 byte = 0x04
)

// HAP pairing method values.
const (
	MethodPairSetup  byte = 0x00
	MethodPairVerify byte = 0x02
)

// HAP TLV8 error codes.
const (
	ErrorUnknown        byte = 0x01
	ErrorAuthentication byte = 0x02
	ErrorBackoff        byte = 0x03
	ErrorMaxPeers       byte = 0x04
	ErrorMaxTries       byte = 0x05
	ErrorUnavailable    byte = 0x06
	ErrorBusy           byte = 0x07
)

// HAP pairing flag bits.
const FlagTransient uint32 = 0x10

// PairingResult is returned by PairingProvider methods.
// Recoverable HAP protocol failures are returned as a TLV8 error payload inside
// ResponseTLV with Established == false and a nil Go error.
type PairingResult struct {
	ResponseTLV  []byte
	Established  bool   // true after transient pair-setup M4 or pair-verify M4 succeeds
	SharedSecret []byte // 64-byte SRP key K (transient pair-setup) or 32-byte X25519 shared secret (pair-verify)
}

// PairingSession holds per-connection HAP pairing state.
// Its internal mutex guards all fields across concurrent calls.
type PairingSession struct {
	mu            sync.Mutex
	Transient     bool
	PairSetupDone bool
	srpSess       *srpServerSession
	verifySess    *verifySession
}

// PairingProvider handles HAP /pair-setup and /pair-verify exchanges.
type PairingProvider interface {
	HandlePairSetup(sess *PairingSession, hkp string, body []byte) (PairingResult, error)
	HandlePairVerify(sess *PairingSession, hkp string, body []byte) (PairingResult, error)
}

// TransientPairingProvider implements AirPlay 2 transient HAP pairing
// (X-Apple-HKP: 4 / Flags=0x10) and pair-verify with a device Ed25519 identity key.
type TransientPairingProvider struct {
	deviceID    string
	identityKey ed25519.PrivateKey
}

var _ PairingProvider = (*TransientPairingProvider)(nil)

// NewTransientPairingProvider constructs a TransientPairingProvider.
func NewTransientPairingProvider(deviceID string, identityKey ed25519.PrivateKey) (*TransientPairingProvider, error) {
	if deviceID == "" {
		return nil, errors.New("hap: deviceID must not be empty")
	}
	if len(identityKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("hap: invalid Ed25519 private key length %d (want %d)", len(identityKey), ed25519.PrivateKeySize)
	}
	return &TransientPairingProvider{
		deviceID:    deviceID,
		identityKey: ed25519.PrivateKey(bytes.Clone(identityKey)),
	}, nil
}

// Inbound TLV8 payload for /pair-setup requests.
type pairSetupInbound struct {
	Method        byte   `tlv8:"0,optional"`
	Identifier    string `tlv8:"1,optional"`
	Salt          []byte `tlv8:"2,optional"`
	PublicKey     []byte `tlv8:"3,optional"`
	Proof         []byte `tlv8:"4,optional"`
	EncryptedData []byte `tlv8:"5,optional"`
	State         byte   `tlv8:"6,optional"`
	Error         byte   `tlv8:"7,optional"`
	RetryDelay    byte   `tlv8:"8,optional"`
	Certificate   []byte `tlv8:"9,optional"`
	Signature     []byte `tlv8:"10,optional"`
	Permissions   byte   `tlv8:"11,optional"`
	FragmentData  []byte `tlv8:"13,optional"`
	FragmentLast  []byte `tlv8:"14,optional"`
	Flags         uint32 `tlv8:"19,optional"`
}

// Outbound TLV8 structs must NOT use ",optional" and must only declare present fields.
type pairSetupM2Payload struct {
	Salt      []byte `tlv8:"2"`
	PublicKey []byte `tlv8:"3"`
	State     byte   `tlv8:"6"`
}

type pairSetupM4Payload struct {
	Proof []byte `tlv8:"4"`
	State byte   `tlv8:"6"`
}

type tlvErrorPayload struct {
	State byte `tlv8:"6"`
	Error byte `tlv8:"7"`
}

func tlvErrorResult(state, errCode byte) (PairingResult, error) {
	b, err := tlv8.Marshal(tlvErrorPayload{
		State: state,
		Error: errCode,
	})
	if err != nil {
		return PairingResult{}, fmt.Errorf("hap: marshal error TLV: %w", err)
	}
	return PairingResult{
		ResponseTLV: b,
		Established: false,
	}, nil
}

// HandlePairSetup processes a POST /pair-setup TLV8 message (always parsed as
// TLV8 regardless of HTTP/RTSP Content-Type).
func (p *TransientPairingProvider) HandlePairSetup(sess *PairingSession, hkp string, body []byte) (PairingResult, error) {
	if p == nil {
		return PairingResult{}, errors.New("hap: nil TransientPairingProvider")
	}
	if sess == nil {
		return PairingResult{}, errors.New("hap: nil PairingSession")
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	var req pairSetupInbound
	if err := tlv8.Unmarshal(body, &req); err != nil {
		sess.srpSess = nil
		return tlvErrorResult(StateM2, ErrorUnknown)
	}

	switch req.State {
	case StateM1:
		sess.srpSess = nil
		sess.Transient = false
		sess.PairSetupDone = false

		if req.Method != MethodPairSetup {
			return tlvErrorResult(StateM2, ErrorAuthentication)
		}
		isTransient := hkp == "4" || (req.Flags&FlagTransient) != 0
		if !isTransient {
			return tlvErrorResult(StateM2, ErrorAuthentication)
		}

		srpSess, err := newTransientSRPServerSession()
		if err != nil {
			return PairingResult{}, fmt.Errorf("hap: start SRP session: %w", err)
		}

		resp, err := tlv8.Marshal(pairSetupM2Payload{
			Salt:      srpSess.salt,
			PublicKey: srpSess.publicB,
			State:     StateM2,
		})
		if err != nil {
			return PairingResult{}, fmt.Errorf("hap: marshal pair-setup M2: %w", err)
		}

		sess.Transient = true
		sess.srpSess = srpSess
		return PairingResult{
			ResponseTLV: resp,
			Established: false,
		}, nil

	case StateM3:
		srpSess := sess.srpSess
		if srpSess == nil || len(req.PublicKey) == 0 || len(req.Proof) == 0 {
			sess.srpSess = nil
			return tlvErrorResult(StateM4, ErrorAuthentication)
		}

		srpKey, err := srpSess.session.ComputeKey(req.PublicKey)
		if err != nil {
			sess.srpSess = nil
			return tlvErrorResult(StateM4, ErrorAuthentication)
		}

		if !srpSess.session.VerifyClientAuthenticator(req.Proof) {
			sess.srpSess = nil
			return tlvErrorResult(StateM4, ErrorAuthentication)
		}

		serverProof := srpSess.session.ComputeAuthenticator(req.Proof)
		resp, err := tlv8.Marshal(pairSetupM4Payload{
			Proof: serverProof,
			State: StateM4,
		})
		if err != nil {
			sess.srpSess = nil
			return PairingResult{}, fmt.Errorf("hap: marshal pair-setup M4: %w", err)
		}

		sess.PairSetupDone = true
		sess.srpSess = nil

		if sess.Transient {
			return PairingResult{
				ResponseTLV:  resp,
				Established:  true,
				SharedSecret: bytes.Clone(srpKey),
			}, nil
		}
		return PairingResult{
			ResponseTLV: resp,
			Established: false,
		}, nil

	default:
		sess.srpSess = nil
		return tlvErrorResult(StateM2, ErrorAuthentication)
	}
}
