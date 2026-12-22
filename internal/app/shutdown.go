package app

import (
	"context"
	"time"

	"github.com/bradsheets/timeblaster/internal/web"
)

// shutdownAnswerDelay lets the ACCEPTED answer reach the Nano before services
// begin stopping. systemctl returns at once and the daemon is among the first
// things stopped, so without it the Nano could be left holding the loading
// animation waiting for an answer that was never sent -- and after a few seconds
// it would give up and show the clock while the Pi was in fact shutting down.
const shutdownAnswerDelay = 500 * time.Millisecond

// shutdownTimeout bounds the call to the helper.
const shutdownTimeout = 30 * time.Second

// ShutdownRequested handles the big red button's shutdown request.
//
// The Nano has already timed the ten-second hold, shown the countdown and
// confirmed the button was still down at the end. This is the second opinion,
// and it can only say no for reasons the Nano cannot know about.
func (a *App) ShutdownRequested() {
	// The Nano refuses to start a countdown during a ringing alarm, but it learns
	// that the alarm is ringing over the same link, a moment late. Checked again
	// here, against the scheduler itself.
	if a.scheduler.IsRinging() {
		a.log.Warn("shutdown requested from the button while an alarm is ringing; refusing")
		a.answerShutdown(false, "alarm ringing")
		return
	}
	if a.wifi == nil {
		a.log.Warn("shutdown requested from the button, but there is no privileged helper; refusing")
		a.answerShutdown(false, "no helper")
		return
	}

	// Loud on purpose: this is the line someone reads to find out why the
	// Timeblaster went off, and the journal is persistent now.
	a.log.Warn("shutdown requested from the big red button; powering off")
	a.answerShutdown(true, "")

	go func() {
		wait := a.clock.NewTimer(shutdownAnswerDelay)
		<-wait.C()

		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := a.wifi.PowerOff(ctx); err != nil {
			a.log.Error("could not power off", "error", err)
			// The Nano is showing the animation as though it worked. Tell it
			// otherwise, or it would sit there until the Pi went quiet -- which,
			// with the Pi still running, it never would.
			a.answerShutdown(false, "power off failed")
		}
	}()
}

// appPowerDelay lets the app's reply leave before the helper is asked: the
// daemon is among the first things stopped, and a phone left waiting on a
// connection that just closes shows an error rather than "Shutting down".
const appPowerDelay = 500 * time.Millisecond

// PowerOffNow shuts the Timeblaster down at the companion app's request.
func (a *App) PowerOffNow() error { return a.powerFromApp(false) }

// RebootNow restarts the Timeblaster at the companion app's request.
func (a *App) RebootNow() error { return a.powerFromApp(true) }

// powerFromApp is the app's shutdown and restart. The app asks "are you
// sure?" first, so unlike the big red button there is no hold: it acts at
// once, refusing only for the reasons the buttons do.
func (a *App) powerFromApp(reboot bool) error {
	switch {
	case a.scheduler.IsRinging():
		return web.ErrAlarmRinging
	case a.firmwareUpdating():
		// Interrupting a flash could leave the Nano half-written.
		return web.ErrFirmwareUpdating
	case a.wifi == nil || !a.wifi.Available():
		return web.ErrNoHelper
	}

	what, display := "shutting down", "OFF"
	if reboot {
		what, display = "restarting", "rEbOOt"
	}
	// Loud on purpose, like the button's: the line someone reads to find out
	// why the Timeblaster went off.
	a.log.Warn("the companion app asked for it; " + what)
	a.flashNanoText(display, 30*time.Second)

	go func() {
		<-a.clock.NewTimer(appPowerDelay).C()
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		do := a.wifi.PowerOff
		if reboot {
			do = a.wifi.Reboot
		}
		if err := do(ctx); err != nil {
			a.log.Error("could not finish "+what, "error", err)
			a.flashNanoText("Err", 3*time.Second)
		}
	}()
	return nil
}

func (a *App) answerShutdown(accepted bool, reason string) {
	if a.nano == nil {
		return
	}
	if err := a.nano.AnswerShutdown(accepted, reason); err != nil {
		a.log.Warn("could not answer the shutdown request", "error", err)
	}
}

// nanoRecovery resets the Nano's USB connection through the privileged
// helper, for the link to use when the Nano stops taking input. The helper is
// looked up when needed: the link is built before the helper's client.
type nanoRecovery struct{ a *App }

func (r nanoRecovery) ResetNano(ctx context.Context) error {
	if r.a.wifi == nil {
		return web.ErrNoHelper
	}
	return r.a.wifi.ResetNano(ctx)
}
