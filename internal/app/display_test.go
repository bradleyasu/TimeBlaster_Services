package app

import (
	"context"
	"github.com/bradsheets/timeblaster/internal/alarm"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bradsheets/timeblaster/internal/config"
	"github.com/bradsheets/timeblaster/internal/ersatztv"
	"github.com/bradsheets/timeblaster/internal/hardware"
	"github.com/bradsheets/timeblaster/internal/input"
	"github.com/bradsheets/timeblaster/internal/mpv"
	"github.com/bradsheets/timeblaster/internal/protocol"
	"github.com/bradsheets/timeblaster/internal/wifi"
)

func TestNanoChannelText(t *testing.T) {
	// Four cells, and the firmware binds a '.' to the character before it
	// instead of spending a cell on it, so "Ch.02" fits exactly.
	for _, tc := range []struct{ number, want string }{
		{"1", "Ch.01"},
		{"2", "Ch.02"},
		{"12", "Ch.12"},
		{"99", "Ch.99"},
		{"0", "Ch.00"},
		{" 7 ", "Ch.07"},
		{"100", "100"},   // too wide for the banner; shown bare
		{"12.1", "12.1"}, // sub-channels are not integers
		{"", ""},
	} {
		if got := nanoChannelText(tc.number); got != tc.want {
			t.Errorf("nanoChannelText(%q) = %q, want %q", tc.number, got, tc.want)
		}
	}
}

// waitForDisplay blocks until the fake Nano has recorded n commands of kind, so
// a test never races the goroutine that reverts the banner.
func waitForDisplay(t *testing.T, nano *hardware.FakeNano, kind string, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(nano.CommandsOfKind(kind)) >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d %q command(s), got %d",
		n, kind, len(nano.CommandsOfKind(kind)))
}

func waitForWaiters(t *testing.T, h *harness, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.clock.Waiters() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d clock waiter(s), got %d", n, h.clock.Waiters())
}

func TestChannelChangeFlashesTheChannelThenReturnsToTheClock(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.General.ChannelBanner = config.Dur(2 * time.Second)
	})
	h.nano.Reset()

	h.app.ChannelChanged(&ersatztv.Channel{ID: 2, Number: "2", Name: "Cartoons"})

	waitForDisplay(t, h.nano, "display-text", 1)
	if got := h.nano.CommandsOfKind("display-text")[0].Text; got != "Ch.02" {
		t.Errorf("display text: %q, want %q", got, "Ch.02")
	}
	if n := len(h.nano.CommandsOfKind("display-clock")); n != 0 {
		t.Fatalf("returned to the clock before the banner expired (%d times)", n)
	}

	// The banner is on a timer, so it must be up until that timer fires.
	waitForWaiters(t, h, 1)
	h.clock.Advance(2 * time.Second)
	waitForDisplay(t, h.nano, "display-clock", 1)
}

func TestAnExpiringChannelBannerDoesNotWipeALaterMessage(t *testing.T) {
	// The Wi-Fi button can be held while a channel banner is still on screen.
	// When the banner's timer fires it must not clear "SETUP".
	h := newHarness(t, func(c *config.Config) {
		c.General.ChannelBanner = config.Dur(2 * time.Second)
	})
	h.nano.Reset()

	h.app.ChannelChanged(&ersatztv.Channel{ID: 2, Number: "2", Name: "Cartoons"})
	waitForDisplay(t, h.nano, "display-text", 1)
	waitForWaiters(t, h, 1)

	// Something else claims the display before the banner expires.
	h.app.showNanoText("SETUP")
	waitForDisplay(t, h.nano, "display-text", 2)

	h.clock.Advance(5 * time.Second)
	time.Sleep(50 * time.Millisecond)

	if n := len(h.nano.CommandsOfKind("display-clock")); n != 0 {
		t.Errorf("the expiring banner wiped a later message: %d clock reverts", n)
	}
	last, _ := h.nano.LastOfKind("display-text")
	if last.Text != "SETUP" {
		t.Errorf("display should still read SETUP, got %q", last.Text)
	}
}

func TestChannelBannerCanBeTurnedOff(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.General.ChannelBanner = config.Dur(0)
	})
	h.nano.Reset()

	h.app.ChannelChanged(&ersatztv.Channel{ID: 2, Number: "2", Name: "Cartoons"})
	time.Sleep(50 * time.Millisecond)

	if n := len(h.nano.CommandsOfKind("display-text")); n != 0 {
		t.Errorf("banner is disabled but %d display-text commands were sent", n)
	}
}

func ledState(t *testing.T, h *harness, name string) (on bool, seen bool) {
	t.Helper()
	for _, c := range h.nano.CommandsOfKind("led") {
		if c.Text == name {
			on, seen = c.Flag, true
		}
	}
	return on, seen
}

func TestEnteringSetupFromTheCompanionAppAnnouncesItOnTheDevice(t *testing.T) {
	// The companion app's button reaches the Wi-Fi manager directly, with no
	// access to the display. Entering setup that way used to leave the clock
	// showing the time and the Wi-Fi LED dark, while the Pi quietly dropped off
	// the network -- so the only feedback the user got was everything breaking.
	h := newHarness(t, nil)
	h.nano.Reset()

	if err := h.app.wifi.EnterSetupMode(context.Background()); err != nil {
		t.Fatalf("EnterSetupMode: %v", err)
	}

	last, ok := h.nano.LastOfKind("display-text")
	if !ok || last.Text != "SETUP" {
		t.Errorf("display should read SETUP, got %q (present=%v)", last.Text, ok)
	}
	if on, seen := ledState(t, h, protocol.LEDWiFi); !seen || !on {
		t.Errorf("the Wi-Fi LED should be lit (seen=%v on=%v)", seen, on)
	}
}

func TestLeavingSetupClearsTheAnnouncement(t *testing.T) {
	// Nothing used to put the display back: setup ends on the helper's side, so
	// SETUP stayed up and the LED stayed lit after the Pi was back online.
	h := newHarness(t, nil)
	if err := h.app.wifi.EnterSetupMode(context.Background()); err != nil {
		t.Fatalf("EnterSetupMode: %v", err)
	}
	h.nano.Reset()

	if err := h.app.wifi.ExitSetupMode(context.Background()); err != nil {
		t.Fatalf("ExitSetupMode: %v", err)
	}

	if n := len(h.nano.CommandsOfKind("display-clock")); n == 0 {
		t.Error("the display was not returned to the clock")
	}
	if on, seen := ledState(t, h, protocol.LEDWiFi); !seen || on {
		t.Errorf("the Wi-Fi LED should be out (seen=%v on=%v)", seen, on)
	}
}

func TestSetupModeEndingOnTheHelperSideClearsTheDisplay(t *testing.T) {
	// The usual way setup ends: the user picks a network in the captive portal,
	// or the timeout expires. Neither goes through the daemon, so it has to
	// notice for itself or the display sits on SETUP indefinitely.
	h := newHarness(t, nil)
	h.wifi.SetStatus(wifi.Status{Mode: wifi.ModeSetup})
	if err := h.app.wifi.EnterSetupMode(context.Background()); err != nil {
		t.Fatalf("EnterSetupMode: %v", err)
	}
	h.nano.Reset()

	// The helper finishes setup without telling anyone.
	h.wifi.SetStatus(wifi.Status{Mode: wifi.ModeNormal, Connected: true, SSID: "the_wifi"})

	// Nudge the clock in a loop rather than once: the watcher re-registers its
	// timer after every poll, and a single Advance can land in the gap between
	// the two and be lost.
	waitForWaiters(t, h, 1) // the watcher's poll timer
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(h.nano.CommandsOfKind("display-clock")) == 0 {
		h.clock.Advance(10 * time.Second)
		time.Sleep(20 * time.Millisecond)
	}
	waitForDisplay(t, h.nano, "display-clock", 1)
	if on, seen := ledState(t, h, protocol.LEDWiFi); !seen || on {
		t.Errorf("the Wi-Fi LED should be out (seen=%v on=%v)", seen, on)
	}
}

func TestChangingTheClockFormatReachesTheNano(t *testing.T) {
	// The setting used to change only the companion app: the seven-segment
	// display formats the time itself from a unix timestamp, so nothing about
	// the preference ever reached it and the hardware stayed in whatever mode
	// it had booted in.
	h := newHarness(t, nil)
	h.nano.Reset()

	cur := h.app.Settings()
	cur.Clock24h = !cur.Clock24h
	if _, err := h.app.UpdateSettings(context.Background(), cur); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	cmds := h.nano.CommandsOfKind("clock-24h")
	if len(cmds) != 1 {
		t.Fatalf("expected one clock-24h command, got %d", len(cmds))
	}
	if cmds[0].Flag != cur.Clock24h {
		t.Errorf("sent clock_24h=%v, want %v", cmds[0].Flag, cur.Clock24h)
	}

	// Saving the same value again is not a change and must not re-send.
	h.nano.Reset()
	if _, err := h.app.UpdateSettings(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	if n := len(h.nano.CommandsOfKind("clock-24h")); n != 0 {
		t.Errorf("an unchanged setting re-sent %d commands", n)
	}
}

func TestTurningTheKnobShowsTheVolumeThenReturnsToTheClock(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.General.VolumeBanner = config.Dur(1500 * time.Millisecond)
	})
	h.nano.Reset()

	h.app.OnVolumeChange(input.VolumeChange{Percent: 44, Physical: true})

	waitForDisplay(t, h.nano, "display-text", 1)
	if got := h.nano.CommandsOfKind("display-text")[0].Text; got != "V 44" {
		t.Errorf("display text: %q, want %q", got, "V 44")
	}
	if n := len(h.nano.CommandsOfKind("display-clock")); n != 0 {
		t.Fatal("returned to the clock before the banner expired")
	}

	waitForWaiters(t, h, 1)
	h.clock.Advance(1500 * time.Millisecond)
	waitForDisplay(t, h.nano, "display-clock", 1)
}

func TestAVolumeChangeFromTheAppDoesNotTouchTheDisplay(t *testing.T) {
	// Nobody is standing in front of the device when the change came from a
	// phone, so flashing the clock at them serves no one.
	h := newHarness(t, nil)
	h.nano.Reset()

	h.app.OnVolumeChange(input.VolumeChange{Percent: 44, Physical: false})
	time.Sleep(50 * time.Millisecond)

	if n := len(h.nano.CommandsOfKind("display-text")); n != 0 {
		t.Errorf("a software volume change wrote to the display %d time(s)", n)
	}
}

func TestNanoVolumeTextAlwaysFitsFourCells(t *testing.T) {
	// Four cells is all there is. "V" plus a right-aligned number covers every
	// value from 0 to 100 exactly, which is why there are no special cases.
	for _, tc := range []struct {
		percent int
		want    string
	}{
		{0, "V  0"},
		{5, "V  5"},
		{44, "V 44"},
		{100, "V100"},
		{-10, "V  0"}, // clamped rather than rendered as "V -10"
		{150, "V100"},
	} {
		got := nanoVolumeText(tc.percent)
		if got != tc.want {
			t.Errorf("nanoVolumeText(%d) = %q, want %q", tc.percent, got, tc.want)
		}
		if len(got) != 4 {
			t.Errorf("nanoVolumeText(%d) = %q, which is %d cells, not 4", tc.percent, got, len(got))
		}
	}
}

func TestTVAudioOutputSetting(t *testing.T) {
	// mpv's "auto" follows ALSA's default, which is card 0, and card numbers
	// are assigned in enumeration order -- so plugging in a USB speaker made it
	// card 0 and the television's sound started coming out of it. The device is
	// therefore always named, never numbered.
	h := newHarness(t, nil)
	ctx := context.Background()

	if got := h.app.Settings().TVAudioOutput; got != config.TVAudioHDMI {
		t.Errorf("default output = %q, want %q", got, config.TVAudioHDMI)
	}

	cur := h.app.Settings()
	cur.TVAudioOutput = config.TVAudioSpeaker
	saved, err := h.app.UpdateSettings(ctx, cur)
	if err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	if saved.TVAudioOutput != config.TVAudioSpeaker {
		t.Errorf("saved %q", saved.TVAudioOutput)
	}

	// mpv must be pointed at the SPEAKER's card specifically. Checking only for
	// "CARD=" was useless: falling through to HDMI also produces a CARD= string,
	// so the assertion held whether the speaker branch ran or not.
	speakerCard := h.app.audio.CardID()
	if speakerCard == "" {
		t.Fatal("the harness has no resolved speaker, so this proves nothing")
	}
	last, ok := lastSetProperty(h.player, "audio-device")
	if !ok {
		t.Fatal("mpv was never told which audio device to use")
	}
	if !strings.Contains(last, "CARD="+speakerCard) {
		t.Errorf("expected the speaker card %q, got %q", speakerCard, last)
	}
	if strings.Contains(last, "vc4hdmi") {
		t.Errorf("selecting the speaker still routed to HDMI: %q", last)
	}

	// The speaker keeps mpv's default handling between files.
	if g, _ := lastSetProperty(h.player, "gapless-audio"); g != "weak" {
		t.Errorf("speaker: gapless-audio %q, want weak", g)
	}

	// And back to HDMI.
	cur.TVAudioOutput = config.TVAudioHDMI
	if _, err := h.app.UpdateSettings(ctx, cur); err != nil {
		t.Fatal(err)
	}
	// On HDMI the output is reopened between files: a restarted stream can
	// leave the television silent.
	if g, _ := lastSetProperty(h.player, "gapless-audio"); g != "no" {
		t.Errorf("HDMI: gapless-audio %q, want no", g)
	}
	last, _ = lastSetProperty(h.player, "audio-device")
	if !strings.HasPrefix(last, "alsa/hdmi:CARD=vc4hdmi") {
		t.Errorf("expected the HDMI card's hdmi device, got %q", last)
	}

	// An unknown value is refused rather than silently ignored.
	cur.TVAudioOutput = "bluetooth"
	if _, err := h.app.UpdateSettings(ctx, cur); err == nil {
		t.Error("an unknown output should be rejected")
	}
}

func TestChangingTVAudioOutputReloadsPlayback(t *testing.T) {
	// Setting the property alone does nothing to a stream that is already
	// playing. When an audio output fails to open -- an HDMI sink with no
	// speakers behind it -- mpv gives up on audio for that session and leaves
	// the track deselected; pointing it somewhere working afterwards changes
	// nothing, and even selecting the track by hand stays silent, because the
	// output object was never created. Only a reload rebuilds the audio chain.
	h := newHarness(t, nil)
	ctx := context.Background()
	h.player.Reset()

	cur := h.app.Settings()
	cur.TVAudioOutput = config.TVAudioSpeaker
	if _, err := h.app.UpdateSettings(ctx, cur); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	// The reload goes through the screen director, so it lands a moment later.
	waitFor(t, "the reload", func() bool { return len(h.player.CallsNamed("loadfile")) > 0 })
}

// lastSetProperty returns the most recent value mpv was given for a property.
func lastSetProperty(p *mpv.Fake, name string) (string, bool) {
	calls := p.CallsNamed("set_property")
	for i := len(calls) - 1; i >= 0; i-- {
		if len(calls[i].Args) >= 3 {
			if n, _ := calls[i].Args[1].(string); n == name {
				v, _ := calls[i].Args[2].(string)
				return v, true
			}
		}
	}
	return "", false
}

// lastAlarmPending returns the most recent alarm-point state pushed to the
// Nano, and whether anything was pushed at all.
func lastAlarmPending(h *harness) (bool, bool) {
	cmds := h.nano.CommandsOfKind("alarm-pending")
	if len(cmds) == 0 {
		return false, false
	}
	return cmds[len(cmds)-1].Flag, true
}

func TestAlarmPointFollowsTheNextAlarm(t *testing.T) {
	// The point answers one question -- "am I going to be woken up?" -- so it
	// tracks whether the next alarm falls inside the next day, not whether any
	// alarm exists.
	now := time.Date(2026, 10, 5, 22, 40, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		next *alarm.Upcoming
		want bool
	}{
		{"nothing scheduled", nil, false},
		{
			// The case from the example: 10:40pm, alarm at 7am tomorrow.
			"tomorrow morning",
			&alarm.Upcoming{At: now.Add(8*time.Hour + 20*time.Minute)}, true,
		},
		{"just inside the day", &alarm.Upcoming{At: now.Add(24*time.Hour - time.Minute)}, true},
		{"exactly a day", &alarm.Upcoming{At: now.Add(24 * time.Hour)}, true},
		{"just outside the day", &alarm.Upcoming{At: now.Add(24*time.Hour + time.Minute)}, false},
		{"a week away", &alarm.Upcoming{At: now.Add(7 * 24 * time.Hour)}, false},
		{
			// The scheduler has not caught up yet; it is certainly within the day.
			"already due",
			&alarm.Upcoming{At: now.Add(-time.Minute)}, true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.clock.SetNow(now)
			h.nano.Reset()

			h.app.pushAlarmPending(tc.next)

			got, pushed := lastAlarmPending(h)
			if !pushed {
				t.Fatal("nothing was pushed to the Nano")
			}
			if got != tc.want {
				t.Errorf("alarm point = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAlarmPointUpdatesWhenTheScheduleChanges(t *testing.T) {
	// Editing an alarm should light or clear the point at once rather than up
	// to half a minute later when the timer next comes round.
	now := time.Date(2026, 10, 5, 22, 40, 0, 0, time.UTC)
	h := newHarness(t, nil)
	h.clock.SetNow(now)
	h.nano.Reset()

	h.app.ScheduleChanged(&alarm.Upcoming{At: now.Add(9 * time.Hour)})
	if got, pushed := lastAlarmPending(h); !pushed || !got {
		t.Errorf("scheduling an alarm for tomorrow did not light the point (pushed=%v, on=%v)", pushed, got)
	}

	h.app.ScheduleChanged(nil)
	if got, pushed := lastAlarmPending(h); !pushed || got {
		t.Errorf("clearing the schedule did not put the point out (pushed=%v, on=%v)", pushed, got)
	}
}

func TestASoundCopiedInSinceTheLastScanCanBeTheDefault(t *testing.T) {
	// Copied onto the Timeblaster a minute ago, before the periodic rescan has
	// seen it: choosing it must scan again rather than call it missing.
	h := newHarness(t, nil)
	body := append([]byte("ID3\x03\x00\x00\x00\x00\x00\x00"), make([]byte, 2048)...)
	if err := os.WriteFile(filepath.Join(h.app.cfg.Storage.AlarmSoundsDir, "klaxon.mp3"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	cur := h.app.Settings()
	cur.DefaultSoundID = "klaxon"
	got, err := h.app.UpdateSettings(context.Background(), cur)
	if err != nil {
		t.Fatalf("a sound that is on disk was refused: %v", err)
	}
	if got.DefaultSoundID != "klaxon" {
		t.Errorf("default is %q", got.DefaultSoundID)
	}

	// A sound that truly is not there is still refused.
	cur.DefaultSoundID = "nope"
	if _, err := h.app.UpdateSettings(context.Background(), cur); err == nil {
		t.Error("a missing sound was accepted as the default")
	}
}

// setSpeakerPresent plugs the harness's USB speaker in or pulls it out.
func (h *harness) setSpeakerPresent(t *testing.T, present bool) {
	t.Helper()
	cards := " 0 [vc4hdmi0       ]: vc4-hdmi - vc4-hdmi-0\n" +
		"                      vc4-hdmi-0\n"
	if present {
		cards += " 1 [Device         ]: USB-Audio - USB Audio Device\n" +
			"                      Generic USB Audio Device\n"
	}
	if err := os.WriteFile(h.cardsPath, []byte(cards), 0o644); err != nil {
		t.Fatal(err)
	}
}

// loseSpeakerWhileOnUSB leaves the harness with the audio set to the speaker
// but the speaker gone -- what a USB controller reset did on the device -- and
// mpv pointed at HDMI as the fallback.
func loseSpeakerWhileOnUSB(t *testing.T, h *harness) {
	t.Helper()
	ctx := context.Background()
	h.setSpeakerPresent(t, false)
	if err := h.app.audio.ResolveDevice(ctx); err == nil {
		t.Fatal("the speaker should be gone")
	}
	cur := h.app.Settings()
	cur.TVAudioOutput = config.TVAudioSpeaker
	if _, err := h.app.UpdateSettings(ctx, cur); err != nil {
		t.Fatal(err)
	}
	if last, _ := lastSetProperty(h.player, "audio-device"); !strings.Contains(last, "vc4hdmi") {
		t.Fatalf("with no speaker the audio should fall back to HDMI, got %q", last)
	}
}

func TestChoosingTheSpeakerLooksForItAgain(t *testing.T) {
	// The speaker was remembered as missing until an alarm played, so turning
	// the audio knob to USB after it came back still sent the sound to HDMI.
	h := newHarness(t, nil)
	ctx := context.Background()
	loseSpeakerWhileOnUSB(t, h)
	h.setSpeakerPresent(t, true)

	cur := h.app.Settings()
	cur.TVAudioOutput = config.TVAudioHDMI
	if _, err := h.app.UpdateSettings(ctx, cur); err != nil {
		t.Fatal(err)
	}
	cur.TVAudioOutput = config.TVAudioSpeaker
	if _, err := h.app.UpdateSettings(ctx, cur); err != nil {
		t.Fatal(err)
	}
	if last, _ := lastSetProperty(h.player, "audio-device"); !strings.Contains(last, "CARD=Device") {
		t.Errorf("the speaker is back but the audio went to %q", last)
	}
}

func TestSpeakerReturningTakesTheTelevisionsAudioBack(t *testing.T) {
	h := newHarness(t, nil)
	loseSpeakerWhileOnUSB(t, h)

	// Other parts of the app keep timers too; the watcher's is the one more.
	baseline := h.clock.Waiters()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.app.watchSpeaker(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	every := h.app.cfg.Audio.DeviceRecheckInterval.Duration
	// Still missing: a recheck changes nothing.
	waitFor(t, "the watcher's first wait", func() bool { return h.clock.Waiters() > baseline })
	h.player.Reset()
	h.clock.Advance(every)
	waitFor(t, "the watcher's second wait", func() bool { return h.clock.Waiters() > baseline })
	if _, ok := lastSetProperty(h.player, "audio-device"); ok {
		t.Error("the audio was re-routed while the speaker was still missing")
	}

	h.setSpeakerPresent(t, true)
	h.clock.Advance(every)
	waitFor(t, "the audio to return to the speaker", func() bool {
		last, _ := lastSetProperty(h.player, "audio-device")
		return strings.Contains(last, "CARD=Device")
	})
	// And the playing stream is reloaded, or it keeps its dead output.
	waitFor(t, "the reload", func() bool { return len(h.player.CallsNamed("loadfile")) > 0 })
}

func TestVideoModeIsAskedForOnlyWhenTheDisplayHasIt(t *testing.T) {
	drm := t.TempDir()
	connector := filepath.Join(drm, "card1-HDMI-A-1")
	if err := os.MkdirAll(connector, 0o755); err != nil {
		t.Fatal(err)
	}
	attach := func(status, modes string) {
		t.Helper()
		_ = os.WriteFile(filepath.Join(connector, "status"), []byte(status+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(connector, "modes"), []byte(modes), 0o644)
	}
	h := newHarness(t, func(c *config.Config) { c.MPV.DRMRoot = drm })

	// A 4K television: driven at 1080p instead of its preferred 4K.
	attach("connected", "3840x2160\n1920x1080\n1280x720\n")
	if got := h.app.videoModeArgs(); !slices.Equal(got, []string{"--drm-mode=1920x1080@60"}) {
		t.Errorf("4K television: %v", got)
	}

	// A display without 1080p keeps its own mode rather than going dark.
	attach("connected", "1280x720\n1024x768\n")
	if got := h.app.videoModeArgs(); got != nil {
		t.Errorf("a display without 1920x1080 was asked for it: %v", got)
	}

	// Nothing attached: nothing to choose for.
	attach("disconnected", "")
	if got := h.app.videoModeArgs(); got != nil {
		t.Errorf("no display: %v", got)
	}

	// Turned off in the configuration: always the display's preference.
	attach("connected", "3840x2160\n1920x1080\n")
	h.app.cfg.MPV.VideoMode = ""
	if got := h.app.videoModeArgs(); got != nil {
		t.Errorf("video_mode empty: %v", got)
	}
}
