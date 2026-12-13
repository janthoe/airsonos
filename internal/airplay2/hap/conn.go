package hap

import (
	"crypto/cipher"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

const (
	// MaxFramePayload is the maximum plaintext size of a single HAP encrypted frame.
	MaxFramePayload = 1024
	// AuthTagSize is the Poly1305 authentication tag size in bytes.
	AuthTagSize = 16
)

const (
	controlSalt      = "Control-Salt"
	controlReadInfo  = "Control-Write-Encryption-Key" // controller writes, server reads
	controlWriteInfo = "Control-Read-Encryption-Key"  // controller reads, server writes

	eventsSalt      = "Events-Salt"
	eventsReadInfo  = "Events-Write-Encryption-Key" // controller writes, server reads
	eventsWriteInfo = "Events-Read-Encryption-Key"  // controller reads, server writes
)

func deriveDirectionalKeys(sharedSecret []byte, salt, readInfo, writeInfo string) (readKey, writeKey [32]byte, err error) {
	if len(sharedSecret) == 0 {
		return readKey, writeKey, errors.New("hap: sharedSecret must not be empty")
	}

	rKDF := hkdf.New(sha512.New, sharedSecret, []byte(salt), []byte(readInfo))
	if _, err := io.ReadFull(rKDF, readKey[:]); err != nil {
		return readKey, writeKey, fmt.Errorf("hap: derive read key: %w", err)
	}

	wKDF := hkdf.New(sha512.New, sharedSecret, []byte(salt), []byte(writeInfo))
	if _, err := io.ReadFull(wKDF, writeKey[:]); err != nil {
		return readKey, writeKey, fmt.Errorf("hap: derive write key: %w", err)
	}

	return readKey, writeKey, nil
}

// DeriveControlKeys derives the server-side read and write ChaCha20-Poly1305 keys
// for the RTSP control channel from the HAP shared secret.
func DeriveControlKeys(sharedSecret []byte) (readKey, writeKey [32]byte, err error) {
	return deriveDirectionalKeys(sharedSecret, controlSalt, controlReadInfo, controlWriteInfo)
}

// DeriveEventKeys derives the server-side read and write ChaCha20-Poly1305 keys
// for the AirPlay 2 event channel from the HAP shared secret.
func DeriveEventKeys(sharedSecret []byte) (readKey, writeKey [32]byte, err error) {
	return deriveDirectionalKeys(sharedSecret, eventsSalt, eventsReadInfo, eventsWriteInfo)
}

// EncryptedConn wraps a net.Conn with HAP 1024-byte framed ChaCha20-Poly1305
// encryption and independent read/write locks for full-duplex operation.
type EncryptedConn struct {
	conn net.Conn

	readMu      sync.Mutex
	readAEAD    cipher.AEAD
	readCounter uint64
	readPlain   []byte
	readOff     int
	readScratch []byte

	writeMu      sync.Mutex
	writeAEAD    cipher.AEAD
	writeCounter uint64
	writeScratch []byte
}

var _ net.Conn = (*EncryptedConn)(nil)

// NewEncryptedConn wraps conn with HAP ChaCha20-Poly1305 encryption using
// separate 32-byte read and write keys and zero-indexed frame counters.
func NewEncryptedConn(conn net.Conn, readKey, writeKey [32]byte) (*EncryptedConn, error) {
	if conn == nil {
		return nil, errors.New("hap: conn must not be nil")
	}

	readAEAD, err := chacha20poly1305.New(readKey[:])
	if err != nil {
		return nil, fmt.Errorf("hap: init read AEAD: %w", err)
	}
	writeAEAD, err := chacha20poly1305.New(writeKey[:])
	if err != nil {
		return nil, fmt.Errorf("hap: init write AEAD: %w", err)
	}

	return &EncryptedConn{
		conn:         conn,
		readAEAD:     readAEAD,
		readPlain:    make([]byte, 0, MaxFramePayload),
		readScratch:  make([]byte, MaxFramePayload+AuthTagSize),
		writeAEAD:    writeAEAD,
		writeScratch: make([]byte, 0, 2+MaxFramePayload+AuthTagSize),
	}, nil
}

// Read decrypts HAP frames from the underlying connection into p.
func (c *EncryptedConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	c.readMu.Lock()
	defer c.readMu.Unlock()

	if c.readOff < len(c.readPlain) {
		n := copy(p, c.readPlain[c.readOff:])
		c.readOff += n
		if c.readOff == len(c.readPlain) {
			c.readPlain = c.readPlain[:0]
			c.readOff = 0
		}
		return n, nil
	}

	var aad [2]byte
	if _, err := io.ReadFull(c.conn, aad[:]); err != nil {
		return 0, err
	}

	frameLen := int(binary.LittleEndian.Uint16(aad[:]))
	if frameLen == 0 || frameLen > MaxFramePayload {
		return 0, fmt.Errorf("hap: invalid encrypted frame length %d", frameLen)
	}

	frameBuf := c.readScratch[:frameLen+AuthTagSize]
	if _, err := io.ReadFull(c.conn, frameBuf); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, io.ErrUnexpectedEOF
		}
		return 0, err
	}

	var nonce [chacha20poly1305.NonceSize]byte
	binary.LittleEndian.PutUint64(nonce[4:], c.readCounter)
	c.readCounter++

	plain, err := c.readAEAD.Open(c.readPlain[:0], nonce[:], frameBuf, aad[:])
	if err != nil {
		return 0, fmt.Errorf("hap: decrypt frame: %w", err)
	}

	n := copy(p, plain)
	if n < len(plain) {
		c.readPlain = plain
		c.readOff = n
	} else {
		c.readPlain = plain[:0]
		c.readOff = 0
	}
	return n, nil
}

// Write encrypts p into <=1024-byte HAP frames and writes them atomically to
// the underlying connection.
func (c *EncryptedConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	written := 0
	for written < len(p) {
		chunkLen := len(p) - written
		if chunkLen > MaxFramePayload {
			chunkLen = MaxFramePayload
		}
		chunk := p[written : written+chunkLen]

		var aad [2]byte
		binary.LittleEndian.PutUint16(aad[:], uint16(chunkLen))

		var nonce [chacha20poly1305.NonceSize]byte
		binary.LittleEndian.PutUint64(nonce[4:], c.writeCounter)
		c.writeCounter++

		c.writeScratch = append(c.writeScratch[:0], aad[0], aad[1])
		c.writeScratch = c.writeAEAD.Seal(c.writeScratch, nonce[:], chunk, aad[:])

		if err := writeFull(c.conn, c.writeScratch); err != nil {
			return written, err
		}
		written += chunkLen
	}
	return written, nil
}

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		b = b[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// Close forwards directly to the underlying net.Conn without locking readMu or writeMu.
func (c *EncryptedConn) Close() error {
	return c.conn.Close()
}

// LocalAddr forwards directly to the underlying net.Conn.
func (c *EncryptedConn) LocalAddr() net.Addr {
	return c.conn.LocalAddr()
}

// RemoteAddr forwards directly to the underlying net.Conn.
func (c *EncryptedConn) RemoteAddr() net.Addr {
	return c.conn.RemoteAddr()
}

// SetDeadline forwards directly to the underlying net.Conn without locking readMu or writeMu.
func (c *EncryptedConn) SetDeadline(t time.Time) error {
	return c.conn.SetDeadline(t)
}

// SetReadDeadline forwards directly to the underlying net.Conn without locking readMu or writeMu.
func (c *EncryptedConn) SetReadDeadline(t time.Time) error {
	return c.conn.SetReadDeadline(t)
}

// SetWriteDeadline forwards directly to the underlying net.Conn without locking readMu or writeMu.
func (c *EncryptedConn) SetWriteDeadline(t time.Time) error {
	return c.conn.SetWriteDeadline(t)
}
