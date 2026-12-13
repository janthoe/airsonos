package airplay2

import (
	"strings"

	"airsonos/internal/config"
	"airsonos/internal/mdns"

	"howett.net/plist"
)

const (
	defaultOutputLatencyMicros   = 2000000
	audioFormatBitmaskAll        = 0x01000000 | 0x00400000 | 0x00000004 // PCM / ALAC / AAC-LC bitmask
	supportedAudioStreamFormats  = 0x40000                              // ALAC/44100/S16/2
	supportedBufferStreamFormats = 0x440000                             // ALAC/44100/S16/2 | AAC-LC/44100/F24/2
	defaultVolumeControlType     = 3
)

// InfoConfig configures the binary plist payload returned by GET /info.
type InfoConfig struct {
	DeviceID            string
	Features            uint64
	Model               string
	Name                string
	PI                  string
	PK                  []byte
	TxtAirPlay          []byte
	SourceVersion       string
	StatusFlags         uint64
	OutputLatencyMicros int
}

type infoSupportedFormats struct {
	AudioStream  uint64 `plist:"audioStream"`
	BufferStream uint64 `plist:"bufferStream"`
}

type infoPlist struct {
	DeviceID               string                `plist:"deviceID"`
	Features               uint64                `plist:"features"`
	FeaturesEx             string                `plist:"featuresEx,omitempty"`
	Model                  string                `plist:"model"`
	Name                   string                `plist:"name"`
	PI                     string                `plist:"pi"`
	PSI                    string                `plist:"psi,omitempty"`
	PK                     []byte                `plist:"pk"`
	ProtocolVersion        string                `plist:"protocolVersion,omitempty"`
	SourceVersion          string                `plist:"sourceVersion"`
	StatusFlags            uint64                `plist:"statusFlags"`
	SupportedFormats       *infoSupportedFormats `plist:"supportedFormats,omitempty"`
	TxtAirPlay             []byte                `plist:"txtAirPlay,omitempty"`
	VV                     int                   `plist:"vv"`
	VolumeControlType      int                   `plist:"volumeControlType,omitempty"`
	KeepAliveLowPower      bool                  `plist:"keepAliveLowPower"`
	KeepAliveSendStatsBody bool                  `plist:"keepAliveSendStatsAsBody"`
	AudioFormats           []infoAudioFormat     `plist:"audioFormats"`
	AudioLatencies         []infoAudioLatency    `plist:"audioLatencies"`
}

type infoAudioFormat struct {
	Type               int    `plist:"type"`
	AudioInputFormats  uint64 `plist:"audioInputFormats"`
	AudioOutputFormats uint64 `plist:"audioOutputFormats"`
}

type infoAudioLatency struct {
	Type                int    `plist:"type"`
	AudioType           string `plist:"audioType,omitempty"`
	InputLatencyMicros  int    `plist:"inputLatencyMicros"`
	OutputLatencyMicros int    `plist:"outputLatencyMicros"`
}

// BuildInfoPlist serializes the GET /info AirPlay 2 binary plist response.
func BuildInfoPlist(cfg InfoConfig) ([]byte, error) {
	if cfg.Model == "" {
		cfg.Model = mdns.DefaultAirPlay2Model
	}
	if cfg.SourceVersion == "" {
		cfg.SourceVersion = mdns.DefaultAirPlay2SourceVers
	}
	if cfg.Features == 0 {
		cfg.Features = mdns.DefaultAirPlay2Features
	}
	if cfg.StatusFlags == 0 {
		cfg.StatusFlags = 0x4
	}
	outLat := cfg.OutputLatencyMicros
	if outLat <= 0 {
		outLat = defaultOutputLatencyMicros
	}

	payload := infoPlist{
		DeviceID:        cfg.DeviceID,
		Features:        cfg.Features,
		FeaturesEx:      mdns.FormatFeaturesEx(cfg.Features),
		Model:           cfg.Model,
		Name:            cfg.Name,
		PI:              cfg.PI,
		PSI:             cfg.PI,
		PK:              cfg.PK,
		ProtocolVersion: "1.1",
		SourceVersion:   cfg.SourceVersion,
		StatusFlags:     cfg.StatusFlags,
		SupportedFormats: &infoSupportedFormats{
			AudioStream:  supportedAudioStreamFormats,
			BufferStream: supportedBufferStreamFormats,
		},
		TxtAirPlay:             cfg.TxtAirPlay,
		VV:                     1,
		VolumeControlType:      defaultVolumeControlType,
		KeepAliveLowPower:      true,
		KeepAliveSendStatsBody: false,
		AudioFormats: []infoAudioFormat{
			{
				Type:               StreamTypeRealtime,
				AudioInputFormats:  audioFormatBitmaskAll,
				AudioOutputFormats: audioFormatBitmaskAll,
			},
			{
				Type:               StreamTypeBuffered,
				AudioInputFormats:  audioFormatBitmaskAll,
				AudioOutputFormats: audioFormatBitmaskAll,
			},
		},
		AudioLatencies: []infoAudioLatency{
			{
				Type:                StreamTypeRealtime,
				AudioType:           "default",
				InputLatencyMicros:  0,
				OutputLatencyMicros: outLat,
			},
			{
				Type:                StreamTypeBuffered,
				AudioType:           "default",
				InputLatencyMicros:  0,
				OutputLatencyMicros: outLat,
			},
		},
	}

	return plist.Marshal(payload, plist.BinaryFormat)
}

func outputLatencyMicrosFromSpec(lat string) int {
	rtpMs, httpMs, _, err := config.ParseLatency(lat)
	if err != nil {
		return defaultOutputLatencyMicros
	}
	totalMs := 0
	if rtpMs > 0 {
		totalMs += rtpMs
	}
	if httpMs > 0 {
		totalMs += httpMs
	}
	if totalMs <= 0 {
		return defaultOutputLatencyMicros
	}
	return totalMs * 1000
}

func parseRTPLatencyMs(lat string) int {
	first, _, _ := strings.Cut(strings.TrimSpace(lat), ":")
	rtpMs, _, _, err := config.ParseLatency(first)
	if err != nil || rtpMs <= 0 {
		return 0
	}
	return rtpMs
}
