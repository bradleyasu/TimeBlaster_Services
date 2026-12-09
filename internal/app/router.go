package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bradsheets/timeblaster/internal/alarm"
	"github.com/bradsheets/timeblaster/internal/config"
	"github.com/bradsheets/timeblaster/internal/ersatztv"
	"github.com/bradsheets/timeblaster/internal/hardware"
	"github.com/bradsheets/timeblaster/internal/input"
	"github.com/bradsheets/timeblaster/internal/protocol"
	"github.com/bradsheets/timeblaster/internal/state"
	"github.com/bradsheets/timeblaster/internal/storage"
	"github.com/bradsheets/timeblaster/internal/wifi"
)

// This file holds every cross-subsystem policy decision in the device. It is
// deliberately the only place where "a knob moved" becomes "change the channel"
// and "a button was pressed" becomes "stop the alarm", so the behavior of the
// physical hardware can be read end to end without chasing callbacks.

// --- physical input ----------------------------------------------------------

// OnChannelSelect handles movement of the channel potentiometer.
//
// The knob is an absolute-position control: its physical position, divided into
// as many bands as there are channels, *is* the current channel. A band of -1
// means the knob is somewhere with no channel behind it, and the television
// shows the standby image.
//
// What a band means belongs to the current mode: an ErsatzTV channel in TV
// mode, an ambience folder in ambience mode.
func (a *App) OnChannelSelect(ev input.ChannelSelect) {
	a.noteActivity()
	a.requestBand(ev.Band)
}

// OnVolumeChange handles movement of the alarm-volume potentiometer.
//
// Physical=true marks the knob as authoritative, which is what stops any
// software-set value from surviving past the next time someone touches it.
func (a *App) OnVolumeChange(ev input.VolumeChange) {
	// Show the level on the seven-segment display while the knob is moving, the
	// way a stereo does, then let it fall back to the clock. Only for a physical
	// turn: a change from the companion app would otherwise flash the clock at
	// someone who is not standing in front of it.
	//
	// Each turn re-claims the display and restarts the timer, so a slow sweep
	// tracks the knob and the clock returns once it stops.
	if ev.Physical {
		a.noteActivity()
		a.flashNanoText(nanoVolumeText(ev.Percent), a.cfg.General.VolumeBanner.Duration)
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := a.audio.SetAlarmVolume(ctx, ev.Percent, ev.Physical); err != nil {
			a.log.Warn("could not apply the alarm volume", "percent", ev.Percent, "error", err)
			return
		}
		// Recorded for diagnostics only. It is deliberately never replayed at
		// startup: the knob's physical position is the truth, and restoring a
		// stale value would fight it.
		if err := storage.SetInt(a.store, storage.KeyLastKnownVolume, ev.Percent); err != nil {
			a.log.Debug("could not record the last known volume", "error", err)
		}
		a.publish(state.NewEvent(state.EventVolumeChanged, map[string]any{
			"percent":            ev.Percent,
			"knob_authoritative": ev.Physical,
		}))
	}()
}

// OnAudioOutputSelect handles the audio knob: a two-position switch between
// the television's HDMI sound and the USB speaker. It does exactly what the
// companion app's switch does, and like the other knobs it is authoritative --
// the app's choice holds only until the knob next moves.
func (a *App) OnAudioOutputSelect(ev input.AudioOutputSelect) {
	a.noteActivity()
	output := config.TVAudioHDMI
	if ev.Band == 1 {
		output = config.TVAudioSpeaker
	}
	// Off the input path: switching reloads the picture, which takes a moment.
	a.knobWork.Add(1)
	go func() {
		defer a.knobWork.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		changed, err := a.setTVAudioOutput(ctx, output)
		if err != nil {
			a.log.Warn("could not switch the television's audio from the knob", "output", output, "error", err)
			return
		}
		// Only for a real change: the knob re-reports its position after every
		// reconnect, and flashing the display then would be noise.
		if changed {
			a.flashNanoText(nanoAudioText(output), a.cfg.General.VolumeBanner.Duration)
			a.publish(state.NewEvent(state.EventSettingsChanged, a.Settings()))
		}
	}()
}

// nanoAudioText names an audio output on the seven-segment display.
//
// The speaker is "Int", for internal: to someone holding the clock it is the
// clock's own speaker, and that it hangs off USB inside is nobody's business.
func nanoAudioText(output string) string {
	if output == config.TVAudioSpeaker {
		return "Int"
	}
	return "HdMi"
}

// OnButton handles the two physical buttons.
func (a *App) OnButton(ev input.ButtonEvent) {
	a.noteActivity()
	switch ev.Name {
	case protocol.ButtonAlarmOff:
		a.handleAlarmOffButton(ev)
	case protocol.ButtonWiFi:
		a.handleWiFiButton(ev)
	default:
		a.log.Debug("press of an unrecognized button", "button", ev.Name, "action", ev.Action.String())
	}
}

// handleAlarmOffButton implements the big red button.
//
// Its one job is dismissing a ringing alarm. When nothing is ringing a press
// does nothing at all — deliberately, so the button never acquires a second
// meaning that could surprise someone slapping it half-asleep.
func (a *App) handleAlarmOffButton(ev input.ButtonEvent) {
	if ev.Action != input.ActionShortPress && ev.Action != input.ActionHold {
		return
	}
	if a.scheduler.Active() == nil {
		a.log.Debug("big red button pressed with no alarm active; ignoring")
		return
	}
	a.log.Info("big red button pressed; dismissing the active alarm")
	if err := a.scheduler.Dismiss(); err != nil && !errors.Is(err, alarm.ErrNoneActive) {
		a.log.Error("could not dismiss the alarm from the button", "error", err)
	}
}

// doubleTapWindow is how close together two taps of the Wi-Fi button must be
// to count as a double tap. A single tap waits this long before it acts, so
// the first tap of a double tap never does anything of its own.
const doubleTapWindow = 700 * time.Millisecond

// restartDelay leaves rEStArt on the display long enough to be read before
// the daemon -- and with it the display's driver -- goes down.
const restartDelay = 1500 * time.Millisecond

// wifiTapped handles one short press of the Wi-Fi button. While an alarm
// rings, it snoozes it. Otherwise one on its own puts the television on the
// standby screen, and the second of two in quick succession restarts the
// Timeblaster's services instead.
func (a *App) wifiTapped() {
	now := a.clock.Now()

	// The snooze button, while an alarm rings. The big red button stays
	// "off": the two never overlap, so a half-asleep slap of either does
	// exactly one thing.
	if a.scheduler.IsRinging() {
		a.tapMu.Lock()
		a.lastWiFiTap = time.Time{} // a snoozing tap is never half of a double tap
		a.tapMu.Unlock()
		a.log.Info("Wi-Fi button tapped during the alarm; snoozing")
		if err := a.scheduler.Snooze(); err != nil && !errors.Is(err, alarm.ErrNotRinging) &&
			!errors.Is(err, alarm.ErrNoneActive) {
			a.log.Error("could not snooze the alarm from the button", "error", err)
			return
		}
		a.flashNanoText("SnooZE", 3*time.Second)
		return
	}

	a.tapMu.Lock()
	double := !a.lastWiFiTap.IsZero() && now.Sub(a.lastWiFiTap) <= doubleTapWindow
	if double {
		a.lastWiFiTap = time.Time{} // a third tap starts afresh
	} else {
		a.lastWiFiTap = now
	}
	a.tapMu.Unlock()

	if !double {
		// Wait to see whether a second tap follows. If one does, it clears
		// lastWiFiTap, and this tap was only the first half of a double tap.
		go func() {
			<-a.clock.NewTimer(doubleTapWindow).C()
			a.tapMu.Lock()
			alone := a.lastWiFiTap.Equal(now)
			a.tapMu.Unlock()
			if alone {
				a.showStandbyFromButton()
			}
		}()
		return
	}
	a.restartServices()
}

// showStandbyFromButton puts the television on the standby screen from any
// mode: TV mode with no channel, as the app's Standby button does. From the
// guide or ambience it switches to TV mode to get there. Like a choice made in
// the app, it holds until a knob is next turned: the channel knob then picks
// up where the mode knob points, and the mode knob picks its mode.
func (a *App) showStandbyFromButton() {
	// An alarm that began ringing during the wait takes the tap as a snooze
	// next time; this one is not acted on.
	if a.scheduler.IsRinging() {
		return
	}
	if a.screen == nil {
		if a.media == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := a.media.ShowNoChannel(ctx); err != nil {
			a.log.Warn("could not show the standby screen from the Wi-Fi button", "error", err)
			return
		}
		a.log.Info("Wi-Fi button tapped; showing the standby screen")
		return
	}
	tv := a.screen.Index(config.ModeTV)
	if tv < 0 {
		a.log.Warn("Wi-Fi button tapped, but there is no TV mode to show the standby screen in")
		return
	}
	a.log.Info("Wi-Fi button tapped; showing the standby screen", "from", a.screen.Active().ID())
	a.screen.Request(tv, -1)
}

// restartServices restarts the daemon and the Wi-Fi helper, from the Wi-Fi
// button's double tap: a way to recover from a stuck picture or a wedged
// controller without the app or a terminal. Refused, with "no" on the
// display, when a restart would do harm.
func (a *App) restartServices() {
	refuse := func(why string) {
		a.log.Warn("Wi-Fi button double-tapped; not restarting", "reason", why)
		a.flashNanoText("no", 2*time.Second)
	}
	switch {
	case a.scheduler.Active() != nil:
		// Ringing or snoozed: a restart would lose it, and a missed alarm is
		// not rung later. Snoozed counts too, because the tap that snoozes is
		// often followed by a sleepy second one.
		refuse("an alarm is active")
		return
	case a.firmwareUpdating():
		// Interrupting a flash could leave the Nano half-written.
		refuse("a firmware update is running")
		return
	case a.inSetup.Load():
		// Setup has its own way out: hold the button again.
		refuse("Wi-Fi setup is active")
		return
	case a.wifi == nil:
		refuse("there is no privileged helper to restart them")
		return
	}

	a.log.Warn("Wi-Fi button double-tapped; restarting the Timeblaster services")
	a.flashNanoText("rEStArt", 5*time.Second)
	go func() {
		<-a.clock.NewTimer(restartDelay).C()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err := a.wifi.RestartServices(ctx)
		switch {
		case err == nil:
		case errors.Is(err, wifi.ErrHelperUnavailable):
			// The helper queues the restart and replies, but systemd can stop
			// it a few milliseconds later, before the reply gets out. The
			// connection dropping after the request is the restart under way.
			a.log.Info("the helper went down as it took the restart request; the restart is under way")
		default:
			a.log.Error("could not restart the Timeblaster services", "error", err)
			a.flashNanoText("Err", 3*time.Second)
		}
	}()
}

// handleWiFiButton implements the Wi-Fi setup button.
//
// A five-second hold is the one and only way into Wi-Fi setup mode; the device
// never enters setup mode on its own just because a network is unreachable. A
// short press is wifiTapped: snooze, standby, or with a second, a restart.
func (a *App) handleWiFiButton(ev input.ButtonEvent) {
	if ev.Action != input.ActionHold {
		if ev.Action == input.ActionShortPress {
			a.wifiTapped()
		}
		return
	}

	// Held again while in setup mode: the way back. Setup is canceled and the
	// Timeblaster rejoins the network it was on, so there is always a physical
	// way out -- no waiting for the timeout, and never a reason to open the
	// case for the Ethernet port.
	if a.inSetup.Load() {
		a.log.Warn("Wi-Fi button held during setup; canceling setup and rejoining the saved network",
			"held", ev.Held.Round(time.Millisecond))
		a.flashNanoText("bAcK", 3*time.Second)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if err := a.wifi.ExitSetupMode(ctx); err != nil {
				a.log.Error("could not cancel Wi-Fi setup mode", "error", err)
				return
			}
			a.publish(state.NewEvent(state.EventWiFiChanged, map[string]any{"mode": "normal"}))
		}()
		return
	}

	a.log.Warn("Wi-Fi button held; entering setup mode",
		"held", ev.Held.Round(time.Millisecond), "ssid", a.cfg.WiFi.SetupSSID)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		// Telling the user something is happening -- SETUP on the display, the
		// Wi-Fi LED, the notice on the television -- is the wrapper's job, so
		// this path and the companion app's button behave identically.
		if err := a.wifi.EnterSetupMode(ctx); err != nil {
			a.log.Error("could not enter Wi-Fi setup mode", "error", err)
			return
		}
		a.log.Warn("Wi-Fi setup mode active",
			"ssid", a.cfg.WiFi.SetupSSID,
			"portal", "http://"+trimCIDR(a.cfg.WiFi.SetupAddress))
		a.publish(state.NewEvent(state.EventWiFiChanged, map[string]any{
			"mode": "setup", "ssid": a.cfg.WiFi.SetupSSID,
		}))
	}()
}

// --- alarm lifecycle ---------------------------------------------------------

// AlarmStarted begins alarm audio and tells the Nano.
//
// Audio and hardware are handled independently: a failure in either must not
// prevent the other, because an alarm that lights the LED but makes no sound is
// still better than nothing, and vice versa.
func (a *App) AlarmStarted(active alarm.Active) {
	a.log.Info("alarm ringing", "alarm_id", active.AlarmID, "label", active.Label, "sound", active.SoundID)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := a.audio.PlayAlarm(ctx, active.SoundID); err != nil {
			a.log.Error("alarm audio failed to start; the alarm is still active "+
				"and can be dismissed with the big red button",
				"alarm_id", active.AlarmID, "sound", active.SoundID, "error", err)
		}
	}()

	if a.nano != nil {
		if err := a.nano.SetAlarmActive(true); err != nil {
			a.log.Debug("could not tell the Nano the alarm is active", "error", err)
		}
		_ = a.nano.SetLED(protocol.LEDAlarm, true)
	}
	a.publish(state.NewEvent(state.EventAlarmStarted, active))
}

// AlarmStopped silences the speaker and returns the hardware to normal.
func (a *App) AlarmStopped(active alarm.Active, reason alarm.StopReason) {
	a.log.Info("alarm ended", "alarm_id", active.AlarmID, "reason", string(reason))

	if err := a.audio.StopAlarm(); err != nil {
		a.log.Warn("could not stop alarm audio", "alarm_id", active.AlarmID, "error", err)
	}
	if a.nano != nil {
		if err := a.nano.SetAlarmActive(false); err != nil {
			a.log.Debug("could not tell the Nano the alarm ended", "error", err)
		}
		_ = a.nano.SetLED(protocol.LEDAlarm, false)
		a.showNanoClock()
	}
	a.publish(state.NewEvent(state.EventAlarmStopped, map[string]any{
		"alarm_id": active.AlarmID, "reason": string(reason),
	}))
}

// AlarmSnoozed quiets the speaker but leaves the alarm active.
func (a *App) AlarmSnoozed(active alarm.Active) {
	if err := a.audio.StopAlarm(); err != nil {
		a.log.Warn("could not stop alarm audio for the snooze", "error", err)
	}
	// The Nano is still told the alarm is active: the display and LED should keep
	// showing that something is pending, not return to a normal clock face.
	if a.nano != nil {
		_ = a.nano.SetAlarmActive(true)
		_ = a.nano.SetLED(protocol.LEDAlarm, false)
	}
	a.publish(state.NewEvent(state.EventAlarmSnoozed, active))
}

// ScheduleChanged pushes the next-alarm time to connected apps.
func (a *App) ScheduleChanged(next *alarm.Upcoming) {
	a.publish(state.NewEvent(state.EventScheduleChanged, next))
	// The display's alarm point follows the same answer, so update it here as
	// well as on the timer: editing an alarm should light or clear the point at
	// once rather than up to half a minute later.
	a.pushAlarmPending(next)
}

// alarmPendingWindow is how far ahead an alarm counts as pending.
//
// A day, because the question the point answers is "am I going to be woken
// up?", and the person asking it is standing in front of the clock at night.
const alarmPendingWindow = 24 * time.Hour

// alarmPendingInterval re-checks the window as time passes. An alarm 25 hours
// away becomes 24 hours away with nothing having changed, so the event alone is
// not enough.
const alarmPendingInterval = 30 * time.Second

// pushAlarmPending lights or clears the display's alarm point.
//
// next is passed in where the caller already has it, because the scheduler
// publishes the new value before Next() would return it.
func (a *App) pushAlarmPending(next *alarm.Upcoming) {
	if a.nano == nil {
		return
	}
	var within bool
	if next != nil {
		d := next.At.Sub(a.clock.Now())
		// An alarm due in the past is one the scheduler has not caught up with
		// yet, and it is certainly within the day.
		within = d <= alarmPendingWindow
	}
	if err := a.nano.SetAlarmPending(within); err != nil {
		a.log.Debug("could not update the alarm indicator", "error", err)
	}
}

// runAlarmIndicator keeps the display's alarm point honest as time passes.
func (a *App) runAlarmIndicator(ctx context.Context) error {
	for {
		a.pushAlarmPending(a.scheduler.Next())

		timer := a.clock.NewTimer(alarmPendingInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C():
		}
	}
}

// --- hardware link -----------------------------------------------------------

// LinkUp resynchronizes derived state when the Nano appears.
func (a *App) LinkUp(device string) {
	a.log.Info("Nano link established", "device", device)

	// Everything the input layer derived from the old session is stale: knobs may
	// have been turned and buttons pressed while the cable was out. Forget it all
	// and let the Nano's first reports re-establish the truth.
	a.router.Reset()
	if a.screen != nil {
		a.router.SetChannelCount(a.wantedMode().ChannelCount())
	}
	a.publish(state.NewEvent(state.EventHardwareChanged, map[string]any{
		"connected": true, "device": device,
	}))
}

// LinkDown records the Nano disappearing.
func (a *App) LinkDown(err error) {
	if errors.Is(err, hardware.ErrPaused) {
		// A firmware update, which logs its own progress. Not a fault.
		a.log.Info("Nano link paused for a firmware update")
	} else {
		a.log.Warn("Nano link lost; physical controls are unavailable until it returns", "error", err)
	}
	a.router.Reset()
	a.publish(state.NewEvent(state.EventHardwareChanged, map[string]any{
		"connected": false,
	}))
}

// --- media -------------------------------------------------------------------

// ChannelListChanged re-bands the channel knob for the new channel count.
//
// This is what makes the channel count dynamic: adding a channel in ErsatzTV
// re-divides the knob's travel immediately, with no restart and nothing
// hardcoded.
func (a *App) ChannelListChanged(channels []ersatztv.Channel) {
	// Re-band the knob for the new count and take its verdict -- but only in
	// TV mode. In another mode the knob is divided for that mode's channels,
	// and the TV's list is read afresh when the mode knob comes back to it.
	//
	// Exactly one request follows, which is the point: this used to both ask
	// the knob and separately decide for itself, and the two raced.
	// The guide's channel knob picks a TV channel for its corner, so the list
	// is the guide's as well.
	a.modeChannelsChanged(config.ModeTV)
	a.modeChannelsChanged(config.ModeGuide)

	a.publish(state.NewEvent(state.EventChannelsChanged, channels))
}

// ChannelChanged records and announces the selected channel.
func (a *App) ChannelChanged(ch *ersatztv.Channel) {
	if ch != nil {
		if err := a.store.SetSetting(storage.KeyLastChannelNumber, ch.Number); err != nil {
			a.log.Debug("could not record the last channel", "error", err)
		}
		// Flash the channel on the seven-segment display the way a television
		// does, then let it fall back to the clock.
		a.flashChannelText(nanoChannelText(ch.Number))
	}
	a.publish(state.NewEvent(state.EventChannelChanged, ch))
}

// nanoVolumeText renders a volume percentage for the seven-segment display.
//
// "V" and a right-aligned number is exactly the four cells available, for every
// value from 0 to 100, so nothing needs a special case. V is used rather than U
// because this font draws it with a pointed base, which no digit resembles.
func nanoVolumeText(percent int) string {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	return fmt.Sprintf("V%3d", percent)
}

// nanoChannelText renders a channel number for the seven-segment display.
//
// The display has four cells, and the firmware binds a '.' to the character
// before it rather than spending a cell on it, so "Ch.02" occupies exactly
// four: C, h with its dot lit, 0, 2. A number too wide for that falls back to
// the bare number, which the firmware scrolls rather than truncates.
func nanoChannelText(number string) string {
	if n, err := strconv.Atoi(strings.TrimSpace(number)); err == nil && n >= 0 && n <= 99 {
		return fmt.Sprintf("Ch.%02d", n)
	}
	return strings.TrimSpace(number)
}

// publish broadcasts an event to connected companion apps.
//
// It tolerates a nil hub because the subsystems are wired before the web server
// exists, and loading the alarm set during construction legitimately produces a
// schedule-changed event before anything is listening.
func (a *App) publish(ev state.Event) {
	if a.hub == nil {
		return
	}
	a.hub.Publish(ev)
}

func trimCIDR(addr string) string {
	for i, c := range addr {
		if c == '/' {
			return addr[:i]
		}
	}
	return addr
}
