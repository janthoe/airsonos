package codec

import "testing"

func TestParseSpecBoundaries(t *testing.T) {
	tests := []struct {
		spec      string
		wantName  string
		wantBlock int
		wantErr   bool
	}{
		{"", "flac", 4096, false},
		{"flac", "flac", 4096, false},
		{"flc", "flac", 4096, false},
		{"flac:5/1152", "flac", 1152, false},
		{"flac:0/16384", "flac", 16384, false},
		{"flac/2048", "flac", 2048, false},
		{"wav", "wav", 0, false},
		{"WAV", "wav", 0, false},
		{"flac:5/1151", "", 0, true},
		{"flac:5/16385", "", 0, true},
		{"mp3", "", 0, true},
	}

	for _, tc := range tests {
		name, blk, err := ParseSpec(tc.spec)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseSpec(%q) err=%v wantErr=%v", tc.spec, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && (name != tc.wantName || blk != tc.wantBlock) {
			t.Errorf("ParseSpec(%q) = (%q,%d) want (%q,%d)", tc.spec, name, blk, tc.wantName, tc.wantBlock)
		}
	}
}
