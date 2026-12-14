// Package esphome is the product-side knowledge Briard holds about ESPHome, the firmware builder
// for the household's own Wi-Fi devices: its dashboard, ESPHome Device Builder, run as Home
// Assistant's own add-on runs it.
//
// Signed in by the reverse proxy, trusting an address. Device Builder's password is a handshake
// on its WebSocket, which no header carries, so it runs as the add-on does: with no public site,
// and a trusted site bound to the guest's loopback that asks for no sign-in and refuses any caller
// that is not on loopback. The reverse proxy reaches it there, behind the dashboard's session;
// Home Assistant reaches it there too, to read each device's key and offer its firmware updates.
// What else runs on the guest's network can reach it as well, which is the boundary Home
// Assistant's own add-on accepts.
//
// Its command line, its cache and its build directory are its catalog entry's: the entry gives
// the image's entrypoint `dashboard /config --ha-addon --ingress-host 127.0.0.1 --ingress-port`,
// and mounts the toolchains and the builds in the cache tier.
package esphome

import "strings"

// Name is ESPHome's catalog slug. Everything in this package is keyed on it.
const Name = "esphome"

// Port is the trusted site's, on the guest's loopback: what the catalog entry tells Device Builder
// to listen on, and what Home Assistant is told to reach it at.
const Port = 6052

// Release is the monthly release a version belongs to: `2026.11` for `2026.11.3`, and for a
// revision of it, `2026.11.3.1`. ESPHome moves its toolchains (ESP-IDF, the compilers) only at a
// monthly release, never in a patch release, and never removes one it has stopped using, so its
// cache is kept across a month's patch releases and emptied when the month changes. A version
// without two dotted parts is its own release.
func Release(version string) string {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return version
	}
	return parts[0] + "." + parts[1]
}
