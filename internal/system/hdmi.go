package system

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DefaultDRMRoot is where the kernel exposes display connectors.
const DefaultDRMRoot = "/sys/class/drm"

// HDMICards are the ALSA card names for the Pi's two HDMI outputs, in port
// order. Card *numbers* are useless here: they are assigned in enumeration
// order, so plugging in a USB speaker renumbers everything. On this device the
// speaker took card 0 and pushed both HDMI outputs up by one, which is exactly
// how the television's audio ended up coming out of the speaker.
var HDMICards = []string{"vc4hdmi0", "vc4hdmi1"}

// ConnectedHDMICard returns the ALSA card name of the HDMI port with something
// plugged into it.
//
// Connector HDMI-A-1 is the first port and pairs with vc4hdmi0, HDMI-A-2 with
// vc4hdmi1. With both connected the first wins; with neither, the first is
// still returned, because a television plugged in later should find audio
// already pointed at it rather than silently at the other port.
func ConnectedHDMICard(drmRoot string) string {
	if drmRoot == "" {
		drmRoot = DefaultDRMRoot
	}
	matches, err := filepath.Glob(filepath.Join(drmRoot, "*-HDMI-A-*"))
	if err != nil || len(matches) == 0 {
		return HDMICards[0]
	}
	sort.Strings(matches)

	for _, dir := range matches {
		status, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil || strings.TrimSpace(string(status)) != "connected" {
			continue
		}
		// ".../card1-HDMI-A-2" -> port 2 -> HDMICards[1]
		name := filepath.Base(dir)
		switch {
		case strings.HasSuffix(name, "-HDMI-A-1"):
			return HDMICards[0]
		case strings.HasSuffix(name, "-HDMI-A-2"):
			return HDMICards[1]
		}
	}
	return HDMICards[0]
}

// HDMIConnected reports whether anything is plugged into either HDMI port --
// and switched on, since most televisions drop the hotplug line when they are
// turned off.
func HDMIConnected(drmRoot string) bool {
	if drmRoot == "" {
		drmRoot = DefaultDRMRoot
	}
	matches, _ := filepath.Glob(filepath.Join(drmRoot, "*-HDMI-A-*"))
	for _, dir := range matches {
		status, err := os.ReadFile(filepath.Join(dir, "status"))
		if err == nil && strings.TrimSpace(string(status)) == "connected" {
			return true
		}
	}
	return false
}

// HDMIOffersSize reports whether a connected HDMI display lists a mode of the
// given size, such as "1920x1080". The kernel's list has sizes only, not
// refresh rates; an interlaced mode is listed with an "i" and does not count.
func HDMIOffersSize(drmRoot, size string) bool {
	if drmRoot == "" {
		drmRoot = DefaultDRMRoot
	}
	matches, _ := filepath.Glob(filepath.Join(drmRoot, "*-HDMI-A-*"))
	for _, dir := range matches {
		status, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil || strings.TrimSpace(string(status)) != "connected" {
			continue
		}
		modes, err := os.ReadFile(filepath.Join(dir, "modes"))
		if err != nil {
			continue
		}
		for _, m := range strings.Fields(string(modes)) {
			if m == size {
				return true
			}
		}
	}
	return false
}

// WatchHDMI calls onConnect each time a television appears on HDMI -- plugged
// in, or switched on -- having been absent. It polls every interval until ctx
// is cancelled, and always returns ctx.Err().
//
// A connection must be seen on two polls running before it counts, so a
// television that flickers its hotplug line while it powers up is one
// connection rather than several. Whatever is attached when watching starts is
// taken as the starting point, not announced.
//
// Polling rather than listening for udev events: a read of a sysfs file every
// few seconds costs nothing, needs no netlink socket, and cannot miss an event
// that arrived while nothing was listening.
func WatchHDMI(ctx context.Context, clock Clock, drmRoot string, interval time.Duration, onConnect func()) error {
	connected := HDMIConnected(drmRoot)
	seen := 0 // polls in a row that found a connection, while counted absent
	for {
		timer := clock.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C():
		}

		now := HDMIConnected(drmRoot)
		switch {
		case !now:
			connected, seen = false, 0
		case connected:
			// Still there; nothing new.
		default:
			seen++
			if seen >= 2 {
				connected, seen = true, 0
				onConnect()
			}
		}
	}
}

// HDMIALSADevice renders the mpv audio-device string for an HDMI card.
//
// The card's own "hdmi" device, which Raspberry Pi OS defines for vc4-hdmi,
// rather than plughw. The hardware takes IEC958 subframes, and plughw makes
// them with a generic conversion: no HDMI framing mode, and channel status
// that leaves the sample rate unstated. The hdmi device sets both properly.
// On plughw a television's sound dropped out at file and channel changes --
// each one stops and restarts the stream -- and sometimes stayed out until
// the output was reopened.
func HDMIALSADevice(card string) string {
	if card == "" {
		return "auto"
	}
	return "alsa/hdmi:CARD=" + card + ",DEV=0"
}

// ALSADeviceForCard renders an mpv audio-device string for a card name.
//
// plughw rather than hw so ALSA resamples when the sink cannot take the
// stream's rate directly -- an HDMI sink advertising only 48 kHz would
// otherwise refuse a 44.1 kHz track outright.
func ALSADeviceForCard(card string) string {
	if card == "" {
		return "auto"
	}
	return "alsa/plughw:CARD=" + card
}
