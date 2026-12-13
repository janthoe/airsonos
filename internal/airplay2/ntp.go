package airplay2

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"
)

const ntpEpochOffset uint64 = 2208988800

// NTPResponder implements a per-session UDP NTP timing responder for AirPlay 2 (timingProtocol=NTP).
type NTPResponder struct {
	conn      *net.UDPConn
	port      uint16
	startWall time.Time
	startMono time.Time

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewNTPResponder binds a UDP4 socket on localIP (respecting portBase/portRange) and
// starts responding to AirPlay NTP timing requests.
func NewNTPResponder(localIP net.IP, portBase, portRange uint16) (TimingSession, error) {
	conn, port, err := listenUDPPortRange(localIP, portBase, portRange)
	if err != nil {
		return nil, fmt.Errorf("airplay2: bind NTP UDP: %w", err)
	}

	now := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	r := &NTPResponder{
		conn:      conn,
		port:      port,
		startWall: now,
		startMono: now,
		cancel:    cancel,
	}
	r.wg.Add(1)
	go r.readLoop(ctx)
	return r, nil
}

// Port returns the bound UDP port.
func (r *NTPResponder) Port() uint16 {
	return r.port
}

// Close stops the NTP responder socket and waits for its reader goroutine to exit.
func (r *NTPResponder) Close() {
	if r == nil {
		return
	}
	r.cancel()
	if r.conn != nil {
		_ = r.conn.Close()
	}
	r.wg.Wait()
}

func (r *NTPResponder) monotonicNow() time.Time {
	return r.startWall.Add(time.Since(r.startMono))
}

func (r *NTPResponder) readLoop(ctx context.Context) {
	defer r.wg.Done()
	buf := make([]byte, 256)
	for {
		n, peer, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		rx := r.monotonicNow()
		resp, ok := HandleNTPPacket(buf[:n], rx, r.monotonicNow())
		if !ok {
			continue
		}
		_, _ = r.conn.WriteToUDP(resp, peer)
	}
}

// HandleNTPPacket parses a 32-byte AirPlay NTP timing request (type 0x52) and builds
// the 32-byte timing reply (type 0x53) using rxTime and txTime.
func HandleNTPPacket(req []byte, rxTime, txTime time.Time) ([]byte, bool) {
	if len(req) < 32 {
		return nil, false
	}
	if (req[1] & 0x7f) != 0x52 {
		return nil, false
	}

	resp := make([]byte, 32)
	resp[0] = 0x80
	resp[1] = 0x53 | 0x80
	copy(resp[2:8], req[2:8])
	// Client's transmit timestamp (bytes 24..32) becomes originate timestamp (bytes 8..16).
	copy(resp[8:16], req[24:32])

	rxSec, rxFrac := TimeToNTP(rxTime)
	txSec, txFrac := TimeToNTP(txTime)
	binary.BigEndian.PutUint32(resp[16:20], rxSec)
	binary.BigEndian.PutUint32(resp[20:24], rxFrac)
	binary.BigEndian.PutUint32(resp[24:28], txSec)
	binary.BigEndian.PutUint32(resp[28:32], txFrac)
	return resp, true
}

// TimeToNTP converts a Go time.Time into 32-bit NTP seconds (since 1900-01-01) and fractional units.
func TimeToNTP(t time.Time) (secs, frac uint32) {
	unixSec := t.Unix()
	nsec := uint64(t.Nanosecond())
	ntpSec := uint64(unixSec) + ntpEpochOffset
	ntpFrac := (nsec << 32) / 1_000_000_000
	return uint32(ntpSec), uint32(ntpFrac)
}

// AnchorToLocalTime converts an AirPlay SETRATEANCHORTIME (networkTimeSecs, networkTimeFrac)
// NTP timestamp back to local time.Time.
func AnchorToLocalTime(netSecs, netFrac uint64) time.Time {
	if netSecs == 0 && netFrac == 0 {
		return time.Time{}
	}
	var unixSec int64
	if netSecs >= ntpEpochOffset {
		unixSec = int64(netSecs - ntpEpochOffset)
	}
	// If netFrac fits in 32 bits, treat it as 32-bit NTP fraction; otherwise clamp/scale high 32 bits.
	frac32 := netFrac
	if frac32 > 0xFFFFFFFF {
		frac32 >>= 32
	}
	nsec := int64((frac32 * 1_000_000_000) >> 32)
	return time.Unix(unixSec, nsec)
}

func listenUDPPortRange(ip net.IP, base, portRange uint16) (*net.UDPConn, uint16, error) {
	listenUDP := func(port int) (*net.UDPConn, error) {
		if ip != nil && ip.IsLoopback() {
			ip4 := net.IPv4(127, 0, 0, 1)
			if v := ip.To4(); v != nil {
				ip4 = v
			}
			return net.ListenUDP("udp4", &net.UDPAddr{IP: ip4, Port: port})
		}
		return net.ListenUDP("udp", &net.UDPAddr{Port: port})
	}

	if base == 0 || portRange == 0 {
		conn, err := listenUDP(0)
		if err != nil {
			return nil, 0, err
		}
		return conn, uint16(conn.LocalAddr().(*net.UDPAddr).Port), nil
	}

	maxPort := int(base) + int(portRange) - 1
	if maxPort > 65535 {
		maxPort = 65535
	}
	var lastErr error
	for p := int(base); p <= maxPort; p++ {
		conn, err := listenUDP(p)
		if err == nil {
			return conn, uint16(p), nil
		}
		lastErr = err
	}
	return nil, 0, fmt.Errorf("no free UDP port in %d..%d: %w", base, maxPort, lastErr)
}
