// Package hardware owns the session with the Arduino Nano: reading its reports,
// queueing commands to it, keeping the link alive, and re-establishing it when
// the USB cable is disturbed.
//
// It sits between serialport (bytes) and input (meaning). It decides *when* to
// talk to the Nano — heartbeats, time sync cadence, resync after reconnect — but
// never what an input event means; that is the application's job.
package hardware

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bradsheets/timeblaster/internal/protocol"
	"github.com/bradsheets/timeblaster/internal/serialport"
	"github.com/bradsheets/timeblaster/internal/system"
)

// Nano is the command interface the rest of the application uses to drive the
// hardware. Every method is non-blocking: commands are queued, and a command
// issued while the Nano is unplugged is dropped with a debug log rather than
// failing a caller that has better things to worry about.
type Nano interface {
	// SetTime synchronizes the Nano's clock.
	SetTime(t time.Time) error
	// SetAlarmActive tells the Nano whether an alarm is ringing.
	SetAlarmActive(active bool) error
	// SetAlarmPending tells the Nano whether an alarm is due within the day.
	SetAlarmPending(pending bool) error
	// AnswerShutdown replies to the Nano's shutdown request.
	AnswerShutdown(accepted bool, reason string) error
	// ShowText displays literal text instead of the clock.
	ShowText(text string) error
	// ShowClock returns the display to normal.
	ShowClock() error
	// SetDisplayOn lights or blanks the 7-segment display.
	SetDisplayOn(on bool) error
	// SetClock24h selects 12- or 24-hour time on the 7-segment display.
	SetClock24h(on bool) error
	// SetLED sets a named LED.
	SetLED(name string, on bool) error
	// Connected reports whether the Nano is currently reachable.
	Connected() bool
}

// Observer receives hardware reports. The input router implements it.
type Observer interface {
	// PotReport delivers a raw potentiometer reading.
	PotReport(index, raw int)
	// ButtonEdge delivers a debounced button edge.
	ButtonEdge(name string, down bool)
}

// ShutdownHook receives the Nano's request to shut the Timeblaster down.
//
// Separate from LifecycleHook so that adding it changed none of that interface's
// implementers. The hook decides; the link only carries the message.
type ShutdownHook interface {
	ShutdownRequested()
}

// LifecycleHook is called when the link comes up or goes down, so the
// application can resync state and update health.
type LifecycleHook interface {
	// LinkUp is called after a successful connection, before any resync.
	LinkUp(device string)
	// LinkDown is called when the connection is lost.
	LinkDown(reason error)
}

// Config tunes the link.
type Config struct {
	// TimeSyncInterval is how often the Pi pushes the current time. The Nano
	// free-runs its display between syncs, so a minute is plenty; sending the
	// time every second would be pure waste.
	TimeSyncInterval time.Duration
	// HeartbeatTimeout is how long without a PING before the link is considered
	// dead and reopened.
	HeartbeatTimeout time.Duration
	// ReconnectMin and ReconnectMax bound the reconnect backoff.
	ReconnectMin time.Duration
	ReconnectMax time.Duration
	// WriteQueueSize bounds buffered outbound messages.
	WriteQueueSize int
	// DisplayOn is applied to the display on every (re)connection.
	DisplayOn bool
	// Clock24h seeds the display's 12/24-hour mode, so the Nano is put into the
	// stored preference the first time it connects rather than after the user
	// next touches the setting.
	Clock24h bool
}

// DefaultConfig returns sensible link tuning.
func DefaultConfig() Config {
	return Config{
		TimeSyncInterval: time.Minute,
		HeartbeatTimeout: 8 * time.Second,
		ReconnectMin:     500 * time.Millisecond,
		ReconnectMax:     15 * time.Second,
		WriteQueueSize:   64,
		DisplayOn:        true,
	}
}

// Status describes the link for the health endpoint.
type Status struct {
	// Connected means the serial port is open. It does not mean the Nano is
	// answering -- see Live.
	Connected bool `json:"connected"`
	// Live means the Nano has actually spoken recently. This is the field worth
	// showing a user: a firmware that stops transmitting leaves Connected true
	// forever while the link is, in every way that matters, down.
	Live   bool   `json:"live"`
	Device string `json:"device,omitempty"`
	// Firmware is the version the Nano reports, from PING and HELLO. Empty
	// until it has said, and for firmware too old to say.
	Firmware        string    `json:"firmware,omitempty"`
	ConnectedAt     time.Time `json:"connected_at,omitzero"`
	LastMessageAt   time.Time `json:"last_message_at,omitzero"`
	Reconnects      int       `json:"reconnects"`
	MessagesRx      int64     `json:"messages_received"`
	MessagesTx      int64     `json:"messages_sent"`
	MalformedFrames int64     `json:"malformed_frames"`
	// FirmwareTxDropped is the Nano's own count of frames it could not write,
	// reported in every PING. Non-zero means its transmit path is discarding
	// messages, which is otherwise invisible from this side: a frame that was
	// never sent looks exactly like one that was never generated.
	FirmwareTxDropped int64 `json:"firmware_tx_dropped"`
	// FirmwareRxBytes and FirmwareRxOverflows are the Nano's counts of bytes
	// it has read from this side and of receive-buffer overflows its USB
	// stack reported. Firmware that predates them reports neither.
	FirmwareRxBytes     int64 `json:"firmware_rx_bytes"`
	FirmwareRxOverflows int64 `json:"firmware_rx_overflows"`
	// LastResetReason is why the Nano last started, from its HELLO: power-on,
	// crash, watchdog, or one of its own recoveries.
	LastResetReason string `json:"last_reset_reason,omitempty"`
	DroppedWrites   int64  `json:"dropped_writes"`
	LastError       string `json:"last_error,omitempty"`
	// Paused means the port has been deliberately released -- for a firmware
	// update -- and the link will not reconnect until it is resumed.
	Paused bool `json:"paused,omitempty"`
}

// Link is a supervised session with the Nano.
type Link struct {
	cfg    Config
	opener serialport.Opener
	clock  system.Clock
	log    *slog.Logger

	observer  Observer
	lifecycle LifecycleHook
	shutdown  ShutdownHook
	clockSync system.ClockSync

	// outbound carries queued messages to the writer. It is buffered; when full,
	// the oldest message is dropped rather than blocking a caller, because no
	// part of the application should stall waiting on a serial port.
	outbound chan protocol.Message
	seq      protocol.Sequencer

	mu     sync.RWMutex
	status Status
	// alarmActive, displayText and clock24h hold the state to restore after a
	// reconnect. The Nano keeps none of it across a replug.
	alarmActive  bool
	alarmPending bool
	displayText  string
	clock24h     bool

	connected atomic.Bool
	// sessionLive records whether the current session has heard anything from
	// the Nano. It gates the lifecycle notifications, so an open port that never
	// answers is not announced as a working link.
	sessionLive atomic.Bool
	// writeStarted is when the write now in progress began, in Unix
	// nanoseconds, or zero when none is. A write that never returns means the
	// Nano has stopped taking USB input; see writeStallTimeout.
	writeStarted atomic.Int64
	// recovery resets the Nano's USB connection when a write is stuck; nil
	// means there is no way to, and the session is only restarted. Guarded by
	// mu, as is lastRecovery, the last time it was used.
	recovery     RecoveryHook
	lastRecovery time.Time

	// mute tracks a run of sessions in which the Nano said nothing, to keep a
	// permanently wedged board from filling the journal. Run's goroutine owns it.
	mute muteState

	// txDroppedSeen marks the first drop count of a session as adopted rather
	// than reported, and lastTxDropLog rate-limits the rest. Both are guarded
	// by mu.
	txDroppedSeen bool
	lastTxDropLog time.Time

	// pauseMu guards the pause state. resume is non-nil exactly while paused,
	// and is closed to let Run reconnect. cancelSession ends the running
	// session, if there is one.
	pauseMu       sync.Mutex
	resume        chan struct{}
	cancelSession context.CancelFunc
}

// Deps are the link's collaborators.
type Deps struct {
	Opener    serialport.Opener
	Clock     system.Clock
	Logger    *slog.Logger
	Observer  Observer
	Lifecycle LifecycleHook
	// Shutdown receives the big red button's shutdown request. Nil refuses
	// every request, so a Timeblaster wired without it can never power off from
	// the button by accident.
	Shutdown ShutdownHook
	// ClockSync reports whether the system clock is trustworthy yet. Nil trusts
	// it unconditionally.
	ClockSync system.ClockSync
	// Recovery resets the Nano's USB connection when writes to it are stuck.
	// Nil restarts the session only.
	Recovery RecoveryHook
}

// RecoveryHook resets the Nano's USB connection: the equivalent of unplugging
// it and plugging it back in, which is what clears a Nano that has stopped
// taking input over USB while still sending.
type RecoveryHook interface {
	ResetNano(ctx context.Context) error
}

// writeStallTimeout is how long one write to the Nano may take before the
// link counts it as stuck. A frame is tens of bytes; a healthy write returns
// in microseconds.
const writeStallTimeout = 5 * time.Second

// recoveryInterval is the least time between USB resets, so a Nano that
// cannot be cleared is not reset in a tight loop.
const recoveryInterval = 2 * time.Minute

// errWriteStalled ends a session whose writes to the Nano are stuck.
var errWriteStalled = errors.New("hardware: a write to the Nano has not finished; the Nano has stopped taking input")

// NewLink builds a link. Call Run to start the connect/reconnect loop.
func NewLink(cfg Config, d Deps) *Link {
	if cfg.WriteQueueSize <= 0 {
		cfg.WriteQueueSize = 64
	}
	if cfg.ReconnectMin <= 0 {
		cfg.ReconnectMin = 500 * time.Millisecond
	}
	if cfg.ReconnectMax < cfg.ReconnectMin {
		cfg.ReconnectMax = 15 * time.Second
	}
	return &Link{
		cfg:       cfg,
		opener:    d.Opener,
		clock:     d.Clock,
		log:       d.Logger,
		observer:  d.Observer,
		lifecycle: d.Lifecycle,
		shutdown:  d.Shutdown,
		recovery:  d.Recovery,
		clockSync: d.ClockSync,
		clock24h:  cfg.Clock24h,
		outbound:  make(chan protocol.Message, cfg.WriteQueueSize),
	}
}

// SetObserver installs the input observer after construction.
func (l *Link) SetObserver(o Observer) {
	l.mu.Lock()
	l.observer = o
	l.mu.Unlock()
}

// SetRecovery installs the USB recovery hook after construction.
func (l *Link) SetRecovery(h RecoveryHook) {
	l.mu.Lock()
	l.recovery = h
	l.mu.Unlock()
}

// SetShutdown installs the shutdown hook after construction.
func (l *Link) SetShutdown(h ShutdownHook) {
	l.mu.Lock()
	l.shutdown = h
	l.mu.Unlock()
}

// SetLifecycle installs the lifecycle hook after construction.
func (l *Link) SetLifecycle(h LifecycleHook) {
	l.mu.Lock()
	l.lifecycle = h
	l.mu.Unlock()
}

// Connected reports whether the serial port is open.
func (l *Link) Connected() bool { return l.connected.Load() }

// Live reports whether the Nano has sent anything within the heartbeat window.
func (l *Link) Live() bool {
	l.mu.RLock()
	last := l.status.LastMessageAt
	l.mu.RUnlock()
	return l.liveAt(last)
}

// liveAt is the shared rule, so Live and Status cannot drift apart.
func (l *Link) liveAt(last time.Time) bool {
	if !l.connected.Load() || last.IsZero() {
		return false
	}
	if l.cfg.HeartbeatTimeout <= 0 {
		return true
	}
	return l.clock.Since(last) <= l.cfg.HeartbeatTimeout
}

// mute tracking. Only Run's goroutine touches these, so they need no lock.
//
// muteStreak counts consecutive sessions in which the Nano said nothing at all.
type muteState struct {
	streak  int
	since   time.Time
	lastLog time.Time
}

// Status returns a snapshot for the health endpoint.
func (l *Link) Status() Status {
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.status
	s.Connected = l.connected.Load()
	s.Live = l.liveAt(s.LastMessageAt)
	return s
}

// Run maintains the connection until the context is canceled.
//
// It always returns ctx.Err(). A Nano that never appears is a degraded
// Timeblaster — no knobs, no display — but alarms, the web UI and television
// playback all keep working, so this must never take the daemon down.
func (l *Link) Run(ctx context.Context) error {
	backoff := l.cfg.ReconnectMin
	l.log.Info("hardware link starting", "looking_in", l.opener.Describe(),
		"time_sync_interval", l.cfg.TimeSyncInterval, "heartbeat_timeout", l.cfg.HeartbeatTimeout)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if resume := l.pausedUntil(); resume != nil {
			select {
			case <-resume:
				l.log.Info("hardware link resumed")
				backoff = l.cfg.ReconnectMin
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		transport, device, err := l.opener.Open(ctx)
		if err != nil {
			l.recordError(err)
			if errors.Is(err, serialport.ErrNoDevice) {
				// Expected while the Nano is unplugged or still enumerating.
				l.log.Debug("no Nano present; will retry", "error", err, "retry_in", backoff)
			} else {
				l.log.Warn("could not open the Nano serial port", "error", err, "retry_in", backoff)
			}
			if !l.sleep(ctx, backoff) {
				return ctx.Err()
			}
			backoff = nextBackoff(backoff, l.cfg.ReconnectMax)
			continue
		}

		if l.mute.streak > muteLogAttempts {
			l.log.Debug("Nano serial port reopened", "device", device)
		} else {
			l.log.Info("Nano connected", "device", device)
		}
		backoff = l.cfg.ReconnectMin

		err = l.session(ctx, transport, device)
		_ = transport.Close()

		l.connected.Store(false)
		l.mu.Lock()
		l.status.Reconnects++
		l.mu.Unlock()

		live := l.sessionLive.Load()

		if ctx.Err() != nil {
			if live {
				l.notifyDown(ctx.Err())
			}
			return ctx.Err()
		}
		if l.pausedUntil() != nil {
			// Released on purpose. Not an error, and nothing to back off from.
			if live {
				l.notifyDown(ErrPaused)
			}
			l.log.Info("hardware link paused; serial port released", "device", device)
			continue
		}
		l.recordError(err)
		// A session that never produced a byte never came up, so there is no
		// "down" to report: the link has simply stayed broken.
		if live {
			l.notifyDown(err)
		}
		l.logDisconnect(device, err, backoff, live)

		if !l.sleep(ctx, backoff) {
			return ctx.Err()
		}
		backoff = nextBackoff(backoff, l.cfg.ReconnectMax)
	}
}

// ErrPaused ends a session that Pause asked to release the port. LinkDown
// receives it, so a deliberate pause can be told apart from a lost Nano.
var ErrPaused = errors.New("hardware: link paused")

// pausedUntil returns the channel Resume will close, or nil when not paused.
func (l *Link) pausedUntil() chan struct{} {
	l.pauseMu.Lock()
	defer l.pauseMu.Unlock()
	return l.resume
}

// Pause closes the serial port and keeps it closed until Resume, so another
// program -- dfu-util, flashing new firmware -- can have the Nano to itself.
// It returns once the port is closed, or with ctx's error if that takes too
// long. Pausing an already-paused link is harmless.
func (l *Link) Pause(ctx context.Context) error {
	l.pauseMu.Lock()
	if l.resume == nil {
		l.resume = make(chan struct{})
	}
	cancel := l.cancelSession
	l.pauseMu.Unlock()
	l.mu.Lock()
	l.status.Paused = true
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Real time, not the link's clock: this waits on goroutines, not on the
	// passage of time the link schedules by.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for l.connected.Load() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("hardware: the serial port was not released: %w", ctx.Err())
		case <-tick.C:
		}
	}
	return nil
}

// Resume lets the link reconnect after Pause. Resuming a running link is
// harmless.
func (l *Link) Resume() {
	l.pauseMu.Lock()
	if l.resume != nil {
		close(l.resume)
		l.resume = nil
	}
	l.pauseMu.Unlock()
	l.mu.Lock()
	l.status.Paused = false
	l.mu.Unlock()
}

// session runs one connected session, returning when it ends.
func (l *Link) session(ctx context.Context, t serialport.Transport, device string) error {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// A pause that landed while the port was being opened must not be missed:
	// Pause only cancels a session it can see.
	l.pauseMu.Lock()
	if l.resume != nil {
		l.pauseMu.Unlock()
		return ErrPaused
	}
	l.cancelSession = cancel
	l.pauseMu.Unlock()
	defer func() {
		l.pauseMu.Lock()
		l.cancelSession = nil
		l.pauseMu.Unlock()
	}()

	now := l.clock.Now()
	l.mu.Lock()
	l.status.Device = device
	l.status.ConnectedAt = now
	// Whatever is on the other end reports its own version. Keeping the last
	// one would show the old version through a firmware update, or another
	// board's after a swap.
	l.status.Firmware = ""
	// LastMessageAt is deliberately NOT stamped here. Opening the port proves
	// nothing about the Nano: a wedged board still enumerates and still accepts
	// an open, so stamping it made "has never said a word" look identical to
	// "answered a moment ago".
	l.status.LastMessageAt = time.Time{}
	l.status.LastError = ""
	// A fresh session adopts whatever count the Nano reports first.
	l.txDroppedSeen = false
	l.mu.Unlock()
	l.connected.Store(true)

	// Drain anything queued while disconnected: those commands describe a state
	// that may no longer be current, and resync below sends the truth anyway.
	l.drainQueue()
	// Resync must happen now regardless: it is what puts the time on the
	// seven-segment display, and that has to work whether or not the Nano
	// answers.
	l.Resync()
	// LinkUp is deliberately NOT sent here. An open port is not a working link,
	// and announcing one per reconnect made a wedged Nano generate a LinkUp /
	// LinkDown pair every 8.5 seconds -- six journal lines and two full snapshot
	// refetches in every connected phone, forever. It is sent below, the moment
	// the Nano actually says something.
	l.sessionLive.Store(false)

	var wg sync.WaitGroup
	readErr := make(chan error, 1)
	lastRx := make(chan time.Time, 64)

	wg.Add(1)
	go func() {
		defer wg.Done()
		readErr <- l.readLoop(sessionCtx, t, lastRx)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		l.writeLoop(sessionCtx, t)
	}()

	err := l.supervise(sessionCtx, readErr, lastRx, device)
	cancel()
	if errors.Is(err, errWriteStalled) {
		l.recoverStuckNano()
	}
	// Closing the transport is what unblocks a reader parked in Read.
	_ = t.Close()
	// A writer stuck inside the kernel's write may not come back even then --
	// that is the very fault a stall is -- so it is waited for only briefly.
	// The USB reset above normally frees it; if not, it is left behind rather
	// than allowed to hang the reconnect, and so the Nano, forever.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		l.log.Warn("a write to the Nano is still stuck after closing the port; reconnecting without it")
	}
	return err
}

// recoverStuckNano resets the Nano's USB connection after a stuck write, at
// most once per recoveryInterval.
func (l *Link) recoverStuckNano() {
	l.mu.Lock()
	hook := l.recovery
	recent := !l.lastRecovery.IsZero() && l.clock.Since(l.lastRecovery) < recoveryInterval
	if hook != nil && !recent {
		l.lastRecovery = l.clock.Now()
	}
	l.mu.Unlock()
	switch {
	case hook == nil:
		l.log.Error("the Nano has stopped taking input and cannot be reset from here; reconnecting")
		return
	case recent:
		l.log.Error("the Nano has stopped taking input again; reconnecting, and resetting it again later")
		return
	}
	l.log.Error("the Nano has stopped taking input; resetting its USB connection")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := hook.ResetNano(ctx); err != nil {
		l.log.Error("could not reset the Nano's USB connection", "error", err)
	}
}

// How loudly to report a Nano that opens but never speaks.
//
// A wedged board still enumerates, so the reconnect loop keeps succeeding and
// failing every heartbeat window. Logged in full that is six lines per cycle:
// one real incident produced 39478 journal lines overnight and said nothing the
// first three had not. After a few attempts the per-cycle lines drop to Debug
// and a periodic summary carries the diagnosis instead.
const (
	muteLogAttempts     = 3
	muteSummaryInterval = 5 * time.Minute
)

// supervise drives time sync and heartbeat checking for one session.
func (l *Link) supervise(ctx context.Context, readErr <-chan error, lastRx <-chan time.Time, device string) error {
	// Start on the short re-check when the clock is not trustworthy yet.
	// Scheduling the first tick a whole TimeSyncInterval out would leave the
	// Nano animating for the full minute even though NTP typically lands after
	// about thirty seconds.
	firstTick := l.cfg.TimeSyncInterval
	if !l.clockReady() {
		firstTick = clockWaitPoll
	}
	syncTimer := l.clock.NewTimer(firstTick)
	// Tracks whether the "waiting for the clock" notice has been logged, so a
	// two-second poll does not fill the journal.
	waitingLogged := false
	defer syncTimer.Stop()

	// The heartbeat is checked on its own cadence rather than with a per-message
	// timer reset, so a burst of potentiometer reports cannot mask a Nano that
	// has stopped sending PINGs.
	checkInterval := l.cfg.HeartbeatTimeout / 2
	if checkInterval <= 0 {
		checkInterval = time.Second
	}
	beatTimer := l.clock.NewTimer(checkInterval)
	defer beatTimer.Stop()

	last := l.clock.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case err := <-readErr:
			if err == nil {
				return errors.New("hardware: the Nano closed the connection")
			}
			return err

		case t := <-lastRx:
			last = t
			// The first word from the Nano is what makes this a live link.
			if !l.sessionLive.Swap(true) {
				l.notifyUp(device)
			}

		case <-syncTimer.C():
			if !l.clockReady() {
				// The Nano keeps its loading animation running until the first
				// TIME arrives, so withholding it is what keeps yesterday's
				// time off the display. Poll briskly rather than at the normal
				// interval, so the clock appears promptly once NTP lands
				// instead of up to a minute later.
				if !waitingLogged {
					l.log.Info("holding the clock display until the system clock is synchronized")
					waitingLogged = true
				}
				syncTimer.Reset(clockWaitPoll)
				break
			}
			if waitingLogged {
				l.log.Info("system clock synchronized; sending the time to the Nano",
					"now", l.clock.Now().Format(time.RFC3339))
				waitingLogged = false
			}
			if err := l.SetTime(l.clock.Now()); err != nil {
				l.log.Debug("periodic time sync could not be queued", "error", err)
			}
			syncTimer.Reset(l.cfg.TimeSyncInterval)

		case <-beatTimer.C():
			if started := l.writeStarted.Load(); started != 0 &&
				l.clock.Since(time.Unix(0, started)) > writeStallTimeout {
				return errWriteStalled
			}
			if l.cfg.HeartbeatTimeout > 0 && l.clock.Since(last) > l.cfg.HeartbeatTimeout {
				return fmt.Errorf("hardware: no message from the Nano for %s",
					l.clock.Since(last).Round(time.Second))
			}
			beatTimer.Reset(checkInterval)
		}
	}
}

// readLoop parses inbound frames until the transport fails.
func (l *Link) readLoop(ctx context.Context, t serialport.Transport, lastRx chan<- time.Time) error {
	scanner := serialport.NewScanner(t)
	// Malformed frames are logged at most this often, so a peer speaking the
	// wrong protocol cannot fill the journal.
	const malformedLogInterval = 5 * time.Second
	lastMalformedLog := time.Time{}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := l.clock.Now()

		msg, err := scanner.Message()
		if err != nil {
			l.mu.Lock()
			l.status.MalformedFrames++
			count := l.status.MalformedFrames
			l.mu.Unlock()
			if now.Sub(lastMalformedLog) > malformedLogInterval {
				lastMalformedLog = now
				l.log.Warn("discarding a malformed frame from the Nano",
					"error", err, "total_malformed", count, "frame", string(scanner.Bytes()))
			}
			continue
		}

		l.mu.Lock()
		l.status.MessagesRx++
		l.status.LastMessageAt = now
		l.mu.Unlock()

		select {
		case lastRx <- now:
		default: // the supervisor is behind; its own clock check still covers us
		}

		l.dispatch(msg)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("hardware: reading from the Nano: %w", err)
	}
	return nil
}

// dispatch routes one decoded message.
func (l *Link) dispatch(msg protocol.Message) {
	l.mu.RLock()
	obs := l.observer
	l.mu.RUnlock()

	switch msg.Type {
	case protocol.TypePing:
		// Answering keeps the Nano's own liveness check satisfied.
		l.enqueue(protocol.Pong(l.seq.Next()), false)
		// Newer firmware reports how many frames it has had to discard. Older
		// firmware sends uptime alone, so a missing argument is not an error.
		if dropped, err := msg.Int64Arg(1); err == nil {
			l.noteDroppedFrames(dropped)
		}
		// And its version, which HELLO also carries but is easily missed: the
		// Nano sends it once at boot, usually before this port is open.
		if version := msg.Arg(2); version != "" {
			l.mu.Lock()
			l.status.Firmware = version
			l.mu.Unlock()
		}
		// And its receive counts, from firmware new enough to send them.
		if rxBytes, err := msg.Int64Arg(3); err == nil {
			overflows, _ := msg.Int64Arg(4)
			l.noteReceiveCounts(rxBytes, overflows)
		}

	case protocol.TypeHello:
		firmware, hardware, reason := msg.Arg(0), msg.Arg(1), msg.Arg(2)
		l.mu.Lock()
		l.status.Firmware = firmware
		if reason != "" {
			l.status.LastResetReason = reason
		}
		l.mu.Unlock()
		switch reason {
		case "rx-recovery", "tx-recovery", "crash", "watchdog", "brownout":
			l.log.Warn("Nano announced itself after restarting", "reason", reason,
				"firmware", firmware, "hardware", hardware)
		default:
			l.log.Info("Nano announced itself", "firmware", firmware, "hardware", hardware, "reason", reason)
		}
		// A HELLO means the Nano rebooted and has forgotten everything.
		l.Resync()

	case protocol.TypePot:
		report, err := protocol.ParsePot(msg)
		if err != nil {
			l.log.Debug("ignoring a malformed potentiometer report", "error", err)
			return
		}
		if obs != nil {
			obs.PotReport(report.Index, report.Raw)
		}

	case protocol.TypeButton:
		report, err := protocol.ParseButton(msg)
		if err != nil {
			l.log.Debug("ignoring a malformed button report", "error", err)
			return
		}
		if obs != nil {
			obs.ButtonEdge(report.Name, report.Down)
		}

	case protocol.TypeLog:
		// Firmware diagnostics are surfaced but kept out of the way.
		l.log.Debug("nano log", "level", msg.Arg(0), "message", msg.Arg(1))

	case protocol.TypeAck:
		l.log.Debug("nano acknowledged a command", "seq", msg.Arg(0))

	case protocol.TypeNak:
		l.log.Warn("the Nano rejected a command", "seq", msg.Arg(0), "reason", msg.Arg(1))

	case protocol.TypeShutdown:
		if msg.Arg(0) != protocol.ShutdownRequest {
			l.log.Debug("ignoring an unexpected shutdown message from the Nano", "args", msg.Args)
			return
		}
		l.mu.RLock()
		hook := l.shutdown
		l.mu.RUnlock()
		if hook == nil {
			// No one to decide, so the answer is no. The Nano returns to normal.
			l.log.Warn("shutdown requested from the button, but nothing handles it; refusing")
			_ = l.AnswerShutdown(false, "not supported")
			return
		}
		hook.ShutdownRequested()

	default:
		l.log.Debug("ignoring an unknown message type from the Nano", "type", msg.Type)
	}
}

// writeLoop drains the outbound queue.
func (l *Link) writeLoop(ctx context.Context, t serialport.Transport) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-l.outbound:
			l.writeStarted.Store(l.clock.Now().UnixNano())
			_, err := t.Write(protocol.Encode(msg))
			l.writeStarted.Store(0)
			if err != nil {
				// The read loop will notice the same failure and end the session;
				// there is no need to escalate from here.
				l.log.Debug("write to the Nano failed", "type", msg.Type, "error", err)
				return
			}
			l.mu.Lock()
			l.status.MessagesTx++
			l.mu.Unlock()
			l.log.Debug("sent to the Nano", "message", msg.String())
		}
	}
}

// enqueue queues a message. critical messages displace an older queued message
// when the queue is full; non-critical ones are simply dropped.
func (l *Link) enqueue(msg protocol.Message, critical bool) error {
	if !l.connected.Load() {
		l.log.Debug("dropping a command because the Nano is not connected", "type", msg.Type)
		return ErrNotConnected
	}
	select {
	case l.outbound <- msg:
		return nil
	default:
	}

	l.mu.Lock()
	l.status.DroppedWrites++
	l.mu.Unlock()

	if !critical {
		l.log.Debug("outbound queue is full; dropping a command", "type", msg.Type)
		return ErrQueueFull
	}
	// Make room by discarding the oldest queued message. An alarm state change
	// must reach the Nano even if the queue is backed up with display updates.
	select {
	case <-l.outbound:
	default:
	}
	select {
	case l.outbound <- msg:
		l.log.Warn("outbound queue was full; dropped an older command to make room", "type", msg.Type)
		return nil
	default:
		return ErrQueueFull
	}
}

func (l *Link) drainQueue() {
	for {
		select {
		case <-l.outbound:
		default:
			return
		}
	}
}

// Errors returned by command methods.
var (
	// ErrNotConnected means the Nano is unplugged. Callers should treat it as
	// informational: the state will be resent on reconnect.
	ErrNotConnected = errors.New("hardware: the Nano is not connected")
	// ErrQueueFull means the outbound queue is saturated.
	ErrQueueFull = errors.New("hardware: outbound queue is full")
)

// Resync pushes the full authoritative state to the Nano.
//
// It runs on every connection and on every HELLO, which is what makes the
// unplug/replug path work without anyone having to think about it: the Nano
// comes back knowing nothing, and a moment later it knows the time, the alarm
// state, whether the display is lit, and what to display.
// clockWaitPoll is how often the link rechecks an unsynchronized clock. NTP
// typically lands about half a minute after boot, and two seconds keeps the
// delay between that and the display updating imperceptible.
const clockWaitPoll = 2 * time.Second

// clockReady reports whether the system clock is worth sending to the Nano.
func (l *Link) clockReady() bool {
	if l.clockSync == nil {
		return true
	}
	return l.clockSync.Synced()
}

func (l *Link) Resync() {
	l.mu.RLock()
	alarmActive, text, displayOn := l.alarmActive, l.displayText, l.cfg.DisplayOn
	clock24h, alarmPending := l.clock24h, l.alarmPending
	l.mu.RUnlock()

	// Only if the Pi knows what time it is. Sending an unsynchronized clock
	// would replace the Nano's loading animation with yesterday's time.
	if l.clockReady() {
		_ = l.SetTime(l.clock.Now())
	}
	_ = l.SetDisplayOn(displayOn)
	_ = l.SetClock24h(clock24h)
	_ = l.SetAlarmActive(alarmActive)
	_ = l.SetLED(protocol.LEDAlarm, alarmActive)
	// Forced rather than compared: the Nano forgot everything, so the cached
	// value here no longer describes what is on the display.
	l.mu.Lock()
	l.alarmPending = !alarmPending
	l.mu.Unlock()
	_ = l.SetAlarmPending(alarmPending)
	if text != "" {
		_ = l.ShowText(text)
	} else {
		_ = l.ShowClock()
	}
	l.log.Debug("resynchronized Nano state",
		"alarm_active", alarmActive, "display_on", displayOn, "display_text", text)
}

// SetTime synchronizes the Nano's clock.
func (l *Link) SetTime(t time.Time) error {
	return l.enqueue(protocol.Time(l.seq.Next(), t), true)
}

// AnswerShutdown replies to the Nano's shutdown request.
//
// Critical: the Nano is holding the loading animation until it hears back, and
// gives up after a few seconds. A queue too full to carry the answer would turn
// an accepted shutdown into one the display says was abandoned.
func (l *Link) AnswerShutdown(accepted bool, reason string) error {
	return l.enqueue(protocol.ShutdownAnswer(l.seq.Next(), accepted, reason), true)
}

// SetAlarmPending tells the Nano whether an alarm is due within the day.
//
// Not critical, unlike SetAlarmActive: a dot that is one minute late is a
// cosmetic lag, while a ringing alarm that still looks dismissed is not, and
// only one of those is worth pushing past a full queue.
func (l *Link) SetAlarmPending(pending bool) error {
	l.mu.Lock()
	if l.alarmPending == pending {
		l.mu.Unlock()
		return nil // nothing changed; do not spend a queue slot
	}
	l.alarmPending = pending
	l.mu.Unlock()
	return l.enqueue(protocol.AlarmPending(l.seq.Next(), pending), false)
}

// SetAlarmActive tells the Nano whether an alarm is ringing.
func (l *Link) SetAlarmActive(active bool) error {
	l.mu.Lock()
	l.alarmActive = active
	l.mu.Unlock()
	// Critical: the display and LEDs must reflect a dismissed alarm even under
	// queue pressure, or the Timeblaster looks like it is still going off.
	return l.enqueue(protocol.AlarmActive(l.seq.Next(), active), true)
}

// ShowText displays literal text instead of the clock.
func (l *Link) ShowText(text string) error {
	l.mu.Lock()
	l.displayText = text
	l.mu.Unlock()
	return l.enqueue(protocol.DisplayText(l.seq.Next(), text), true)
}

// SetClock24h selects 12- or 24-hour time on the 7-segment display.
//
// The Nano forgets this when it is unplugged, so the value is kept here and
// re-sent by Resync on every reconnect.
func (l *Link) SetClock24h(on bool) error {
	l.mu.Lock()
	l.clock24h = on
	l.mu.Unlock()
	return l.enqueue(protocol.ConfigClock24h(l.seq.Next(), on), true)
}

// ShowClock returns the display to normal.
func (l *Link) ShowClock() error {
	l.mu.Lock()
	l.displayText = ""
	l.mu.Unlock()
	return l.enqueue(protocol.DisplayClock(l.seq.Next()), true)
}

// SetDisplayOn lights or blanks the 7-segment display.
//
// The wire format keeps a 0-100 brightness field so that a board with ~OE wired
// would need no protocol change, but this hardware can only honor the two
// ends of it: the firmware blanks the display at 0 and lights it otherwise.
func (l *Link) SetDisplayOn(on bool) error {
	l.mu.Lock()
	l.cfg.DisplayOn = on
	l.mu.Unlock()

	level := 0
	if on {
		level = 100
	}
	return l.enqueue(protocol.DisplayBrightness(l.seq.Next(), level), false)
}

// SetLED sets a named LED.
func (l *Link) SetLED(name string, on bool) error {
	return l.enqueue(protocol.LED(l.seq.Next(), name, on), false)
}

func (l *Link) recordError(err error) {
	if err == nil {
		return
	}
	l.mu.Lock()
	l.status.LastError = err.Error()
	l.mu.Unlock()
}

// How often a growing drop count may be reported. The Nano pings every two
// seconds, so an unrate-limited warning would be thirty lines a minute.
const txDropLogInterval = time.Minute

// noteDroppedFrames records the Nano's own count of frames it could not send.
//
// Only growth during an established session is worth a word. The first count of
// a session is almost always non-zero and almost always benign: the Nano pings
// into the void whenever nothing has the port open, which is every moment
// between it powering up and the daemon connecting, and every service restart.
// Reporting that as a fault cried wolf on every boot.
func (l *Link) noteDroppedFrames(dropped int64) {
	l.mu.Lock()
	defer l.mu.Unlock()

	previous := l.status.FirmwareTxDropped
	l.status.FirmwareTxDropped = dropped

	// First report of this session: adopt it as the baseline. The same applies
	// when the count goes backwards, which means the Nano restarted and began
	// counting again rather than anything going wrong.
	if !l.txDroppedSeen || dropped < previous {
		l.txDroppedSeen = true
		return
	}
	if dropped == previous {
		return
	}

	// Growing while we are listening: the firmware is generating frames it
	// cannot get out, which is the symptom worth chasing.
	if l.clock.Since(l.lastTxDropLog) < txDropLogInterval {
		return
	}
	l.lastTxDropLog = l.clock.Now()
	l.log.Warn("the Nano is discarding frames it cannot transmit",
		"total", dropped, "since_last_report", dropped-previous)
}

// noteReceiveCounts records the Nano's receive counts and reports a receive
// overflow, the first suspect for the receive path dying as it did in Dec 2026.
func (l *Link) noteReceiveCounts(rxBytes, overflows int64) {
	l.mu.Lock()
	previous := l.status.FirmwareRxOverflows
	l.status.FirmwareRxBytes = rxBytes
	l.status.FirmwareRxOverflows = overflows
	l.mu.Unlock()
	// A count lower than before is a Nano that restarted and began again.
	if overflows > previous && previous >= 0 {
		l.log.Warn("the Nano's USB receive buffer overflowed", "total", overflows, "new", overflows-previous)
	}
}

// logDisconnect reports a lost session at a volume that suits how long the
// Nano has been failing the same way.
func (l *Link) logDisconnect(device string, err error, backoff time.Duration, live bool) {
	if live {
		// A link that was working and then dropped is a genuine event every
		// time, so this is always worth a line.
		l.mute = muteState{}
		l.log.Warn("Nano disconnected", "device", device, "error", err, "reconnect_in", backoff)
		return
	}

	now := l.clock.Now()
	if l.mute.streak == 0 {
		l.mute.since = now
		l.mute.lastLog = now
	}
	l.mute.streak++

	if l.mute.streak <= muteLogAttempts {
		l.log.Warn("Nano disconnected without ever answering",
			"device", device, "error", err, "reconnect_in", backoff, "attempt", l.mute.streak)
		return
	}

	l.log.Debug("Nano still not answering", "device", device, "error", err,
		"attempt", l.mute.streak)

	if l.clock.Since(l.mute.lastLog) >= muteSummaryInterval {
		l.mute.lastLog = now
		// The actionable diagnosis, stated once per interval rather than per
		// cycle. A board in this state does not recover on its own: reopening
		// the port does not reset it, so it needs power cycling or a reflash.
		l.log.Warn("the Nano has not answered once since it was first opened; it is probably wedged and needs a physical reset",
			"device", device, "silent_for", l.clock.Since(l.mute.since).Round(time.Second),
			"attempts", l.mute.streak, "last_error", err)
	}
}

func (l *Link) notifyUp(device string) {
	l.mu.RLock()
	h := l.lifecycle
	l.mu.RUnlock()
	if h != nil {
		h.LinkUp(device)
	}
}

func (l *Link) notifyDown(err error) {
	l.mu.RLock()
	h := l.lifecycle
	l.mu.RUnlock()
	if h != nil {
		h.LinkDown(err)
	}
}

func (l *Link) sleep(ctx context.Context, d time.Duration) bool {
	t := l.clock.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C():
		return true
	}
}

func nextBackoff(current, max time.Duration) time.Duration {
	next := current * 2
	if next > max {
		return max
	}
	return next
}

var _ Nano = (*Link)(nil)
