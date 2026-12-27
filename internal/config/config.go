package config

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	DefaultMaxPlayers  = 32
	DefaultPortRange   = 128
	DefaultMetricsAddr = ":9490"

	ProtocolAirPlay1 = "airplay1"
	ProtocolAirPlay2 = "airplay2"

	IconSpeaker = "speaker"
	IconHomePod = "homepod"
	IconAirPlay = "airplay"
)

// Config holds top-level airsonos configuration loaded from YAML.
type Config struct {
	LogLevel    string         `yaml:"log_level"`
	LogLimit    int            `yaml:"log_limit"`
	MaxPlayers  int            `yaml:"max_players"`
	Binding     string         `yaml:"binding"`
	Ports       string         `yaml:"ports"`
	FFmpegPath  string         `yaml:"ffmpeg_path,omitempty"`
	MetricsAddr string         `yaml:"metrics_addr,omitempty"`
	Common      CommonConfig   `yaml:"common"`
	Devices     []DeviceConfig `yaml:"devices,omitempty"`
}

// CommonConfig holds default per-player settings under `common:`.
type CommonConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Protocol   string `yaml:"protocol"`
	Icon       string `yaml:"icon"`
	Codec      string `yaml:"codec"`
	Latency    string `yaml:"latency"`
	Drift      bool   `yaml:"drift"`
	Flush      bool   `yaml:"flush"`
	StreamType string `yaml:"stream_type"`
	MaxVolume  int    `yaml:"max_volume"`
	ArtWork    string `yaml:"artwork"`
}

// DeviceConfig holds per-device identity and optional overrides under `devices:`.
type DeviceConfig struct {
	UDN        string  `yaml:"udn"`
	Name       string  `yaml:"name,omitempty"`
	MAC        string  `yaml:"mac,omitempty"`
	Enabled    *bool   `yaml:"enabled,omitempty"`
	Protocol   *string `yaml:"protocol,omitempty"`
	Icon       *string `yaml:"icon,omitempty"`
	Codec      *string `yaml:"codec,omitempty"`
	Latency    *string `yaml:"latency,omitempty"`
	Drift      *bool   `yaml:"drift,omitempty"`
	Flush      *bool   `yaml:"flush,omitempty"`
	StreamType *string `yaml:"stream_type,omitempty"`
	MaxVolume  *int    `yaml:"max_volume,omitempty"`
	ArtWork    *string `yaml:"artwork,omitempty"`
}

// Default returns a Config populated with AirSonos defaults.
func Default() *Config {
	return &Config{
		LogLevel:    "info",
		LogLimit:    -1,
		MaxPlayers:  DefaultMaxPlayers,
		MetricsAddr: DefaultMetricsAddr,
		Common: CommonConfig{
			Enabled:    true,
			Protocol:   ProtocolAirPlay2,
			Icon:       IconSpeaker,
			Codec:      "flac",
			Latency:    "1000:0",
			Drift:      false,
			Flush:      true,
			StreamType: "broadcast",
			MaxVolume:  100,
			ArtWork:    "",
		},
	}
}

// Load reads YAML configuration from path.
// If the file does not exist, it returns (Default(), false, nil).
// An empty YAML file returns (Default(), true, nil).
func Load(path string) (*Config, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Default(), false, nil
		}
		return nil, false, err
	}

	cfg := Default()
	if len(bytes.TrimSpace(data)) == 0 {
		return cfg, true, nil
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return cfg, true, nil
		}
		return nil, true, fmt.Errorf("parse config %s: %w", path, err)
	}

	cfg.Common.MaxVolume = ClampVolume(cfg.Common.MaxVolume)
	if cfg.MaxPlayers <= 0 {
		cfg.MaxPlayers = DefaultMaxPlayers
	}
	cfg.MetricsAddr = NormalizeMetricsAddr(cfg.MetricsAddr)
	if cfg.MetricsAddr != "" {
		if _, _, err := net.SplitHostPort(cfg.MetricsAddr); err != nil {
			return nil, true, fmt.Errorf("parse config %s: invalid metrics_addr %q: %w", path, cfg.MetricsAddr, err)
		}
	}
	proto, err := NormalizeProtocol(cfg.Common.Protocol)
	if err != nil {
		return nil, true, fmt.Errorf("parse config %s: %w", path, err)
	}
	if proto == "" {
		proto = ProtocolAirPlay2
	}
	cfg.Common.Protocol = proto
	icon, err := NormalizeIcon(cfg.Common.Icon)
	if err != nil {
		return nil, true, fmt.Errorf("parse config %s: %w", path, err)
	}
	if icon == "" {
		icon = IconSpeaker
	}
	cfg.Common.Icon = icon
	for i := range cfg.Devices {
		if cfg.Devices[i].Protocol != nil {
			dp, err := NormalizeProtocol(*cfg.Devices[i].Protocol)
			if err != nil {
				return nil, true, fmt.Errorf("parse config %s device %q: %w", path, cfg.Devices[i].UDN, err)
			}
			if dp != "" {
				cfg.Devices[i].Protocol = &dp
			}
		}
		if cfg.Devices[i].Icon != nil {
			di, err := NormalizeIcon(*cfg.Devices[i].Icon)
			if err != nil {
				return nil, true, fmt.Errorf("parse config %s device %q: %w", path, cfg.Devices[i].UDN, err)
			}
			if di != "" {
				cfg.Devices[i].Icon = &di
			}
		}
	}
	return cfg, true, nil
}

// Save writes cfg as YAML to path atomically via a temporary file in the same directory.
func (c *Config) Save(path string) error {
	out, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".airsonos-config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// FindDevice returns a pointer to the DeviceConfig matching udn, or nil.
func (c *Config) FindDevice(udn string) *DeviceConfig {
	for i := range c.Devices {
		if c.Devices[i].UDN == udn {
			return &c.Devices[i]
		}
	}
	return nil
}

// UpsertDevice updates or appends a DeviceConfig entry by UDN.
func (c *Config) UpsertDevice(dev DeviceConfig) {
	for i := range c.Devices {
		if c.Devices[i].UDN == dev.UDN {
			c.Devices[i] = dev
			return
		}
	}
	c.Devices = append(c.Devices, dev)
}

// EffectiveFor merges CommonConfig with any per-device overrides for udn and clamps bounds.
func (c *Config) EffectiveFor(udn string) (CommonConfig, *DeviceConfig) {
	eff := c.Common
	dev := c.FindDevice(udn)
	if dev != nil {
		if dev.Enabled != nil {
			eff.Enabled = *dev.Enabled
		}
		if dev.Protocol != nil && strings.TrimSpace(*dev.Protocol) != "" {
			eff.Protocol = *dev.Protocol
		}
		if dev.Icon != nil && strings.TrimSpace(*dev.Icon) != "" {
			eff.Icon = *dev.Icon
		}
		if dev.Codec != nil {
			eff.Codec = *dev.Codec
		}
		if dev.Latency != nil {
			eff.Latency = *dev.Latency
		}
		if dev.Drift != nil {
			eff.Drift = *dev.Drift
		}
		if dev.Flush != nil {
			eff.Flush = *dev.Flush
		}
		if dev.StreamType != nil {
			eff.StreamType = *dev.StreamType
		}
		if dev.MaxVolume != nil {
			eff.MaxVolume = *dev.MaxVolume
		}
		if dev.ArtWork != nil {
			eff.ArtWork = *dev.ArtWork
		}
	}
	eff.MaxVolume = ClampVolume(eff.MaxVolume)
	if norm, err := NormalizeProtocol(eff.Protocol); err == nil && norm != "" {
		eff.Protocol = norm
	} else if eff.Protocol == "" {
		eff.Protocol = ProtocolAirPlay2
	}
	if norm, err := NormalizeIcon(eff.Icon); err == nil && norm != "" {
		eff.Icon = norm
	} else if eff.Icon == "" {
		eff.Icon = IconSpeaker
	}
	return eff, dev
}

// UsesAirPlay2 reports whether any enabled player (via common or per-device config)
// resolves to the AirPlay 2 protocol.
func (c *Config) UsesAirPlay2() bool {
	if c == nil {
		return false
	}
	commonProto, err := NormalizeProtocol(c.Common.Protocol)
	if err == nil && commonProto == "" {
		commonProto = ProtocolAirPlay2
	}
	if c.Common.Enabled && commonProto == ProtocolAirPlay2 {
		return true
	}
	for _, dev := range c.Devices {
		eff, _ := c.EffectiveFor(dev.UDN)
		if eff.Enabled && eff.Protocol == ProtocolAirPlay2 {
			return true
		}
	}
	return false
}

// NormalizeProtocol trims, lowercases, and validates an AirPlay protocol selector.
// Empty string returns ("", nil); valid values are "airplay1" and "airplay2".
func NormalizeProtocol(s string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(s))
	switch p {
	case "", ProtocolAirPlay1, ProtocolAirPlay2:
		return p, nil
	default:
		return "", fmt.Errorf("unsupported protocol %q (supported: %s, %s)", s, ProtocolAirPlay1, ProtocolAirPlay2)
	}
}

// NormalizeIcon trims, lowercases, and validates an AirPlay 2 picker icon selector.
// Empty string returns ("", nil); valid values are "speaker", "homepod", and "airplay".
func NormalizeIcon(s string) (string, error) {
	i := strings.ToLower(strings.TrimSpace(s))
	switch i {
	case "", IconSpeaker, IconHomePod, IconAirPlay:
		return i, nil
	default:
		return "", fmt.Errorf("unsupported icon %q (supported: %s, %s, %s)", s, IconSpeaker, IconHomePod, IconAirPlay)
	}
}

// NormalizeMetricsAddr trims s and maps disable keywords ("off", "disabled",
// "none", "false") to an empty string so the observability server stays off.
func NormalizeMetricsAddr(s string) string {
	trimmed := strings.TrimSpace(s)
	switch strings.ToLower(trimmed) {
	case "", "off", "disabled", "none", "false":
		return ""
	default:
		return trimmed
	}
}

// ClampVolume constrains v to [0, 100].
func ClampVolume(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// ParseLatency parses "[rtp][:http][:f]" latency specifications.
// Empty string returns (0, 0, false, nil). Negative RTP values are allowed.
func ParseLatency(s string) (rtpMs, httpMs int, forceFill bool, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, false, nil
	}

	parts := strings.Split(s, ":")
	if len(parts) > 3 {
		return 0, 0, false, fmt.Errorf("invalid latency %q: too many parts", s)
	}

	if parts[0] != "" {
		rtpMs, err = strconv.Atoi(parts[0])
		if err != nil {
			return 0, 0, false, fmt.Errorf("invalid rtp latency %q: %w", parts[0], err)
		}
	}

	if len(parts) >= 2 && parts[1] != "" {
		httpMs, err = strconv.Atoi(parts[1])
		if err != nil {
			return 0, 0, false, fmt.Errorf("invalid http latency %q: %w", parts[1], err)
		}
		if httpMs < 0 {
			return 0, 0, false, fmt.Errorf("invalid negative http latency %d", httpMs)
		}
	}

	if len(parts) == 3 && parts[2] != "" {
		if parts[2] != "f" {
			return 0, 0, false, fmt.Errorf("invalid latency flag %q (expected 'f')", parts[2])
		}
		forceFill = true
	}

	return rtpMs, httpMs, forceFill, nil
}

// ParsePortRange parses "<port>[:<count>]".
// Empty string returns (0, 0, nil). If count is omitted or 0 while port > 0, count defaults to 128.
// Returns an error if base + count - 1 exceeds 65535.
func ParsePortRange(s string) (base, count uint16, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, nil
	}

	parts := strings.Split(s, ":")
	if len(parts) > 2 {
		return 0, 0, fmt.Errorf("invalid port range %q", s)
	}

	b, err := strconv.Atoi(parts[0])
	if err != nil || b <= 0 || b > 65535 {
		return 0, 0, fmt.Errorf("invalid base port %q", parts[0])
	}

	c := DefaultPortRange
	if len(parts) == 2 && parts[1] != "" {
		c, err = strconv.Atoi(parts[1])
		if err != nil || c < 0 || c > 65535 {
			return 0, 0, fmt.Errorf("invalid port count %q", parts[1])
		}
		if c == 0 {
			c = DefaultPortRange
		}
	}

	if b+c-1 > 65535 {
		return 0, 0, fmt.Errorf("port range %d:%d exceeds 65535", b, c)
	}

	return uint16(b), uint16(c), nil
}

// FormatDeviceName safely applies a format template (default "%s+") without treating
// '%' characters in friendlyName as format verbs.
func FormatDeviceName(format, friendlyName string) string {
	if format == "" {
		return friendlyName
	}
	if idx := strings.Index(format, "%s"); idx >= 0 {
		return format[:idx] + friendlyName + format[idx+2:]
	}
	return format
}

// ParseMAC parses a colon- or dash-delimited 6-byte MAC address.
func ParseMAC(s string) ([6]byte, error) {
	var mac [6]byte
	s = strings.TrimSpace(s)
	if s == "" {
		return mac, nil
	}
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 {
		return mac, fmt.Errorf("invalid MAC %q", s)
	}
	copy(mac[:], hw)
	return mac, nil
}

// FormatMAC formats a 6-byte MAC as lowercase colon-separated hex.
func FormatMAC(mac [6]byte) string {
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x",
		mac[0], mac[1], mac[2], mac[3], mac[4], mac[5])
}

// DeriveMAC produces a deterministic virtual AirPlay MAC prefixed with 0xbb:0xbb from udn.
func DeriveMAC(udn string) [6]byte {
	h := fnv.New32a()
	_, _ = h.Write([]byte(udn))
	sum := h.Sum32()
	return [6]byte{
		0xbb,
		0xbb,
		byte(sum >> 24),
		byte(sum >> 16),
		byte(sum >> 8),
		byte(sum),
	}
}

// ResolveUniqueMAC returns candidate (if non-zero and unused) or derives a unique 0xbb:0xbb MAC.
func ResolveUniqueMAC(udn string, candidate [6]byte, used [][6]byte) [6]byte {
	var zero [6]byte
	isUsed := func(m [6]byte) bool {
		for _, u := range used {
			if u == m {
				return true
			}
		}
		return false
	}

	if candidate != zero && !isUsed(candidate) {
		return candidate
	}

	mac := DeriveMAC(udn)
	for i := 0; i < 256 && isUsed(mac); i++ {
		mac[5]++
	}
	return mac
}
