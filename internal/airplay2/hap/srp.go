package hap

import (
	"crypto/sha512"
	"fmt"
	"sync"

	"github.com/tadglines/go-pkgs/crypto/srp"
)

const (
	srpGroupName    = "rfc5054.3072"
	srpSaltLength   = 16
	srpUsername     = "Pair-Setup"
	srpTransientPIN = "3939"
)

var (
	srpOnce sync.Once
	srpCtx  *srp.SRP
	srpErr  error
)

type srpServerSession struct {
	session *srp.ServerSession
	salt    []byte
	publicB []byte
}

// keyDerivativeFuncRFC2945 implements the Apple HAP RFC 2945 SRP-6a key
// derivation: x = H(salt || H(username || ":" || pin)).
func keyDerivativeFuncRFC2945(h srp.HashFunc, username []byte) srp.KeyDerivationFunc {
	return func(salt, pin []byte) []byte {
		d := h()
		d.Write(username)
		d.Write([]byte(":"))
		d.Write(pin)
		inner := d.Sum(nil)

		d.Reset()
		d.Write(salt)
		d.Write(inner)
		return d.Sum(nil)
	}
}

func getTransientSRP() (*srp.SRP, error) {
	srpOnce.Do(func() {
		ctx, err := srp.NewSRP(
			srpGroupName,
			sha512.New,
			keyDerivativeFuncRFC2945(sha512.New, []byte(srpUsername)),
		)
		if err != nil {
			srpErr = err
			return
		}
		ctx.SaltLength = srpSaltLength
		srpCtx = ctx
	})
	return srpCtx, srpErr
}

func newTransientSRPServerSession() (*srpServerSession, error) {
	ctx, err := getTransientSRP()
	if err != nil {
		return nil, fmt.Errorf("init SRP: %w", err)
	}

	salt, verifier, err := ctx.ComputeVerifier([]byte(srpTransientPIN))
	if err != nil {
		return nil, fmt.Errorf("compute SRP verifier: %w", err)
	}

	sess := ctx.NewServerSession([]byte(srpUsername), salt, verifier)
	return &srpServerSession{
		session: sess,
		salt:    salt,
		publicB: sess.GetB(),
	}, nil
}
