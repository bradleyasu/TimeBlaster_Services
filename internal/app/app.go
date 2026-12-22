package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bradsheets/timeblaster/internal/alarm"
	"github.com/bradsheets/timeblaster/internal/ambience"
	"github.com/bradsheets/timeblaster/internal/audio"
	"github.com/bradsheets/timeblaster/internal/config"
	"github.com/bradsheets/timeblaster/internal/ersatztv"
	"github.com/bradsheets/timeblaster/internal/guide"
	"github.com/bradsheets/timeblaster/internal/hardware"
	"github.com/bradsheets/timeblaster/internal/input"
	"github.com/bradsheets/timeblaster/internal/media"
	"github.com/bradsheets/timeblaster/internal/mpv"
	"github.com/bradsheets/timeblaster/internal/screen"
	"github.com/bradsheets/timeblaster/internal/serialport"
	"github.com/bradsheets/timeblaster/internal/state"
	"github.com/bradsheets/timeblaster/internal/storage"
	"github.com/bradsheets/timeblaster/internal/system"
	"github.com/bradsheets/timeblaster/internal/web"
	"github.com/bradsheets/timeblaster/internal/wifi"
	"github.com/bradsheets/timeblaster/internal/wsocket"
)

// Deps lets a caller substitute any collaborator. Production passes an empty
// Deps and New builds the real implementations; tests pass fakes and get the
// entire application graph with no hardware, no processes and no network.
type Deps struct {
	Clock       system.Clock
	Runner      system.CommandRunner
	Store       storage.Store
	SerialOpen  serialport.Opener
	Nano        hardware.Nano
	Player      mpv.Controller
	ErsatzTV    ersatztv.API
	AudioPlayer audio.Player
	WiFi        wifi.Manager
	ALSAProbe   *system.ALSAProbe
	Disk        system.Disk
}

// App is the assembled Timeblaster daemon.
type App struct {
	cfg     config.Config
	log     *slog.Logger
	clock   system.Clock
	disk    system.Disk
	version string

	store     storage.Store
	tracker   *state.Tracker
	scheduler *alarm.Scheduler
	audio     *audio.AlarmService
	library   *audio.Library
	router    *input.Router
	link      *hardware.Link
	nano      hardware.Nano
	// fwPort is the link as a firmware update sees it; nil without a real
	// link, which leaves the update button permanently disabled.
	fwPort   firmwarePort
	fw       firmwareUpdater
	tvPlayer mpv.Controller
	tvSuper  *mpv.Supervisor
	overlay  *mpv.OverlayRenderer
	media    *media.Service
	ambience *ambience.Mode
	guide    *guide.Mode
	// screen switches the television between modes. Nil without a player.
	screen *screen.Director
	// wantMode is the mode knob's choice, as an index into the knob's modes.
	wantMode atomic.Int32
	// audioOutMu serializes switching the television's audio, which the app
	// and the audio knob can both ask for at once.
	audioOutMu sync.Mutex
	// tapMu guards lastWiFiTap, the time of the Wi-Fi button's last short
	// press, for spotting a double tap.
	tapMu       sync.Mutex
	lastWiFiTap time.Time

	// inSetup is set while Wi-Fi setup mode is active, as announced.
	inSetup atomic.Bool
	// wifiOnline is whether the Timeblaster is on the home Wi-Fi, for the
	// guide's indicator; kept current by runWiFiIndicator.
	wifiOnline atomic.Bool

	// standbyDrawn is the standby screen's live layer as last sent to mpv;
	// see standby.go.
	standbyMu    sync.Mutex
	standbyDrawn string
	// standbyShowing is whether the standby screen was up at the last check.
	standbyShowing bool
	// standbyIdleSince is when the standby screen came up or was last
	// touched, whichever is later; past standby.dim_after it dims.
	standbyIdleSince time.Time
	// standbyGuide is the schedule behind the standby card, re-read by
	// runStandbyGuide; nil when there is none to show.
	standbyGuide *ersatztv.Guide
	// standbyOSD is the television's on-screen size, for placing posters.
	standbyOSD [2]int
	// posterDrawn is the poster overlay as last sent to mpv.
	posterDrawn posterOverlay
	// standbyWake asks runStandbyGuide to refresh now, when the screen appears.
	standbyWake chan struct{}
	posters     *posterCache
	// knobWork tracks switches the audio knob has started in the background,
	// so shutdown can let them finish before the database closes under them.
	knobWork sync.WaitGroup
	wifi     wifi.Manager
	hub      *wsocket.Hub
	web      *web.Server
	sup      *supervisor

	// ownsStore records whether we opened the database and must close it.
	ownsStore bool

	// displayMu guards displayGen, the seven-segment display's claim counter.
	//
	// Anything that puts text on the display takes a new generation. A timed
	// revert only fires if it still holds the latest one, so a banner that
	// expires cannot wipe a message something else has put up in the meantime --
	// a channel banner timing out must not erase "SETUP".
	displayMu  sync.Mutex
	displayGen uint64
	// lastChannelText is the channel last flashed on the display, guarded by
	// displayMu; see flashChannelText.
	lastChannelText string
}

// claimDisplay takes ownership of the seven-segment display and returns the
// generation of the claim.
func (a *App) claimDisplay() uint64 {
	a.displayMu.Lock()
	defer a.displayMu.Unlock()
	a.displayGen++
	return a.displayGen
}

// holdsDisplay reports whether gen is still the newest claim.
func (a *App) holdsDisplay(gen uint64) bool {
	a.displayMu.Lock()
	defer a.displayMu.Unlock()
	return a.displayGen == gen
}

// showNanoText puts text on the seven-segment display and leaves it there until
// something else claims the display.
func (a *App) showNanoText(text string) {
	if a.nano == nil {
		return
	}
	a.claimDisplay()
	if err := a.nano.ShowText(text); err != nil {
		a.log.Debug("could not put text on the display", "text", text, "error", err)
	}
}

// showNanoClock returns the seven-segment display to the clock.
func (a *App) showNanoClock() {
	if a.nano == nil {
		return
	}
	a.claimDisplay()
	if err := a.nano.ShowClock(); err != nil {
		a.log.Debug("could not return the display to the clock", "error", err)
	}
}

// flashNanoText shows text for d and then returns the display to the clock.
//
// The revert is skipped if something else has claimed the display in the
// meantime, so a channel banner expiring cannot clear a Wi-Fi setup message or
// an error that arrived after it.
// flashChannelText flashes what is now on the television -- "Ch.02", "Am.01"
// -- but only when it differs from the last one flashed.
//
// A channel is loaded again for reasons that change nothing the viewer chose:
// switching the audio output, recovering a frozen picture, mpv restarting.
// Flashing the same number for those buried whatever the display was saying,
// such as the audio knob's HdMi, under a channel the viewer was already on.
func (a *App) flashChannelText(text string) {
	a.displayMu.Lock()
	same := text == a.lastChannelText
	a.lastChannelText = text
	a.displayMu.Unlock()
	if same {
		return
	}
	a.flashNanoText(text, a.cfg.General.ChannelBanner.Duration)
}

func (a *App) flashNanoText(text string, d time.Duration) {
	if a.nano == nil {
		return
	}
	if d <= 0 {
		return // the banner is turned off
	}
	gen := a.claimDisplay()
	if err := a.nano.ShowText(text); err != nil {
		a.log.Debug("could not put text on the display", "text", text, "error", err)
		return
	}
	go func() {
		timer := a.clock.NewTimer(d)
		defer timer.Stop()
		<-timer.C()
		if !a.holdsDisplay(gen) {
			return
		}
		if err := a.nano.ShowClock(); err != nil {
			a.log.Debug("could not return the display to the clock", "error", err)
		}
	}()
}

// New assembles the application.
//
// Construction order matters: storage, then the alarm path, then everything
// else. If anything after the alarm path fails to build, the daemon still
// starts — an appliance that will not boot because ErsatzTV is missing would be
// a poor alarm clock.
func New(cfg config.Config, log *slog.Logger, version string, deps Deps) (*App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("app: invalid configuration: %w", err)
	}

	clock := deps.Clock
	if clock == nil {
		clock = system.RealClock{}
	}
	runner := deps.Runner
	if runner == nil {
		runner = system.ExecRunner{}
	}
	disk := deps.Disk
	if disk == nil {
		disk = system.Statfs{}
	}

	a := &App{
		cfg:     cfg,
		log:     log,
		clock:   clock,
		disk:    disk,
		version: version,
		sup:     newSupervisor(log),
		tracker: state.NewTracker(version, cfg.General.Hostname, clock.Now()),
	}

	if err := ensureRuntimeDir(cfg.Storage.RuntimeDir); err != nil {
		// Several subsystems write sockets and the fallback tone here. systemd
		// normally provides it via RuntimeDirectory=, so a failure is unusual but
		// not fatal: the affected features degrade individually.
		log.Warn("could not create the runtime directory", "path", cfg.Storage.RuntimeDir, "error", err)
	}
	if err := a.initStorage(deps); err != nil {
		return nil, err
	}
	if err := a.initAudio(deps, runner); err != nil {
		return nil, err
	}
	if err := a.initAlarms(); err != nil {
		return nil, err
	}
	a.initHardware(deps)
	if err := a.initMedia(deps); err != nil {
		// The television is optional. Log loudly and carry on: alarms matter more.
		a.log.Error("television subsystem unavailable; continuing without it", "error", err)
	}
	a.initWiFi(deps)
	if err := a.initWeb(); err != nil {
		return nil, err
	}
	a.registerTasks()
	return a, nil
}

func (a *App) initStorage(deps Deps) error {
	if deps.Store != nil {
		a.store = deps.Store
		return nil
	}
	db, err := storage.Open(a.cfg.Storage.DatabasePath)
	if err != nil {
		// A Timeblaster that rings alarms but forgets them on reboot is far
		// better than one that refuses to start, so fall back to memory and say
		// so at every level of loudness available.
		a.log.Error("could not open the database; running with in-memory state only. "+
			"Alarms created now will not survive a restart",
			"path", a.cfg.Storage.DatabasePath, "error", err)
		a.store = storage.NewMemory()
		return nil
	}
	a.store = db
	a.ownsStore = true
	a.log.Info("database opened", "path", a.cfg.Storage.DatabasePath)
	return nil
}

func (a *App) initAudio(deps Deps, runner system.CommandRunner) error {
	a.library = audio.NewLibrary(a.cfg.Storage.AlarmSoundsDir)
	if err := a.library.Refresh(); err != nil {
		a.log.Error("could not read the alarm sounds directory", "error", err)
	}

	// The built-in tone guarantees an alarm always makes a noise, even if every
	// sound file is missing or corrupt.
	tonePath := filepath.Join(a.cfg.Storage.RuntimeDir, "fallback-tone.wav")
	if tone, err := audio.WriteFallbackTone(tonePath); err != nil {
		a.log.Error("could not create the fallback alarm tone", "path", tonePath, "error", err)
	} else {
		a.library.SetFallback(tone)
	}

	player := deps.AudioPlayer
	if player == nil {
		player = audio.NewMPVPlayer(audio.MPVPlayerOptions{
			Binary:    a.cfg.Audio.PlayerBinary,
			SocketDir: a.cfg.Storage.RuntimeDir,
		}, a.log.With("component", "alarm-player"))
	}

	probe := system.ALSAProbe{Runner: runner}
	if deps.ALSAProbe != nil {
		probe = *deps.ALSAProbe
		if probe.Runner == nil {
			probe.Runner = runner
		}
	}

	audioCfg := a.cfg.Audio
	if id := storage.GetString(a.store, storage.KeyDefaultSoundID, ""); id != "" {
		audioCfg.DefaultSoundID = id
	}

	a.audio = audio.NewService(audioCfg, audio.Deps{
		Library: a.library, Player: player, Probe: probe,
		Runner: runner, Clock: a.clock, Logger: a.log.With("component", "audio"),
	})

	// A missing speaker is logged, not fatal: the alarm still fires, the red
	// button still works, and the device re-probes when one appears.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.audio.ResolveDevice(ctx); err != nil {
		a.log.Error("alarm audio device is not available at startup; "+
			"alarms will still fire and can still be dismissed", "error", err)
	}
	return nil
}

func (a *App) initAlarms() error {
	loc := a.resolveLocation()

	cfg := alarm.DefaultConfig()
	cfg.Location = loc
	cfg.DefaultSound = a.cfg.Audio.DefaultSoundID
	if id := storage.GetString(a.store, storage.KeyDefaultSoundID, ""); id != "" {
		cfg.DefaultSound = id
	}

	a.scheduler = alarm.NewScheduler(cfg, a.store, a.clock, a.log.With("component", "alarm"), nil)
	a.scheduler.SetSink(a)
	if err := a.scheduler.Load(); err != nil {
		return fmt.Errorf("app: loading alarms: %w", err)
	}
	return nil
}

// resolveLocation picks the timezone: the stored user preference wins, then the
// configuration file, then the system default.
func (a *App) resolveLocation() *time.Location {
	if name := storage.GetString(a.store, storage.KeyTimezone, ""); name != "" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
		a.log.Warn("stored timezone is not recognized; ignoring it", "timezone", name)
	}
	if a.cfg.General.Timezone != "" {
		if loc, err := time.LoadLocation(a.cfg.General.Timezone); err == nil {
			return loc
		}
		a.log.Warn("configured timezone is not recognized; using the system default",
			"timezone", a.cfg.General.Timezone)
	}
	// time.Local reports itself as "Local", which is useless in the companion
	// app and in logs. Resolve it to the real IANA name where the system records
	// one, so the UI shows "America/New_York" rather than "Local".
	if name := SystemTimezoneName(); name != "" {
		if loc, err := time.LoadLocation(name); err == nil {
			a.log.Info("using the system timezone", "timezone", name)
			return loc
		}
	}
	return time.Local
}

// SystemTimezoneName reads the host's configured IANA timezone.
//
// Debian and Raspberry Pi OS record it in /etc/timezone; systemd systems also
// expose it as the target of the /etc/localtime symlink. Both are checked
// because neither is universally present, and an empty result simply means
// "fall back to time.Local".
func SystemTimezoneName() string {
	if tz := os.Getenv("TZ"); tz != "" && tz != "Local" {
		return tz
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil {
		if name := strings.TrimSpace(string(b)); name != "" {
			return name
		}
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		// e.g. ../usr/share/zoneinfo/America/New_York
		const marker = "zoneinfo/"
		if i := strings.LastIndex(target, marker); i >= 0 {
			return target[i+len(marker):]
		}
	}
	return ""
}

func (a *App) initHardware(deps Deps) {
	inputCfg := input.DefaultConfig()
	inputCfg.Calibration = input.Calibration{
		Min:              a.cfg.Input.ADCMin,
		Max:              a.cfg.Input.ADCMax,
		EndMarginPercent: a.cfg.Input.EndMarginPercent,
	}
	inputCfg.FilterAlpha = a.cfg.Input.FilterAlpha
	inputCfg.FilterSnap = a.cfg.Input.FilterSnapThreshold
	inputCfg.ChannelHysteresis = a.cfg.Input.ChannelHysteresis
	inputCfg.VolumeDeadband = a.cfg.Input.VolumeDeadbandPercent
	inputCfg.VolumePotFitted = a.cfg.Input.VolumePotFitted
	inputCfg.ChannelMarks = a.cfg.Input.ChannelMarks
	inputCfg.AudioMarks = a.cfg.Input.AudioMarks
	inputCfg.AudioPotFitted = a.cfg.Input.AudioPotFitted
	inputCfg.ModeCount = len(a.cfg.Input.ModeKnob)
	inputCfg.ModePotFitted = a.cfg.Input.ModePotFitted
	inputCfg.HoldDuration = a.cfg.Input.WiFiHoldDuration.Duration
	inputCfg.MinPressDuration = a.cfg.Input.MinPressDuration.Duration
	inputCfg.PollInterval = a.cfg.Input.HoldPollInterval.Duration

	a.router = input.NewRouter(inputCfg, a.clock, a.log.With("component", "input"), a)

	if deps.Nano != nil {
		a.nano = deps.Nano
		return
	}

	opener := deps.SerialOpen
	if opener == nil {
		opener = serialport.DeviceOpener{Config: serialport.Config{
			Device:      a.cfg.Serial.Device,
			Globs:       a.cfg.Serial.DeviceGlobs,
			BaudRate:    a.cfg.Serial.BaudRate,
			ReadTimeout: a.cfg.Serial.ReadTimeout.Duration,
		}}
	}

	linkCfg := hardware.Config{
		TimeSyncInterval: a.cfg.Serial.TimeSyncInterval.Duration,
		HeartbeatTimeout: a.cfg.Serial.HeartbeatTimeout.Duration,
		ReconnectMin:     a.cfg.Serial.ReconnectMinBackoff.Duration,
		ReconnectMax:     a.cfg.Serial.ReconnectMaxBackoff.Duration,
		WriteQueueSize:   a.cfg.Serial.WriteQueueSize,
		DisplayOn:        a.storedDisplayOn(),
		Clock24h:         storage.GetBool(a.store, storage.KeyClock24h, a.cfg.General.Clock24h),
	}
	// Without this the Nano is handed whatever the Pi currently believes the
	// time to be, which on a battery-less Pi 5 is yesterday's for the first
	// half-minute after boot.
	var clockSync system.ClockSync = system.AlwaysSynced{}
	if a.cfg.Serial.WaitForTimeSync {
		// Either proof will do: NTP having confirmed the time, or a hardware
		// clock that carried a real date through the power cut. Requiring the
		// first alone made a Pi with a fitted RTC battery -- which knows the
		// time at boot -- sit on the loading animation for half a minute.
		clockSync = system.AnyClockSync{
			system.TimesyncdMarker{},
			system.RTCClock{},
		}
	}
	a.link = hardware.NewLink(linkCfg, hardware.Deps{
		Opener: opener, Clock: a.clock, Logger: a.log.With("component", "nano"),
		Observer: a.router, Lifecycle: a, Shutdown: a, ClockSync: clockSync,
		Recovery: nanoRecovery{a},
	})
	a.nano = a.link
	a.fwPort = a.link
}

func (a *App) initMedia(deps Deps) error {
	etv := deps.ErsatzTV
	if etv == nil {
		client, err := ersatztv.New(ersatztv.Options{
			BaseURL:      a.cfg.ErsatzTV.BaseURL,
			Timeout:      a.cfg.ErsatzTV.RequestTimeout.Duration,
			StreamMode:   a.cfg.ErsatzTV.StreamMode,
			StreamFormat: a.cfg.ErsatzTV.StreamFormat,
		})
		if err != nil {
			return err
		}
		etv = client
	}

	player := deps.Player
	if player == nil {
		a.tvSuper = mpv.NewSupervisor(mpv.Options{
			Name:           "tv",
			Binary:         a.cfg.MPV.Binary,
			Socket:         a.cfg.MPV.IPCSocket,
			Args:           a.cfg.MPV.Args,
			StartupTimeout: a.cfg.MPV.StartupTimeout.Duration,
			CommandTimeout: a.cfg.MPV.CommandTimeout.Duration,
			MinBackoff:     a.cfg.MPV.RestartMinBackoff.Duration,
			MaxBackoff:     a.cfg.MPV.RestartMaxBackoff.Duration,
			StartArgs:      a.videoModeArgs,
			OnConnect:      a.onPlayerConnect,
			OnEvent:        a.onPlayerEvent,
		}, a.log.With("component", "mpv"))
		player = a.tvSuper
	}
	a.tvPlayer = player
	a.standbyWake = make(chan struct{}, 1)
	a.posters = newPosterCache(filepath.Join(a.cfg.Storage.RuntimeDir, "posters"), etv.Artwork, a.clock.Now)

	overlayCfg := a.cfg.Overlay
	if v, ok, _ := a.store.GetSetting(storage.KeyChannelOverlayOn); ok {
		overlayCfg.Enabled = v == "true"
	}
	a.overlay = mpv.NewOverlayRenderer(overlayCfg, player, a.clock, a.log.With("component", "overlay"))

	a.media = media.NewService(a.cfg.ErsatzTV, a.cfg.MPV, media.Deps{
		ErsatzTV: etv, Player: player, Overlay: a.overlay,
		Clock: a.clock, Logger: a.log.With("component", "media"), Observer: a,
	})
	return a.initScreen()
}

func (a *App) initWiFi(deps Deps) {
	m := deps.WiFi
	if m == nil {
		m = wifi.NewClient(a.cfg.WiFi.HelperSocket,
			a.cfg.WiFi.ConnectTimeout.Duration+a.cfg.WiFi.ValidateTimeout.Duration+30*time.Second,
			a.log.With("component", "wifi"))
	}
	// Wrapped so that entering setup mode always announces itself on the
	// hardware, whether the request came from the button or the companion app.
	a.wifi = announcingWiFi{Manager: m, app: a}
}

func (a *App) initWeb() error {
	a.hub = wsocket.NewHub(a.log.With("component", "websocket"), a.Snapshot,
		a.cfg.Web.WebSocketPingInterval.Duration)

	var mediaSvc web.MediaService
	if a.media != nil {
		mediaSvc = a.media
	} else {
		mediaSvc = unavailableMedia{}
	}

	srv, err := web.NewServer(a.cfg.Web, web.Deps{
		Config: a.cfg, Alarms: a.scheduler, Audio: a.audio, Media: mediaSvc,
		Hardware: a.hardwareStatus(), Inputs: a.router, WiFi: a.wifi,
		Settings: a, Snapshots: a, Firmware: a, Setup: a, Ambience: a, Highlights: a, Activity: a, Power: a, WebSocket: http.Handler(a.hub),
		Logger: a.log.With("component", "web"), Version: a.version,
	})
	if err != nil {
		return err
	}
	a.web = srv
	return nil
}

// registerTasks declares the supervised goroutines.
//
// Only the alarm scheduler is critical. Everything else is allowed to fail
// permanently without taking the daemon down, which is the whole point.
func (a *App) registerTasks() {
	a.sup.add("alarm-scheduler", true, a.scheduler.Run)
	a.sup.add("input-router", false, a.router.Run)
	a.sup.add("web", false, a.web.Run)

	if a.link != nil {
		a.sup.add("nano-link", false, a.link.Run)
	}
	if a.tvSuper != nil {
		a.sup.add("tv-player", false, a.tvSuper.Run)
		a.sup.add("hdmi-watch", false, a.watchHDMI)
	}
	if a.media != nil {
		a.sup.add("channel-refresh", false, a.media.Run)
		a.sup.add("playback-watchdog", false, a.media.WatchPlayback)
	}
	if a.ambience != nil {
		a.sup.add("ambience", false, a.ambience.Run)
	}
	if a.guide != nil {
		a.sup.add("guide", false, a.guide.Run)
	}
	a.sup.add("screen", false, a.runScreen)
	if a.media != nil && a.tvPlayer != nil {
		a.sup.add("standby-info", false, a.runStandbyInfo)
		a.sup.add("standby-guide", false, a.runStandbyGuide)
	}
	a.sup.add("clock-broadcast", false, a.runClockBroadcast)
	a.sup.add("sound-library-refresh", false, a.runLibraryRefresh)
	a.sup.add("speaker-watch", false, a.watchSpeaker)
	a.sup.add("remote-access", false, a.applyRemoteAccessAtStartup)
	a.sup.add("wifi-setup-check", false, a.adoptSetupModeAtStartup)
	a.sup.add("wifi-indicator", false, a.runWiFiIndicator)
	a.sup.add("alarm-indicator", false, a.runAlarmIndicator)
}

// applyRemoteAccessAtStartup puts Raspberry Pi Connect back where the stored
// preference says it should be, which is off unless somebody turned it on.
//
// This is what makes the switch mean anything. Connect installs itself as an
// enabled user service with lingering on, so without this it runs continuously
// from the moment the Pi boots, whatever the switch in the app says. Running it
// once at startup rather than continuously is deliberate: the preference is a
// starting position, not a policy to enforce against someone at a terminal.
// remoteStartupDelay gives the privileged helper time to start listening
// before the first remote access call.
const remoteStartupDelay = 5 * time.Second

func (a *App) applyRemoteAccessAtStartup(ctx context.Context) error {
	if a.wifi == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	want := storage.GetBool(a.store, storage.KeyRemoteAccessOn, false)

	// The helper starts alongside this daemon and may not be listening yet.
	// Waiting beats reporting a failure nobody can act on.
	ready := a.clock.NewTimer(remoteStartupDelay)
	defer ready.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ready.C():
	}

	st, err := a.wifi.RemoteStatus(ctx)
	if err != nil {
		// Connect not installed, or the helper is unreachable. Neither is worth
		// failing the daemon over, and the settings tab reports it as
		// unavailable rather than pretending.
		a.log.Debug("remote access state is unavailable at startup", "error", err)
		<-ctx.Done()
		return ctx.Err()
	}
	if st.Enabled != want {
		if _, err := a.wifi.SetRemoteAccess(ctx, want); err != nil {
			a.log.Warn("could not put remote access back where it was left",
				"wanted", want, "error", err)
		} else {
			a.log.Info("remote access restored at startup", "enabled", want)
		}
	}

	<-ctx.Done()
	return ctx.Err()
}

// Run starts the application and blocks until the context is canceled.
func (a *App) Run(ctx context.Context) error {
	a.log.Info("timeblaster starting",
		"version", a.version,
		"hostname", a.cfg.General.Hostname,
		"timezone", a.scheduler.Location().String(),
		"database", a.cfg.Storage.DatabasePath,
		"web", a.cfg.Web.ListenAddress)

	// Put something on the television before anything else can, so a Linux
	// console is never visible.
	if a.screen != nil && a.screen.Active().ID() != config.ModeTV {
		// Another mode comes first on the knob; it shows its own standby.
		a.requestBand(-1)
	} else if a.media != nil {
		go func() {
			showCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := a.media.ShowNoChannel(showCtx); err != nil {
				a.log.Debug("could not show the standby image at startup", "error", err)
			}
		}()
	}

	err := a.sup.run(ctx)

	a.log.Info("timeblaster shutting down")
	a.shutdown()
	return err
}

// shutdown releases resources in an order that leaves the device quiet and the
// database consistent.
func (a *App) shutdown() {
	// Silence the speaker first: an alarm still ringing after the service stops
	// would be the single most annoying possible failure.
	if err := a.audio.StopAlarm(); err != nil {
		a.log.Warn("could not stop alarm audio during shutdown", "error", err)
	}
	if a.nano != nil {
		_ = a.nano.SetAlarmActive(false)
		_ = a.nano.ShowClock()
	}
	if a.hub != nil {
		a.hub.Close()
	}
	// A knob switch still writing its setting must finish first. Bounded, so
	// a wedged player cannot hold the shutdown.
	done := make(chan struct{})
	go func() { a.knobWork.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		a.log.Warn("an audio switch was still running at shutdown")
	}
	if a.ownsStore {
		if err := a.store.Close(); err != nil {
			a.log.Warn("could not close the database cleanly", "error", err)
		}
	}
	a.log.Info("timeblaster stopped")
}

// runClockBroadcast pushes the time to connected apps once a second.
//
// It is a cheap way to keep the companion app's clock anchored to the Pi rather
// than to the phone, and it doubles as a heartbeat that tells the app the device
// is alive.
func (a *App) runClockBroadcast(ctx context.Context) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if a.hub == nil || a.hub.Clients() == 0 {
				continue // nobody is listening; do no work at all
			}
			a.publish(state.NewEvent(state.EventTick, map[string]any{
				"now": a.clock.Now(),
			}))
		}
	}
}

// runLibraryRefresh rescans the sounds directory periodically so an MP3 copied
// onto the device shows up without a restart.
func (a *App) runLibraryRefresh(ctx context.Context) error {
	const interval = 5 * time.Minute
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := a.library.Refresh(); err != nil {
				a.log.Debug("periodic sound library refresh failed", "error", err)
			}
		}
	}
}

// videoModeArgs asks mpv for the configured HDMI mode, if the display attached
// right now offers that size. Worked out at every player start, so a different
// television plugged in later is judged on its own.
//
// A display without the size is left on its own preferred mode: mpv given a
// mode the display does not have shows nothing at all.
func (a *App) videoModeArgs() []string {
	mode := a.cfg.MPV.VideoMode
	if mode == "" {
		return nil
	}
	size, _, _ := strings.Cut(mode, "@")
	if !system.HDMIOffersSize(a.cfg.MPV.DRMRoot, size) {
		if system.HDMIConnected(a.cfg.MPV.DRMRoot) {
			a.log.Info("the display does not offer the configured video mode; using its own",
				"video_mode", mode)
		}
		return nil
	}
	return []string{"--drm-mode=" + mode}
}

// hdmiPollInterval is how often the HDMI ports are checked for a television.
const hdmiPollInterval = 2 * time.Second

// watchHDMI restarts the television's player whenever a television appears.
//
// Started with nothing attached, mpv turns its video off for whatever it is
// playing and never looks for a display again: plugging the television in, or
// switching it on, showed a black screen until the channel was changed. A fresh
// mpv finds the display, and restores the picture and the audio output on its
// own as it connects.
func (a *App) watchHDMI(ctx context.Context) error {
	return system.WatchHDMI(ctx, a.clock, a.cfg.MPV.DRMRoot, hdmiPollInterval, func() {
		a.log.Info("television connected on HDMI; restarting the player to use it")
		a.tvSuper.Restart("television connected")
	})
}

func (a *App) onPlayerConnect(ctx context.Context, c *mpv.Client) {
	// A fresh player has no overlays; the standby clock is redrawn rather than
	// assumed to still be there.
	a.forgetStandbyInfo()
	// Observing properties beats polling them: the daemon stays idle while a
	// channel plays.
	if err := c.ObserveProperty(ctx, 1, "idle-active"); err != nil {
		a.log.Debug("could not observe mpv idle state", "error", err)
	}
	// A fresh mpv starts on its own default, which follows ALSA's card 0 and so
	// can land on the alarm speaker. Point it back where the user asked.
	a.applyTVAudioOutput(ctx)

	if a.screen != nil {
		a.screen.RestorePlayback()
	}
}

func (a *App) onPlayerEvent(ev mpv.Event) {
	if a.screen != nil {
		a.screen.HandlePlayerEvent(ev)
	}
}

func (a *App) hardwareStatus() web.HardwareService {
	if a.link != nil {
		return a.link
	}
	return staticHardware{nano: a.nano}
}

// staticHardware reports a substituted Nano's state when there is no real link,
// which is what lets the daemon run on a development machine.
type staticHardware struct{ nano hardware.Nano }

func (s staticHardware) Status() hardware.Status {
	return hardware.Status{Connected: s.nano != nil && s.nano.Connected(), Device: "(substituted)"}
}

func (s staticHardware) Connected() bool { return s.nano != nil && s.nano.Connected() }

// unavailableMedia stands in when the television subsystem could not be built,
// so the API returns empty results rather than nil-dereferencing.
type unavailableMedia struct{}

func (unavailableMedia) Channels() []ersatztv.Channel        { return nil }
func (unavailableMedia) Current() *ersatztv.Channel          { return nil }
func (unavailableMedia) ShowNoChannel(context.Context) error { return nil }
func (unavailableMedia) RefreshSoon()                        {}
func (unavailableMedia) Artwork(context.Context, string) ([]byte, error) {
	return nil, errors.New("the television subsystem is not configured")
}
func (unavailableMedia) Status() media.Status {
	return media.Status{LastError: "the television subsystem is not configured"}
}
func (unavailableMedia) SelectNumber(context.Context, string) error {
	return errors.New("the television subsystem is not configured")
}
func (unavailableMedia) Guide(context.Context, time.Duration) (ersatztv.Guide, error) {
	return ersatztv.Guide{}, errors.New("the television subsystem is not configured")
}

// ensure the runtime directory exists early, since several subsystems write there.
func ensureRuntimeDir(path string) error {
	if path == "" {
		return nil
	}
	return os.MkdirAll(path, 0o750)
}
