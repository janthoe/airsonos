package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadBoundaries(t *testing.T) {
	t.Run("missing file returns defaults", func(t *testing.T) {
		cfg, found, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if found {
			t.Fatalf("expected found=false for missing file")
		}
		if cfg.Common.Codec != "flac" || cfg.Common.Protocol != ProtocolAirPlay2 || cfg.Common.Icon != IconSpeaker || cfg.Common.Latency != "1000:0" || cfg.Common.MaxVolume != 100 || !cfg.Common.Enabled || cfg.MetricsAddr != DefaultMetricsAddr {
			t.Fatalf("unexpected defaults: %+v metrics=%q", cfg.Common, cfg.MetricsAddr)
		}
	})

	t.Run("empty file returns defaults", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "empty.yaml")
		if err := os.WriteFile(p, []byte("   \n\t\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, found, err := Load(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !found {
			t.Fatalf("expected found=true")
		}
		if cfg.Common.StreamType != "broadcast" || cfg.MaxPlayers != DefaultMaxPlayers {
			t.Fatalf("unexpected defaults on empty file: %+v", cfg)
		}
	})

	t.Run("malformed YAML returns error", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "bad.yaml")
		if err := os.WriteFile(p, []byte("common:\n  enabled: [not-a-bool"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(p); err == nil {
			t.Fatalf("expected error on malformed YAML")
		}
	})

	t.Run("unknown YAML field returns error", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "unknown.yaml")
		if err := os.WriteFile(p, []byte("upnp_max: 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(p); err == nil {
			t.Fatalf("expected error on unknown field")
		}
	})

	t.Run("invalid protocol returns error", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "badproto.yaml")
		if err := os.WriteFile(p, []byte("common:\n  protocol: airplay3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(p); err == nil {
			t.Fatalf("expected error on invalid common.protocol")
		}

		p2 := filepath.Join(t.TempDir(), "baddevproto.yaml")
		if err := os.WriteFile(p2, []byte("devices:\n  - udn: uuid:1\n    protocol: bogus\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(p2); err == nil {
			t.Fatalf("expected error on invalid device protocol")
		}
	})

	t.Run("invalid icon returns error", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "badicon.yaml")
		if err := os.WriteFile(p, []byte("common:\n  icon: tv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(p); err == nil {
			t.Fatalf("expected error on invalid common.icon")
		}

		p2 := filepath.Join(t.TempDir(), "baddevicon.yaml")
		if err := os.WriteFile(p2, []byte("devices:\n  - udn: uuid:1\n    icon: bogus\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(p2); err == nil {
			t.Fatalf("expected error on invalid device icon")
		}
	})

	t.Run("metrics_addr off and invalid", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "metricsoff.yaml")
		if err := os.WriteFile(p, []byte("metrics_addr: \"off\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := Load(p)
		if err != nil {
			t.Fatalf("unexpected error for metrics_addr off: %v", err)
		}
		if cfg.MetricsAddr != "" {
			t.Fatalf("expected empty MetricsAddr for off, got %q", cfg.MetricsAddr)
		}

		p2 := filepath.Join(t.TempDir(), "metricsbad.yaml")
		if err := os.WriteFile(p2, []byte("metrics_addr: not-a-host-port\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(p2); err == nil {
			t.Fatalf("expected error on invalid metrics_addr")
		}
	})
}

func TestParseLatencyBoundaries(t *testing.T) {
	tests := []struct {
		in      string
		rtp     int
		http    int
		fill    bool
		wantErr bool
	}{
		{"", 0, 0, false, false},
		{"0", 0, 0, false, false},
		{"1000", 1000, 0, false, false},
		{"1000:2000", 1000, 2000, false, false},
		{":2000", 0, 2000, false, false},
		{"1000:2000:f", 1000, 2000, true, false},
		{"-500:1000:f", -500, 1000, true, false},
		{"::f", 0, 0, true, false},
		{"abc", 0, 0, false, true},
		{"1000:xyz", 0, 0, false, true},
		{"1000:-1", 0, 0, false, true},
		{"1000:2000:x", 0, 0, false, true},
		{"1000:2000:f:extra", 0, 0, false, true},
	}

	for _, tc := range tests {
		rtp, http, fill, err := ParseLatency(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseLatency(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && (rtp != tc.rtp || http != tc.http || fill != tc.fill) {
			t.Errorf("ParseLatency(%q) = (%d,%d,%v), want (%d,%d,%v)", tc.in, rtp, http, fill, tc.rtp, tc.http, tc.fill)
		}
	}
}

func TestParsePortRangeBoundaries(t *testing.T) {
	tests := []struct {
		in      string
		base    uint16
		count   uint16
		wantErr bool
	}{
		{"", 0, 0, false},
		{"5000", 5000, 128, false},
		{"5000:0", 5000, 128, false},
		{"5000:128", 5000, 128, false},
		{"65500:36", 65500, 36, false}, // 65500 + 36 - 1 == 65535 exact max
		{"65500:100", 0, 0, true},      // overflows 65535
		{"0:10", 0, 0, true},
		{"70000:10", 0, 0, true},
		{"5000:10:20", 0, 0, true},
		{"abc:10", 0, 0, true},
	}

	for _, tc := range tests {
		base, count, err := ParsePortRange(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParsePortRange(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && (base != tc.base || count != tc.count) {
			t.Errorf("ParsePortRange(%q) = (%d,%d), want (%d,%d)", tc.in, base, count, tc.base, tc.count)
		}
	}
}

func TestEffectiveForAndPrecedence(t *testing.T) {
	cfg := Default()
	cfg.Common.Enabled = true
	cfg.Common.MaxVolume = 150 // clamps to 100

	disabled := false
	negVol := -10
	wavCodec := "wav"
	ap1 := "AIRPLAY1"
	homepod := "HOMEPOD"
	cfg.UpsertDevice(DeviceConfig{
		UDN:       "uuid:RINCON_1",
		Name:      "One SL",
		Enabled:   &disabled,
		Protocol:  &ap1,
		Icon:      &homepod,
		MaxVolume: &negVol,
		Codec:     &wavCodec,
	})

	eff, dev := cfg.EffectiveFor("uuid:RINCON_1")
	if dev == nil {
		t.Fatalf("expected matching device")
	}
	if eff.Enabled {
		t.Errorf("expected per-device enabled=false to override common enabled=true")
	}
	if eff.Protocol != ProtocolAirPlay1 {
		t.Errorf("expected normalized protocol=airplay1, got %q", eff.Protocol)
	}
	if eff.Icon != IconHomePod {
		t.Errorf("expected normalized icon=homepod, got %q", eff.Icon)
	}
	if eff.MaxVolume != 0 {
		t.Errorf("expected clamped max_volume=0, got %d", eff.MaxVolume)
	}
	if eff.Codec != "wav" {
		t.Errorf("expected wav codec override, got %q", eff.Codec)
	}

	effOther, devOther := cfg.EffectiveFor("uuid:RINCON_UNKNOWN")
	if devOther != nil || !effOther.Enabled || effOther.Protocol != ProtocolAirPlay2 || effOther.Icon != IconSpeaker || effOther.MaxVolume != 100 {
		t.Fatalf("unexpected fallback effective config: %+v dev=%v", effOther, devOther)
	}
}

func TestUsesAirPlay2(t *testing.T) {
	// Default config uses airplay2.
	cfg := Default()
	if !cfg.UsesAirPlay2() {
		t.Fatal("expected default config to use AirPlay 2")
	}

	// Common=airplay1 with no overrides -> false.
	cfg.Common.Protocol = ProtocolAirPlay1
	if cfg.UsesAirPlay2() {
		t.Fatal("expected UsesAirPlay2=false when common=airplay1")
	}

	// Disabled device overridden to airplay2 -> still false.
	disabled := false
	ap2 := ProtocolAirPlay2
	cfg.UpsertDevice(DeviceConfig{
		UDN:      "uuid:RINCON_DISABLED",
		Enabled:  &disabled,
		Protocol: &ap2,
	})
	if cfg.UsesAirPlay2() {
		t.Fatal("expected UsesAirPlay2=false when only airplay2 device is disabled")
	}

	// Enabled device overridden to airplay2 -> true.
	enabled := true
	cfg.UpsertDevice(DeviceConfig{
		UDN:      "uuid:RINCON_ENABLED",
		Enabled:  &enabled,
		Protocol: &ap2,
	})
	if !cfg.UsesAirPlay2() {
		t.Fatal("expected UsesAirPlay2=true when an enabled device uses airplay2")
	}
}

func TestFormatDeviceNameAndMACBoundaries(t *testing.T) {
	// Percent signs inside friendly names must never be interpreted as format verbs.
	if got := FormatDeviceName("%s+", "Living 100% Room %n"); got != "Living 100% Room %n+" {
		t.Fatalf("unexpected formatted name: %q", got)
	}
	if got := FormatDeviceName("", "Office"); got != "Office" {
		t.Fatalf("expected empty format to return friendly name, got %q", got)
	}

	mac1, err := ParseMAC("bb:bb:fd:53:11:70")
	if err != nil {
		t.Fatal(err)
	}
	if FormatMAC(mac1) != "bb:bb:fd:53:11:70" {
		t.Fatalf("unexpected FormatMAC: %s", FormatMAC(mac1))
	}
	if _, err := ParseMAC("not-a-mac"); err == nil {
		t.Fatalf("expected error for invalid MAC")
	}

	// Collision resolution: if candidate MAC is already in used slice, derive unique bb:bb MAC.
	used := [][6]byte{mac1}
	resolved := ResolveUniqueMAC("uuid:RINCON_TEST", mac1, used)
	if resolved == mac1 || resolved[0] != 0xbb || resolved[1] != 0xbb {
		t.Fatalf("expected collision-free 0xbb:0xbb MAC, got %v", FormatMAC(resolved))
	}

	// Zero candidate derives deterministic MAC, and repeated calls collide-bump cleanly.
	mA := ResolveUniqueMAC("uuid:SAME", [6]byte{}, nil)
	mB := ResolveUniqueMAC("uuid:SAME", [6]byte{}, [][6]byte{mA})
	if mA == mB {
		t.Fatalf("expected collision bump to yield distinct MACs")
	}
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	cfg := Default()
	cfg.Binding = "en0"
	cfg.Ports = "5000:64"
	cfg.FFmpegPath = "/opt/homebrew/bin/ffmpeg"
	cfg.MetricsAddr = "127.0.0.1:9491"
	cfg.Common.Protocol = ProtocolAirPlay2
	cfg.Common.Icon = IconAirPlay
	disabled := false
	ap1 := ProtocolAirPlay1
	homepod := IconHomePod
	cfg.UpsertDevice(DeviceConfig{
		UDN:      "uuid:RINCON_5CAAFD53117001400",
		Name:     "Office+",
		MAC:      "bb:bb:fd:53:11:70",
		Enabled:  &disabled,
		Protocol: &ap1,
		Icon:     &homepod,
	})
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}

	loaded, found, err := Load(p)
	if err != nil || !found {
		t.Fatalf("Load failed: found=%v err=%v", found, err)
	}
	if loaded.Binding != "en0" || loaded.Ports != "5000:64" || loaded.FFmpegPath != "/opt/homebrew/bin/ffmpeg" || loaded.MetricsAddr != "127.0.0.1:9491" || loaded.Common.Protocol != ProtocolAirPlay2 || loaded.Common.Icon != IconAirPlay || len(loaded.Devices) != 1 {
		t.Fatalf("round-trip mismatch: %+v", loaded)
	}
	eff, _ := loaded.EffectiveFor("uuid:RINCON_5CAAFD53117001400")
	if eff.Enabled || eff.Protocol != ProtocolAirPlay1 || eff.Icon != IconHomePod {
		t.Fatalf("expected persisted enabled=false, protocol=airplay1, icon=homepod, got %+v", eff)
	}
}
