package system

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func writeConnector(t *testing.T, root, name, status string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConnectedHDMICard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup map[string]string
		want  string
	}{
		{
			"second port connected",
			map[string]string{"card1-HDMI-A-1": "disconnected", "card1-HDMI-A-2": "connected"},
			"vc4hdmi1",
		},
		{
			"first port connected",
			map[string]string{"card1-HDMI-A-1": "connected", "card1-HDMI-A-2": "disconnected"},
			"vc4hdmi0",
		},
		{
			// A television plugged in later should find audio already pointed
			// at the first port rather than silently at the other one.
			"neither connected falls back to the first",
			map[string]string{"card1-HDMI-A-1": "disconnected", "card1-HDMI-A-2": "disconnected"},
			"vc4hdmi0",
		},
		{
			"both connected prefers the first",
			map[string]string{"card1-HDMI-A-1": "connected", "card1-HDMI-A-2": "connected"},
			"vc4hdmi0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for conn, status := range tc.setup {
				writeConnector(t, root, conn, status)
			}
			// Connectors that are not HDMI must be ignored.
			writeConnector(t, root, "card1-DP-1", "connected")

			if got := ConnectedHDMICard(root); got != tc.want {
				t.Errorf("ConnectedHDMICard = %q, want %q", got, tc.want)
			}
		})
	}

	// No DRM at all, as on a development machine.
	if got := ConnectedHDMICard(t.TempDir()); got != "vc4hdmi0" {
		t.Errorf("with no connectors, got %q", got)
	}
}

func TestALSADeviceForCard(t *testing.T) {
	// Named, never numbered: card numbers shift with enumeration order, which
	// is how a USB speaker became card 0 and stole the television's audio.
	if got := ALSADeviceForCard("vc4hdmi0"); got != "alsa/plughw:CARD=vc4hdmi0" {
		t.Errorf("got %q", got)
	}
	if got := ALSADeviceForCard(""); got != "auto" {
		t.Errorf("an empty card should fall back to auto, got %q", got)
	}
}

func TestHDMIALSADevice(t *testing.T) {
	// The card's hdmi device, with proper HDMI framing and channel status --
	// not plughw, on which a television's sound dropped out at file changes.
	if got := HDMIALSADevice("vc4hdmi1"); got != "alsa/hdmi:CARD=vc4hdmi1,DEV=0" {
		t.Errorf("got %q", got)
	}
	if got := HDMIALSADevice(""); got != "auto" {
		t.Errorf("an empty card should fall back to auto, got %q", got)
	}
}

func TestHDMIConnected(t *testing.T) {
	root := t.TempDir()
	if HDMIConnected(root) {
		t.Error("no connectors at all should be not connected")
	}
	writeConnector(t, root, "card1-HDMI-A-1", "disconnected")
	writeConnector(t, root, "card1-Writeback-1", "connected")
	if HDMIConnected(root) {
		t.Error("only HDMI connectors count")
	}
	writeConnector(t, root, "card1-HDMI-A-2", "connected")
	if !HDMIConnected(root) {
		t.Error("the second port is connected")
	}
}

// pollHDMI advances the fake clock through one poll of WatchHDMI and gives it a
// moment to act on what it read.
func pollHDMI(t *testing.T, clock *FakeClock, interval time.Duration) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for clock.Waiters() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the watcher never waited for its next poll")
		}
		time.Sleep(time.Millisecond)
	}
	clock.Advance(interval)
	for clock.Waiters() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
}

func TestWatchHDMIAnnouncesEachArrivalOnce(t *testing.T) {
	root := t.TempDir()
	writeConnector(t, root, "card1-HDMI-A-1", "disconnected")
	clock := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	const every = 2 * time.Second

	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- WatchHDMI(ctx, clock, root, every, func() { calls.Add(1) }) }()

	expect := func(step string, want int32) {
		t.Helper()
		if got := calls.Load(); got != want {
			t.Fatalf("%s: %d connections announced, want %d", step, got, want)
		}
	}

	pollHDMI(t, clock, every)
	expect("still unplugged", 0)

	writeConnector(t, root, "card1-HDMI-A-1", "connected")
	pollHDMI(t, clock, every)
	expect("first sight of a television", 0)

	// A flicker while it powers up starts the count again.
	writeConnector(t, root, "card1-HDMI-A-1", "disconnected")
	pollHDMI(t, clock, every)
	writeConnector(t, root, "card1-HDMI-A-1", "connected")
	pollHDMI(t, clock, every)
	expect("after a flicker", 0)

	pollHDMI(t, clock, every)
	expect("seen twice running", 1)
	pollHDMI(t, clock, every)
	pollHDMI(t, clock, every)
	expect("staying connected", 1)

	writeConnector(t, root, "card1-HDMI-A-1", "disconnected")
	pollHDMI(t, clock, every)
	writeConnector(t, root, "card1-HDMI-A-1", "connected")
	pollHDMI(t, clock, every)
	pollHDMI(t, clock, every)
	expect("switched off and on again", 2)

	cancel()
	if err := <-done; err != context.Canceled {
		t.Errorf("WatchHDMI returned %v, want context.Canceled", err)
	}
}

func TestWatchHDMITakesWhatIsAttachedAtStartAsGiven(t *testing.T) {
	root := t.TempDir()
	writeConnector(t, root, "card1-HDMI-A-1", "connected")
	clock := NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = WatchHDMI(ctx, clock, root, time.Second, func() { calls.Add(1) }) }()

	for range 4 {
		pollHDMI(t, clock, time.Second)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("a television already attached at start was announced %d times", got)
	}
}

func writeModes(t *testing.T, root, name, modes string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name, "modes"), []byte(modes), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHDMIOffersSize(t *testing.T) {
	root := t.TempDir()
	// The 4K television: its list leads with 4K and offers 1080p further down.
	writeConnector(t, root, "card1-HDMI-A-1", "connected")
	writeModes(t, root, "card1-HDMI-A-1", "3840x2160\n4096x2160\n1920x1080\n1920x1080i\n1280x720\n")
	if !HDMIOffersSize(root, "1920x1080") {
		t.Error("the television offers 1920x1080")
	}
	if HDMIOffersSize(root, "2560x1440") {
		t.Error("2560x1440 is not in its list")
	}

	// An interlaced-only size does not count, and a disconnected port's
	// stale list is not consulted.
	writeModes(t, root, "card1-HDMI-A-1", "1920x1080i\n720x480\n")
	writeConnector(t, root, "card1-HDMI-A-2", "disconnected")
	writeModes(t, root, "card1-HDMI-A-2", "1920x1080\n")
	if HDMIOffersSize(root, "1920x1080") {
		t.Error("only an interlaced 1920x1080 on the connected port, and the other is unplugged")
	}
}
