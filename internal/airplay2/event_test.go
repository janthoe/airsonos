package airplay2

import (
	"bufio"
	"bytes"
	"net"
	"strings"
	"testing"
	"time"

	"airsonos/internal/airplay2/hap"
)

func TestEventServer_EncryptedReverseCommandsAndNonBlockingStall(t *testing.T) {
	secret := bytes.Repeat([]byte{0x99}, 32)
	rKey, wKey, err := hap.DeriveEventKeys(secret)
	if err != nil {
		t.Fatalf("DeriveEventKeys: %v", err)
	}

	es, err := newEventServer(net.IPv4(127, 0, 0, 1), 0, 0, rKey, wKey, false, nil)
	if err != nil {
		t.Fatalf("newEventServer: %v", err)
	}
	defer es.Close()

	// Safe no-op when no peer is attached.
	if err := es.SendPlay(); err != nil {
		t.Fatalf("SendPlay without peer: %v", err)
	}

	clientPipe, serverPipe := net.Pipe()
	defer clientPipe.Close()
	if err := es.attachConn(serverPipe); err != nil {
		t.Fatalf("attachConn: %v", err)
	}

	// Swap keys on client side.
	clientEnc, err := hap.NewEncryptedConn(clientPipe, wKey, rKey)
	if err != nil {
		t.Fatalf("NewEncryptedConn client: %v", err)
	}
	defer clientEnc.Close()
	br := bufio.NewReader(clientEnc)

	if err := es.SendPause(); err != nil {
		t.Fatalf("SendPause: %v", err)
	}
	req1, err := readRequest(br)
	if err != nil || req1.Method != "POST" || req1.Target != "/command" {
		t.Fatalf("unexpected pause command: err=%v req=%+v", err, req1)
	}
	var cmdBody map[string]any
	if err := UnmarshalBinaryPlist(req1.Body, &cmdBody); err != nil || cmdBody["type"] != "pause" {
		t.Fatalf("unexpected pause plist: err=%v body=%v", err, cmdBody)
	}

	if err := es.SendVolume(0.5); err != nil {
		t.Fatalf("SendVolume: %v", err)
	}
	req2, err := readRequest(br)
	if err != nil || req2.Method != "SET_PARAMETER" || !strings.Contains(string(req2.Body), "volume: -15.000000") {
		t.Fatalf("unexpected volume event: err=%v req=%+v body=%q", err, req2, req2.Body)
	}

	if err := es.SendStop(); err != nil {
		t.Fatalf("SendStop: %v", err)
	}
	req3, err := readRequest(br)
	if err != nil || req3.Method != "POST" {
		t.Fatalf("unexpected stop event: err=%v req=%+v", err, req3)
	}

	// Non-blocking enqueue even if peer stalls completely (never reading from clientEnc).
	start := time.Now()
	for i := 0; i < 32; i++ {
		if err := es.SendPlay(); err != nil {
			t.Fatalf("SendPlay %d: %v", i, err)
		}
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("SendPlay blocked on stalled peer (%v)", time.Since(start))
	}
}
