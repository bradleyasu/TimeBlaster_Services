package app

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/bradsheets/timeblaster/internal/mpv"
)

// The night screen: what the standby screen dims to after standby.dim_after
// with nothing touched, to spare an OLED television burn-in. It is black --
// an OLED's black pixels are off, so they do not wear -- with a small group in
// muted colors: the clock, the next alarm, and the On Now / Later card. The
// group drifts slowly around the screen, so nothing sits on the same pixels
// for long, and nothing fixed is drawn at all: no logo, frame or pill.
//
// Only the standby screen dims. A channel can play for hours untouched; the
// idle time starts when the standby screen comes up, and any knob, button or
// alarm starts it again.

// The group's size, and where its parts sit inside it, on the 1920x1080 grid.
const (
	nightW, nightH = 560, 400
	// The clock, on its baseline, with AM/PM beside it.
	nightClockBase, nightClockSize, nightAMPMSize = 150, 150, 44
	// The next alarm, beneath it.
	nightAlarmBase, nightAlarmSize = 196, 26
	// The card's poster, and its three lines beside it.
	nightPosterX, nightPosterY, nightPosterW, nightPosterH, nightPosterR = 4, 236, 100, 150, 10
	nightTextX                                                           = nightPosterX + nightPosterW + 22
	nightLabelBase, nightTitleBase, nightMetaBase                        = 265, 306, 344
)

// nightDriftPeriod is how long the group takes to go once around its path.
const nightDriftPeriod = time.Hour

// nightMargin keeps the group this far in from the screen's edges.
const nightMarginX, nightMarginY = 120, 100

// nightPosition is where the group is at a moment: a slow figure-of-eight,
// moved once a second so the screen is redrawn no more often than that.
func nightPosition(now time.Time) (x, y int) {
	period := int64(nightDriftPeriod / time.Second)
	t := float64(((now.Unix()%period)+period)%period) / float64(period)
	spanX := float64(standbyResX - 2*nightMarginX - nightW)
	spanY := float64(standbyResY - 2*nightMarginY - nightH)
	x = nightMarginX + int(math.Round(spanX*(0.5+0.5*math.Sin(2*math.Pi*t))))
	y = nightMarginY + int(math.Round(spanY*(0.5+0.5*math.Sin(4*math.Pi*t+0.6))))
	return x, y
}

// nightPosterRect is the card's poster on the 1920x1080 grid, at a moment.
func nightPosterRect(now time.Time) (x, y, w, h int) {
	gx, gy := nightPosition(now)
	return gx + nightPosterX, gy + nightPosterY, nightPosterW, nightPosterH
}

// rgb is a color as red, green and blue.
type rgb struct{ r, g, b uint8 }

// The standby screen's colors, which the night screen dims.
var (
	rgbText   = rgb{0xF3, 0xEE, 0xFF}
	rgbSoft   = rgb{0xC9, 0xBE, 0xE6}
	rgbMuted  = rgb{0xA9, 0x9B, 0xC9}
	rgbLive   = rgb{0xFF, 0x7A, 0x9A}
	rgbAccent = rgb{0x97, 0xD7, 0x00}
)

// dimmed is c at level (0-1) of its brightness, as an ASS color.
func (c rgb) dimmed(level float64) string {
	f := func(v uint8) int { return int(math.Round(float64(v) * level)) }
	return fmt.Sprintf("&H%02X%02X%02X&", f(c.b), f(c.g), f(c.r))
}

// baselineText adds a line of text with its baseline at y, at size in ems.
func baselineText(b *strings.Builder, x, y int, face string, size int, color, s string) {
	f := cardFaces[face]
	top := float64(y) - textAscents[face]*float64(size)
	fmt.Fprintf(b, "{\\an7\\pos(%d,%d)\\fn%s\\b%d\\fs%d\\c%s\\bord0\\shad0\\q2}%s\n",
		x, int(math.Round(top)), f.family, f.weight, int(math.Round(float64(size)*textLineHeights[face])),
		color, mpv.EscapeASS(s))
}

// nightASS draws the night screen.
func nightASS(in standbyInfo) string {
	var b strings.Builder
	level := in.DimLevel
	if level <= 0 || level > 1 {
		level = 1
	}

	// Black over everything, the standby image included. Drawn past the
	// edges, so a screen of another shape has no uncovered strip.
	drawShape(&b, "&H000000&", "", "m -200 -200 l 2120 -200 2120 1280 -200 1280")

	gx, gy := nightPosition(in.Now)

	clock, suffix := clockParts(in.Now, in.Clock24h)
	baselineText(&b, gx, gy+nightClockBase, "SpaceGrotesk-Medium", nightClockSize, rgbText.dimmed(level), clock)
	if suffix != "" {
		w := textWidth("SpaceGrotesk-Medium", nightClockSize, clock) / kerningRoom
		baselineText(&b, gx+int(w)+14, gy+nightClockBase, "SpaceGrotesk-Medium", nightAMPMSize,
			rgbSoft.dimmed(level), suffix)
	}
	if in.Next != nil {
		baselineText(&b, gx+4, gy+nightAlarmBase, "Inter-Medium", nightAlarmSize, rgbMuted.dimmed(level),
			nightAlarmText(in.Now, in.Next.At.In(in.Now.Location()), in.Clock24h))
	}

	if len(in.Cards) == 0 {
		return b.String()
	}
	c := in.Cards[in.Card%len(in.Cards)]
	tx := gx + nightTextX
	if in.Poster != posterShown {
		tx = gx + nightPosterX // no poster: the lines move over into its place
	}
	textW := float64(gx + nightW - tx)

	label, labelColor := "LATER", rgbAccent
	if c.Live {
		label, labelColor = "ON NOW · CH "+c.Channel, rgbLive
		drawShape(&b, labelColor.dimmed(level), "", circle(tx+6, gy+nightLabelBase-7, 6))
		baselineText(&b, tx+20, gy+nightLabelBase, "Inter-Bold", 20, labelColor.dimmed(level),
			shorten("Inter-Bold", 20, textW-20, label))
	} else {
		if c.Kind != "" {
			label += " · " + c.Kind
		}
		baselineText(&b, tx, gy+nightLabelBase, "Inter-Bold", 20, labelColor.dimmed(level),
			shorten("Inter-Bold", 20, textW, label))
	}
	baselineText(&b, tx, gy+nightTitleBase, "SpaceGrotesk-Bold", 34, rgbText.dimmed(level),
		shorten("SpaceGrotesk-Bold", 34, textW, c.Title))
	meta := c.When
	if !c.Live {
		meta += " · Ch " + c.Channel
	}
	baselineText(&b, tx, gy+nightMetaBase, "Inter-Medium", 24, rgbSoft.dimmed(level),
		shorten("Inter-Medium", 24, textW, meta))
	return b.String()
}

// nightAlarmText is the night screen's alarm line: "Alarm 6:30 AM" within the
// next day, with the weekday further out.
func nightAlarmText(now, at time.Time, use24 bool) string {
	clock := at.Format("3:04 PM")
	if use24 {
		clock = at.Format("15:04")
	}
	if at.Sub(now) < 24*time.Hour {
		return "Alarm " + clock
	}
	return "Alarm " + at.Format("Mon") + " " + clock
}

// noteActivity records that someone touched the Timeblaster, which keeps the
// standby screen from dimming, or wakes it.
func (a *App) noteActivity() {
	a.standbyMu.Lock()
	a.standbyIdleSince = a.clock.Now()
	a.standbyMu.Unlock()
}

// NoteActivity is noteActivity for the companion app, which calls it when
// it opens.
func (a *App) NoteActivity() { a.noteActivity() }

// standbyDimmed reports whether the standby screen, up and untouched since
// idleSince, has been left long enough to dim.
func (a *App) standbyDimmed(now time.Time) bool {
	after := a.cfg.Standby.DimAfter.Duration
	if after <= 0 {
		return false
	}
	a.standbyMu.Lock()
	since := a.standbyIdleSince
	a.standbyMu.Unlock()
	return !since.IsZero() && now.Sub(since) >= after
}
