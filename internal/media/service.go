// Package media owns what appears on the television: which channel is selected,
// what mpv is told to play, and the channel-change overlay.
//
// It is the only package that knows both about ErsatzTV and about mpv. Nothing
// in the alarm path depends on it, so every failure mode here — no channels, a
// dead ErsatzTV, a crashed mpv, a stream that will not load — degrades the
// television and nothing else.
package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bradsheets/timeblaster/internal/config"
	"github.com/bradsheets/timeblaster/internal/ersatztv"
	"github.com/bradsheets/timeblaster/internal/mpv"
	"github.com/bradsheets/timeblaster/internal/screen"
	"github.com/bradsheets/timeblaster/internal/system"
)

// Observer is notified when the channel or channel list changes, so the input
// router can re-band the knob and the web layer can push an update.
type Observer interface {
	// ChannelListChanged reports a new channel count and list.
	ChannelListChanged(channels []ersatztv.Channel)
	// ChannelChanged reports the newly selected channel, or nil for none.
	ChannelChanged(ch *ersatztv.Channel)
}

// Status describes the television subsystem for the health endpoint.
type Status struct {
	// ErsatzTVReachable is false while the server is down or starting.
	ErsatzTVReachable bool `json:"ersatztv_reachable"`
	// ErsatzTVURL is the configured server address.
	ErsatzTVURL string `json:"ersatztv_url"`
	// ChannelCount is how many channels the knob is divided across.
	ChannelCount int `json:"channel_count"`
	// CurrentChannel is the selected channel number, empty when none.
	CurrentChannel string `json:"current_channel,omitempty"`
	// CurrentChannelName is its display name.
	CurrentChannelName string `json:"current_channel_name,omitempty"`
	// PlayerAlive reports whether mpv is controllable.
	PlayerAlive bool `json:"player_alive"`
	// LastRefresh is when the channel list was last read successfully.
	LastRefresh time.Time `json:"last_refresh,omitzero"`
	// LastError describes the most recent failure.
	LastError string `json:"last_error,omitempty"`
}

// ErrNoChannels means no channel is available to select.
var ErrNoChannels = errors.New("media: no channels are available")

// How hard to retry a channel whose stream dies as soon as it is loaded.
//
// A stream that drops after hours of play deserves an immediate reload; one
// that has never produced a picture is broken, and hammering it helps nobody.
// The counter is reset by playback-restart -- actual video on screen -- so a
// channel that works keeps its full retry budget for later.
const (
	maxReloadFailures = 3
	reloadBackoff     = 2 * time.Second
	maxReloadBackoff  = 30 * time.Second
	// reloadFailureReset is how long a channel must behave before earlier
	// failures are forgotten, for a stream that breaks once an hour rather
	// than instantly.
	reloadFailureReset = 5 * time.Minute
)

// standbyRetryDelay is how long to wait before restoring the standby image the
// nth time running: at once the first time, which covers a one-off glitch,
// then 2 seconds, doubling to a minute -- so a television switched off for the
// night costs one reload a minute, and comes back within one of being on.
func standbyRetryDelay(n int) time.Duration {
	if n <= 1 {
		return 0
	}
	d := 2 * time.Second
	for i := 2; i < n && d < time.Minute; i++ {
		d *= 2
	}
	return min(d, time.Minute)
}

// stoppedScreen marks "playback stopped" in shownImage. It is a sentinel rather
// than an empty string so that the no-image-configured case is still
// de-duplicated: without it, every failed refresh would re-issue a stop.
const stoppedScreen = "\x00stopped"

// Deps are the service's collaborators.
type Deps struct {
	ErsatzTV ersatztv.API
	Player   mpv.Controller
	Overlay  *mpv.OverlayRenderer
	Clock    system.Clock
	Logger   *slog.Logger
	Observer Observer
}

// Service selects and plays channels.
type Service struct {
	etvCfg config.ErsatzTV
	mpvCfg config.MPV

	etv     ersatztv.API
	player  mpv.Controller
	overlay *mpv.OverlayRenderer
	clock   system.Clock
	log     *slog.Logger

	// gate admits player work only while this is the active television mode.
	// Every load, and the bookkeeping that records it, happens inside it.
	gate screen.Gate
	// quiet suppresses the channel banner, for when another mode presents
	// this service's picture in its own frame -- the guide, whose corner
	// video would otherwise be covered by a full-screen tuning card.
	quiet atomic.Bool

	mu       sync.RWMutex
	observer Observer
	channels []ersatztv.Channel
	current  *ersatztv.Channel
	// shownImage is the static image currently on screen, so we do not reload it
	// on every failed refresh and make the television flicker. Empty means a
	// channel is playing, or nothing has been shown yet.
	shownImage string
	// ready becomes true once the channel list has been read successfully. Until
	// then the television shows the booting screen rather than inviting the user
	// to turn a knob that cannot do anything yet.
	ready        bool
	bootDeadline time.Time
	reachable    bool
	lastRefresh  time.Time
	lastErr      error

	refreshNow chan struct{}

	// Reload bookkeeping for a channel that fails the moment it is loaded.
	// A channel ErsatzTV cannot serve ends instantly and forever, so reloading
	// it on every failure is an unbounded loop: one such channel produced 22541
	// reloads in 19 hours, and because every channel change flashes the number
	// at the Nano, it buried the serial link in tens of thousands of writes.
	reloadChannel  string
	reloadFailures int
	reloadLastAt   time.Time
	// standbyFailures counts the standby image failing to stay up since a
	// picture last appeared, which sets how long to wait before restoring it.
	standbyFailures int
	// firstTuneDone records that the first channel since startup has been
	// tuned; see warmUpFirstTune. Set before the warm-up runs, so it runs at
	// most once whatever happens.
	firstTuneDone bool
	// started records that the selected channel has produced a picture since
	// it was last loaded. Until it has, the watchdog allows it the longer
	// start-up time rather than calling it stalled.
	started bool

	// guide caches the parsed XMLTV document. It is a few hundred kilobytes of
	// XML describing two days of scheduling, so re-fetching it for every phone
	// that opens the guide tab would be wasteful on a Pi already busy
	// transcoding.
	guideMu sync.Mutex
	guide   ersatztv.XMLTV
	// guideUntil is when the cached schedule is next re-read.
	guideUntil time.Time
	guideValid bool
}

// GuideTTL is how long a fetched schedule is reused. The guide changes only
// when a playout is rebuilt, which is rare, so this is about protecting the Pi
// rather than about freshness.
const GuideTTL = 2 * time.Minute

// GuideStaleRetry is how soon a schedule with nothing on now is re-read.
//
// ErsatzTV serves the schedule it saved before shutting down until its
// scheduler has rebuilt today's, a minute or so after it starts. After the
// Timeblaster has been off for days, that saved schedule is entirely in the
// past; kept for the full GuideTTL, it left the guide saying "no listings" for
// minutes after a boot. A schedule that covers nothing from now on is treated
// as ErsatzTV not being ready yet.
const GuideStaleRetry = 10 * time.Second

// Guide returns the channel lineup paired with its schedule for the window
// starting now.
//
// The lineup comes from the cached channel list rather than the guide document:
// XMLTV only publishes channels that have programs, so a channel added but
// not yet scheduled would otherwise vanish from the guide entirely.
func (s *Service) Guide(ctx context.Context, window time.Duration) (ersatztv.Guide, error) {
	if window <= 0 {
		window = 24 * time.Hour
	}
	now := s.clock.Now()
	return s.GuideBetween(ctx, now, now.Add(window))
}

// GuideBetween returns the lineup paired with every program overlapping
// from..until. The TV guide's grid starts at the half hour, before now, and a
// program that has already finished still belongs in it.
func (s *Service) GuideBetween(ctx context.Context, from, until time.Time) (ersatztv.Guide, error) {
	s.guideMu.Lock()
	cached, expires, valid := s.guide, s.guideUntil, s.guideValid
	s.guideMu.Unlock()

	if !valid || !s.clock.Now().Before(expires) {
		fetched, err := s.etv.Guide(ctx)
		if err != nil {
			if !valid {
				return ersatztv.Guide{}, err
			}
			// Serve what we have rather than nothing: a stale listing beats an
			// error page when ErsatzTV is briefly restarting.
			s.log.Debug("guide refresh failed; serving the cached one", "error", err)
		} else {
			cached = fetched
			s.guideMu.Lock()
			keep := GuideTTL
			if !coversNow(fetched, s.clock.Now()) {
				keep = GuideStaleRetry
				s.log.Debug("ErsatzTV's schedule has nothing on now; it is probably still being rebuilt")
			}
			s.guide, s.guideUntil, s.guideValid = fetched, s.clock.Now().Add(keep), true
			s.guideMu.Unlock()
		}
	}

	return ersatztv.MergeGuide(s.Channels(), cached, from, until), nil
}

// coversNow reports whether a schedule has anything on now or later.
func coversNow(x ersatztv.XMLTV, now time.Time) bool {
	for _, ps := range x.Programs {
		for _, p := range ps {
			if p.Stop.After(now) {
				return true
			}
		}
	}
	return false
}

// NewService builds the media service.
func NewService(etvCfg config.ErsatzTV, mpvCfg config.MPV, d Deps) *Service {
	timeout := mpvCfg.BootingTimeout.Duration
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	s := &Service{
		etvCfg:       etvCfg,
		mpvCfg:       mpvCfg,
		etv:          d.ErsatzTV,
		player:       d.Player,
		overlay:      d.Overlay,
		clock:        d.Clock,
		log:          d.Logger,
		observer:     d.Observer,
		bootDeadline: d.Clock.Now().Add(timeout),
		refreshNow:   make(chan struct{}, 1),
	}
	// Active until told otherwise. On its own the service is the whole
	// television; under a screen.Director, the director decides.
	s.gate.Open()
	return s
}

var _ screen.Mode = (*Service)(nil)

// ID names this mode in configuration and the API.
func (s *Service) ID() string { return "tv" }

// Title names this mode for people.
func (s *Service) Title() string { return "TV" }

// Activate lets the service use the player again.
func (s *Service) Activate() { s.gate.Open() }

// Deactivate hands the player to another mode.
//
// The selection is forgotten rather than kept: whatever the other mode puts on
// screen replaces this one's picture, so on the way back the channel has to be
// loaded again, and a remembered selection would make SelectChannel decide it
// was already playing.
func (s *Service) Deactivate() {
	s.gate.Close()
	s.mu.Lock()
	s.current = nil
	s.shownImage = ""
	s.reloadChannel, s.reloadFailures = "", 0
	s.mu.Unlock()

	// A tuning card still waiting for this mode's picture would otherwise keep
	// animating over the next mode's until its safety-net hold ran out.
	if s.overlay != nil && s.overlay.Awaiting() {
		ctx, cancel := context.WithTimeout(context.Background(), s.mpvCfg.CommandTimeout.Duration)
		if err := s.overlay.Hide(ctx); err != nil {
			s.log.Debug("could not take down the channel card", "error", err)
		}
		cancel()
	}
}

// SetQuiet turns the channel banner off or back on.
func (s *Service) SetQuiet(quiet bool) { s.quiet.Store(quiet) }

// Showing reports the selected channel.
func (s *Service) Showing() screen.Showing {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		return screen.Showing{}
	}
	return screen.Showing{Number: s.current.Number, Name: s.current.Name}
}

// SetObserver installs the observer after construction.
func (s *Service) SetObserver(o Observer) {
	s.mu.Lock()
	s.observer = o
	s.mu.Unlock()
}

// Channels returns the current channel list.
func (s *Service) Channels() []ersatztv.Channel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]ersatztv.Channel(nil), s.channels...)
}

// ChannelCount returns how many channels are available.
func (s *Service) ChannelCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.channels)
}

// Current returns the selected channel, or nil.
func (s *Service) Current() *ersatztv.Channel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		return nil
	}
	cp := *s.current
	return &cp
}

// Status reports the subsystem state.
func (s *Service) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Status{
		ErsatzTVReachable: s.reachable,
		ErsatzTVURL:       s.etv.BaseURL(),
		ChannelCount:      len(s.channels),
		PlayerAlive:       s.player.Alive(),
		LastRefresh:       s.lastRefresh,
	}
	if s.current != nil {
		st.CurrentChannel = s.current.Number
		st.CurrentChannelName = s.current.Name
	}
	if s.lastErr != nil {
		st.LastError = s.lastErr.Error()
	}
	return st
}

// Refresh re-reads the channel list from ErsatzTV.
func (s *Service) Refresh(ctx context.Context) error {
	channels, err := s.etv.Channels(ctx)
	if err != nil {
		s.mu.Lock()
		wasReachable := s.reachable
		s.reachable = false
		s.lastErr = err
		s.mu.Unlock()

		if wasReachable {
			s.log.Warn("lost contact with ErsatzTV; keeping the current channel list",
				"url", s.etv.BaseURL(), "error", err)
		} else {
			s.log.Debug("ErsatzTV is still unreachable", "url", s.etv.BaseURL(), "error", err)
		}
		return err
	}

	s.mu.Lock()
	wasReachable := s.reachable
	wasReady := s.ready
	changed := !channelsEqual(s.channels, channels)
	s.channels = channels
	s.reachable = true
	s.ready = true
	s.lastRefresh = s.clock.Now()
	s.lastErr = nil
	// If the selected channel disappeared, drop the selection so the knob's
	// position is re-evaluated against the new list.
	dropped := false
	if s.current != nil && findByNumber(channels, s.current.Number) == nil {
		s.current = nil
		dropped = true
	}
	obs := s.observer
	s.mu.Unlock()

	if !wasReachable {
		s.log.Info("ErsatzTV is reachable", "url", s.etv.BaseURL(), "channels", len(channels))
	}
	if changed {
		s.log.Info("channel list updated", "count", len(channels), "channels", channelLabels(channels))
		if obs != nil {
			obs.ChannelListChanged(channels)
		}
	}
	if dropped {
		s.log.Info("the selected channel no longer exists; showing the no-channel image")
		if err := s.ShowNoChannel(ctx); err != nil && !errors.Is(err, screen.ErrInactive) {
			s.log.Warn("could not show the no-channel image", "error", err)
		}
	}
	// Deliberately no decision about what is on screen here.
	//
	// Announcing the new list above hands the channel knob its bands, and the
	// knob then selects a channel -- asynchronously, because loading a stream
	// must not block the input path. Deciding here as well raced that
	// selection: with a knob connected, Refresh found Current() still nil three
	// milliseconds after the knob had chosen channel 1, and replaced it with
	// the standby image.
	//
	// The caller owns the decision instead, where "has the knob ever reported"
	// is knowable synchronously. See app.ChannelListChanged.
	_ = wasReady
	return nil
}

// Artwork fetches an image the guide links to, such as a poster.
func (s *Service) Artwork(ctx context.Context, src string) ([]byte, error) {
	return s.etv.Artwork(ctx, src)
}

// RefreshSoon asks the refresh loop to run immediately.
func (s *Service) RefreshSoon() {
	select {
	case s.refreshNow <- struct{}{}:
	default:
	}
}

// Run keeps the channel list current until the context is canceled.
//
// It uses exponential backoff while ErsatzTV is unreachable, which is the normal
// state for the first thirty seconds or so after a cold boot: timeblasterd starts
// well before a .NET application has finished initializing its database.
func (s *Service) Run(ctx context.Context) error {
	backoff := s.etvCfg.RetryMinBackoff.Duration
	if backoff <= 0 {
		backoff = 2 * time.Second
	}

	for {
		err := s.Refresh(ctx)

		wait := s.etvCfg.RefreshInterval.Duration
		if err != nil {
			wait = backoff
			backoff = minDuration(backoff*2, s.etvCfg.RetryMaxBackoff.Duration)
		} else {
			backoff = s.etvCfg.RetryMinBackoff.Duration
		}
		if wait <= 0 {
			wait = 30 * time.Second
		}

		timer := s.clock.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C():
		case <-s.refreshNow:
			timer.Stop()
		}
	}
}

// SelectBand selects the channel in the given zero-based position band.
//
// The band comes from the channel potentiometer's absolute position, already
// filtered and hysteresis-stabilized by the input package. A band of -1, or one
// beyond the end of the list, means "no channel" and shows the static image.
func (s *Service) SelectBand(ctx context.Context, band int) error {
	s.mu.RLock()
	channels := s.channels
	s.mu.RUnlock()

	if band < 0 || band >= len(channels) {
		if len(channels) > 0 && band >= len(channels) {
			// The knob is past the end of a shrunken list; clamp to the last
			// channel rather than blanking the screen.
			band = len(channels) - 1
		} else {
			return s.ShowNoChannel(ctx)
		}
	}
	return s.SelectChannel(ctx, channels[band])
}

// SelectNumber selects a channel by its number, which is what the companion app
// and tbctl use.
func (s *Service) SelectNumber(ctx context.Context, number string) error {
	s.mu.RLock()
	ch := findByNumber(s.channels, number)
	s.mu.RUnlock()
	if ch == nil {
		return fmt.Errorf("%w: no channel numbered %q", ErrNoChannels, number)
	}
	return s.SelectChannel(ctx, *ch)
}

// SelectChannel plays a channel and shows the change overlay.
func (s *Service) SelectChannel(ctx context.Context, ch ersatztv.Channel) error {
	s.mu.Lock()
	unchanged := s.current != nil && s.current.Number == ch.Number && s.shownImage == ""
	s.mu.Unlock()
	if unchanged {
		return nil
	}

	s.warmUpFirstTune(ctx, ch)

	url := s.etv.StreamURL(ch)

	err := s.gate.Do(func() error {
		s.log.Info("channel change", "number", ch.Number, "name", ch.Name, "url", url)

		// The overlay goes up before the load, not after it.
		//
		// ErsatzTV needs several seconds to cold-start a channel it is not
		// already streaming, and mpv holds the outgoing channel's last frame
		// until the new one decodes — so the wait looks like the picture has
		// frozen. Drawing afterwards meant the card only landed on a screen
		// that had already been sitting still for a while. Drawing first puts
		// it up before the old picture stops moving.
		//
		// The overlay is cosmetic: a failure must not turn a successful
		// channel change into an error.
		if s.overlay != nil && !s.quiet.Load() {
			if err := s.overlay.ShowChannel(ctx, ch.Number, ch.Name); err != nil {
				s.log.Debug("could not draw the channel overlay", "error", err)
			}
		}

		if err := s.player.LoadFile(ctx, url); err != nil {
			// The card promised a channel that is not coming. Take it down
			// rather than leave it up until the safety-net hold expires.
			if s.overlay != nil {
				if herr := s.overlay.Hide(ctx); herr != nil {
					s.log.Debug("could not hide the channel overlay", "error", herr)
				}
			}
			s.mu.Lock()
			s.lastErr = err
			s.mu.Unlock()
			if errors.Is(err, mpv.ErrNotConnected) {
				// The same boot-time race as the standby image's: asked for a
				// channel a moment before mpv has the display, and restored
				// the moment it connects.
				s.log.Debug("player not ready for the channel yet; "+
					"it will be restored when mpv connects", "number", ch.Number)
			} else {
				s.log.Error("could not start the channel stream",
					"number", ch.Number, "url", url, "error", err)
			}
			return fmt.Errorf("media: loading channel %s: %w", ch.Number, err)
		}

		// Recorded inside the gate, so a mode switch cannot clear the
		// selection between the load and this line and leave an inactive
		// service believing it has a channel on screen.
		s.mu.Lock()
		s.current = &ch
		s.shownImage = ""
		s.lastErr = nil
		s.started = false
		s.mu.Unlock()
		return nil
	})
	if err != nil {
		return err
	}

	s.mu.RLock()
	obs := s.observer
	s.mu.RUnlock()

	if obs != nil {
		cp := ch
		obs.ChannelChanged(&cp)
	}
	return nil
}

// ShowNoChannel displays the configured static image fullscreen.
//
// This is what keeps a Linux console off the television: mpv stays running with
// the image loaded whenever no channel is selected.
func (s *Service) ShowNoChannel(ctx context.Context) error {
	image := s.standbyImage()

	shown := image
	if shown == "" {
		shown = stoppedScreen
	}

	s.mu.Lock()
	already := s.shownImage == shown && s.current == nil
	s.mu.Unlock()
	if already {
		return nil
	}

	var had bool
	err := s.gate.Do(func() error {
		if image == "" {
			s.log.Debug("no no-channel image is configured; stopping playback instead")
			if _, err := s.player.Command(ctx, "stop"); err != nil {
				return fmt.Errorf("media: stopping playback: %w", err)
			}
		} else if err := s.loadStandby(ctx, image); err != nil {
			s.mu.Lock()
			s.lastErr = err
			s.mu.Unlock()
			if errors.Is(err, mpv.ErrNotConnected) {
				// Normal at startup: the daemon puts something on screen as
				// early as it can, which is usually a second or two before mpv
				// has finished claiming the display. The supervisor restores
				// playback the moment it connects, so this corrects itself.
				// Logging it as an error would put a red line in every single
				// boot and teach you to ignore them.
				s.log.Debug("player not ready for the standby image yet; "+
					"it will be restored when mpv connects", "image", image)
			} else {
				s.log.Error("could not display the no-channel image", "image", image, "error", err)
			}
			return fmt.Errorf("media: loading %s: %w", image, err)
		}

		s.mu.Lock()
		had = s.current != nil
		s.current = nil
		s.shownImage = shown
		s.mu.Unlock()
		return nil
	})
	if err != nil {
		return err
	}

	s.mu.RLock()
	obs := s.observer
	s.mu.RUnlock()

	if had {
		s.log.Info("no channel selected; showing the static image", "image", image)
	}
	if obs != nil {
		obs.ChannelChanged(nil)
	}
	return nil
}

// loadStandby puts a standby screen up. A still image stays for as long as
// mpv's image-display-duration says, which is forever; a video -- the startup
// screen, whose progress bar moves -- is told to loop, or it would end after a
// few seconds and be reloaded as if it had failed.
func (s *Service) loadStandby(ctx context.Context, path string) error {
	if !isVideo(path) {
		return s.player.LoadFile(ctx, path)
	}
	_, err := s.player.Command(ctx, "loadfile", path, "replace", -1, "loop-file=inf")
	return err
}

func isVideo(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".mkv", ".webm", ".mov", ".m4v":
		return true
	}
	return false
}

// ShowingNoChannelScreen reports whether the television is showing the
// no-channel screen -- not the booting one, not a channel, and not another
// mode's picture. It is what the clock and next alarm drawn over that screen
// follow.
func (s *Service) ShowingNoChannelScreen() bool {
	if !s.gate.IsOpen() {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current == nil && s.shownImage != "" && s.shownImage == s.mpvCfg.NoChannelImage
}

// The first tune's warm-up: how long it may take in all, each check's limit,
// and the pause between checks.
const (
	warmUpLimit   = 20 * time.Second
	warmUpAttempt = 6 * time.Second
	warmUpPause   = time.Second
)

// warmUpFirstTune holds the first channel of a start-up until ErsatzTV is
// actually serving it, leaving the startup screen up meanwhile.
//
// ErsatzTV answers for its channel list a few seconds before it can stream:
// at start it clears its working folders, and a channel asked for in that gap
// fails ("failed to scan the segment folder"), leaving a black screen until
// something tunes again. So the first tune checks first: each check asks for
// the stream and sees whether it is ready, which needs nothing to have been
// noticed earlier -- a stream that is already up passes at once. Checks are
// bounded, and the whole wait is capped at warmUpLimit, after which the
// channel is tuned as it always was. It happens once per start: later tunes
// never wait.
func (s *Service) warmUpFirstTune(ctx context.Context, ch ersatztv.Channel) {
	s.mu.Lock()
	first := !s.firstTuneDone
	s.firstTuneDone = true
	s.mu.Unlock()
	if !first {
		return
	}

	start := s.clock.Now()
	for attempt := 1; ; attempt++ {
		actx, cancel := context.WithTimeout(ctx, warmUpAttempt)
		err := s.etv.WarmUp(actx, ch)
		cancel()
		if err == nil {
			if attempt > 1 {
				s.log.Info("ErsatzTV is serving the first channel; tuning",
					"number", ch.Number, "checks", attempt, "waited", s.clock.Since(start).Round(100*time.Millisecond))
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		if s.clock.Since(start)+warmUpPause >= warmUpLimit {
			s.log.Warn("ErsatzTV is not serving the first channel yet; tuning anyway",
				"number", ch.Number, "checks", attempt, "error", err)
			return
		}
		s.log.Debug("ErsatzTV is not serving the first channel yet", "number", ch.Number, "error", err)
		t := s.clock.NewTimer(warmUpPause)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C():
		}
	}
}

// standbyImage picks which static screen belongs on the television.
//
// The booting screen stays up until the channel list has been read once, so the
// device never invites the user to turn the channel knob before there is
// anything behind it. The deadline stops it lingering forever when ErsatzTV is
// simply broken: past it the device is not booting, something is wrong, and the
// no-channel screen is the more honest thing to show.
func (s *Service) standbyImage() string {
	s.mu.RLock()
	ready := s.ready
	deadline := s.bootDeadline
	s.mu.RUnlock()

	booting := s.mpvCfg.BootingImage
	if !ready && booting != "" && s.clock.Now().Before(deadline) {
		return booting
	}
	return s.mpvCfg.NoChannelImage
}

// RestorePlayback re-establishes what should be on screen. It is called after
// mpv restarts: the supervisor hands back a fresh, idle player, and this puts
// the current channel (or the static image) back without the user noticing
// anything beyond a brief gap.
func (s *Service) RestorePlayback(ctx context.Context) {
	if !s.gate.IsOpen() {
		return // another mode owns the screen and restores its own picture
	}
	s.mu.Lock()
	current := s.current
	// Force a reload even though the selection has not changed.
	s.current, s.shownImage = nil, ""
	s.mu.Unlock()

	if current == nil {
		if err := s.ShowNoChannel(ctx); err != nil {
			s.log.Warn("could not restore the no-channel image after a player restart", "error", err)
		}
		return
	}
	s.log.Info("restoring playback after a player restart", "channel", current.Number)
	if err := s.SelectChannel(ctx, *current); err != nil {
		s.log.Warn("could not restore the channel after a player restart",
			"channel", current.Number, "error", err)
		if err := s.ShowNoChannel(ctx); err != nil {
			s.log.Warn("could not fall back to the no-channel image", "error", err)
		}
	}
}

// HandlePlayerEvent reacts to mpv's asynchronous events.
//
// A stream that ends or fails — ErsatzTV restarting mid-program, a transcode
// dying — leaves mpv idle and the television black. Reloading the same channel
// is almost always the right response, and falling back to the static image
// after that fails keeps a console off the screen.
func (s *Service) HandlePlayerEvent(ev mpv.Event) {
	if !s.gate.IsOpen() {
		return // the event is about another mode's picture
	}
	// The picture has arrived. This is what releases a channel banner that has
	// been holding since the channel was requested.
	if ev.Name == "playback-restart" {
		// Video is on screen, so whatever was wrong with this channel is over
		// and it has earned its retries back.
		s.mu.Lock()
		s.reloadChannel = ""
		s.reloadFailures = 0
		s.standbyFailures = 0
		s.started = true
		s.mu.Unlock()
		if s.overlay != nil {
			s.overlay.PlaybackStarted()
		}
		return
	}

	if ev.Name != "end-file" {
		return
	}
	switch ev.Reason {
	case "eof", "error":
	default:
		// "stop", "quit" and "redirect" are our own doing or benign.
		return
	}

	s.mu.RLock()
	current := s.current
	s.mu.RUnlock()

	if current == nil {
		// The standby image ended. With --image-display-duration=inf it should
		// not, but if it ever does the television goes black -- which is the
		// single thing this subsystem exists to prevent, so put it back rather
		// than assuming nothing is wrong.
		//
		// But not instantly, and not forever at full speed. With no display
		// attached -- the television off, or unplugged -- mpv cannot open its
		// video output, so every file ends at once with an error. Restored
		// immediately each time, that was 88 reloads a second until something
		// else took the screen.
		s.mu.Lock()
		s.standbyFailures++
		n := s.standbyFailures
		s.mu.Unlock()
		delay := standbyRetryDelay(n)
		switch {
		case n <= 3:
			s.log.Warn("the standby image ended unexpectedly; restoring it",
				"reason", ev.Reason, "error", ev.Error, "attempt", n, "retry_in", delay)
		case n%30 == 0:
			s.log.Warn("still cannot show the standby image; is the television connected and on?",
				"attempts", n, "error", ev.Error, "retry_in", delay)
		default:
			s.log.Debug("the standby image ended again", "attempt", n, "error", ev.Error)
		}
		go func() {
			if delay > 0 {
				<-s.clock.NewTimer(delay).C()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			// Clear what we believe is on screen, or ShowNoChannel would decide
			// the right image is already up and do nothing -- unless a channel
			// has taken the screen while we waited, which settles it.
			s.mu.Lock()
			if s.current != nil {
				s.mu.Unlock()
				return
			}
			s.shownImage = ""
			s.mu.Unlock()

			if err := s.ShowNoChannel(ctx); err != nil && !errors.Is(err, screen.ErrInactive) {
				s.log.Error("could not restore the standby image", "error", err)
			}
		}()
		return
	}

	failures := s.noteFailure(current.Number)

	if failures > maxReloadFailures {
		// Giving up is the point: the standby image is a better television
		// picture than an endless reload, and it stops the churn reaching the
		// rest of the system.
		s.log.Error("giving up on a channel that will not play; showing the standby image",
			"channel", current.Number, "failures", failures, "reason", ev.Reason, "error", ev.Error)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			s.mu.Lock()
			s.current = nil
			s.shownImage = ""
			s.mu.Unlock()

			if err := s.ShowNoChannel(ctx); err != nil && !errors.Is(err, screen.ErrInactive) {
				s.log.Error("could not show the no-channel image", "error", err)
			}
		}()
		return
	}

	backoff := reloadBackoff * time.Duration(1<<(failures-1))
	if backoff > maxReloadBackoff {
		backoff = maxReloadBackoff
	}

	s.log.Warn("the channel stream ended unexpectedly; reloading",
		"channel", current.Number, "reason", ev.Reason, "error", ev.Error,
		"failures", failures, "retry_in", backoff)

	go func(ch ersatztv.Channel) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// Wait before retrying, so a channel that fails instantly cannot spin.
		s.clock.Sleep(backoff)

		s.mu.Lock()
		s.current = nil // force SelectChannel to actually reload
		s.mu.Unlock()

		if err := s.SelectChannel(ctx, ch); err != nil {
			if errors.Is(err, screen.ErrInactive) {
				return // switched to another mode while waiting to retry
			}
			s.log.Error("could not reload the channel after a stream failure",
				"channel", ch.Number, "error", err)
			if err := s.ShowNoChannel(ctx); err != nil && !errors.Is(err, screen.ErrInactive) {
				s.log.Error("could not show the no-channel image", "error", err)
			}
		}
	}(*current)
}

// noteFailure records a playback failure for a channel and returns how many
// have accumulated without a picture since.
//
// Shared by both recovery paths -- a stream that ends and one that silently
// stops advancing -- so a channel that cannot play is given up on however it
// fails, rather than each path getting its own unbounded budget.
func (s *Service) noteFailure(number string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reloadChannel != number || s.clock.Since(s.reloadLastAt) > reloadFailureReset {
		// A different channel, or this one after a long quiet spell.
		s.reloadChannel = number
		s.reloadFailures = 0
	}
	s.reloadFailures++
	s.reloadLastAt = s.clock.Now()
	return s.reloadFailures
}

// WatchPlayback reloads a channel whose playback has silently stopped.
//
// mpv can end up holding an audio device it prepared but never started. The
// picture freezes on the last frame, no property reports an error, and no
// end-file event arrives, so HandlePlayerEvent never runs and the television
// stays frozen until something else forces a load. This is the backstop: if the
// playback position stops advancing while nothing says it should have, reload.
//
// It deliberately reloads at once rather than backing off. A stall is not a
// failing stream -- the usual cause is the audio output, and rebuilding it is
// exactly the fix -- so waiting only prolongs a frozen screen. The shared
// failure budget still applies, so a channel that stalls forever is eventually
// left on the standby image instead of being reloaded forever.
func (s *Service) WatchPlayback(ctx context.Context) error {
	timeout := s.mpvCfg.StallTimeout.Duration
	if timeout <= 0 {
		s.log.Debug("playback stall detection is disabled")
		<-ctx.Done()
		return ctx.Err()
	}
	interval := s.mpvCfg.StallCheckInterval.Duration
	if interval <= 0 || interval >= timeout {
		interval = timeout / 4
	}

	startTimeout := s.mpvCfg.StallStartTimeout.Duration
	if startTimeout < timeout {
		startTimeout = timeout
	}

	var (
		lastPos     float64
		lastChannel string
		movedAt     = s.clock.Now()
	)

	for {
		timer := s.clock.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C():
		}

		s.mu.RLock()
		current := s.current
		started := s.started
		s.mu.RUnlock()

		// Nothing to stall: a static image has no playback position, and its
		// own event handler puts it back if it ends.
		if current == nil || s.player == nil || !s.player.Alive() {
			movedAt = s.clock.Now()
			lastChannel = ""
			continue
		}
		if current.Number != lastChannel {
			// A fresh channel starts its own clock, so a slow tune is not
			// counted against the previous one.
			lastChannel = current.Number
			lastPos = -1
			movedAt = s.clock.Now()
			continue
		}

		pos, state := s.playbackPosition(ctx)
		switch state {
		case mpv.PositionHalted:
			// Paused, buffering, or finished: the position is meant to be
			// still, so this is not a stall and the clock is reset.
			movedAt = s.clock.Now()
			continue
		case mpv.PositionUnknown:
			// Unreadable is not progress. During the observed freeze several
			// properties went unavailable while the picture sat still, so
			// treating this as healthy would miss the very case this exists
			// for. The timeout is long enough to absorb a brief gap at startup.
		case mpv.PositionKnown:
			if pos != lastPos {
				lastPos = pos
				movedAt = s.clock.Now()
				continue
			}
		}

		// A channel still waiting for its first picture is starting, not
		// stalled, and gets the longer allowance.
		limit := timeout
		if !started {
			limit = startTimeout
		}
		if s.clock.Since(movedAt) < limit {
			continue
		}

		stalled := s.clock.Since(movedAt).Round(time.Second)
		failures := s.noteFailure(current.Number)
		if failures > maxReloadFailures {
			s.log.Error("playback keeps stalling; showing the standby image",
				"channel", current.Number, "stalled_for", stalled, "failures", failures)
			s.mu.Lock()
			s.current = nil
			s.shownImage = ""
			s.mu.Unlock()
			if err := s.ShowNoChannel(ctx); err != nil && !errors.Is(err, screen.ErrInactive) {
				s.log.Error("could not show the no-channel image", "error", err)
			}
			movedAt = s.clock.Now()
			lastChannel = ""
			continue
		}

		s.log.Warn("playback has stopped advancing; reloading the channel",
			"channel", current.Number, "stalled_for", stalled,
			"position", pos, "failures", failures)

		ch := *current
		// Clearing current is what makes SelectChannel actually reload: asked
		// for the channel already playing it does nothing, which is why
		// re-selecting the same channel by hand did not clear the freeze.
		s.mu.Lock()
		s.current = nil
		s.mu.Unlock()

		if err := s.SelectChannel(ctx, ch); err != nil && !errors.Is(err, screen.ErrInactive) {
			s.log.Error("could not reload a stalled channel", "channel", ch.Number, "error", err)
		}
		lastPos = -1
		movedAt = s.clock.Now()
	}
}

// playbackPosition reads mpv's playback position.
func (s *Service) playbackPosition(ctx context.Context) (float64, mpv.PositionState) {
	ctx, cancel := context.WithTimeout(ctx, s.mpvCfg.CommandTimeout.Duration)
	defer cancel()
	pos, state := mpv.ProbePosition(ctx, s.player)
	if state == mpv.PositionUnknown {
		s.log.Debug("could not read the playback position")
	}
	return pos, state
}

// ChannelNumberInt returns a channel's number as an integer where possible,
// which the 7-segment display and the API find convenient.
func ChannelNumberInt(number string) (int, bool) {
	n, err := strconv.Atoi(number)
	return n, err == nil
}

func findByNumber(chs []ersatztv.Channel, number string) *ersatztv.Channel {
	for i := range chs {
		if chs[i].Number == number {
			return &chs[i]
		}
	}
	return nil
}

func channelsEqual(a, b []ersatztv.Channel) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Number != b[i].Number || a[i].Name != b[i].Name || a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

func channelLabels(chs []ersatztv.Channel) []string {
	out := make([]string, len(chs))
	for i, c := range chs {
		out[i] = c.Label()
	}
	return out
}

func minDuration(a, b time.Duration) time.Duration {
	if b <= 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}
