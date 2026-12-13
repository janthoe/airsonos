package dmap

import (
	"encoding/binary"
	"strings"
)

// Metadata holds track metadata parsed from AirPlay SET_PARAMETER DMAP payloads.
type Metadata struct {
	Title  string
	Artist string
	Album  string
}

// Parse extracts minm (title), asar (artist), and asal (album) from an AirPlay
// application/x-dmap-tagged payload, descending recursively into known DMAP container tags.
func Parse(buf []byte) Metadata {
	var m Metadata
	parseSlice(buf, &m)
	return m
}

func parseSlice(buf []byte, m *Metadata) {
	for len(buf) >= 8 {
		code := string(buf[0:4])
		size := int(binary.BigEndian.Uint32(buf[4:8]))
		buf = buf[8:]
		if size < 0 || size > len(buf) {
			return
		}
		val := buf[:size]
		buf = buf[size:]

		switch code {
		case "mlit", "mlcl", "mdcl", "mcon", "mupd", "mlog", "mbcl":
			parseSlice(val, m)
		case "minm":
			m.Title = strings.TrimRight(string(val), "\x00")
		case "asar":
			m.Artist = strings.TrimRight(string(val), "\x00")
		case "asal":
			m.Album = strings.TrimRight(string(val), "\x00")
		}
	}
}
