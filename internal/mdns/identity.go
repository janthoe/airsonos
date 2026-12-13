package mdns

import (
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
)

// DeriveEd25519Key deterministically derives a stable Ed25519 keypair from a Sonos UDN.
func DeriveEd25519Key(udn string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("airsonos-ap2-ed25519:" + udn))
	return ed25519.NewKeyFromSeed(seed[:])
}

// DeriveUUID deterministically derives an RFC 4122 version 5 UUID string from a Sonos UDN.
func DeriveUUID(udn string) string {
	sum := sha256.Sum256([]byte("airsonos-ap2-uuid:" + udn))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x50 // RFC 4122 version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant (10xx)
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
