package raop

import "airsonos/internal/dmap"

// Metadata holds track metadata parsed from AirPlay SET_PARAMETER DMAP payloads.
type Metadata = dmap.Metadata

// ParseDMAP extracts minm (title), asar (artist), and asal (album) from an AirPlay
// application/x-dmap-tagged payload, descending recursively into known DMAP container tags.
func ParseDMAP(buf []byte) Metadata {
	return dmap.Parse(buf)
}
