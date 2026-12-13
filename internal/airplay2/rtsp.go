package airplay2

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const maxRTSPBodySize = 2 * 1024 * 1024

type rtspRequest struct {
	Method  string
	Target  string
	Proto   string
	Headers map[string]string
	Body    []byte
}

func readRequest(r *bufio.Reader) (*rtspRequest, error) {
	var startLine string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		startLine = strings.TrimSpace(line)
		if startLine != "" {
			break
		}
	}

	parts := strings.Fields(startLine)
	if len(parts) < 2 {
		return nil, fmt.Errorf("malformed RTSP request line %q", startLine)
	}

	proto := "RTSP/1.0"
	if len(parts) >= 3 && parts[2] != "" {
		proto = parts[2]
	}

	req := &rtspRequest{
		Method:  strings.ToUpper(parts[0]),
		Target:  parts[1],
		Proto:   proto,
		Headers: make(map[string]string),
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		req.Headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}

	if clStr := req.Headers["content-length"]; clStr != "" {
		cl, err := strconv.Atoi(clStr)
		if err != nil || cl < 0 {
			return nil, fmt.Errorf("invalid RTSP content-length %q", clStr)
		}
		if cl > maxRTSPBodySize {
			return nil, fmt.Errorf("RTSP content-length too large: %d", cl)
		}
		if cl > 0 {
			body := make([]byte, cl)
			if _, err := io.ReadFull(r, body); err != nil {
				return nil, err
			}
			req.Body = body
		}
	}

	return req, nil
}

func writeResponse(w io.Writer, proto, serverHdr string, statusCode int, statusText string, headers [][2]string, body []byte) error {
	if proto == "" {
		proto = "RTSP/1.0"
	}
	if serverHdr == "" {
		serverHdr = "AirTunes/366.0"
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %d %s\r\n", proto, statusCode, statusText)
	fmt.Fprintf(&b, "Server: %s\r\n", serverHdr)
	fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	for _, h := range headers {
		b.WriteString(h[0])
		b.WriteString(": ")
		b.WriteString(h[1])
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	if len(body) > 0 {
		b.Write(body)
	}
	return writeAll(w, b.Bytes())
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		p = p[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// ParseVolumeDB maps an AirPlay "volume: <dB>" payload to normalized [0.0..1.0].
// -144.0 (muted) maps to 0.0; [-30.0..0.0] maps linearly via 1 + db/30, clamped to [0, 1].
func ParseVolumeDB(body string) (float64, bool) {
	for _, line := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "volume") {
			continue
		}
		db, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		if db <= -144.0 {
			return 0, true
		}
		norm := 1.0 + db/30.0
		if norm < 0 {
			norm = 0
		} else if norm > 1 {
			norm = 1
		}
		return norm, true
	}
	return 0, false
}

// FormatVolumeDB maps a normalized [0.0..1.0] volume back to AirPlay dB string.
func FormatVolumeDB(norm float64) string {
	if norm <= 0 {
		return "-144.000000"
	}
	if norm > 1 {
		norm = 1
	}
	db := (norm - 1.0) * 30.0
	return fmt.Sprintf("%.6f", db)
}

func parseRTPInfo(hdr string) (seqno uint16, rtptime uint32) {
	for _, part := range strings.Split(hdr, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "seq":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				seqno = uint16(n)
			}
		case "rtptime":
			if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 32); err == nil {
				rtptime = uint32(n)
			}
		}
	}
	return seqno, rtptime
}
