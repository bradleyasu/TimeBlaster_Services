package app

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bradsheets/timeblaster/internal/config"
	"github.com/bradsheets/timeblaster/internal/ersatztv"
)

// The standby screen's card takes turns showing what is on each channel now,
// then what is worth knowing about later: the films, the marathons, and the
// shows in the featured slots. Everything here is worked out from ErsatzTV's
// guide, as pure functions of the guide and the time.

// standbyCard is one card of the rotation.
type standbyCard struct {
	// Live is set for a program that is on now.
	Live bool
	// Kind is what makes it worth a card: "MOVIE", "MARATHON", a featured
	// slot's label, or empty for an ordinary program on now.
	Kind string
	// When is the headline: "18 min left", "Tonight 9:00 PM".
	When        string
	Channel     string
	ChannelName string
	Title       string
	// Meta is the second line: year, rating and length for a film, the
	// episode for a show, the artist for a music video.
	Meta string
	// Genre is the third, quieter line.
	Genre string
	// Start and Stop bound the program: a live one's timeline, or when a
	// later one (a whole marathon) runs.
	Start, Stop time.Time
	// Poster is the artwork link from the guide, if there is one.
	Poster string
	// Still is a landscape frame from the episode, if the guide has one.
	Still string
}

// standbyRules are the settings that choose the cards.
type standbyRules struct {
	Featured  []featuredRule
	LaterDays int
	LaterMax  int
	Clock24h  bool
}

type featuredRule struct {
	Label    string
	Day      time.Weekday
	Minute   int
	Channels map[string]bool
}

// featuredWindow is how soon after a featured slot's time a show may start
// and still count: ErsatzTV's schedules drift by a few seconds to minutes.
const featuredWindow = 5

// marathonGap is the most time between two films on a channel for them still
// to be one run. Filler and short items fill gaps like this.
const marathonGap = 30 * time.Minute

// marathonMin is how many films a run needs to be called a marathon.
const marathonMin = 3

// laterPerChannel is the most "Later" cards any one channel gets.
const laterPerChannel = 2

// soonWindow is how far ahead a channel with nothing on now looks for what
// it shows next.
const soonWindow = 2 * time.Hour

func rulesFromConfig(c config.Standby, clock24h bool) standbyRules {
	r := standbyRules{LaterDays: c.LaterDays, LaterMax: c.LaterMax, Clock24h: clock24h}
	for _, f := range c.Featured {
		day, ok1 := f.Weekday()
		minute, ok2 := f.Minute()
		if !ok1 || !ok2 {
			continue // Validate has already said so
		}
		chs := map[string]bool{}
		for _, ch := range f.Channels {
			chs[strings.TrimSpace(ch)] = true
		}
		r.Featured = append(r.Featured, featuredRule{
			Label: strings.TrimSpace(f.Label), Day: day, Minute: minute, Channels: chs,
		})
	}
	return r
}

// progKey identifies a program across the guide.
type progKey struct {
	channel string
	start   int64
}

func keyOf(ch string, p ersatztv.Program) progKey { return progKey{ch, p.Start.Unix()} }

// marathon is a run of films on one channel that share a name.
type marathon struct {
	Name    string
	Channel ersatztv.GuideChannel
	Films   []ersatztv.Program
}

// standbyCards builds the rotation: a card for each channel's program on now,
// then the "Later" cards, nearest first.
func standbyCards(g ersatztv.Guide, now time.Time, r standbyRules) []standbyCard {
	loc := now.Location()

	var marathons []marathon
	inMarathon := map[progKey]bool{}
	for _, ch := range g.Channels {
		for _, m := range findMarathons(ch, loc) {
			marathons = append(marathons, m)
			for _, f := range m.Films {
				inMarathon[keyOf(ch.Number, f)] = true
			}
		}
	}
	kindOf := func(ch string, p ersatztv.Program) string {
		switch {
		case inMarathon[keyOf(ch, p)]:
			return "MARATHON"
		case p.HasCategory("Movie"):
			return "MOVIE"
		}
		if label := featuredLabel(r.Featured, ch, p, loc); label != "" {
			return strings.ToUpper(label)
		}
		return ""
	}

	var cards []standbyCard
	shownSoon := map[progKey]bool{}
	for _, ch := range g.Channels {
		var current, next *ersatztv.Program
		for i := range ch.Programs {
			p := &ch.Programs[i]
			if !p.Start.After(now) && p.Stop.After(now) {
				current = p
				break
			}
			if p.Start.After(now) && p.Start.Before(now.Add(soonWindow)) {
				next = p
				break
			}
		}
		switch {
		case current != nil:
			c := cardFor(ch, *current)
			c.Live = true
			c.Kind = kindOf(ch.Number, *current)
			c.When = timeLeft(current.Stop.Sub(now))
			c.Start, c.Stop = current.Start, current.Stop
			cards = append(cards, c)
		case next != nil:
			// Nothing on now -- a gap in the schedule -- so say what is next.
			c := cardFor(ch, *next)
			c.Kind = kindOf(ch.Number, *next)
			c.When = whenText(now, next.Start.In(loc), r.Clock24h, false)
			cards = append(cards, c)
			shownSoon[keyOf(ch.Number, *next)] = true
		}
	}

	return append(cards, laterCards(g, now, r, marathons, inMarathon, shownSoon)...)
}

// laterCards are the films, marathons and featured shows starting in the
// next LaterDays, one card per title, nearest first.
func laterCards(g ersatztv.Guide, now time.Time, r standbyRules, marathons []marathon,
	inMarathon, skip map[progKey]bool) []standbyCard {
	if r.LaterMax <= 0 {
		return nil
	}
	loc := now.Location()
	until := now.AddDate(0, 0, r.LaterDays)

	type later struct {
		start time.Time
		key   string
		card  standbyCard
	}
	var all []later
	for _, m := range marathons {
		first := m.Films[0]
		if !first.Start.After(now) || !first.Start.Before(until) {
			continue // under way already -- its channel's card covers it -- or too far off
		}
		c := cardFor(m.Channel, first)
		c.Kind = "MARATHON"
		c.Title = m.Name + " Marathon"
		c.Meta = fmt.Sprintf("%d films", distinctTitles(m.Films))
		c.Genre = "Starting with " + first.Title
		c.When = whenText(now, first.Start.In(loc), r.Clock24h, true)
		c.Start, c.Stop = first.Start, m.Films[len(m.Films)-1].Stop
		// Keyed by channel as well: on Christmas Eve several channels each
		// run a "Christmas Marathon", and each is its own card.
		all = append(all, later{first.Start, "marathon:" + m.Channel.Number + ":" + strings.ToLower(m.Name), c})
	}
	for _, ch := range g.Channels {
		for _, p := range ch.Programs {
			if !p.Start.After(now) || !p.Start.Before(until) {
				continue
			}
			k := keyOf(ch.Number, p)
			if inMarathon[k] || skip[k] {
				continue
			}
			kind := ""
			if p.HasCategory("Movie") {
				kind = "MOVIE"
			} else if label := featuredLabel(r.Featured, ch.Number, p, loc); label != "" {
				kind = strings.ToUpper(label)
			} else {
				continue
			}
			c := cardFor(ch, p)
			c.Kind = kind
			c.When = whenText(now, p.Start.In(loc), r.Clock24h, false)
			c.Start, c.Stop = p.Start, p.Stop
			all = append(all, later{p.Start, strings.ToLower(p.Title), c})
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].start.Before(all[j].start) })

	var out []standbyCard
	seen := map[string]bool{}
	perChannel := map[string]int{}
	for _, l := range all {
		// One card per title, and only a couple per channel, so one busy
		// channel's day of films cannot crowd out everything else.
		if seen[l.key] || perChannel[l.card.Channel] >= laterPerChannel {
			continue
		}
		seen[l.key] = true
		perChannel[l.card.Channel]++
		out = append(out, l.card)
		if len(out) == r.LaterMax {
			break
		}
	}
	return out
}

func featuredLabel(rules []featuredRule, ch string, p ersatztv.Program, loc *time.Location) string {
	t := p.Start.In(loc)
	minute := t.Hour()*60 + t.Minute()
	for _, f := range rules {
		if f.Channels[ch] && t.Weekday() == f.Day && minute >= f.Minute && minute < f.Minute+featuredWindow {
			return f.Label
		}
	}
	return ""
}

// cardFor fills in what a program's card says about the program itself.
func cardFor(ch ersatztv.GuideChannel, p ersatztv.Program) standbyCard {
	c := standbyCard{Channel: ch.Number, ChannelName: ch.Name, Title: p.Title, Poster: p.Poster, Still: p.Still}
	switch {
	case p.HasCategory("Music") && p.SubTitle != "":
		// Music videos are listed as the artist, with the song as the episode.
		c.Title, c.Meta, c.Genre = p.SubTitle, p.Title, "Music video"
	case p.HasCategory("Movie"):
		var parts []string
		for _, s := range []string{p.Year, p.Rating, filmLength(p.Duration())} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		c.Meta = strings.Join(parts, " · ")
		c.Genre = genres(p)
	default:
		var parts []string
		if ep := episodeText(p.Episode); ep != "" {
			parts = append(parts, ep)
		}
		if p.SubTitle != "" {
			parts = append(parts, "“"+p.SubTitle+"”")
		}
		c.Meta = strings.Join(parts, " · ")
		c.Genre = genres(p)
	}
	return c
}

// genres lists up to three of a program's categories, leaving out the ones
// that only say what kind of program it is.
func genres(p ersatztv.Program) string {
	var out []string
	for _, c := range p.Categories {
		switch strings.ToLower(c) {
		case "movie", "series", "music":
			continue
		}
		out = append(out, c)
		if len(out) == 3 {
			break
		}
	}
	return strings.Join(out, " · ")
}

var episodeRE = regexp.MustCompile(`^S(\d+)E(\d+)$`)

// episodeText turns "S02E14" into "S2 E14".
func episodeText(s string) string {
	m := episodeRE.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(s)))
	if m == nil {
		return strings.TrimSpace(s)
	}
	season, _ := strconv.Atoi(m[1])
	ep, _ := strconv.Atoi(m[2])
	return fmt.Sprintf("S%d E%d", season, ep)
}

// filmLength is a film's length, rounded to the minute: "1h 50m".
func filmLength(d time.Duration) string {
	m := int(math.Round(d.Minutes()))
	switch {
	case m <= 0:
		return ""
	case m < 60:
		return fmt.Sprintf("%dm", m)
	case m%60 == 0:
		return fmt.Sprintf("%dh", m/60)
	}
	return fmt.Sprintf("%dh %dm", m/60, m%60)
}

// timeLeft is the headline of a card for something on now.
func timeLeft(d time.Duration) string {
	m := int(math.Ceil(d.Minutes()))
	if m < 1 {
		m = 1
	}
	if m < 60 {
		return fmt.Sprintf("%d min left", m)
	}
	if m%60 == 0 {
		return fmt.Sprintf("%dh left", m/60)
	}
	return fmt.Sprintf("%dh %dm left", m/60, m%60)
}

// whenText says when something starts, as people say it: "Tonight 9:00 PM",
// "Tomorrow 9:00 PM", "Sat 9:00 PM", or the date beyond a week. from adds the
// word for a marathon, "Sat from 10:00 AM".
func whenText(now, t time.Time, use24, from bool) string {
	clock := t.Format("3:04 PM")
	if use24 {
		clock = t.Format("15:04")
	}
	y1, m1, d1 := now.Date()
	y2, m2, d2 := t.Date()
	days := int(math.Round(time.Date(y2, m2, d2, 0, 0, 0, 0, time.UTC).
		Sub(time.Date(y1, m1, d1, 0, 0, 0, 0, time.UTC)).Hours() / 24))
	var day string
	switch {
	case days == 0 && t.Hour() >= 17:
		day = "Tonight"
	case days == 0:
		day = "Today"
	case days == 1:
		day = "Tomorrow"
	case days < 7:
		day = t.Format("Mon")
	default:
		day = t.Format("Jan 2")
	}
	if from {
		return day + " from " + clock
	}
	return day + " " + clock
}

// distinctTitles counts the different films in a marathon: over two days a
// Christmas Marathon shows each of its films two or three times.
func distinctTitles(films []ersatztv.Program) int {
	seen := map[string]bool{}
	for _, f := range films {
		seen[strings.ToLower(strings.TrimSpace(f.Title))] = true
	}
	return len(seen)
}

// findMarathons finds a channel's marathons: runs of back-to-back films
// that share a name -- the Harry Potter films -- by the words their titles
// start with, and on Christmas Eve, Christmas Day and Halloween, any block of
// films at all, which is a Christmas or Halloween Marathon whatever is in it.
//
// Otherwise a run of unrelated films is not a marathon, which is what keeps an
// ordinary evening of movies from being announced as one.
func findMarathons(ch ersatztv.GuideChannel, loc *time.Location) []marathon {
	var films []ersatztv.Program
	for _, p := range ch.Programs {
		if p.HasCategory("Movie") {
			films = append(films, p)
		}
	}
	var out []marathon
	for start := 0; start < len(films); {
		// A run: films back to back, give or take filler between them.
		end := start + 1
		for end < len(films) && films[end].Start.Sub(films[end-1].Stop) <= marathonGap {
			end++
		}
		// Within it, the films on a holiday, and those that are not.
		run := films[start:end]
		for i := 0; i < len(run); {
			name := holidayName(run[i].Start.In(loc))
			j := i + 1
			for j < len(run) && holidayName(run[j].Start.In(loc)) == name {
				j++
			}
			if name != "" && j-i >= marathonMin {
				out = append(out, marathon{Name: name, Channel: ch, Films: run[i:j]})
			} else {
				out = append(out, namedMarathons(ch, run[i:j])...)
			}
			i = j
		}
		start = end
	}
	return out
}

// holidayName names the holiday a film starting at t falls on, for its
// block's marathon: Christmas Eve and Christmas Day are both Christmas.
func holidayName(t time.Time) string {
	switch _, m, d := t.Date(); {
	case m == time.October && d == 31:
		return "Halloween"
	case m == time.December && (d == 24 || d == 25):
		return "Christmas"
	}
	return ""
}

// namedMarathons finds the runs among back-to-back films that share a name.
func namedMarathons(ch ersatztv.GuideChannel, films []ersatztv.Program) []marathon {
	var out []marathon
	for i := 0; i < len(films); {
		prefix := strings.Fields(films[i].Title)
		j := i + 1
		for ; j < len(films); j++ {
			common := commonWords(prefix, strings.Fields(films[j].Title))
			if seriesName(common) == "" {
				break
			}
			prefix = common
		}
		if j-i >= marathonMin {
			out = append(out, marathon{Name: seriesName(prefix), Channel: ch, Films: films[i:j]})
			i = j
			continue
		}
		i++
	}
	return out
}

// commonWords is the words two titles start with, compared loosely.
func commonWords(a, b []string) []string {
	n := 0
	for n < len(a) && n < len(b) && normWord(a[n]) == normWord(b[n]) {
		n++
	}
	return a[:n]
}

func normWord(w string) string {
	return strings.ToLower(strings.TrimRight(w, ":,-–—."))
}

var joiningWords = map[string]bool{
	"and": true, "the": true, "of": true, "a": true, "an": true, "&": true,
	"-": true, "–": true, "—": true, "in": true, "part": true,
}

// seriesName makes a name of the words some titles share: "Harry Potter and
// the" becomes "Harry Potter". It is empty when there is nothing that reads as
// a name.
func seriesName(words []string) string {
	for len(words) > 0 && joiningWords[normWord(words[len(words)-1])] {
		words = words[:len(words)-1]
	}
	if len(words) == 0 {
		return ""
	}
	name := strings.TrimRight(strings.Join(words, " "), ":,-–— ")
	letters := 0
	for _, r := range name {
		if r != ' ' {
			letters++
		}
	}
	if letters < 4 {
		return ""
	}
	return name
}
