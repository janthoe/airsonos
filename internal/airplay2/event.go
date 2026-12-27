package airplay2

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"airsonos/internal/airplay2/hap"
)

const (
	eventSendQueueCap = 16
	eventWriteTimeout = 2 * time.Second
)

// EventServer implements the AirPlay 2 encrypted reverse TCP event channel
// opened by the sender to eventPort during SETUP Phase 1.
type EventServer struct {
	ln       net.Listener
	port     uint16
	readKey  [32]byte
	writeKey [32]byte
	logger   *slog.Logger

	sendCh chan []byte
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu         sync.Mutex
	closed     bool
	activeConn *hap.EncryptedConn
}

// NewEventChannel binds an AirPlay 2 event listener and implements EventChannelFactory.
func NewEventChannel(localIP net.IP, portBase, portRange uint16, readKey, writeKey [32]byte) (EventChannel, error) {
	return newEventServer(localIP, portBase, portRange, readKey, writeKey, true, nil)
}

func newEventServer(localIP net.IP, portBase, portRange uint16, readKey, writeKey [32]byte, bind bool, logger *slog.Logger) (*EventServer, error) {
	if logger == nil {
		logger = slog.Default()
	}
	ip := localIP
	if ip == nil {
		ip = net.IPv4(127, 0, 0, 1)
	}

	var (
		ln   net.Listener
		port uint16
		err  error
	)
	if bind {
		ln, port, err = listenInRange(ip, portBase, portRange)
		if err != nil {
			return nil, fmt.Errorf("airplay2: bind event TCP: %w", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	es := &EventServer{
		ln:       ln,
		port:     port,
		readKey:  readKey,
		writeKey: writeKey,
		logger:   logger,
		sendCh:   make(chan []byte, eventSendQueueCap),
		ctx:      ctx,
		cancel:   cancel,
	}

	if bind {
		es.wg.Add(1)
		go es.acceptLoop()
	}
	es.wg.Add(1)
	go es.writeLoop()
	return es, nil
}

// Port returns the bound event channel TCP port.
func (e *EventServer) Port() uint16 {
	return e.port
}

// SendPlay queues a reverse "play" command to the connected AirPlay 2 sender.
func (e *EventServer) SendPlay() error {
	return e.enqueueCommand("play")
}

// SendPause queues a reverse "pause" command to the connected AirPlay 2 sender.
func (e *EventServer) SendPause() error {
	return e.enqueueCommand("pause")
}

// SendStop queues a reverse "stop" command to the connected AirPlay 2 sender.
func (e *EventServer) SendStop() error {
	return e.enqueueCommand("stop")
}

// SendVolume queues a reverse volume update (normalized [0..1]) to the connected sender.
func (e *EventServer) SendVolume(norm float64) error {
	if e == nil {
		return nil
	}
	body := fmt.Sprintf("volume: %s\r\n", FormatVolumeDB(norm))
	msg := fmt.Sprintf(
		"SET_PARAMETER rtsp://localhost/1 RTSP/1.0\r\nContent-Type: text/parameters\r\nContent-Length: %d\r\n\r\n%s",
		len(body), body,
	)
	return e.enqueue([]byte(msg))
}

func (e *EventServer) enqueueCommand(cmd string) error {
	if e == nil {
		return nil
	}
	plistBody, err := MarshalBinaryPlist(map[string]any{"type": cmd})
	if err != nil {
		return err
	}
	hdr := fmt.Sprintf(
		"POST /command RTSP/1.0\r\nContent-Type: application/x-apple-binary-plist\r\nContent-Length: %d\r\n\r\n",
		len(plistBody),
	)
	msg := make([]byte, len(hdr)+len(plistBody))
	copy(msg, hdr)
	copy(msg[len(hdr):], plistBody)
	return e.enqueue(msg)
}

func (e *EventServer) enqueue(msg []byte) error {
	e.mu.Lock()
	drop := e.closed || e.activeConn == nil
	e.mu.Unlock()
	if drop {
		return nil
	}

	select {
	case e.sendCh <- msg:
	default:
		// Drop oldest queued message to remain non-blocking if sender stalls.
		select {
		case <-e.sendCh:
		default:
		}
		select {
		case e.sendCh <- msg:
		default:
		}
	}
	return nil
}

// Close closes the listener, active encrypted connection, and writer goroutine.
func (e *EventServer) Close() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	conn := e.activeConn
	e.activeConn = nil
	e.mu.Unlock()

	e.cancel()
	if e.ln != nil {
		_ = e.ln.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
	e.wg.Wait()
}

func (e *EventServer) acceptLoop() {
	defer e.wg.Done()
	for {
		c, err := e.ln.Accept()
		if err != nil {
			if e.ctx.Err() != nil {
				return
			}
			e.mu.Lock()
			closed := e.closed
			e.mu.Unlock()
			if closed {
				return
			}
			continue
		}
		if err := e.attachConn(c); err != nil {
			_ = c.Close()
		}
	}
}

func (e *EventServer) attachConn(raw net.Conn) error {
	enc, err := hap.NewEncryptedConn(raw, e.readKey, e.writeKey)
	if err != nil {
		return err
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		_ = enc.Close()
		return nil
	}
	prev := e.activeConn
	e.activeConn = enc
	e.mu.Unlock()

	if prev != nil {
		_ = prev.Close()
	}

	e.wg.Add(1)
	go e.drainIncoming(enc)
	return nil
}

func (e *EventServer) drainIncoming(conn *hap.EncryptedConn) {
	defer e.wg.Done()
	buf := make([]byte, 1024)
	for {
		if _, err := conn.Read(buf); err != nil {
			return
		}
	}
}

func (e *EventServer) writeLoop() {
	defer e.wg.Done()
	for {
		select {
		case <-e.ctx.Done():
			return
		case msg := <-e.sendCh:
			e.mu.Lock()
			conn := e.activeConn
			e.mu.Unlock()
			if conn == nil {
				continue
			}
			_ = conn.SetWriteDeadline(time.Now().Add(eventWriteTimeout))
			if err := writeAll(conn, msg); err != nil {
				e.logger.Debug("airplay2 event write failed", "err", err)
				_ = conn.Close()
				e.mu.Lock()
				if e.activeConn == conn {
					e.activeConn = nil
				}
				e.mu.Unlock()
			}
			_ = conn.SetWriteDeadline(time.Time{})
		}
	}
}
