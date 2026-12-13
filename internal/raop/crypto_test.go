package raop

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/base64"
	"math/big"
	"net"
	"testing"
)

func TestBase64UnpaddedBoundaries(t *testing.T) {
	// Test lengths mod 4 == 0, 2, 3 (in raw base64, len 1 never exists; 1 byte->2 chars, 2->3, 3->4).
	cases := [][]byte{
		{},
		{0x41},
		{0x41, 0x42},
		{0x41, 0x42, 0x43},
		{0x01, 0x02, 0x03, 0x04, 0x05},
	}
	for _, raw := range cases {
		unpadded := EncodeBase64Unpadded(raw)
		padded := base64.StdEncoding.EncodeToString(raw)

		dec1, err := DecodeBase64(unpadded)
		if err != nil || !bytes.Equal(dec1, raw) {
			t.Fatalf("DecodeBase64(%q) = (%x,%v) want %x", unpadded, dec1, err, raw)
		}
		dec2, err := DecodeBase64(padded)
		if err != nil || !bytes.Equal(dec2, raw) {
			t.Fatalf("DecodeBase64(%q) = (%x,%v) want %x", padded, dec2, err, raw)
		}
	}
}

func TestSignAppleChallengeBoundaries(t *testing.T) {
	ip := net.IPv4(192, 168, 86, 25)
	mac := [6]byte{0xbb, 0xbb, 0xfd, 0x53, 0x11, 0x70}

	// Verify PKCS#1 v1.5 type-1 public verification (sig^e mod n == 00 01 FF...FF 00 <32-byte data>).
	verifyRawPKCS1 := func(respB64 string, wantData []byte) {
		t.Helper()
		sig, err := DecodeBase64(respB64)
		if err != nil {
			t.Fatal(err)
		}
		m := new(big.Int).SetBytes(sig)
		e := big.NewInt(int64(airportPrivKey.E))
		em := m.Exp(m, e, airportPrivKey.N).Bytes()
		// Public key size is 256 bytes (2048-bit key; wait: PEM key above is 2048-bit!).
		k := airportPrivKey.Size()
		padded := make([]byte, k)
		copy(padded[k-len(em):], em)

		if padded[0] != 0x00 || padded[1] != 0x01 {
			t.Fatalf("bad PKCS#1 block header: %x", padded[:4])
		}
		sep := bytes.IndexByte(padded[2:], 0x00)
		if sep < 8 {
			t.Fatalf("missing PKCS#1 padding separator")
		}
		for i := 2; i < 2+sep; i++ {
			if padded[i] != 0xFF {
				t.Fatalf("non-0xFF padding byte at %d", i)
			}
		}
		gotData := padded[2+sep+1:]
		if !bytes.Equal(gotData, wantData) {
			t.Fatalf("recovered challenge data mismatch:\ngot:  %x\nwant: %x", gotData, wantData)
		}
	}

	// < 16 bytes, == 16 bytes, and > 22 bytes (clamped at 32 - 10 = 22).
	for _, chLen := range []int{8, 16, 22, 30} {
		ch := make([]byte, chLen)
		for i := range ch {
			ch[i] = byte(i + 1)
		}
		resp, err := SignAppleChallenge(EncodeBase64Unpadded(ch), ip, mac)
		if err != nil {
			t.Fatalf("len=%d err=%v", chLen, err)
		}
		var want [32]byte
		clamped := chLen
		if clamped > 22 {
			clamped = 22
		}
		copy(want[:], ch[:clamped])
		copy(want[clamped:clamped+4], ip.To4())
		copy(want[clamped+4:clamped+10], mac[:])
		verifyRawPKCS1(resp, want[:])
	}
}

func TestDecryptAESKeyRoundTrip(t *testing.T) {
	secret := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	ct, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, &airportPrivKey.PublicKey, secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecryptAESKey(EncodeBase64Unpadded(ct))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, secret) {
		t.Fatalf("got %x want %x", got, secret)
	}
}

func TestDecryptAudioPacketBoundaries(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := []byte("fedcba9876543210")

	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}

	for _, length := range []int{0, 15, 16, 17, 2048} {
		plain := make([]byte, length)
		for i := range plain {
			plain[i] = byte((i*17 + 3) & 0xff)
		}
		cipherBuf := make([]byte, length)
		aesLen := length &^ 0xf
		if aesLen > 0 {
			cipher.NewCBCEncrypter(blk, iv).CryptBlocks(cipherBuf[:aesLen], plain[:aesLen])
		}
		if aesLen < length {
			copy(cipherBuf[aesLen:], plain[aesLen:])
		}

		out := make([]byte, length)
		n, err := DecryptAudioPacket(key, iv, cipherBuf, out)
		if err != nil || n != length {
			t.Fatalf("len=%d n=%d err=%v", length, n, err)
		}
		if !bytes.Equal(out, plain) {
			t.Fatalf("len=%d decrypted mismatch", length)
		}
	}
}
