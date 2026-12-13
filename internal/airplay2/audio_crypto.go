package airplay2

import (
	"crypto/cipher"
	"errors"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	// AudioTagSize is the Poly1305 authentication tag length appended to encrypted audio payloads.
	AudioTagSize = 16
	// AudioNonceSize is the 8-byte little-endian / trailer nonce appended after the Poly1305 tag.
	AudioNonceSize = 8
	// AudioTrailerSize is the combined 16-byte tag + 8-byte nonce trailer size.
	AudioTrailerSize = AudioTagSize + AudioNonceSize
)

// AudioDecryptor decrypts AirPlay 2 ChaCha20-Poly1305 audio packets using the session shk key.
type AudioDecryptor struct {
	aead cipher.AEAD
}

// NewAudioDecryptor initializes an AudioDecryptor from a 32-byte AirPlay 2 shared key (shk).
func NewAudioDecryptor(key []byte) (*AudioDecryptor, error) {
	if len(key) != chacha20poly1305.KeySize {
		return nil, fmt.Errorf("airplay2: invalid audio key length %d (want %d)", len(key), chacha20poly1305.KeySize)
	}
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, fmt.Errorf("airplay2: init audio AEAD: %w", err)
	}
	return &AudioDecryptor{aead: aead}, nil
}

// Decrypt authenticates and decrypts payloadWithTrailer (ciphertext || 16B tag || 8B nonce)
// using aad as associated authenticated data, appending plaintext into dst[:0].
func (d *AudioDecryptor) Decrypt(dst, aad, payloadWithTrailer []byte) ([]byte, error) {
	if d == nil || d.aead == nil {
		return nil, errors.New("airplay2: nil AudioDecryptor")
	}
	if len(payloadWithTrailer) < AudioTrailerSize {
		return nil, fmt.Errorf("airplay2: encrypted audio packet too short (%d bytes)", len(payloadWithTrailer))
	}

	split := len(payloadWithTrailer) - AudioNonceSize
	ctAndTag := payloadWithTrailer[:split]
	nonce8 := payloadWithTrailer[split:]

	var nonce [chacha20poly1305.NonceSize]byte
	copy(nonce[4:], nonce8)

	plain, err := d.aead.Open(dst[:0], nonce[:], ctAndTag, aad)
	if err != nil {
		return nil, fmt.Errorf("airplay2: audio packet decrypt failed: %w", err)
	}
	return plain, nil
}

// SealAudioPacket encrypts plain with key, aad, and an 8-byte nonce trailer into
// ciphertext || 16B tag || 8B nonce. Used by unit tests and tooling.
func SealAudioPacket(key, aad, nonce8, plain []byte) ([]byte, error) {
	if len(key) != chacha20poly1305.KeySize {
		return nil, fmt.Errorf("airplay2: invalid audio key length %d (want %d)", len(key), chacha20poly1305.KeySize)
	}
	if len(nonce8) != AudioNonceSize {
		return nil, fmt.Errorf("airplay2: invalid audio nonce length %d (want %d)", len(nonce8), AudioNonceSize)
	}
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, err
	}

	var nonce [chacha20poly1305.NonceSize]byte
	copy(nonce[4:], nonce8)

	out := make([]byte, 0, len(plain)+AudioTrailerSize)
	out = aead.Seal(out, nonce[:], plain, aad)
	out = append(out, nonce8...)
	return out, nil
}
