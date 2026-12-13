package raop

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"airsonos/internal/mdns"
)

const dacpTimeout = 2 * time.Second

// DACPClient sends AirPlay remote control commands (play, pause, stop, volume)
// back to the AirPlay sender via its advertised _dacp._tcp endpoint.
type DACPClient struct {
	mu           sync.Mutex
	dacpID       string
	activeRemote string
	host         net.IP
	port         uint16
}

func NewDACPClient() *DACPClient {
	return &DACPClient{}
}

func (c *DACPClient) SetTarget(dacpID, activeRemote string) {
	c.mu.Lock()
	c.dacpID = dacpID
	c.activeRemote = activeRemote
	c.host = nil
	c.port = 0
	c.mu.Unlock()
}

func (c *DACPClient) Clear() {
	c.SetTarget("", "")
}

// Resolve looks up the _dacp._tcp endpoint matching DACP-ID.
func (c *DACPClient) Resolve(ctx context.Context) {
	c.mu.Lock()
	id := c.dacpID
	c.mu.Unlock()
	if id == "" {
		return
	}
	ip, port, err := mdns.LookupDACP(ctx, id)
	if err != nil {
		return
	}
	c.mu.Lock()
	if c.dacpID == id {
		c.host = ip
		c.port = port
	}
	c.mu.Unlock()
}

// SendPlay sends play command.
func (c *DACPClient) SendPlay() error { return c.sendCommand("play") }

// SendPause sends pause command.
func (c *DACPClient) SendPause() error { return c.sendCommand("pause") }

// SendStop sends stop command.
func (c *DACPClient) SendStop() error { return c.sendCommand("stop") }

// SendVolume sends normalized [0..1] volume to the AirPlay sender.
func (c *DACPClient) SendVolume(norm float64) error {
	if norm < 0 {
		norm = 0
	} else if norm > 1 {
		norm = 1
	}
	db := -144.0
	if norm > 0 {
		db = (norm - 1.0) * 30.0
	}
	return c.sendCommand(fmt.Sprintf("setproperty?dmcp.device-volume=%0.4f", db))
}

func (c *DACPClient) sendCommand(cmd string) error {
	c.mu.Lock()
	host := c.host
	port := c.port
	activeRemote := c.activeRemote
	c.mu.Unlock()

	if host == nil || port == 0 {
		return nil
	}

	addr := net.JoinHostPort(host.String(), fmt.Sprintf("%d", port))
	conn, err := net.DialTimeout("tcp4", addr, dacpTimeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(dacpTimeout))

	req := fmt.Sprintf("GET /ctrl-int/1/%s HTTP/1.0\r\nActive-Remote: %s\r\nConnection: close\r\n\r\n",
		cmd, activeRemote)
	if _, err := conn.Write([]byte(req)); err != nil {
		return err
	}

	// Drain response line with bounded deadline.
	_, _ = bufio.NewReader(conn).ReadString('\n')
	return nil
}
