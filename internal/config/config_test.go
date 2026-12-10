package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("the default configuration must be valid: %v", err)
	}
}

func TestLoadMissingFileUsesDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "absent.toml"))
	if err != nil {
		t.Fatalf("a missing config file must not be an error: %v", err)
	}
	if cfg.Web.ListenAddress != Default().Web.ListenAddress {
		t.Errorf("defaults not applied: %+v", cfg.Web)
	}
}

func TestLoadEmptyPathUsesDefaults(t *testing.T) {
	cfg, err := Load("")
	if err != nil || cfg.General.Hostname != "timeblaster" {
		t.Fatalf("got %+v, %v", cfg.General, err)
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "timeblaster.toml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadLayersOverDefaults(t *testing.T) {
	path := writeConfig(t, `
[general]
hostname = "bedroom-blaster"
display_on = false

[serial]
time_sync_interval = "2m"

[audio]
alarm_device = "hw:CARD=Device,DEV=0"
startup_volume_percent = 55

[overlay]
channel_overlay_text_format = "CHANNEL %s"
channel_overlay_duration = "4s"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.General.Hostname != "bedroom-blaster" || cfg.General.DisplayOn {
		t.Errorf("general: %+v", cfg.General)
	}
	if cfg.Serial.TimeSyncInterval.Duration != 2*time.Minute {
		t.Errorf("duration parsing: %v", cfg.Serial.TimeSyncInterval)
	}
	if cfg.Audio.StartupVolumePercent != 55 {
		t.Errorf("audio: %+v", cfg.Audio)
	}
	if cfg.Overlay.Duration.Duration != 4*time.Second {
		t.Errorf("overlay duration: %v", cfg.Overlay.Duration)
	}
	// Untouched sections keep their defaults.
	if cfg.MPV.Binary != "mpv" || len(cfg.MPV.Args) == 0 {
		t.Errorf("mpv defaults lost: %+v", cfg.MPV)
	}
	if cfg.ErsatzTV.BaseURL != "http://127.0.0.1:8409" {
		t.Errorf("ersatztv default lost: %q", cfg.ErsatzTV.BaseURL)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	// A typo in an appliance's config file must be loud, not silent.
	path := writeConfig(t, "[general]\nhostnmae = \"typo\"\n")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected an error for an unknown key")
	}
	if !strings.Contains(err.Error(), "hostnmae") {
		t.Errorf("error should name the offending key: %v", err)
	}
}

func TestLoadRejectsMalformedTOML(t *testing.T) {
	path := writeConfig(t, "[general\nhostname = \"x\"\n")
	if _, err := Load(path); err == nil {
		t.Fatal("expected a parse error")
	}
}

func TestLoadRejectsBadDuration(t *testing.T) {
	path := writeConfig(t, "[serial]\ntime_sync_interval = \"soon\"\n")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected a duration error")
	}
	if !strings.Contains(err.Error(), "duration") {
		t.Errorf("unhelpful error: %v", err)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	path := writeConfig(t, "[general]\nhostname = \"\"\n")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected a validation error")
	}
	if !strings.Contains(err.Error(), "hostname") {
		t.Errorf("error should name the field: %v", err)
	}
}

func TestValidateReportsEveryProblemAtOnce(t *testing.T) {
	// Fixing config on an appliance one error at a time is miserable, so Validate
	// joins every failure.
	cfg := Default()
	cfg.General.Hostname = ""
	cfg.Logging.Level = "loud"
	cfg.Input.FilterAlpha = 3
	cfg.WiFi.SetupPassphrase = "short"

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"hostname", "logging.level", "filter_alpha", "setup_passphrase"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q: %v", want, err)
		}
	}
}

func TestValidateFieldRanges(t *testing.T) {
	tests := []struct {
		name  string
		mut   func(*Config)
		field string
	}{
		{"bad timezone", func(c *Config) { c.General.Timezone = "Mars/Olympus" }, "timezone"},
		{"empty hostname", func(c *Config) { c.General.Hostname = "" }, "hostname"},
		{"empty database path", func(c *Config) { c.Storage.DatabasePath = "" }, "database_path"},
		{"no serial device", func(c *Config) { c.Serial.Device = ""; c.Serial.DeviceGlobs = nil }, "serial"},
		{"backoff inverted", func(c *Config) { c.Serial.ReconnectMaxBackoff = Dur(time.Millisecond) }, "reconnect_max_backoff"},
		{"adc range inverted", func(c *Config) { c.Input.ADCMax = 0 }, "adc_max"},
		{"hysteresis too large", func(c *Config) { c.Input.ChannelHysteresis = 0.9 }, "channel_hysteresis"},
		{"volume out of range", func(c *Config) { c.Audio.StartupVolumePercent = 101 }, "startup_volume_percent"},
		{"base url without scheme", func(c *Config) { c.ErsatzTV.BaseURL = "127.0.0.1:8409" }, "base_url"},
		{"bad stream format", func(c *Config) { c.ErsatzTV.StreamFormat = "rtsp" }, "stream_format"},
		{"empty mpv socket", func(c *Config) { c.MPV.IPCSocket = "" }, "ipc_socket"},
		{"overlay format without verb", func(c *Config) { c.Overlay.TextFormat = "CHANNEL" }, "text_format"},
		{"overlay bad color", func(c *Config) { c.Overlay.Color = "green" }, "color"},
		{"overlay bad position", func(c *Config) { c.Overlay.Position = "middle-ish" }, "position"},
		{"ssid too long", func(c *Config) { c.WiFi.SetupSSID = strings.Repeat("x", 33) }, "setup_ssid"},
		{"one channel mark", func(c *Config) { c.Input.ChannelMarks = []int{900} }, "channel_marks"},
		{"marks out of order", func(c *Config) { c.Input.ChannelMarks = []int{900, 1400, 1200} }, "one direction"},
		{"marks too close", func(c *Config) { c.Input.ChannelMarks = []int{900, 920, 1500} }, "apart"},
		{"mark beyond the ADC", func(c *Config) { c.Input.ChannelMarks = []int{900, 5000} }, "outside"},
		{"start allowance shorter than a stall", func(c *Config) { c.MPV.StallStartTimeout = Dur(5 * time.Second) }, "stall_start_timeout"},
		{"three audio marks", func(c *Config) { c.Input.AudioMarks = []int{900, 1500, 2100} }, "audio_marks"},
		{"audio marks together", func(c *Config) { c.Input.AudioMarks = []int{900, 910} }, "audio_marks"},
		{"no modes", func(c *Config) { c.Input.ModeKnob = nil }, "mode_knob"},
		{"unknown mode", func(c *Config) { c.Input.ModeKnob = []string{"tv", "teletext"} }, "mode_knob"},
		// Two bands of the knob leading to the same mode would be a dead zone
		// that looks like a broken knob.
		{"duplicate mode", func(c *Config) { c.Input.ModeKnob = []string{"tv", "ambience", "tv"} }, "twice"},
		{"relative ambience dir", func(c *Config) { c.Ambience.Dir = "ambient" }, "ambience.dir"},
		{"no ambience rescan", func(c *Config) { c.Ambience.RescanInterval = Dur(0) }, "rescan_interval"},
		// usb_id reaches dfu-util as an argument, run as root.
		{"usb id that is an option", func(c *Config) { c.Firmware.USBID = "-R" }, "usb_id"},
		{"usb id with extra words", func(c *Config) { c.Firmware.USBID = "2341:0070 -D /etc/shadow" }, "usb_id"},
		{"relative firmware image", func(c *Config) { c.Firmware.Image = "nano.bin" }, "firmware.image"},
		{"relative version file", func(c *Config) { c.Firmware.VersionFile = "v" }, "version_file"},
		{"no flash timeout", func(c *Config) { c.Firmware.FlashTimeout = Dur(0) }, "flash_timeout"},
		// Inverted disk thresholds would mean the warning only ever appears
		// after the fault it was meant to precede.
		{"disk thresholds inverted", func(c *Config) { c.Storage.DiskDownBelowMB = 99999 }, "disk_down_below_mb"},
		{"negative disk threshold", func(c *Config) { c.Storage.DiskDegradedBelowMB = -1 }, "disk"},
		// Checking no more often than the timeout doubles the real time before
		// a frozen picture is recovered.
		{"stall check not shorter than timeout", func(c *Config) {
			c.MPV.StallCheckInterval = Dur(30 * time.Second)
		}, "stall_check_interval"},
		{"negative stall timeout", func(c *Config) { c.MPV.StallTimeout = Dur(-time.Second) }, "stall_timeout"},
		// It reaches mpv's command line; only a plain mode gets there.
		{"video mode by name", func(c *Config) { c.MPV.VideoMode = "1080p" }, "video_mode"},
		{"video mode with no rate", func(c *Config) { c.MPV.VideoMode = "1920x1080@" }, "video_mode"},
		{"video mode smuggling an option", func(c *Config) { c.MPV.VideoMode = "1920x1080 --vo=null" }, "video_mode"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			tc.mut(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("%s should be invalid", tc.name)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Errorf("error should mention %q: %v", tc.field, err)
			}
		})
	}
}

func TestOverlayValidationSkippedWhenDisabled(t *testing.T) {
	cfg := Default()
	cfg.Overlay.Enabled = false
	cfg.Overlay.Color = "not a color"
	cfg.Overlay.FontSize = 0
	if err := cfg.Validate(); err != nil {
		t.Errorf("a disabled overlay should not be validated: %v", err)
	}
}

func TestSoundPathRejectsTraversal(t *testing.T) {
	cfg := Default()
	cfg.Storage.AlarmSoundsDir = "/var/lib/timeblaster/alarm-sounds"

	got, err := cfg.SoundPath("alarm1")
	if err != nil {
		t.Fatalf("SoundPath: %v", err)
	}
	if got != "/var/lib/timeblaster/alarm-sounds/alarm1.mp3" {
		t.Errorf("got %q", got)
	}
	// An explicit extension is respected rather than doubled.
	if got, _ := cfg.SoundPath("alarm2.mp3"); got != "/var/lib/timeblaster/alarm-sounds/alarm2.mp3" {
		t.Errorf("got %q", got)
	}

	// Sound ids arrive over HTTP, so traversal must be impossible.
	for _, bad := range []string{"", "../../etc/shadow", "/etc/passwd", "sub/dir.mp3", `..\windows`} {
		if _, err := cfg.SoundPath(bad); err == nil {
			t.Errorf("SoundPath(%q) should have been rejected", bad)
		}
	}
}

func TestParseHexColor(t *testing.T) {
	for _, tc := range []struct {
		in      string
		r, g, b uint8
	}{
		{"#33FF33", 0x33, 0xFF, 0x33},
		{"33ff33", 0x33, 0xFF, 0x33},
		{"  #000000 ", 0, 0, 0},
		{"#FFFFFF", 255, 255, 255},
	} {
		r, g, b, err := ParseHexColor(tc.in)
		if err != nil {
			t.Fatalf("ParseHexColor(%q): %v", tc.in, err)
		}
		if r != tc.r || g != tc.g || b != tc.b {
			t.Errorf("ParseHexColor(%q) = %d,%d,%d", tc.in, r, g, b)
		}
	}
	for _, bad := range []string{"", "#FFF", "green", "#GGGGGG", "#1234567"} {
		if _, _, _, err := ParseHexColor(bad); err == nil {
			t.Errorf("ParseHexColor(%q) should fail", bad)
		}
	}
}

func TestDurationRoundTrip(t *testing.T) {
	var d Duration
	if err := d.UnmarshalText([]byte("2m30s")); err != nil {
		t.Fatal(err)
	}
	if d.Duration != 150*time.Second {
		t.Fatalf("got %v", d.Duration)
	}
	b, err := d.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "2m30s" {
		t.Errorf("got %q", b)
	}
}

// TestShippedConfigMatchesDefaults guards the installed configuration file
// against drift. Every value in deploy/config/timeblaster.toml is documented as
// being the built-in default, so a commented-out line and a deleted line behave
// identically — and that promise is only true if the file really does match.
//
// It also proves the file parses with no unknown keys, which catches a renamed
// field before it ships rather than on first boot.
func TestShippedConfigMatchesDefaults(t *testing.T) {
	const path = "../../deploy/config/timeblaster.toml"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("shipped config not present: %v", err)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatalf("the shipped configuration does not load: %v", err)
	}
	want := Default()

	// Compare section by section so a failure names the offending block.
	checks := []struct {
		name      string
		got, want any
	}{
		{"general", got.General, want.General},
		{"logging", got.Logging, want.Logging},
		{"storage", got.Storage, want.Storage},
		{"serial", got.Serial, want.Serial},
		{"input", got.Input, want.Input},
		{"audio", got.Audio, want.Audio},
		{"ersatztv", got.ErsatzTV, want.ErsatzTV},
		{"mpv", got.MPV, want.MPV},
		{"overlay", got.Overlay, want.Overlay},
		{"web", got.Web, want.Web},
		{"wifi", got.WiFi, want.WiFi},
	}
	for _, c := range checks {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("[%s] in the shipped config differs from the built-in default:\n got  %+v\n want %+v",
				c.name, c.got, c.want)
		}
	}
}

func TestAppURL(t *testing.T) {
	c := Default()
	if got := c.AppURL(); got != "http://timeblaster.local:8080" {
		t.Errorf("default: %q", got)
	}
	c.General.Hostname = "den"
	c.Web.ListenAddress = ":80"
	if got := c.AppURL(); got != "http://den.local" {
		t.Errorf("port 80 is left implicit: %q", got)
	}
	c.Web.ListenAddress = "0.0.0.0:9000"
	if got := c.AppURL(); got != "http://den.local:9000" {
		t.Errorf("explicit address: %q", got)
	}
}

func TestVideoModeAcceptsPlainModesAndEmpty(t *testing.T) {
	if got := Default().MPV.VideoMode; got != "1920x1080@60" {
		t.Errorf("default video mode %q; a 4K television would be driven at 4K", got)
	}
	for _, mode := range []string{"", "1920x1080@60", "1280x720", "1920x1080@59.94", "3840x2160@30"} {
		cfg := Default()
		cfg.MPV.VideoMode = mode
		if err := cfg.Validate(); err != nil {
			t.Errorf("video_mode %q rejected: %v", mode, err)
		}
	}
}

func TestTheHelperLoadsItsOwnSettings(t *testing.T) {
	path := writeConfig(t, `
[general]
hostname = "bedroom-blaster"

[wifi]
setup_ssid = "Blaster-Setup"
`)
	cfg, warnings := LoadForHelper(path)
	if len(warnings) != 0 {
		t.Errorf("warnings for a good file: %v", warnings)
	}
	if cfg.WiFi.SetupSSID != "Blaster-Setup" || cfg.General.Hostname != "bedroom-blaster" {
		t.Errorf("settings not applied: %q %q", cfg.WiFi.SetupSSID, cfg.General.Hostname)
	}
}

func TestTheHelperSurvivesMistakesElsewhereInTheFile(t *testing.T) {
	// An unknown key, and a bad value in a section the helper never uses: the
	// daemon refuses this file, the helper only warns and carries on.
	path := writeConfig(t, `
[wifi]
setup_ssid = "Blaster-Setup"

[standby]
dim_afer = "30m"
dim_brightness = 500
`)
	if _, err := Load(path); err == nil {
		t.Fatal("the daemon's Load accepted a file with an unknown key and a bad value")
	}
	cfg, warnings := LoadForHelper(path)
	if cfg.WiFi.SetupSSID != "Blaster-Setup" {
		t.Errorf("the helper lost its own setting: %q", cfg.WiFi.SetupSSID)
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{"standby.dim_afer", "dim_brightness"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no warning about %s in:\n%s", want, joined)
		}
	}
}

func TestTheHelperFallsBackWhenItsOwnSectionIsBad(t *testing.T) {
	path := writeConfig(t, `
[general]
hostname = "bedroom-blaster"

[wifi]
setup_ssid = ""
`)
	cfg, warnings := LoadForHelper(path)
	def := Default()
	if cfg.WiFi.SetupSSID != def.WiFi.SetupSSID || cfg.WiFi.HelperSocket != def.WiFi.HelperSocket {
		t.Errorf("a bad [wifi] was used: %+v", cfg.WiFi)
	}
	if cfg.General.Hostname != "bedroom-blaster" {
		t.Error("a good part was thrown away with the bad one")
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "[wifi]") {
		t.Errorf("warnings: %v", warnings)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("the helper's configuration is not valid: %v", err)
	}
}

func TestTheHelperRunsOnDefaultsWhenTheFileWillNotParse(t *testing.T) {
	path := writeConfig(t, "[wifi\nsetup_ssid = \"oops\n")
	cfg, warnings := LoadForHelper(path)
	if cfg.WiFi != Default().WiFi || len(warnings) != 1 {
		t.Errorf("cfg.WiFi %+v, warnings %v", cfg.WiFi, warnings)
	}
}
