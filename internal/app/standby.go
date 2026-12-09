package app

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/bradsheets/timeblaster/internal/alarm"
	"github.com/bradsheets/timeblaster/internal/mpv"
	"github.com/bradsheets/timeblaster/internal/storage"
	"github.com/bradsheets/timeblaster/internal/web"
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
	assFaint  = "&H90626F&"
	assRaised = "&H471A2A&"
)

// The card on the right. Its frame, and the hint under it, are in the image;
// render-screens.py's LAYOUT["card"] is this rectangle.
const (
	cardX, cardY, cardW, cardH = 1000, 250, 800, 556
	// The poster, 2:3, in the card's left side.
	posterX, posterY, posterW, posterH, posterR = 1040, 290, 316, 476, 18
	// The column of text beside it.
	colX, colW = 1396, 360
)

// posterState is how the current card's poster stands.
type posterState int

const (
	// posterNone: there is no artwork, so the card draws a tile in its place.
	posterNone posterState = iota
	// posterLoading: it is being fetched; the space is left plain.
	posterLoading
	// posterShown: the image is on screen, as its own overlay.
	posterShown
)

// standbyInfo is everything the live parts show.
type standbyInfo struct {
	Now      time.Time
	Clock24h bool
	Next     *alarm.Upcoming
	WiFi     bool
	// Cards are the rotation; Card is the one up now. With no cards -- no
	// guide yet, or ErsatzTV down -- the card says no channel is selected.
	Cards  []standbyCard
	Card   int
	Poster posterState
	// Dim is set once the screen has been left long enough to dim to the
	// night screen, drawn at DimLevel (0-1) of the standby screen's
	// brightness; see nightscreen.go.
	Dim      bool
	DimLevel float64
}

// standbyASS draws the live parts as ASS events. A pure function, so what the
// screen says can be tested without a television.
func standbyASS(in standbyInfo) string {
	if in.Dim {
		return nightASS(in)
	}
	var b strings.Builder
	text := func(an, x, y int, font string, weight, size int, color, s string) {
		fmt.Fprintf(&b, "{\\an%d\\pos(%d,%d)\\fn%s\\b%d\\fs%d\\c%s\\bord0\\shad0}%s\n",
			an, x, y, font, weight, size, color, s)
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

	if len(in.Cards) == 0 {
		noChannelCardASS(&b)
	} else {
		cardASS(&b, in)
	}
	return b.String()
}

// drawShape adds an ASS vector drawing in a color, with an optional outline.
func drawShape(b *strings.Builder, fill, outline, shape string) {
	if outline == "" {
		fmt.Fprintf(b, "{\\an7\\pos(0,0)\\bord0\\shad0\\c%s\\p1}%s{\\p0}\n", fill, shape)
		return
	}
	fmt.Fprintf(b, "{\\an7\\pos(0,0)\\bord1\\shad0\\1c%s\\3c%s\\p1}%s{\\p0}\n", fill, outline, shape)
}

// cardFaces are the fonts the card uses, by their names in textwidth_gen.go.
var cardFaces = map[string]struct {
	family string
	weight int
}{
	"Inter-Regular":       {"Inter", 400},
	"Inter-Medium":        {"Inter", 500},
	"Inter-Bold":          {"Inter", 700},
	"SpaceGrotesk-Medium": {"Space Grotesk", 500},
	"SpaceGrotesk-Bold":   {"Space Grotesk", 700},
}

// cardText adds a line of text, vertically centered on y, at size in ems --
// the size the text is measured at, and the design's -- which libass is given
// as the line height it expects.
func cardText(b *strings.Builder, an, x, y int, face string, size int, color, s string) {
	f := cardFaces[face]
	lh := textLineHeights[face]
	if lh == 0 {
		lh = 1
	}
	fmt.Fprintf(b, "{\\an%d\\pos(%d,%d)\\fn%s\\b%d\\fs%d\\c%s\\bord0\\shad0\\q2}%s\n",
		an, x, y, f.family, f.weight, int(math.Round(float64(size)*lh)), color, mpv.EscapeASS(s))
}

// cardASS draws the card up now: its poster's place, what and when, and where
// it sits in the rotation.
func cardASS(b *strings.Builder, in standbyInfo) {
	idx := in.Card % len(in.Cards)
	c := in.Cards[idx]

	switch in.Poster {
	case posterLoading:
		drawShape(b, assRaised, "", roundedRect(posterX, posterY, posterW, posterH, posterR))
	case posterNone:
		// No artwork: a tile with the channel's name.
		drawShape(b, assLine, "", roundedRect(posterX, posterY, posterW, posterH, posterR))
		name := c.ChannelName
		if name == "" {
			name = "Channel " + c.Channel
		}
		cx := posterX + posterW/2
		cardText(b, 5, cx, posterY+posterH/2-14, "SpaceGrotesk-Bold", 40, assText,
			shorten("SpaceGrotesk-Bold", 40, posterW-48, name))
		if c.ChannelName != "" {
			cardText(b, 5, cx, posterY+posterH/2+34, "Inter-Medium", 22, assMuted, "Channel "+c.Channel)
		}
	}

	// What makes it worth a card, and when.
	y := 320
	if c.Live {
		drawShape(b, assDanger, "", circle(colX+7, y, 7))
		label := "ON NOW"
		if c.Kind != "" {
			label += " · " + c.Kind
		}
		cardText(b, 4, colX+24, y, "Inter-Bold", 22, assDanger, shorten("Inter-Bold", 22, colW-24, label))
	} else {
		cardText(b, 4, colX, y, "Inter-Bold", 22, assAccent, shorten("Inter-Bold", 22, colW, laterLabel(c.Kind)))
	}
	// The headline: a size smaller, then smaller again, before it is cut
	// short -- "Tomorrow from 2:00 PM" is longer than most.
	size := fitSize("SpaceGrotesk-Medium", 36, 28, colW, c.When)
	cardText(b, 4, colX, 368, "SpaceGrotesk-Medium", size, assText, shorten("SpaceGrotesk-Medium", float64(size), colW, c.When))

	// The channel, as a chip.
	chip := "Ch " + c.Channel
	if c.ChannelName != "" {
		chip += " · " + c.ChannelName
	}
	chip = shorten("Inter-Medium", 24, colW-36, chip)
	chipW := int(textWidth("Inter-Medium", 24, chip)) + 36
	drawShape(b, assRaised, assLine, roundedRect(colX, 400, chipW, 44, 22))
	cardText(b, 4, colX+18, 422, "Inter-Medium", 24, assSoft, chip)

	// The title, then its details.
	y = 504
	title := fitLines("SpaceGrotesk-Bold", 50, colW, c.Title, 2)
	for i, line := range title {
		if i > 0 {
			y += 58
		}
		cardText(b, 4, colX, y, "SpaceGrotesk-Bold", 50, assText, line)
	}
	if c.Meta != "" {
		metaLines := 2
		if len(title) > 1 {
			metaLines = 1
		}
		y += 64
		for i, line := range fitLines("Inter-Medium", 26, colW, c.Meta, metaLines) {
			if i > 0 {
				y += 36
			}
			cardText(b, 4, colX, y, "Inter-Medium", 26, assSoft, line)
		}
	}
	if c.Genre != "" {
		y += 40
		cardText(b, 4, colX, y, "Inter-Regular", 24, assMuted, shorten("Inter-Regular", 24, colW, c.Genre))
	}

	// A live program's timeline: how far through it is, start to end.
	if c.Live && c.Stop.After(c.Start) {
		frac := float64(in.Now.Sub(c.Start)) / float64(c.Stop.Sub(c.Start))
		frac = max(0, min(1, frac))
		const barY, barH = 712, 8
		drawShape(b, assRaised, "", roundedRect(colX, barY, colW, barH, barH/2))
		drawShape(b, assAccent, "", roundedRect(colX, barY, max(barH, int(float64(colW)*frac)), barH, barH/2))
		loc := in.Now.Location()
		cardText(b, 4, colX, 742, "Inter-Regular", 20, assFaint, clockText(c.Start.In(loc), in.Clock24h))
		cardText(b, 6, colX+colW, 742, "Inter-Regular", 20, assFaint, clockText(c.Stop.In(loc), in.Clock24h))
	}

	// Where this card is in the rotation: one dot each, pink for what is on
	// now, green for later. Left out when there are too many to read.
	n := len(in.Cards)
	if n > 1 && n <= 16 {
		const step, r = 18, 5
		x0 := cardX + cardW - 44 - (n-1)*step
		for k, other := range in.Cards {
			color := assLine
			if k == idx {
				color = assAccent
				if other.Live {
					color = assDanger
				}
			}
			drawShape(b, color, "", circle(x0+k*step, 778, r))
		}
	}
}

func laterLabel(kind string) string {
	if kind == "" {
		return "LATER"
	}
	return "LATER · " + kind
}

// clockText is a time as the card shows it: "9:00 PM", or "21:00".
func clockText(t time.Time, use24 bool) string {
	if use24 {
		return t.Format("15:04")
	}
	return t.Format("3:04 PM")
}

// noChannelCardASS is the card when there is nothing from the guide to show:
// the channel knob, and a word on what to do.
func noChannelCardASS(b *strings.Builder) {
	const kx, ky, kr = cardX + 116, cardY + 200, 60
	fmt.Fprintf(b, "{\\an7\\pos(0,0)\\bord3\\shad0\\1c%s\\3c%s\\p1}%s{\\p0}\n",
		assRaised, assLine, circle(kx, ky, kr))
	drawShape(b, assAccent, "", roundedRect(kx-3, ky-kr+12, 6, 38, 3))
	cardText(b, 4, cardX+210, ky-34, "SpaceGrotesk-Bold", 60, assText, "No channel")
	cardText(b, 4, cardX+210, ky+32, "SpaceGrotesk-Bold", 60, assText, "selected")
	cardText(b, 4, cardX+56, cardY+380, "Inter-Regular", 32, assSoft, "You can also pick a channel")
	cardText(b, 4, cardX+56, cardY+428, "Inter-Regular", 32, assSoft, "in the Timeblaster app.")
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
	showing := a.media.ShowingNoChannelScreen()
	a.standbyMu.Lock()
	appeared := showing && !a.standbyShowing
	a.standbyShowing = showing
	if appeared {
		// Idle time counts from when the standby screen comes up: however
		// long a channel played before, it starts from nothing.
		a.standbyIdleSince = a.clock.Now()
	}
	a.standbyMu.Unlock()
	if a.scheduler.IsRinging() {
		a.noteActivity() // an alarm wakes the screen, and keeps it awake
	}
	if appeared && a.standbyWake != nil {
		select {
		case a.standbyWake <- struct{}{}:
		default:
		}
	}

	want, poster := "", posterOverlay{}
	if showing {
		var info standbyInfo
		info, poster = a.standbyNow()
		want = standbyASS(info)
	}

	a.standbyMu.Lock()
	drawn, posterDrawn := a.standbyDrawn, a.posterDrawn
	a.standbyMu.Unlock()

	if want != drawn {
		cctx, cancel := context.WithTimeout(ctx, a.cfg.MPV.CommandTimeout.Duration)
		var err error
		if want == "" {
			_, err = a.tvPlayer.Command(cctx, "osd-overlay", standbyOverlayID, "none", "",
				standbyResX, standbyResY, 0, false, false)
		} else {
			_, err = a.tvPlayer.Command(cctx, "osd-overlay", standbyOverlayID, "ass-events", want,
				standbyResX, standbyResY, 0, false, false)
		}
		cancel()
		if err != nil {
			a.log.Debug("could not update the standby screen's clock", "error", err)
		} else {
			a.standbyMu.Lock()
			a.standbyDrawn = want
			a.standbyMu.Unlock()
		}
	}

	if poster != posterDrawn {
		cctx, cancel := context.WithTimeout(ctx, a.cfg.MPV.CommandTimeout.Duration)
		var err error
		if poster.path == "" {
			_, err = a.tvPlayer.Command(cctx, "overlay-remove", posterOverlayID)
		} else {
			_, err = a.tvPlayer.Command(cctx, "overlay-add", posterOverlayID, poster.x, poster.y,
				poster.path, 0, "bgra", poster.w, poster.h, poster.w*4)
		}
		cancel()
		if err != nil {
			a.log.Debug("could not update the standby screen's poster", "error", err)
			return
		}
		a.standbyMu.Lock()
		a.posterDrawn = poster
		a.standbyMu.Unlock()
	}
}

// posterOverlay is where a poster is on screen, in screen pixels; the zero
// value is no poster.
type posterOverlay struct {
	path       string
	x, y, w, h int
}

// posterGeometry places the card's poster on a screen of the given size.
func posterGeometry(osdW, osdH int) (x, y, w, h int) {
	return screenRect(osdW, osdH, posterX, posterY, posterW, posterH)
}

// screenRect maps a rectangle on the 1920x1080 grid onto a screen of the
// given size. The rest of the screen is drawn on that grid and scaled by mpv;
// a poster is in real pixels, so it is scaled here to match.
func screenRect(osdW, osdH, x, y, w, h int) (int, int, int, int) {
	s, ox, oy := screenScale(osdW, osdH)
	r := func(v float64) int { return int(math.Round(v)) }
	return r(ox + float64(x)*s), r(oy + float64(y)*s), r(float64(w) * s), r(float64(h) * s)
}

// screenScale is how the 1920x1080 grid maps onto a screen: mpv scales it to
// fit and centers it.
func screenScale(osdW, osdH int) (s, ox, oy float64) {
	if osdW <= 0 || osdH <= 0 {
		osdW, osdH = standbyResX, standbyResY
	}
	s = math.Min(float64(osdW)/standbyResX, float64(osdH)/standbyResY)
	return s, (float64(osdW) - standbyResX*s) / 2, (float64(osdH) - standbyResY*s) / 2
}

// dayPosterStyle is the standby card's poster on a screen of the given size.
func dayPosterStyle(osdW, osdH int) posterStyle {
	s, _, _ := screenScale(osdW, osdH)
	_, _, w, h := posterGeometry(osdW, osdH)
	return posterStyle{w: w, h: h, radius: int(math.Round(posterR * s)), bright: 100}
}

// nightPosterStyle is the night screen's poster, dimmed to its brightness.
func nightPosterStyle(osdW, osdH, bright int) posterStyle {
	s, _, _ := screenScale(osdW, osdH)
	_, _, w, h := screenRect(osdW, osdH, 0, 0, nightPosterW, nightPosterH)
	return posterStyle{w: w, h: h, radius: int(math.Round(nightPosterR * s)), bright: bright}
}

// standbyRefresh is how often the guide behind the card is re-read while the
// standby screen is up. The guide itself is cached for longer; this mostly
// picks up posters for what has come on since.
const standbyRefresh = 30 * time.Second

// posterLookahead is how far ahead posters are fetched for programs about to
// come on, so a card rarely has to wait for one.
const posterLookahead = 10 * time.Minute

// runStandbyGuide keeps the card's schedule and posters ready while the
// standby screen is up. It is separate from the clock's loop so that a slow
// guide or poster never holds up the clock.
func (a *App) runStandbyGuide(ctx context.Context) error {
	for {
		a.refreshStandbyGuide(ctx)
		timer := a.clock.NewTimer(standbyRefresh)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C():
		case <-a.standbyWake:
			timer.Stop()
		}
	}
}

func (a *App) refreshStandbyGuide(ctx context.Context) {
	if a.media == nil || a.tvPlayer == nil || !a.media.ShowingNoChannelScreen() {
		return
	}
	now := a.clock.Now()
	g, err := a.media.GuideBetween(ctx, now, now.AddDate(0, 0, a.cfg.Standby.LaterDays))
	if err != nil {
		a.log.Debug("no guide for the standby screen", "error", err)
		a.standbyMu.Lock()
		a.standbyGuide = nil
		a.standbyMu.Unlock()
		return
	}

	var dims struct {
		W int `json:"w"`
		H int `json:"h"`
	}
	cctx, cancel := context.WithTimeout(ctx, a.cfg.MPV.CommandTimeout.Duration)
	if err := a.tvPlayer.GetProperty(cctx, "osd-dimensions", &dims); err != nil || dims.W <= 0 || dims.H <= 0 {
		dims.W, dims.H = standbyResX, standbyResY
	}
	cancel()

	a.standbyMu.Lock()
	a.standbyGuide = &g
	a.standbyOSD = [2]int{dims.W, dims.H}
	keep := a.posterDrawn.path
	a.standbyMu.Unlock()

	if a.posters == nil {
		return
	}
	info, _ := a.standbyNow()
	var srcs []string
	for _, c := range info.Cards {
		srcs = append(srcs, c.Poster)
	}
	for _, ch := range g.Channels {
		for _, p := range ch.Programs {
			if p.Start.After(now) && p.Start.Before(now.Add(posterLookahead)) {
				srcs = append(srcs, p.Poster)
			}
		}
	}
	// Each poster in both styles, so the screen can dim or wake without
	// waiting for one.
	styles := []posterStyle{dayPosterStyle(dims.W, dims.H)}
	if a.cfg.Standby.DimAfter.Duration > 0 {
		styles = append(styles, nightPosterStyle(dims.W, dims.H, a.cfg.Standby.DimBrightness))
	}
	var jobs []posterJob
	for _, src := range srcs {
		for _, st := range styles {
			jobs = append(jobs, posterJob{src, st})
		}
	}
	a.posters.prepare(ctx, jobs, keep)
}

// Highlights lists what is on each channel now and what is worth knowing
// about later, for the companion app's Home tab: the same cards, chosen by the
// same rules, as the standby screen's.
func (a *App) Highlights(ctx context.Context) ([]web.Highlight, error) {
	if a.media == nil {
		return nil, nil
	}
	loc := a.scheduler.Location()
	now := a.clock.Now().In(loc)
	g, err := a.media.GuideBetween(ctx, now, now.AddDate(0, 0, a.cfg.Standby.LaterDays))
	if err != nil {
		return nil, err
	}
	clock24 := storage.GetBool(a.store, storage.KeyClock24h, a.cfg.General.Clock24h)
	cards := standbyCards(g, now, rulesFromConfig(a.cfg.Standby, clock24))
	out := make([]web.Highlight, 0, len(cards))
	for _, c := range cards {
		h := web.Highlight{
			Live: c.Live, Kind: c.Kind, Channel: c.Channel, ChannelName: c.ChannelName,
			Title: c.Title, Meta: c.Meta, Genre: c.Genre, Start: c.Start, Stop: c.Stop,
			Poster: c.Poster, Still: c.Still,
		}
		// A live card's headline is minutes left, which the app counts down
		// itself from Stop; only a later card's says when.
		if !c.Live {
			h.When = c.When
		}
		out = append(out, h)
	}
	return out, nil
}

// forgetStandbyInfo records that the player has lost every overlay -- it was
// restarted -- so the live parts are drawn afresh rather than assumed present.
func (a *App) forgetStandbyInfo() {
	a.standbyMu.Lock()
	a.standbyDrawn = ""
	a.posterDrawn = posterOverlay{}
	a.standbyMu.Unlock()
}

// standbyNow is what the standby screen should show now, and the poster to go
// with it.
func (a *App) standbyNow() (standbyInfo, posterOverlay) {
	loc := a.scheduler.Location()
	info := standbyInfo{
		Now:      a.clock.Now().In(loc),
		Clock24h: storage.GetBool(a.store, storage.KeyClock24h, a.cfg.General.Clock24h),
		Next:     a.scheduler.Next(),
		WiFi:     a.wifiOnline.Load(),
	}
	if a.standbyDimmed(info.Now) {
		info.Dim = true
		info.DimLevel = float64(a.cfg.Standby.DimBrightness) / 100
	}

	a.standbyMu.Lock()
	g, osd := a.standbyGuide, a.standbyOSD
	a.standbyMu.Unlock()
	if g == nil {
		return info, posterOverlay{}
	}
	info.Cards = standbyCards(*g, info.Now, rulesFromConfig(a.cfg.Standby, info.Clock24h))
	if len(info.Cards) == 0 {
		return info, posterOverlay{}
	}
	// The card up now follows the clock, so the rotation needs no state.
	interval := max(a.cfg.Standby.CardInterval.Duration, time.Second)
	info.Card = int((info.Now.UnixNano() / int64(interval)) % int64(len(info.Cards)))

	x, y, w, h := posterGeometry(osd[0], osd[1])
	style := dayPosterStyle(osd[0], osd[1])
	if info.Dim {
		nx, ny, nw, nh := nightPosterRect(info.Now)
		x, y, w, h = screenRect(osd[0], osd[1], nx, ny, nw, nh)
		style = nightPosterStyle(osd[0], osd[1], a.cfg.Standby.DimBrightness)
	}
	info.Poster = posterNone
	var path string
	if a.posters != nil {
		path, info.Poster = a.posters.lookup(info.Cards[info.Card].Poster, style)
	}
	if info.Poster != posterShown {
		return info, posterOverlay{}
	}
	return info, posterOverlay{path: path, x: x, y: y, w: w, h: h}
}
