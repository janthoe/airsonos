package raop

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"strings"
)

// Standard AirPlay 1 Airport Express RSA-1024 private key (matches raop_server.c:706-729).
const airportPrivateKeyPEM = `-----BEGIN RSA PRIVATE KEY-----
MIIEpQIBAAKCAQEA59dE8qLieItsH1WgjrcFRKj6eUWqi+bGLOX1HL3U3GhC/j0Qg90u3sG/1CUt
wC5vOYvfDmFI6oSFXi5ELabWJmT2dKHzBJKa3k9ok+8t9ucRqMd6DZHJ2YCCLlDRKSKv6kDqnw4U
wPdpOMXziC/AMj3Z/lUVX1G7WSHCAWKf1zNS1eLvqr+boEjXuBOitnZ/bDzPHrTOZz0Dew0uowxf
/+sG+NCK3eQJVxqcaJ/vEHKIVd2M+5qL71yJQ+87X6oV3eaYvt3zWZYD6z5vYTcrtij2VZ9Zmni/
UAaHqn9JdsBWLUEpVviYnhimNVvYFZeCXg/IdTQ+x4IRdiXNv5hEewIDAQABAoIBAQDl8Axy9XfW
BLmkzkEiqoSwF0PsmVrPzH9KsnwLGH+QZlvjWd8SWYGN7u1507HvhF5N3drJoVU3O14nDY4TFQAa
LlJ9VM35AApXaLyY1ERrN7u9ALKd2LUwYhM7Km539O4yUFYikE2nIPscEsA5ltpxOgUGCY7b7ez5
NtD6nL1ZKauw7aNXmVAvmJTcuPxWmoktF3gDJKK2wxZuNGcJE0uFQEG4Z3BrWP7yoNuSK3dii2jm
lpPHr0O/KnPQtzI3eguhe0TwUem/eYSdyzMyVx/YpwkzwtYL3sR5k0o9rKQLtvLzfAqdBxBurciz
aaA/L0HIgAmOit1GJA2saMxTVPNhAoGBAPfgv1oeZxgxmotiCcMXFEQEWflzhWYTsXrhUIuz5jFu
a39GLS99ZEErhLdrwj8rDDViRVJ5skOp9zFvlYAHs0xh92ji1E7V/ysnKBfsMrPkk5KSKPrnjndM
oPdevWnVkgJ5jxFuNgxkOLMuG9i53B4yMvDTCRiIPMQ++N2iLDaRAoGBAO9v//mU8eVkQaoANf0Z
oMjW8CN4xwWA2cSEIHkd9AfFkftuv8oyLDCG3ZAf0vrhrrtkrfa7ef+AUb69DNggq4mHQAYBp7L+
k5DKzJrKuO0r+R0YbY9pZD1+/g9dVt91d6LQNepUE/yY2PP5CNoFmjedpLHMOPFdVgqDzDFxU8hL
AoGBANDrr7xAJbqBjHVwIzQ4To9pb4BNeqDndk5Qe7fT3+/H1njGaC0/rXE0Qb7q5ySgnsCb3DvA
cJyRM9SJ7OKlGt0FMSdJD5KG0XPIpAVNwgpXXH5MDJg09KHeh0kXo+QA6viFBi21y340NonnEfdf
54PX4ZGS/Xac1UK+pLkBB+zRAoGAf0AY3H3qKS2lMEI4bzEFoHeK3G895pDaK3TFBVmD7fV0Zhov
17fegFPMwOII8MisYm9ZfT2Z0s5Ro3s5rkt+nvLAdfC/PYPKzTLalpGSwomSNYJcB9HNMlmhkGzc
1JnLYT4iyUyx6pcZBmCd8bD0iwY/FzcgNDaUmbX9+XDvRA0CgYEAkE7pIPlE71qvfJQgoA9em0gI
LAuE4Pu13aKiJnfft7hIjbK+5kyb3TysZvoyDnb3HOKvInK7vXbKuU4ISgxB2bB3HcYzQMGsz1qJ
2gG0N5hvJpzwwhbhXqFKA4zaaSrw622wDniAK5MlIE0tIAKKP4yxNGjoD2QYjhBGuhvkWKY=
-----END RSA PRIVATE KEY-----`

var airportPrivKey *rsa.PrivateKey

func init() {
	block, _ := pem.Decode([]byte(airportPrivateKeyPEM))
	if block == nil {
		panic("failed to decode embedded AirPlay RSA PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		panic(fmt.Sprintf("failed to parse embedded AirPlay RSA key: %v", err))
	}
	airportPrivKey = key
}

// DecodeBase64 decodes standard base64 with or without trailing '=' padding.
func DecodeBase64(s string) ([]byte, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(s), "=")
	return base64.RawStdEncoding.DecodeString(trimmed)
}

// EncodeBase64Unpadded encodes data as standard base64 with trailing '=' stripped.
func EncodeBase64Unpadded(data []byte) string {
	return base64.RawStdEncoding.EncodeToString(data)
}

// SignAppleChallenge builds the 32-byte challenge response buffer
// (clamped challenge + 4-byte IPv4 + 6-byte MAC + zero pad) and signs it using
// raw RSA PKCS#1 v1.5 type-1 padding matching OpenSSL RSA_private_encrypt.
func SignAppleChallenge(challengeB64 string, hostIP net.IP, mac [6]byte) (string, error) {
	chBytes, err := DecodeBase64(challengeB64)
	if err != nil {
		return "", fmt.Errorf("decode Apple-Challenge: %w", err)
	}
	ip4 := hostIP.To4()
	if ip4 == nil {
		return "", errors.New("hostIP must be IPv4")
	}

	var data [32]byte
	n := len(chBytes)
	if n > len(data)-10 {
		n = len(data) - 10
	}
	copy(data[:], chBytes[:n])
	copy(data[n:n+4], ip4)
	copy(data[n+4:n+10], mac[:])

	sig, err := rsa.SignPKCS1v15(nil, airportPrivKey, crypto.Hash(0), data[:])
	if err != nil {
		return "", fmt.Errorf("RSA sign Apple-Challenge: %w", err)
	}
	return EncodeBase64Unpadded(sig), nil
}

// DecryptAESKey decrypts the RTSP ANNOUNCE `rsaaeskey` using RSA-OAEP-SHA1.
func DecryptAESKey(rsaAESKeyB64 string) ([]byte, error) {
	ct, err := DecodeBase64(rsaAESKeyB64)
	if err != nil {
		return nil, fmt.Errorf("decode rsaaeskey: %w", err)
	}
	key, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, airportPrivKey, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("RSA OAEP decrypt rsaaeskey: %w", err)
	}
	return key, nil
}

// DecryptAudioPacket decrypts an AirPlay RTP payload using AES-128-CBC on full
// 16-byte blocks and copies any trailing < 16 remainder bytes verbatim.
// Returns bytes written to dst.
func DecryptAudioPacket(key, iv, src, dst []byte) (int, error) {
	if len(key) == 0 || len(iv) != aes.BlockSize {
		return 0, errors.New("invalid AES key or IV")
	}
	if len(dst) < len(src) {
		return 0, errors.New("destination buffer smaller than source")
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return 0, err
	}

	aesLen := len(src) &^ (aes.BlockSize - 1)
	if aesLen > 0 {
		mode := cipher.NewCBCDecrypter(blk, iv)
		mode.CryptBlocks(dst[:aesLen], src[:aesLen])
	}
	if aesLen < len(src) {
		copy(dst[aesLen:len(src)], src[aesLen:])
	}
	return len(src), nil
}
