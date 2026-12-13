package hap

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/hkdf"
)

func newEncryptedPipePair(t *testing.T) (server *EncryptedConn, client *EncryptedConn) {
	t.Helper()
	c1, c2 := net.Pipe()
	secret := bytes.Repeat([]byte{0x5A}, 32)
	sRead, sWrite, err := DeriveControlKeys(secret)
	if err != nil {
		t.Fatalf("DeriveControlKeys: %v", err)
	}
	server, err = NewEncryptedConn(c1, sRead, sWrite)
	if err != nil {
		t.Fatalf("NewEncryptedConn server: %v", err)
	}
	// Client swaps read/write relative to server.
	client, err = NewEncryptedConn(c2, sWrite, sRead)
	if err != nil {
		t.Fatalf("NewEncryptedConn client: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = client.Close()
	})
	return server, client
}

func TestDeriveKeysAndConstructorValidation(t *testing.T) {
	if _, _, err := DeriveControlKeys(nil); err == nil {
		t.Fatal("expected error for empty sharedSecret in DeriveControlKeys")
	}
	if _, _, err := DeriveEventKeys([]byte{}); err == nil {
		t.Fatal("expected error for empty sharedSecret in DeriveEventKeys")
	}
	var zero [32]byte
	if _, err := NewEncryptedConn(nil, zero, zero); err == nil {
		t.Fatal("expected error for nil conn in NewEncryptedConn")
	}

	secret := []byte("0123456789abcdef0123456789abcdef")
	cRead, cWrite, err := DeriveControlKeys(secret)
	if err != nil {
		t.Fatalf("DeriveControlKeys: %v", err)
	}
	eRead, eWrite, err := DeriveEventKeys(secret)
	if err != nil {
		t.Fatalf("DeriveEventKeys: %v", err)
	}

	// Verify exact HKDF-SHA-512 outputs.
	checkHKDF := func(salt, info string, got [32]byte) {
		t.Helper()
		var want [32]byte
		r := hkdf.New(sha512.New, secret, []byte(salt), []byte(info))
		if _, err := io.ReadFull(r, want[:]); err != nil {
			t.Fatalf("hkdf: %v", err)
		}
		if got != want {
			t.Fatalf("HKDF mismatch for salt=%q info=%q", salt, info)
		}
	}
	checkHKDF("Control-Salt", "Control-Write-Encryption-Key", cRead)
	checkHKDF("Control-Salt", "Control-Read-Encryption-Key", cWrite)
	checkHKDF("Events-Salt", "Events-Write-Encryption-Key", eRead)
	checkHKDF("Events-Salt", "Events-Read-Encryption-Key", eWrite)
}

func TestEncryptedConnMultiFrameAndSmallReadSlicing(t *testing.T) {
	server, client := newEncryptedPipePair(t)

	// Payload spanning 5 frames: 1024*4 + 904 = 5000 bytes, plus exact boundary sizes.
	for _, size := range []int{1, 1024, 1025, 2048, 5000} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte((i*31 + 7) & 0xFF)
		}

		writeErr := make(chan error, 1)
		go func() {
			n, err := client.Write(payload)
			if err == nil && n != len(payload) {
				err = io.ErrShortWrite
			}
			writeErr <- err
		}()

		// Read back using small odd-sized buffers (e.g. 7 bytes) to exercise buffering.
		var got bytes.Buffer
		buf := make([]byte, 7)
		for got.Len() < len(payload) {
			n, err := server.Read(buf)
			if n > 0 {
				got.Write(buf[:n])
			}
			if err != nil {
				t.Fatalf("size=%d server.Read: %v", size, err)
			}
		}

		if err := <-writeErr; err != nil {
			t.Fatalf("size=%d client.Write: %v", size, err)
		}
		if !bytes.Equal(got.Bytes(), payload) {
			t.Fatalf("size=%d round-trip payload mismatch", size)
		}
	}
}

func TestEncryptedConnZeroLengthReadWrite(t *testing.T) {
	server, client := newEncryptedPipePair(t)

	if n, err := client.Write(nil); err != nil || n != 0 {
		t.Fatalf("Write(nil) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := server.Read(nil); err != nil || n != 0 {
		t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
	}

	// Ensure no 0-byte frame was emitted on the wire by exchanging a real message.
	msg := []byte("hello-hap")
	go func() { _, _ = client.Write(msg) }()
	buf := make([]byte, 32)
	n, err := server.Read(buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !bytes.Equal(buf[:n], msg) {
		t.Fatalf("got %q, want %q", buf[:n], msg)
	}
}

func TestEncryptedConnConcurrentReadWriteRace(t *testing.T) {
	server, client := newEncryptedPipePair(t)

	const messages = 40
	const payloadSize = 2500 // multi-frame per message

	runDir := func(sender, receiver *EncryptedConn, seed byte) error {
		errCh := make(chan error, 2)
		go func() {
			for i := 0; i < messages; i++ {
				msg := bytes.Repeat([]byte{byte(i) ^ seed}, payloadSize)
				if _, err := sender.Write(msg); err != nil {
					errCh <- err
					return
				}
			}
			errCh <- nil
		}()
		go func() {
			buf := make([]byte, payloadSize)
			for i := 0; i < messages; i++ {
				if _, err := io.ReadFull(receiver, buf); err != nil {
					errCh <- err
					return
				}
				want := bytes.Repeat([]byte{byte(i) ^ seed}, payloadSize)
				if !bytes.Equal(buf, want) {
					errCh <- errors.New("concurrent payload mismatch")
					return
				}
			}
			errCh <- nil
		}()
		if err := <-errCh; err != nil {
			return err
		}
		return <-errCh
	}

	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(2)
	go func() {
		defer wg.Done()
		errA = runDir(client, server, 0x11)
	}()
	go func() {
		defer wg.Done()
		errB = runDir(server, client, 0x77)
	}()
	wg.Wait()

	if errA != nil {
		t.Fatalf("client->server error: %v", errA)
	}
	if errB != nil {
		t.Fatalf("server->client error: %v", errB)
	}
}

func TestEncryptedConnTagTamperAndEOFHandling(t *testing.T) {
	t.Run("tag tamper rejected", func(t *testing.T) {
		rawServer, rawClient := net.Pipe()
		defer rawServer.Close()
		defer rawClient.Close()

		secret := bytes.Repeat([]byte{0x22}, 32)
		sRead, sWrite, _ := DeriveControlKeys(secret)
		server, err := NewEncryptedConn(rawServer, sRead, sWrite)
		if err != nil {
			t.Fatalf("NewEncryptedConn server: %v", err)
		}
		client, err := NewEncryptedConn(rawClient, sWrite, sRead)
		if err != nil {
			t.Fatalf("NewEncryptedConn client: %v", err)
		}

		// Intercept raw bytes by encrypting with a separate pipe first.
		capA, capB := net.Pipe()
		capClient, _ := NewEncryptedConn(capA, sWrite, sRead)
		go func() {
			_, _ = capClient.Write([]byte("sensitive-rtsp-body"))
			_ = capClient.Close()
		}()
		rawFrame, err := io.ReadAll(capB)
		_ = capB.Close()
		if err != nil {
			t.Fatalf("ReadAll raw frame: %v", err)
		}

		// Flip last byte (Poly1305 tag).
		rawFrame[len(rawFrame)-1] ^= 0x80
		go func() {
			_, _ = rawClient.Write(rawFrame)
			_ = rawClient.Close()
		}()

		buf := make([]byte, 64)
		if _, err := server.Read(buf); err == nil {
			t.Fatal("expected authentication error on tampered tag")
		}
		_ = client.Close()
	})

	t.Run("clean EOF at frame boundary vs truncated header/body", func(t *testing.T) {
		secret := bytes.Repeat([]byte{0x33}, 32)
		sRead, sWrite, _ := DeriveControlKeys(secret)

		// Clean EOF at frame boundary.
		c1, c2 := net.Pipe()
		ec1, _ := NewEncryptedConn(c1, sRead, sWrite)
		_ = c2.Close()
		if _, err := ec1.Read(make([]byte, 16)); !errors.Is(err, io.EOF) {
			t.Fatalf("clean EOF got %v, want io.EOF", err)
		}
		_ = ec1.Close()

		// Truncated 1-byte header -> io.ErrUnexpectedEOF.
		c3, c4 := net.Pipe()
		ec3, _ := NewEncryptedConn(c3, sRead, sWrite)
		go func() {
			_, _ = c4.Write([]byte{0x10})
			_ = c4.Close()
		}()
		if _, err := ec3.Read(make([]byte, 16)); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("truncated header got %v, want io.ErrUnexpectedEOF", err)
		}
		_ = ec3.Close()

		// Valid 2-byte header followed by immediate EOF -> io.ErrUnexpectedEOF.
		c5, c6 := net.Pipe()
		ec5, _ := NewEncryptedConn(c5, sRead, sWrite)
		go func() {
			var hdr [2]byte
			binary.LittleEndian.PutUint16(hdr[:], 10)
			_, _ = c6.Write(hdr[:])
			_ = c6.Close()
		}()
		if _, err := ec5.Read(make([]byte, 16)); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("truncated body got %v, want io.ErrUnexpectedEOF", err)
		}
		_ = ec5.Close()

		// Invalid frame length (0 and >1024).
		for _, badLen := range []uint16{0, MaxFramePayload + 1} {
			ca, cb := net.Pipe()
			eca, _ := NewEncryptedConn(ca, sRead, sWrite)
			go func(l uint16) {
				var hdr [2]byte
				binary.LittleEndian.PutUint16(hdr[:], l)
				_, _ = cb.Write(hdr[:])
				_ = cb.Close()
			}(badLen)
			if _, err := eca.Read(make([]byte, 16)); err == nil {
				t.Fatalf("expected error for frame length %d", badLen)
			}
			_ = eca.Close()
		}
	})

	t.Run("Close and deadlines do not block on readMu", func(t *testing.T) {
		server, _ := newEncryptedPipePair(t)

		if server.LocalAddr() == nil || server.RemoteAddr() == nil {
			t.Fatal("expected non-nil LocalAddr/RemoteAddr on pipe")
		}
		if err := server.SetDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatalf("SetDeadline: %v", err)
		}
		if err := server.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatalf("SetWriteDeadline: %v", err)
		}

		readDone := make(chan error, 1)
		go func() {
			_, err := server.Read(make([]byte, 16))
			readDone <- err
		}()

		// Give Read goroutine a moment to block inside net.Pipe().Read, then SetReadDeadline.
		time.Sleep(15 * time.Millisecond)
		if err := server.SetReadDeadline(time.Now()); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		if err := <-readDone; err == nil {
			t.Fatal("expected deadline error from blocked Read")
		}
	})
}

func TestTransientPairSetupToEncryptedConnRoundTrip(t *testing.T) {
	p, _ := testProvider(t)
	sess := &PairingSession{}

	m4Res, clientSRP, err := runSRPClientM1ToM4(t, p, sess, "4", "3939")
	if err != nil {
		t.Fatalf("runSRPClientM1ToM4: %v", err)
	}
	if !m4Res.Established {
		t.Fatal("expected Established=true")
	}

	sRead, sWrite, err := DeriveControlKeys(m4Res.SharedSecret)
	if err != nil {
		t.Fatalf("server DeriveControlKeys: %v", err)
	}
	cWrite, cRead, err := DeriveControlKeys(clientSRP.GetKey())
	if err != nil {
		t.Fatalf("client DeriveControlKeys: %v", err)
	}

	c1, c2 := net.Pipe()
	serverConn, err := NewEncryptedConn(c1, sRead, sWrite)
	if err != nil {
		t.Fatalf("NewEncryptedConn server: %v", err)
	}
	defer serverConn.Close()

	clientConn, err := NewEncryptedConn(c2, cRead, cWrite)
	if err != nil {
		t.Fatalf("NewEncryptedConn client: %v", err)
	}
	defer clientConn.Close()

	req := []byte("SETUP rtsp://127.0.0.1/stream RTSP/1.0\r\nCSeq: 4\r\n\r\n")
	resp := bytes.Repeat([]byte("RTSP/1.0 200 OK\r\n"), 80) // >1024B multi-frame

	errCh := make(chan error, 1)
	go func() {
		if _, err := clientConn.Write(req); err != nil {
			errCh <- err
			return
		}
		got := make([]byte, len(resp))
		if _, err := io.ReadFull(clientConn, got); err != nil {
			errCh <- err
			return
		}
		if !bytes.Equal(got, resp) {
			errCh <- errors.New("client response mismatch")
			return
		}
		errCh <- nil
	}()

	gotReq := make([]byte, len(req))
	if _, err := io.ReadFull(serverConn, gotReq); err != nil {
		t.Fatalf("server ReadFull: %v", err)
	}
	if !bytes.Equal(gotReq, req) {
		t.Fatal("server request mismatch")
	}
	if _, err := serverConn.Write(resp); err != nil {
		t.Fatalf("server Write: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("client goroutine: %v", err)
	}
}
