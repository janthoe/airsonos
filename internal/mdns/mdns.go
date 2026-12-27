package mdns

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/brutella/dnssd"
)

const (
	RAOPServiceType           = "_raop._tcp"
	AirPlayServiceType        = "_airplay._tcp"
	DACPServiceType           = "_dacp._tcp"
	MaxInstanceLen            = 63
	DefaultAirPlay2Model      = "airsonos"
	HomePodAirPlay2Model      = "AudioAccessory5,1"
	DefaultAirPlay2SourceVers = "366.0"
)

// AirPlay 2 feature bitmask constants (validated against macOS AirPlay/950.7.1).
const (
	FeatureAudio             uint64 = 1 << 9
	FeatureAudioRedundant    uint64 = 1 << 11
	FeatureFairPlayAuth4     uint64 = 1 << 14
	FeatureAudioMetaDataText uint64 = 1 << 17
	FeatureAudioFormatPCM    uint64 = 1 << 18
	FeatureAudioFormatALAC   uint64 = 1 << 19
	FeatureAudioFormatAAC    uint64 = 1 << 20
	FeatureAudioFormatAACELD uint64 = 1 << 22
	FeatureAuthRSA           uint64 = 1 << 23
	// FeatureAudioAES128MFiSAPv1 marks a third-party speaker for AirPlay 2 picker
	// classification (renders the Hi-Fi speaker icon instead of generic AirPlay).
	FeatureAudioAES128MFiSAPv1               uint64 = 1 << 26
	FeatureUnifiedAdvertisingInfo            uint64 = 1 << 30
	FeatureCoreUtilsPairingAndEncryption     uint64 = 1 << 38
	FeatureBufferedAudio                     uint64 = 1 << 40
	FeaturePTP                               uint64 = 1 << 41
	FeatureSupportsSystemPairing             uint64 = 1 << 43
	FeatureSupportsHKPairingAndAccessControl uint64 = 1 << 46
	FeatureSupportsHKPeerManagement          uint64 = 1 << 47
	FeatureSupportsTransientPairing          uint64 = 1 << 48

	// DefaultAirPlay2Features enables buffered AirPlay 2 audio with Bit 41 (PTP)
	// advertised so macOS/iOS enables AirPlay 2 WHA (shk key delivery), while
	// single-room playback paces locally without nqptp / UDP 319/320.
	// Bit 40 ON, bit 41 ON, bit 14 ON, bit 26 ON, bit 47 ON; bit 43/SystemPairing and bit 23/RSA OFF.
	DefaultAirPlay2Features uint64 = FeatureAudio |
		FeatureAudioRedundant |
		FeatureFairPlayAuth4 |
		FeatureAudioMetaDataText |
		FeatureAudioFormatPCM |
		FeatureAudioFormatALAC |
		FeatureAudioFormatAAC |
		FeatureAudioFormatAACELD |
		FeatureAudioAES128MFiSAPv1 |
		FeatureUnifiedAdvertisingInfo |
		FeatureCoreUtilsPairingAndEncryption |
		FeatureBufferedAudio |
		FeaturePTP |
		FeatureSupportsHKPairingAndAccessControl |
		FeatureSupportsHKPeerManagement |
		FeatureSupportsTransientPairing
)

// FormatFeatures formats a 64-bit AirPlay feature mask in Apple's "0xLOW,0xHIGH" notation.
func FormatFeatures(ft uint64) string {
	return fmt.Sprintf("0x%X,0x%X", uint32(ft), uint32(ft>>32))
}

// FormatFeaturesEx encodes a 64-bit AirPlay feature mask as unpadded base64 of its 8 little-endian bytes.
func FormatFeaturesEx(ft uint64) string {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], ft)
	return base64.RawStdEncoding.EncodeToString(b[:])
}

// AirPlay2IdentityForIcon maps an AirPlay 2 picker icon preference ("speaker",
// "homepod", or "airplay") and base hardware model to the advertised feature
// bitmask and model string.
func AirPlay2IdentityForIcon(icon, baseModel string) (features uint64, model string) {
	model = baseModel
	if model == "" {
		model = DefaultAirPlay2Model
	}
	switch strings.ToLower(strings.TrimSpace(icon)) {
	case "homepod":
		return DefaultAirPlay2Features &^ FeatureAudioAES128MFiSAPv1, HomePodAirPlay2Model
	case "airplay":
		return DefaultAirPlay2Features &^ FeatureAudioAES128MFiSAPv1, model
	default:
		return DefaultAirPlay2Features, model
	}
}

// EncodeTXTRecord serializes a DNS-SD TXT map into length-prefixed wire pstrings sorted by key.
func EncodeTXTRecord(txt map[string]string) []byte {
	keys := make([]string, 0, len(txt))
	for k := range txt {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var out []byte
	for _, k := range keys {
		entry := k + "=" + txt[k]
		if len(entry) > 255 {
			continue
		}
		out = append(out, byte(len(entry)))
		out = append(out, entry...)
	}
	return out
}

// AirPlay2Config describes the mDNS advertisement metadata for an AirPlay 2 speaker.
type AirPlay2Config struct {
	MAC          [6]byte
	Name         string
	Model        string
	DeviceUUID   string // deterministic UUID (pi)
	PublicKeyHex string // 64-char lowercase hex of 32-byte Ed25519 public key (pk)
	Features     uint64 // defaults to DefaultAirPlay2Features when 0
	Flags        uint32 // AirPlay status flags (flags / sf)
	SourceVers   string // defaults to DefaultAirPlay2SourceVers ("366.0") when empty
}

func (c AirPlay2Config) resolvedDefaults() (model, srcvers string, features uint64) {
	model = c.Model
	if model == "" {
		model = DefaultAirPlay2Model
	}
	srcvers = c.SourceVers
	if srcvers == "" {
		srcvers = DefaultAirPlay2SourceVers
	}
	features = c.Features
	if features == 0 {
		features = DefaultAirPlay2Features
	}
	return model, srcvers, features
}

// AirPlay2TXT returns the _airplay._tcp TXT record map for an AirPlay 2 speaker.
// It advertises gid/igl/gcgl matching shairport-sync so macOS/iOS negotiates WHA + shk
// while single-room playback paces locally without multi-room PTP sync.
func AirPlay2TXT(cfg AirPlay2Config) map[string]string {
	model, srcvers, features := cfg.resolvedDefaults()
	return map[string]string{
		"acl":       "0",
		"deviceid":  fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", cfg.MAC[0], cfg.MAC[1], cfg.MAC[2], cfg.MAC[3], cfg.MAC[4], cfg.MAC[5]),
		"features":  FormatFeatures(features),
		"fex":       FormatFeaturesEx(features),
		"flags":     fmt.Sprintf("0x%x", cfg.Flags),
		"gcgl":      "0",
		"gid":       cfg.DeviceUUID,
		"igl":       "0",
		"model":     model,
		"pi":        cfg.DeviceUUID,
		"pk":        cfg.PublicKeyHex,
		"protovers": "1.1",
		"psi":       cfg.DeviceUUID,
		"srcvers":   srcvers,
		"vv":        "1",
	}
}

// AirPlay2RAOPTXT returns the companion _raop._tcp TXT record map for an AirPlay 2 speaker.
func AirPlay2RAOPTXT(cfg AirPlay2Config) map[string]string {
	model, srcvers, features := cfg.resolvedDefaults()
	return map[string]string{
		"am": model,
		"ch": "2",
		"cn": "0,1",
		"da": "true",
		"et": "0,1",
		"ft": FormatFeatures(features),
		"md": "0,1,2",
		"pk": cfg.PublicKeyHex,
		"sf": fmt.Sprintf("0x%x", cfg.Flags),
		"sr": "44100",
		"ss": "16",
		"tp": "UDP",
		"vn": "65537",
		"vs": srcvers,
		"vv": "1",
	}
}

// TruncateInstanceName truncates name to at most maxLen bytes without splitting a multi-byte UTF-8 rune.
func TruncateInstanceName(name string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(name) <= maxLen {
		return name
	}
	cut := 0
	for cut < maxLen {
		_, size := utf8.DecodeRuneInString(name[cut:])
		if cut+size > maxLen {
			break
		}
		cut += size
	}
	return name[:cut]
}

// RAOPTXT returns the standard AirPlay 1 TXT record attributes.
func RAOPTXT(model string) map[string]string {
	if model == "" {
		model = "airsonos"
	}
	return map[string]string{
		"am":      model,
		"tp":      "UDP",
		"sm":      "false",
		"sv":      "false",
		"ek":      "1",
		"et":      "0,1",
		"md":      "0,1,2",
		"cn":      "0,1",
		"ch":      "2",
		"ss":      "16",
		"sr":      "44100",
		"vn":      "3",
		"txtvers": "1",
	}
}

// FormatRAOPInstance formats "<12-HEX-MAC>@<Name>" truncated to 63 bytes (DNS label limit).
// Ensures valid UTF-8 boundary when truncating multi-byte names.
func FormatRAOPInstance(mac [6]byte, name string) string {
	prefix := fmt.Sprintf("%02X%02X%02X%02X%02X%02X@", mac[0], mac[1], mac[2], mac[3], mac[4], mac[5])
	return prefix + TruncateInstanceName(name, MaxInstanceLen-len(prefix))
}

// FormatAirPlayHost returns a deterministic, RFC-1123 hostname per virtual speaker
// ("airsonos-<12-hex-mac>") so mDNS records do not collide with the host OS hostname.
func FormatAirPlayHost(mac [6]byte) string {
	return fmt.Sprintf("airsonos-%02x%02x%02x%02x%02x%02x", mac[0], mac[1], mac[2], mac[3], mac[4], mac[5])
}

// serviceIfaces returns the interface list for a dnssd Service. On macOS, lo0 has
// both FlagUp and FlagMulticast so including it lets brutella/dnssd answer local
// A/AAAA queries while continuing to advertise LAN IPs on ifaceName.
func serviceIfaces(ifaceName string) []string {
	if ifaceName == "" {
		return nil
	}
	ifaces := []string{ifaceName}
	if ifaceName != "lo0" {
		if ifi, err := net.InterfaceByName("lo0"); err == nil && ifi.Flags&(net.FlagUp|net.FlagMulticast) == (net.FlagUp|net.FlagMulticast) {
			ifaces = append(ifaces, "lo0")
		}
	}
	return ifaces
}

// Publisher manages mDNS _raop._tcp service registrations on a single dnssd.Responder.
type Publisher struct {
	mu        sync.Mutex
	responder dnssd.Responder
	ifaceName string
	cancel    context.CancelFunc
	done      chan struct{}
}

// NewPublisher creates and starts a dnssd.Responder bound to ifaceName (if non-empty).
func NewPublisher(ifaceName string) (*Publisher, error) {
	r, err := dnssd.NewResponder()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Publisher{
		responder: r,
		ifaceName: ifaceName,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	go func() {
		defer close(p.done)
		_ = r.Respond(ctx)
	}()
	return p, nil
}

// Close stops the mDNS responder and waits for its goroutine to exit.
func (p *Publisher) Close() {
	if p == nil {
		return
	}
	p.cancel()
	<-p.done
}

// Handle represents a registered _raop._tcp advertisement.
type Handle struct {
	pub    *Publisher
	handle dnssd.ServiceHandle
}

// RegisterRAOP advertises an AirPlay 1 speaker over mDNS.
func (p *Publisher) RegisterRAOP(mac [6]byte, name, model string, port uint16) (*Handle, error) {
	if p == nil {
		return nil, fmt.Errorf("nil publisher")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.responder == nil {
		return nil, fmt.Errorf("nil mDNS responder")
	}

	ifaces := serviceIfaces(p.ifaceName)

	srv, err := dnssd.NewService(dnssd.Config{
		Name:   FormatRAOPInstance(mac, name),
		Type:   RAOPServiceType,
		Domain: "local",
		Host:   FormatAirPlayHost(mac),
		Port:   int(port),
		Text:   RAOPTXT(model),
		Ifaces: ifaces,
	})
	if err != nil {
		return nil, err
	}

	h, err := p.responder.Add(srv)
	if err != nil {
		return nil, err
	}
	return &Handle{pub: p, handle: h}, nil
}

// DualHandle manages paired _airplay._tcp and _raop._tcp registrations for an AirPlay 2 speaker.
type DualHandle struct {
	airplay *Handle
	raop    *Handle
}

// RegisterAirPlay2 atomically advertises both _airplay._tcp and _raop._tcp on the same port.
// If the second service fails to build or register, the first is immediately removed.
func (p *Publisher) RegisterAirPlay2(cfg AirPlay2Config, port uint16) (*DualHandle, error) {
	if p == nil {
		return nil, fmt.Errorf("nil publisher")
	}
	if port == 0 {
		return nil, fmt.Errorf("invalid port 0")
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.responder == nil {
		return nil, fmt.Errorf("nil mDNS responder")
	}

	ifaces := serviceIfaces(p.ifaceName)
	host := FormatAirPlayHost(cfg.MAC)

	apSrv, err := dnssd.NewService(dnssd.Config{
		Name:   TruncateInstanceName(cfg.Name, MaxInstanceLen),
		Type:   AirPlayServiceType,
		Domain: "local",
		Host:   host,
		Port:   int(port),
		Text:   AirPlay2TXT(cfg),
		Ifaces: ifaces,
	})
	if err != nil {
		return nil, err
	}

	apHandle, err := p.responder.Add(apSrv)
	if err != nil {
		return nil, err
	}

	raopSrv, err := dnssd.NewService(dnssd.Config{
		Name:   FormatRAOPInstance(cfg.MAC, cfg.Name),
		Type:   RAOPServiceType,
		Domain: "local",
		Host:   host,
		Port:   int(port),
		Text:   AirPlay2RAOPTXT(cfg),
		Ifaces: ifaces,
	})
	if err != nil {
		p.responder.Remove(apHandle)
		return nil, err
	}

	raopHandle, err := p.responder.Add(raopSrv)
	if err != nil {
		p.responder.Remove(apHandle)
		return nil, err
	}

	return &DualHandle{
		airplay: &Handle{pub: p, handle: apHandle},
		raop:    &Handle{pub: p, handle: raopHandle},
	}, nil
}

// Unregister removes both _raop._tcp and _airplay._tcp advertisements safely and idempotently.
func (d *DualHandle) Unregister() {
	if d == nil {
		return
	}
	d.raop.Unregister()
	d.airplay.Unregister()
}

// Unregister removes the advertisement associated with h safely and idempotently.
func (h *Handle) Unregister() {
	if h == nil || h.pub == nil {
		return
	}
	h.pub.mu.Lock()
	defer h.pub.mu.Unlock()
	if h.handle == nil {
		return
	}
	if h.pub.responder != nil {
		h.pub.responder.Remove(h.handle)
	}
	h.handle = nil
}

// LookupDACP browses _dacp._tcp.local. until ctx expires or an instance matching dacpID is found.
func LookupDACP(ctx context.Context, dacpID string) (net.IP, uint16, error) {
	if dacpID == "" {
		return nil, 0, fmt.Errorf("empty DACP-ID")
	}

	browseCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type res struct {
		ip   net.IP
		port uint16
	}
	found := make(chan res, 1)

	addFn := func(e dnssd.BrowseEntry) {
		if !strings.Contains(strings.ToLower(e.Name), strings.ToLower(dacpID)) {
			return
		}
		for _, ip := range e.IPs {
			if ip4 := ip.To4(); ip4 != nil {
				select {
				case found <- res{ip: ip4, port: uint16(e.Port)}:
				default:
				}
				cancel()
				return
			}
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- dnssd.LookupType(browseCtx, DACPServiceType+".local.", addFn, func(dnssd.BrowseEntry) {})
	}()

	select {
	case r := <-found:
		return r.ip, r.port, nil
	case err := <-errCh:
		select {
		case r := <-found:
			return r.ip, r.port, nil
		default:
		}
		if err != nil {
			return nil, 0, err
		}
		return nil, 0, fmt.Errorf("DACP remote %s not found", dacpID)
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
}
