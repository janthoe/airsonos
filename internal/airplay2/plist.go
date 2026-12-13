package airplay2

import "howett.net/plist"

// SetupRequest represents the binary plist payload sent in RTSP SETUP Phase 1 and Phase 2.
type SetupRequest struct {
	TimingProtocol string               `plist:"timingProtocol"`
	SessionUUID    string               `plist:"sessionUUID"`
	OSName         string               `plist:"osName"`
	Name           string               `plist:"name"`
	EKey           []byte               `plist:"ekey"`
	EIV            []byte               `plist:"eiv"`
	ET             int                  `plist:"et"`
	SharedKey      []byte               `plist:"shk"`
	Streams        []SetupStreamRequest `plist:"streams"`
}

// SetupStreamRequest describes a single stream entry inside SETUP Phase 2.
type SetupStreamRequest struct {
	Type               int    `plist:"type"`
	AudioFormat        uint64 `plist:"audioFormat"`
	CompressionType    int    `plist:"ct"`
	SamplesPerFrame    int    `plist:"spf"`
	SampleRate         int    `plist:"sr"`
	SharedKey          []byte `plist:"shk"`
	ControlPort        uint16 `plist:"controlPort"`
	StreamConnectionID uint64 `plist:"streamConnectionID"`
}

// TimingPeerInfo describes the PTP peer address list returned in SETUP Phase 1.
type TimingPeerInfo struct {
	Addresses []string `plist:"Addresses"`
	ID        string   `plist:"ID"`
}

// SetupPhase1Response is returned in SETUP Phase 1 (timing/event ports and optional PTP peer info).
type SetupPhase1Response struct {
	EventPort      uint16          `plist:"eventPort,omitempty"`
	TimingPort     uint16          `plist:"timingPort"`
	TimingPeerInfo *TimingPeerInfo `plist:"timingPeerInfo,omitempty"`
}

// SetupPhase2Response is returned in SETUP Phase 2 with bound stream ports.
type SetupPhase2Response struct {
	Streams []SetupStreamResponse `plist:"streams"`
}

// SetupStreamResponse describes a negotiated audio stream in SETUP Phase 2.
type SetupStreamResponse struct {
	Type            int    `plist:"type"`
	AudioFormat     uint64 `plist:"audioFormat,omitempty"`
	DataPort        uint16 `plist:"dataPort"`
	ControlPort     uint16 `plist:"controlPort,omitempty"`
	AudioBufferSize uint32 `plist:"audioBufferSize,omitempty"`
}

// RateAnchorTimeRequest represents the binary plist payload of SETRATEANCHORTIME.
type RateAnchorTimeRequest struct {
	Rate            float64 `plist:"rate"`
	RTPTime         uint32  `plist:"rtpTime"`
	NetworkTimeSecs uint64  `plist:"networkTimeSecs"`
	NetworkTimeFrac uint64  `plist:"networkTimeFrac"`
}

// FlushBufferedRequest represents the binary plist payload of FLUSHBUFFERED.
type FlushBufferedRequest struct {
	FlushFromSeq  uint16 `plist:"flushFromSeq"`
	FlushFromTS   uint32 `plist:"flushFromTS"`
	FlushUntilSeq uint16 `plist:"flushUntilSeq"`
	FlushUntilTS  uint32 `plist:"flushUntilTS"`
}

// TeardownRequest represents an optional binary plist body in RTSP TEARDOWN.
type TeardownRequest struct {
	Streams []TeardownStreamRequest `plist:"streams"`
}

// TeardownStreamRequest identifies a single stream to tear down in a partial TEARDOWN.
type TeardownStreamRequest struct {
	Type int `plist:"type"`
}

// MarshalBinaryPlist encodes v as an Apple binary plist.
func MarshalBinaryPlist(v any) ([]byte, error) {
	return plist.Marshal(v, plist.BinaryFormat)
}

// UnmarshalBinaryPlist decodes an Apple binary plist payload into v.
func UnmarshalBinaryPlist(data []byte, v any) error {
	_, err := plist.Unmarshal(data, v)
	return err
}

// EmptyPlist returns a serialized empty Apple binary plist dictionary.
func EmptyPlist() []byte {
	b, _ := plist.Marshal(map[string]any{}, plist.BinaryFormat)
	return b
}

func plistToFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case int:
		return float64(x), true
	default:
		return 0, false
	}
}

func plistToUint64(v any) (uint64, bool) {
	switch x := v.(type) {
	case uint64:
		return x, true
	case int64:
		return uint64(x), true
	case uint:
		return uint64(x), true
	case int:
		return uint64(x), true
	case float64:
		return uint64(x), true
	case float32:
		return uint64(x), true
	default:
		return 0, false
	}
}

// ParseRateAnchorTime decodes a SETRATEANCHORTIME binary plist, accepting
// either integer or floating-point values for numeric fields such as rate.
func ParseRateAnchorTime(data []byte) (RateAnchorTimeRequest, error) {
	var out RateAnchorTimeRequest
	if len(data) == 0 {
		return out, nil
	}
	var m map[string]any
	if _, err := plist.Unmarshal(data, &m); err != nil {
		return out, err
	}
	if v, ok := plistToFloat64(m["rate"]); ok {
		out.Rate = v
	}
	if v, ok := plistToUint64(m["rtpTime"]); ok {
		out.RTPTime = uint32(v)
	}
	if v, ok := plistToUint64(m["networkTimeSecs"]); ok {
		out.NetworkTimeSecs = v
	}
	if v, ok := plistToUint64(m["networkTimeFrac"]); ok {
		out.NetworkTimeFrac = v
	}
	return out, nil
}

// ParseFlushBuffered decodes a FLUSHBUFFERED binary plist, masking 23-bit
// AirPlay 2 sequence numbers safely into uint16.
func ParseFlushBuffered(data []byte) (FlushBufferedRequest, error) {
	var out FlushBufferedRequest
	if len(data) == 0 {
		return out, nil
	}
	var m map[string]any
	if _, err := plist.Unmarshal(data, &m); err != nil {
		return out, err
	}
	if v, ok := plistToUint64(m["flushFromSeq"]); ok {
		out.FlushFromSeq = uint16(v)
	}
	if v, ok := plistToUint64(m["flushUntilSeq"]); ok {
		out.FlushUntilSeq = uint16(v)
	}
	if v, ok := plistToUint64(m["flushFromTS"]); ok {
		out.FlushFromTS = uint32(v)
	}
	if v, ok := plistToUint64(m["flushUntilTS"]); ok {
		out.FlushUntilTS = uint32(v)
	}
	return out, nil
}
