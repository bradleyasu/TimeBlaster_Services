package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bradsheets/timeblaster/internal/alarm"
	"github.com/bradsheets/timeblaster/internal/mpv"
	"github.com/bradsheets/timeblaster/internal/storage"
)

// The standby screen's live parts: the clock, the date, the next alarm and the
// Wi-Fi state, drawn over no-channel.png while it is up.
//
// The image is the rest of the screen, rendered by scripts/render-screens.py
// with spaces left for these. The coordinates here are that script's LAYOUT, on
// the same 1920x1080 grid; change one, change both.
const (
	standbyOverlayID = 3
	standbyResX      = 1920
	standbyResY      = 1080
	// standbyCheck is how often the screen is checked. Drawing happens only when
	// what would be drawn changes -- once a minute, as the clock moves.
	standbyCheck = 250 * time.Millisecond
)

// The palette of the app and the rendered screens.
const (
	assText   = "&HFFEEF3&"
	assSoft   = "&HE6BEC9&"
	assMuted  = "&HC99BA9&"
	assAccent = "&H00D797&"
	assDanger = "&H9A7AFF&"
	assPill   = "&H36121F&"
	assLine   = "&H60283A&"
)

// standbyInfo is everything the live parts show.
type standbyInfo struct {
	Now      time.Time
	Clock24h bool
	Next     *alarm.Upcoming
	WiFi     bool
}

// standbyASS draws the live parts as ASS events. A pure function, so what the
// screen says can be tested without a television.
func standbyASS(in standbyInfo) string {
	var b strings.Builder
	text := func(an, x, y int, font string, weight, size int, colour, s string) {
		fmt.Fprintf(&b, "{\\an%d\\pos(%d,%d)\\fn%s\\b%d\\fs%d\\c%s\\bord0\\shad0}%s\n",
			an, x, y, font, weight, size, colour, s)
	}

	// The date, then the clock with AM/PM set small beside it.
	text(7, 120, 330, "Inter", 500, 34, assMuted, mpv.EscapeASS(in.Now.Format("Monday, January 2")))
	clock, suffix := clockParts(in.Now, in.Clock24h)
	fmt.Fprintf(&b, "{\\an1\\pos(112,646)\\fnSpace Grotesk\\b500\\fs220\\c%s\\bord0\\shad0}%s", assText, clock)
	if suffix != "" {
		fmt.Fprintf(&b, "{\\fs64\\c%s} %s", assMuted, suffix)
	}
	b.WriteString("\n")

	// The next alarm, in the card the image draws.
	if in.Next != nil {
		s := describeNextAlarm(in.Now, in.Next.At.In(in.Now.Location()), in.Clock24h)
		if in.Next.Label != "" {
			s += " · " + in.Next.Label
		}
		text(1, 232, 778, "Inter", 600, 32, assText, mpv.EscapeASS(truncateRunes(s, 34)))
	} else {
		text(1, 232, 778, "Inter", 500, 32, assMuted, "None set")
	}

	// The Wi-Fi pill, top right: a rounded box, a status dot, and a word.
	const pillR, pillT, pillW, pillH = 1800, 66, 270, 56
	l := pillR - pillW
	fmt.Fprintf(&b, "{\\an7\\pos(0,0)\\bord1\\shad0\\1c%s\\3c%s\\p1}%s{\\p0}\n",
		assPill, assLine, roundedRect(l, pillT, pillW, pillH, pillH/2))
	dot, word := assAccent, "Wi-Fi connected"
	if !in.WiFi {
		dot, word = assDanger, "Wi-Fi offline"
	}
	fmt.Fprintf(&b, "{\\an7\\pos(0,0)\\bord0\\shad0\\c%s\\p1}%s{\\p0}\n", dot, circle(l+32, pillT+pillH/2, 8))
	text(4, l+54, pillT+pillH/2, "Inter", 500, 26, assSoft, word)
	return b.String()
}

// clockParts splits a time for a big display: "9:41" and "PM", or "21:41".
func clockParts(t time.Time, use24 bool) (string, string) {
	if use24 {
		return t.Format("15:04"), ""
	}
	return t.Format("3:04"), t.Format("PM")
}

// describeNextAlarm says when an alarm is, the way the app does: "Today, 6:45
// AM", "Tomorrow, 6:45 AM", or the weekday further out.
func describeNextAlarm(now, at time.Time, use24 bool) string {
	clock := at.Format("3:04 PM")
	if use24 {
		clock = at.Format("15:04")
	}
	y1, m1, d1 := now.Date()
	y2, m2, d2 := at.Date()
	today := time.Date(y1, m1, d1, 0, 0, 0, 0, now.Location())
	day := time.Date(y2, m2, d2, 0, 0, 0, 0, now.Location())
	switch int(day.Sub(today).Hours()/24 + 0.5) {
	case 0:
		return "Today, " + clock
	case 1:
		return "Tomorrow, " + clock
	}
	return at.Format("Monday") + ", " + clock
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// roundedRect is an ASS drawing of a rounded rectangle at absolute coordinates.
func roundedRect(x, y, w, h, r int) string {
	const k = 0.55 // Bézier approximation of a quarter circle
	f := func(v float64) string { return fmt.Sprintf("%.1f", v) }
	X, Y, W, H, R := float64(x), float64(y), float64(w), float64(h), float64(r)
	c := R * k
	return strings.Join([]string{
		"m", f(X + R), f(Y),
		"l", f(X + W - R), f(Y),
		"b", f(X + W - R + c), f(Y), f(X + W), f(Y + R - c), f(X + W), f(Y + R),
		"l", f(X + W), f(Y + H - R),
		"b", f(X + W), f(Y + H - R + c), f(X + W - R + c), f(Y + H), f(X + W - R), f(Y + H),
		"l", f(X + R), f(Y + H),
		"b", f(X + R - c), f(Y + H), f(X), f(Y + H - R + c), f(X), f(Y + H - R),
		"l", f(X), f(Y + R),
		"b", f(X), f(Y + R - c), f(X + R - c), f(Y), f(X + R), f(Y),
	}, " ")
}

func circle(cx, cy, r int) string {
	return roundedRect(cx-r, cy-r, 2*r, 2*r, r)
}

// runStandbyInfo keeps the live parts on the standby screen while it is up, and
// off it otherwise.
func (a *App) runStandbyInfo(ctx context.Context) error {
	for {
		a.updateStandbyInfo(ctx)
		timer := a.clock.NewTimer(standbyCheck)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C():
		}
	}
}

// updateStandbyInfo draws, redraws or removes the live parts as the screen
// requires. It sends nothing when nothing has changed.
func (a *App) updateStandbyInfo(ctx context.Context) {
	if a.media == nil || a.tvPlayer == nil {
		return
	}
	want := ""
	if a.media.ShowingNoChannelScreen() {
		want = standbyASS(a.standbyNow())
	}

	a.standbyMu.Lock()
	drawn := a.standbyDrawn
	a.standbyMu.Unlock()
	if want == drawn {
		return
	}

	cctx, cancel := context.WithTimeout(ctx, a.cfg.MPV.CommandTimeout.Duration)
	defer cancel()
	var err error
	if want == "" {
		_, err = a.tvPlayer.Command(cctx, "osd-overlay", standbyOverlayID, "none", "",
			standbyResX, standbyResY, 0, false, false)
	} else {
		_, err = a.tvPlayer.Command(cctx, "osd-overlay", standbyOverlayID, "ass-events", want,
			standbyResX, standbyResY, 0, false, false)
	}
	if err != nil {
		a.log.Debug("could not update the standby screen's clock", "error", err)
		return
	}
	a.standbyMu.Lock()
	a.standbyDrawn = want
	a.standbyMu.Unlock()
}

// forgetStandbyInfo records that the player has lost every overlay -- it was
// restarted -- so the live parts are drawn afresh rather than assumed present.
func (a *App) forgetStandbyInfo() {
	a.standbyMu.Lock()
	a.standbyDrawn = ""
	a.standbyMu.Unlock()
}

func (a *App) standbyNow() standbyInfo {
	loc := a.scheduler.Location()
	return standbyInfo{
		Now:      a.clock.Now().In(loc),
		Clock24h: storage.GetBool(a.store, storage.KeyClock24h, a.cfg.General.Clock24h),
		Next:     a.scheduler.Next(),
		WiFi:     a.wifiOnline.Load(),
	}
}
