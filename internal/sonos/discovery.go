package sonos

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	SSDPAddr            = "239.255.255.250:1900"
	ZonePlayerST        = "urn:schemas-upnp-org:device:ZonePlayer:1"
	MediaRendererPrefix = "urn:schemas-upnp-org:device:MediaRenderer"

	AVTransportPrefix       = "urn:schemas-upnp-org:service:AVTransport"
	RenderingControlPrefix  = "urn:schemas-upnp-org:service:RenderingControl"
	ZoneGroupTopologyPrefix = "urn:schemas-upnp-org:service:ZoneGroupTopology"
)

// ServiceInfo holds resolved UPnP service metadata for a Sonos device.
type ServiceInfo struct {
	Type       string
	ID         string
	ControlURL string
	EventURL   string
}

// DeviceInfo represents a validated Sonos S2 MediaRenderer discovered via SSDP.
type DeviceInfo struct {
	UDN            string
	DescURL        string
	FriendlyName   string
	RoomName       string
	ModelName      string
	DisplayVersion string
	SwGen          int
	AVTransport    ServiceInfo
	RenderingCtrl  ServiceInfo
	Topology       ServiceInfo
}

// SSDPEventType classifies incoming SSDP discovery messages.
type SSDPEventType int

const (
	SSDPDiscovery SSDPEventType = iota
	SSDPByeBye
	SSDPGroupUpdate
)

// SSDPEvent represents a parsed SSDP search reply or multicast NOTIFY.
type SSDPEvent struct {
	Type     SSDPEventType
	Location string
	USN      string
	UDN      string
}

type xmlRoot struct {
	URLBase string    `xml:"URLBase"`
	Device  xmlDevice `xml:"device"`
}

type xmlDevice struct {
	DeviceType     string       `xml:"deviceType"`
	FriendlyName   string       `xml:"friendlyName"`
	RoomName       string       `xml:"roomName"`
	ModelName      string       `xml:"modelName"`
	SwGen          string       `xml:"swGen"`
	DisplayVersion string       `xml:"displayVersion"`
	UDN            string       `xml:"UDN"`
	Services       []xmlService `xml:"serviceList>service"`
	Devices        []xmlDevice  `xml:"deviceList>device"`
}

type xmlService struct {
	ServiceType string `xml:"serviceType"`
	ServiceID   string `xml:"serviceId"`
	ControlURL  string `xml:"controlURL"`
	EventSubURL string `xml:"eventSubURL"`
}

// ParseDescriptionXML parses a UPnP device description XML document and enforces
// Sonos S2 requirements: swGen >= 2, MediaRenderer deviceType, and all three
// required Sonos services (AVTransport, RenderingControl, ZoneGroupTopology).
func ParseDescriptionXML(data []byte, locationURL string) (*DeviceInfo, error) {
	var root xmlRoot
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse device description XML: %w", err)
	}

	swGenStr := strings.TrimSpace(root.Device.SwGen)
	if swGenStr == "" {
		return nil, errors.New("ignoring non-Sonos-S2 device: missing swGen")
	}
	swGen, err := strconv.Atoi(swGenStr)
	if err != nil || swGen < 2 {
		return nil, fmt.Errorf("ignoring non-Sonos-S2 device: swGen=%q", swGenStr)
	}

	baseURL := strings.TrimSpace(root.URLBase)
	if baseURL == "" {
		baseURL = locationURL
	}
	baseParsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL %q: %w", baseURL, err)
	}

	var hasMediaRenderer bool
	services := make([]xmlService, 0, 12)
	var walk func(d *xmlDevice)
	walk = func(d *xmlDevice) {
		if strings.HasPrefix(strings.TrimSpace(d.DeviceType), MediaRendererPrefix) {
			hasMediaRenderer = true
		}
		services = append(services, d.Services...)
		for i := range d.Devices {
			walk(&d.Devices[i])
		}
	}
	walk(&root.Device)

	if !hasMediaRenderer {
		return nil, fmt.Errorf("ignoring non-MediaRenderer Sonos device (%s)", strings.TrimSpace(root.Device.UDN))
	}

	udn := strings.TrimSpace(root.Device.UDN)
	if udn == "" {
		return nil, errors.New("missing device UDN")
	}

	friendly := strings.TrimSpace(root.Device.FriendlyName)
	room := strings.TrimSpace(root.Device.RoomName)
	if room != "" && friendly == "" {
		friendly = room
	}
	if friendly == "" {
		friendly = udn
	}

	info := &DeviceInfo{
		UDN:            udn,
		DescURL:        locationURL,
		FriendlyName:   friendly,
		RoomName:       room,
		ModelName:      strings.TrimSpace(root.Device.ModelName),
		DisplayVersion: strings.TrimSpace(root.Device.DisplayVersion),
		SwGen:          swGen,
	}

	for _, s := range services {
		svcType := strings.TrimSpace(s.ServiceType)
		baseType := svcType
		if idx := strings.LastIndex(baseType, ":"); idx > 0 {
			baseType = baseType[:idx]
		}
		ctrl, err := resolveURL(baseParsed, strings.TrimSpace(s.ControlURL))
		if err != nil {
			continue
		}
		evt, _ := resolveURL(baseParsed, strings.TrimSpace(s.EventSubURL))
		si := ServiceInfo{
			Type:       svcType,
			ID:         strings.TrimSpace(s.ServiceID),
			ControlURL: ctrl,
			EventURL:   evt,
		}
		switch baseType {
		case AVTransportPrefix:
			info.AVTransport = si
		case RenderingControlPrefix:
			info.RenderingCtrl = si
		case ZoneGroupTopologyPrefix:
			info.Topology = si
		}
	}

	if info.AVTransport.ControlURL == "" || info.RenderingCtrl.ControlURL == "" || info.Topology.ControlURL == "" {
		return nil, fmt.Errorf("device %s missing required Sonos control URLs", udn)
	}

	return info, nil
}

func resolveURL(base *url.URL, ref string) (string, error) {
	if ref == "" {
		return "", nil
	}
	u, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(u).String(), nil
}

// FetchDescription downloads and validates a Sonos S2 device description XML document.
func FetchDescription(ctx context.Context, client *http.Client, descURL string) (*DeviceInfo, error) {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, descURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, descURL)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, err
	}
	return ParseDescriptionXML(body, descURL)
}

// ParseSSDPHeaders parses HTTP-like SSDP headers into an uppercased-key map.
func ParseSSDPHeaders(raw []byte) (startLine string, headers map[string]string) {
	headers = make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	if !scanner.Scan() {
		return "", headers
	}
	startLine = strings.TrimSpace(scanner.Text())
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		headers[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return startLine, headers
}

// ParseSSDPMessage turns a raw SSDP packet into an SSDPEvent if relevant to Sonos discovery.
func ParseSSDPMessage(raw []byte) (SSDPEvent, bool) {
	startLine, hdr := ParseSSDPHeaders(raw)
	if startLine == "" {
		return SSDPEvent{}, false
	}

	loc := hdr["LOCATION"]
	usn := hdr["USN"]
	udn := extractUDNFromUSN(usn)

	if strings.HasPrefix(startLine, "HTTP/") {
		if loc == "" {
			return SSDPEvent{}, false
		}
		if strings.Contains(loc, "group_description") {
			return SSDPEvent{Type: SSDPGroupUpdate, Location: loc, USN: usn, UDN: udn}, true
		}
		return SSDPEvent{Type: SSDPDiscovery, Location: loc, USN: usn, UDN: udn}, true
	}

	if strings.HasPrefix(startLine, "NOTIFY") {
		nts := strings.ToLower(hdr["NTS"])
		if nts == "ssdp:byebye" && udn != "" {
			return SSDPEvent{Type: SSDPByeBye, USN: usn, UDN: udn}, true
		}
		if nts == "ssdp:alive" && loc != "" {
			if strings.Contains(loc, "group_description") {
				return SSDPEvent{Type: SSDPGroupUpdate, Location: loc, USN: usn, UDN: udn}, true
			}
			nt := hdr["NT"]
			if nt == ZonePlayerST || strings.Contains(nt, "ZonePlayer") {
				return SSDPEvent{Type: SSDPDiscovery, Location: loc, USN: usn, UDN: udn}, true
			}
		}
	}

	return SSDPEvent{}, false
}

func extractUDNFromUSN(usn string) string {
	if usn == "" {
		return ""
	}
	if idx := strings.Index(usn, "::"); idx > 0 {
		return strings.TrimSpace(usn[:idx])
	}
	return strings.TrimSpace(usn)
}

// BuildMSearchPacket formats an SSDP M-SEARCH request for st.
func BuildMSearchPacket(st string, mx int) []byte {
	return []byte(fmt.Sprintf(
		"M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: %d\r\nST: %s\r\n\r\n",
		SSDPAddr, mx, st,
	))
}

// ResolveInterface picks the local network interface and IPv4 address matching binding
// (interface name, IPv4 string, or empty for auto-selection).
func ResolveInterface(binding string) (*net.Interface, net.IP, error) {
	binding = strings.TrimSpace(binding)
	if host, _, ok := strings.Cut(binding, ":"); ok && host != "" {
		binding = host
	} else if strings.HasPrefix(binding, ":") {
		binding = ""
	}

	targetIP := net.ParseIP(binding).To4()

	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil, err
	}

	for i := range ifaces {
		iface := &ifaces[i]
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			if binding == "" && iface.Flags&net.FlagMulticast != 0 {
				return iface, ip4, nil
			}
			if targetIP != nil && ip4.Equal(targetIP) {
				return iface, ip4, nil
			}
			if binding != "" && targetIP == nil && iface.Name == binding {
				return iface, ip4, nil
			}
		}
	}

	return nil, nil, fmt.Errorf("no suitable IPv4 network interface found for binding %q", binding)
}

// DiscoverOnce sends a single SSDP M-SEARCH burst on bindIP and collects events until timeout.
func DiscoverOnce(ctx context.Context, bindIP net.IP, timeout time.Duration) ([]SSDPEvent, error) {
	laddr := &net.UDPAddr{IP: bindIP, Port: 0}
	conn, err := net.ListenUDP("udp4", laddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	dst, err := net.ResolveUDPAddr("udp4", SSDPAddr)
	if err != nil {
		return nil, err
	}

	pkt := BuildMSearchPacket(ZonePlayerST, 2)
	if _, err := conn.WriteToUDP(pkt, dst); err != nil {
		return nil, err
	}
	// Send a second M-SEARCH after 150ms to mitigate UDP multicast loss over Wi-Fi.
	go func() {
		select {
		case <-time.After(150 * time.Millisecond):
			_, _ = conn.WriteToUDP(pkt, dst)
		case <-ctx.Done():
		}
	}()

	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)

	seenLoc := make(map[string]struct{})
	var events []SSDPEvent
	buf := make([]byte, 4096)

	for {
		if ctx.Err() != nil {
			break
		}
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			break
		}
		ev, ok := ParseSSDPMessage(buf[:n])
		if !ok {
			continue
		}
		if ev.Location != "" {
			if _, dup := seenLoc[ev.Location]; dup {
				continue
			}
			seenLoc[ev.Location] = struct{}{}
		}
		events = append(events, ev)
	}

	return events, nil
}
