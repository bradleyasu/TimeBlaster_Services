package app

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bradsheets/timeblaster/internal/ersatztv"
)

var cardsLoc = time.FixedZone("EST", -5*3600)

// at is a time on the week of Tuesday, December 8 2026.
func at(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, cardsLoc)
}

func prog(title string, start time.Time, length time.Duration, cats ...string) ersatztv.Program {
	p := ersatztv.Program{Title: title, Start: start, Stop: start.Add(length), Categories: cats}
	if len(cats) > 0 {
		p.Category = cats[0]
	}
	return p
}

func film(title string, start time.Time, length time.Duration) ersatztv.Program {
	p := prog(title, start, length, "Movie", "Fantasy")
	p.Year, p.Rating, p.Poster = "2001", "PG", "http://etv/iptv/artwork/posters/"+strings.ReplaceAll(title, " ", "")+".jpg"
	return p
}

func sundayRules() standbyRules {
	return standbyRules{LaterDays: 7, LaterMax: 5, Featured: []featuredRule{{
		Label: "Sunday night", Day: time.Sunday, Minute: 21 * 60, Channels: map[string]bool{"1": true, "5": true},
	}}}
}

func TestStandbyCardsShowEachChannelOnNowThenLater(t *testing.T) {
	now := at(8, 19, 42)
	show := prog("Criminal Minds", at(8, 18, 41), 79*time.Minute, "Series", "Crime", "Drama")
	show.SubTitle, show.Episode = "The Big Game (1)", "S02E14"
	song := prog("Cowboy Junkies", at(8, 19, 41), 3*time.Minute, "Music")
	song.SubTitle = "A Common Disaster"
	wire := prog("The Wire", at(13, 21, 0).Add(11*time.Second), time.Hour, "Series", "Crime")
	g := ersatztv.Guide{Channels: []ersatztv.GuideChannel{
		{Number: "1", Name: "Crime TV", Programs: []ersatztv.Program{show, wire}},
		{Number: "3", Name: "Music TV", Programs: []ersatztv.Program{song}},
		{Number: "4", Name: "Spooky TV", Programs: []ersatztv.Program{
			prog("Goosebumps", at(8, 19, 30), 30*time.Minute, "Series"),
			film("Backrooms", at(8, 21, 0), 110*time.Minute),
			film("Freaky Friday", at(9, 21, 0), 97*time.Minute),
		}},
		{Number: "6", Name: "Empty"},
	}}

	cards := standbyCards(g, now, sundayRules())
	var got []string
	for _, c := range cards {
		got = append(got, c.Channel+" "+c.Title+" | "+c.When)
	}
	want := []string{
		"1 Criminal Minds | 18 min left",
		"3 A Common Disaster | 2 min left",
		"4 Goosebumps | 18 min left",
		"4 Backrooms | Tonight 9:00 PM",
		"4 Freaky Friday | Tomorrow 9:00 PM",
		"1 The Wire | Sun 9:00 PM",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("cards:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if c := cards[0]; !c.Live || c.Meta != "S2 E14 · “The Big Game (1)”" || c.Genre != "Crime · Drama" {
		t.Errorf("show card: %+v", c)
	}
	if c := cards[1]; c.Meta != "Cowboy Junkies" || c.Genre != "Music video" {
		t.Errorf("music video card: %+v", c)
	}
	if c := cards[3]; c.Live || c.Kind != "MOVIE" || c.Meta != "2001 · PG · 1h 50m" || c.Poster == "" {
		t.Errorf("film card: %+v", c)
	}
	if c := cards[5]; c.Kind != "SUNDAY NIGHT" {
		t.Errorf("featured card: %+v", c)
	}
}

func TestStandbyCardsGroupAMarathon(t *testing.T) {
	now := at(8, 19, 0)
	start := at(12, 10, 0)
	var films []ersatztv.Program
	for i, title := range []string{
		"Harry Potter and the Sorcerer's Stone",
		"Harry Potter and the Chamber of Secrets",
		"Harry Potter and the Prisoner of Azkaban",
	} {
		films = append(films, film(title, start.Add(time.Duration(i)*(150*time.Minute)), 140*time.Minute))
	}
	// An ordinary evening of unrelated films is not a marathon.
	evening := []ersatztv.Program{
		film("Jeepers Creepers", at(10, 21, 0), 90*time.Minute),
		film("Freaky Friday", at(10, 22, 40), 97*time.Minute),
		film("Backrooms", at(11, 0, 30), 110*time.Minute),
	}
	g := ersatztv.Guide{Channels: []ersatztv.GuideChannel{
		{Number: "3", Name: "Music TV", Programs: films},
		{Number: "4", Name: "Spooky TV", Programs: evening},
	}}
	r := sundayRules()
	r.LaterMax = 10

	cards := standbyCards(g, now, r)
	var marathons []standbyCard
	for _, c := range cards {
		if c.Kind == "MARATHON" {
			marathons = append(marathons, c)
		}
		if strings.HasPrefix(c.Title, "Harry Potter and") {
			t.Errorf("a marathon film has its own card: %+v", c)
		}
	}
	if len(marathons) != 1 {
		t.Fatalf("got %d marathon cards, want 1: %+v", len(marathons), cards)
	}
	m := marathons[0]
	if m.Title != "Harry Potter Marathon" || m.Meta != "3 films" || m.When != "Sat from 10:00 AM" ||
		m.Genre != "Starting with Harry Potter and the Sorcerer's Stone" {
		t.Errorf("marathon card: %+v", m)
	}
	// The marathon, and two of the evening's three films: no channel gets
	// more than two.
	if len(cards) != 3 {
		t.Errorf("got %d cards, want the marathon and two of the other films: %+v", len(cards), cards)
	}

	// While it is on, the channel's card says so.
	cards = standbyCards(g, start.Add(time.Hour), r)
	if c := cards[0]; !c.Live || c.Kind != "MARATHON" {
		t.Errorf("during the marathon: %+v", c)
	}
}

func TestSeriesName(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"Harry Potter and the Sorcerer's Stone", "Harry Potter and the Chamber of Secrets", "Harry Potter"},
		{"Pirates of the Caribbean: The Curse of the Black Pearl", "Pirates of the Caribbean: Dead Man's Chest", "Pirates of the Caribbean"},
		{"Scream", "Scream 2", "Scream"},
		{"The Lord of the Rings: The Two Towers", "The Lord of the Rings: The Return of the King", "The Lord of the Rings"},
		{"The Mummy", "The Matrix", ""},
		{"Jeepers Creepers", "Freaky Friday", ""},
	} {
		got := seriesName(commonWords(strings.Fields(tc.a), strings.Fields(tc.b)))
		if got != tc.want {
			t.Errorf("%q / %q: got %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestStandbyCardsLaterIsOnePerTitleAndCapped(t *testing.T) {
	now := at(8, 12, 0)
	var ps []ersatztv.Program
	for d := 8; d <= 20; d++ {
		ps = append(ps, film("Backrooms", at(d, 21, 0), 110*time.Minute))
	}
	ps = append(ps, film("Freaky Friday", at(9, 9, 0), 97*time.Minute))
	g := ersatztv.Guide{Channels: []ersatztv.GuideChannel{{Number: "4", Programs: ps}}}

	cards := standbyCards(g, now, standbyRules{LaterDays: 7, LaterMax: 5})
	if len(cards) != 2 || cards[0].Title != "Backrooms" || cards[0].When != "Tonight 9:00 PM" ||
		cards[1].Title != "Freaky Friday" || cards[1].When != "Tomorrow 9:00 AM" {
		t.Errorf("cards: %+v", cards)
	}
	if got := standbyCards(g, now, standbyRules{LaterDays: 7, LaterMax: 0}); len(got) != 0 {
		t.Errorf("later_max 0 still gave %d cards", len(got))
	}
}

func TestStandbyCardsSayWhatIsNextOnAChannelWithAGap(t *testing.T) {
	now := at(8, 19, 42)
	g := ersatztv.Guide{Channels: []ersatztv.GuideChannel{{Number: "2", Programs: []ersatztv.Program{
		prog("The Joy of Painting", at(8, 20, 0), 30*time.Minute, "Series"),
	}}}}
	cards := standbyCards(g, now, standbyRules{LaterDays: 7, LaterMax: 5})
	if len(cards) != 1 || cards[0].Live || cards[0].When != "Tonight 8:00 PM" {
		t.Errorf("cards: %+v", cards)
	}
}

func TestWhenText(t *testing.T) {
	now := at(8, 12, 0)
	for _, tc := range []struct {
		t    time.Time
		from bool
		want string
	}{
		{at(8, 14, 0), false, "Today 2:00 PM"},
		{at(8, 21, 0), false, "Tonight 9:00 PM"},
		{at(9, 0, 30), false, "Tomorrow 12:30 AM"},
		{at(12, 10, 0), true, "Sat from 10:00 AM"},
		{at(15, 21, 0), false, "Dec 15 9:00 PM"},
	} {
		if got := whenText(now, tc.t, false, tc.from); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.t, got, tc.want)
		}
	}
	if got := whenText(now, at(8, 21, 0), true, false); got != "Tonight 21:00" {
		t.Errorf("24-hour: %q", got)
	}
}

func TestTimeLeftAndFilmLength(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Second: "1 min left", 18 * time.Minute: "18 min left",
		time.Hour: "1h left", 70*time.Minute + 10*time.Second: "1h 11m left",
	} {
		if got := timeLeft(d); got != want {
			t.Errorf("timeLeft(%v) = %q, want %q", d, got, want)
		}
	}
	for d, want := range map[time.Duration]string{
		45 * time.Minute: "45m", 2 * time.Hour: "2h", 110 * time.Minute: "1h 50m",
	} {
		if got := filmLength(d); got != want {
			t.Errorf("filmLength(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestFitLines(t *testing.T) {
	lines := fitLines("SpaceGrotesk-Bold", 50, colW, "American Crime Story", 2)
	if len(lines) != 2 || lines[0] != "American" || lines[1] != "Crime Story" {
		t.Errorf("wrapped: %q", lines)
	}
	lines = fitLines("SpaceGrotesk-Bold", 50, colW, "Honey, I Shrunk the Kids: The TV Show Goes On and On", 2)
	if len(lines) != 2 || !strings.HasSuffix(lines[1], "…") {
		t.Errorf("too long for two lines: %q", lines)
	}
	for _, l := range lines {
		if w := textWidth("SpaceGrotesk-Bold", 50, l); w > colW {
			t.Errorf("%q is %.0f wide, over %d", l, w, colW)
		}
	}
	if got := shorten("Inter-Regular", 24, 100, "Comedy · Drama · Kids · Mystery"); !strings.HasSuffix(got, "…") ||
		textWidth("Inter-Regular", 24, got) > 100 {
		t.Errorf("shorten: %q", got)
	}
}

func TestStandbyASSDrawsTheCard(t *testing.T) {
	now := at(8, 19, 42)
	live := standbyCard{Live: true, Kind: "MOVIE", When: "18 min left", Channel: "4", ChannelName: "Spooky TV",
		Title: `{\fs200} Backrooms`, Meta: "2026 · R · 1h 50m", Genre: "Horror",
		Start: at(8, 19, 0), Stop: at(8, 20, 0)}
	later := standbyCard{Kind: "SUNDAY NIGHT", When: "Sun 9:00 PM", Channel: "1", ChannelName: "Crime TV", Title: "The Wire"}

	got := standbyASS(standbyInfo{Now: now, Cards: []standbyCard{live, later}, Card: 0, Poster: posterShown})
	for _, want := range []string{"ON NOW · MOVIE", "18 min left", "Ch 4 · Spooky TV", "Backrooms", "7:00 PM", "8:00 PM"} {
		if !strings.Contains(got, want) {
			t.Errorf("live card: missing %q", want)
		}
	}
	if strings.Contains(got, `{\fs200}`) || strings.Contains(got, "No channel") {
		t.Errorf("live card:\n%s", got)
	}

	got = standbyASS(standbyInfo{Now: now, Cards: []standbyCard{live, later}, Card: 1, Poster: posterNone})
	for _, want := range []string{"LATER · SUNDAY NIGHT", "Sun 9:00 PM", "The Wire", "Channel 1"} {
		if !strings.Contains(got, want) {
			t.Errorf("later card with no poster: missing %q", want)
		}
	}

	got = standbyASS(standbyInfo{Now: now})
	if !strings.Contains(got, "No channel") {
		t.Errorf("with no guide, the card should say no channel is selected:\n%s", got)
	}
}

func TestPosterGeometryScalesWithTheScreen(t *testing.T) {
	x, y, w, h := posterGeometry(1920, 1080)
	if x != posterX || y != posterY || w != posterW || h != posterH {
		t.Errorf("1080p: %d,%d %dx%d", x, y, w, h)
	}
	x, y, w, h = posterGeometry(3840, 2160)
	if x != 2*posterX || y != 2*posterY || w != 2*posterW || h != 2*posterH {
		t.Errorf("4K: %d,%d %dx%d", x, y, w, h)
	}
}

func TestPosterBGRARoundsCornersAndPremultiplies(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 30, 45))
	for i := range img.Pix {
		img.Pix[i] = 200
	}
	out := posterBGRA(img, 60, 90, 10, 1)
	if len(out) != 60*90*4 {
		t.Fatalf("got %d bytes", len(out))
	}
	if a := out[3]; a != 0 {
		t.Errorf("corner pixel alpha %d, want 0", a)
	}
	mid := (45*60 + 30) * 4
	if out[mid] != 200 || out[mid+3] != 255 {
		t.Errorf("middle pixel %v", out[mid:mid+4])
	}
}

func TestStandbyCardPosterIsShownAsAnOverlay(t *testing.T) {
	h := newHarness(t, nil)
	h.syncChannels(t)
	ctx := context.Background()
	now := h.clock.Now()

	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 20, 30))
	for i := 0; i < 20*30; i++ {
		img.Set(i%20, i/20, color.RGBA{200, 10, 10, 255})
	}
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	h.etv.SetArtwork("/iptv/artwork/posters/abc.png", buf.Bytes())
	p := film("Backrooms", now.Add(-10*time.Minute), time.Hour)
	p.Poster = "http://127.0.0.1:8409/iptv/artwork/posters/abc.png?v=1"
	h.etv.SetGuide(ersatztv.XMLTV{
		Programs: map[string][]ersatztv.Program{"C1": {p}},
		Numbers:  map[string]string{"C1": "1"},
	})

	if err := h.app.media.ShowNoChannel(ctx); err != nil {
		t.Fatal(err)
	}
	h.app.updateStandbyInfo(ctx)
	h.app.refreshStandbyGuide(ctx)
	h.app.updateStandbyInfo(ctx)

	adds := h.player.CallsNamed("overlay-add")
	if len(adds) != 1 {
		t.Fatalf("overlay-add calls: %v", adds)
	}
	args := adds[0].Args
	path, _ := args[4].(string)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("poster file: %v", err)
	}
	if st.Size() != int64(posterW*posterH*4) {
		t.Errorf("poster file is %d bytes, want %d", st.Size(), posterW*posterH*4)
	}
	var ass string
	for _, c := range h.player.CallsNamed("osd-overlay") {
		if s, ok := c.Args[3].(string); ok {
			ass = s
		}
	}
	if !strings.Contains(ass, "ON NOW · MOVIE") || !strings.Contains(ass, "Backrooms") {
		t.Errorf("card not drawn:\n%s", ass)
	}

	// A channel is chosen: the poster goes with the rest.
	if err := h.app.media.SelectBand(ctx, 0); err != nil {
		t.Fatal(err)
	}
	h.app.updateStandbyInfo(ctx)
	if got := h.player.CallsNamed("overlay-remove"); len(got) != 1 {
		t.Errorf("overlay-remove calls: %v", got)
	}
}

func TestArtworkLinksStayOnTheServer(t *testing.T) {
	for _, bad := range []string{
		"http://evil.example/secret", "/etc/passwd", "http://etv/iptv/artwork/../channels.m3u",
		"http://etv/iptv/artwork/%2e%2e/x",
	} {
		if _, err := ersatztv.ArtworkRequestPath(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	p, err := ersatztv.ArtworkRequestPath("http://elsewhere:1/iptv/artwork/posters/A.jpg?v=2")
	if err != nil || p != "/iptv/artwork/posters/A.jpg" {
		t.Errorf("got %q, %v", p, err)
	}
}

func TestHighlightsAreTheStandbyCards(t *testing.T) {
	h := newHarness(t, nil)
	h.syncChannels(t)
	now := h.clock.Now()
	show := prog("The Joy of Painting", now.Add(-10*time.Minute), time.Hour, "Series")
	show.Still = "http://127.0.0.1:8409/iptv/artwork/thumbnails/S.jpg"
	h.etv.SetGuide(ersatztv.XMLTV{
		Programs: map[string][]ersatztv.Program{
			"C1": {show},
			"C2": {film("Backrooms", now.Add(5*time.Hour), 110*time.Minute)},
		},
		Numbers: map[string]string{"C1": "1", "C2": "2"},
	})
	got, err := h.app.Highlights(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d cards: %+v", len(got), got)
	}
	live, later := got[0], got[1]
	if !live.Live || live.Channel != "1" || live.Still == "" || live.When != "" || live.Stop.IsZero() {
		t.Errorf("live card: %+v", live)
	}
	if later.Live || later.Kind != "MOVIE" || later.Title != "Backrooms" || later.When == "" || later.Poster == "" || later.Start.IsZero() {
		t.Errorf("later card: %+v", later)
	}
}

func TestAHolidayBlockOfFilmsIsAMarathon(t *testing.T) {
	block := func(day time.Time) []ersatztv.Program {
		var ps []ersatztv.Program
		for i, title := range []string{"Elf", "Home Alone", "The Polar Express", "Jingle All the Way"} {
			ps = append(ps, film(title, day.Add(time.Duration(i)*2*time.Hour), 100*time.Minute))
		}
		return ps
	}
	r := standbyRules{LaterDays: 30, LaterMax: 5}
	for _, tc := range []struct {
		start time.Time
		want  string
	}{
		{time.Date(2026, 12, 24, 12, 0, 0, 0, cardsLoc), "Christmas Marathon"},
		{time.Date(2026, 12, 25, 9, 0, 0, 0, cardsLoc), "Christmas Marathon"},
		{time.Date(2026, 10, 31, 14, 0, 0, 0, cardsLoc), "Halloween Marathon"},
		{time.Date(2026, 12, 20, 12, 0, 0, 0, cardsLoc), ""},
	} {
		g := ersatztv.Guide{Channels: []ersatztv.GuideChannel{{Number: "3", Programs: block(tc.start)}}}
		cards := standbyCards(g, tc.start.Add(-48*time.Hour), r)
		got := ""
		for _, c := range cards {
			if c.Kind == "MARATHON" {
				got = c.Title
			}
		}
		if got != tc.want {
			t.Errorf("%s: marathon %q, want %q (cards %+v)", tc.start.Format("Jan 2"), got, tc.want, cards)
		}
		if tc.want != "" && (len(cards) != 1 || cards[0].Meta != "4 films" || !strings.HasPrefix(cards[0].Genre, "Starting with Elf")) {
			t.Errorf("%s: cards %+v", tc.start.Format("Jan 2"), cards)
		}
	}
}

func TestNoChannelGetsMoreThanTwoLaterCards(t *testing.T) {
	now := at(8, 12, 0)
	var busy []ersatztv.Program
	for i, title := range []string{"Elf", "Jumanji", "Hook", "Big", "Clue"} {
		busy = append(busy, film(title, at(9, 8+3*i, 0), 100*time.Minute))
	}
	g := ersatztv.Guide{Channels: []ersatztv.GuideChannel{
		{Number: "3", Programs: busy},
		{Number: "4", Programs: []ersatztv.Program{film("Backrooms", at(12, 21, 0), 110*time.Minute)}},
	}}
	cards := standbyCards(g, now, standbyRules{LaterDays: 7, LaterMax: 5})
	var got []string
	for _, c := range cards {
		got = append(got, c.Channel+" "+c.Title)
	}
	if strings.Join(got, ", ") != "3 Elf, 3 Jumanji, 4 Backrooms" {
		t.Errorf("cards: %v", got)
	}
}

func TestALongHeadlineShrinksToFit(t *testing.T) {
	if got := fitSize("SpaceGrotesk-Medium", 36, 28, colW, "Tonight 9:00 PM"); got != 36 {
		t.Errorf("a short headline: size %d, want 36", got)
	}
	got := fitSize("SpaceGrotesk-Medium", 36, 28, colW, "Tomorrow from 2:00 PM")
	if got >= 36 || textWidth("SpaceGrotesk-Medium", float64(got), "Tomorrow from 2:00 PM") > colW {
		t.Errorf("a marathon's headline: size %d does not fit", got)
	}
}

func TestEachChannelsHolidayMarathonIsItsOwnCard(t *testing.T) {
	eve := time.Date(2026, 12, 24, 0, 0, 0, 0, cardsLoc)
	block := func(titles ...string) []ersatztv.Program {
		var ps []ersatztv.Program
		for i, title := range titles {
			ps = append(ps, film(title, eve.Add(time.Duration(i)*2*time.Hour), 110*time.Minute))
		}
		return ps
	}
	g := ersatztv.Guide{Channels: []ersatztv.GuideChannel{
		{Number: "1", Name: "Crime TV", Programs: block("Clue", "Fargo", "Zodiac")},
		{Number: "3", Name: "Music TV", Programs: block("Barbie", "Wicked", "Wonka")},
		{Number: "4", Name: "Spooky TV", Programs: block("Scream", "Get Out", "Violent Night")},
		{Number: "5", Name: "JoC TV", Programs: block("Elf", "Home Alone", "The Santa Clause")},
	}}
	cards := standbyCards(g, eve.Add(-5*time.Hour), standbyRules{LaterDays: 7, LaterMax: 5})
	var got []string
	for _, c := range cards {
		if c.Kind == "MARATHON" && c.Title == "Christmas Marathon" {
			got = append(got, c.Channel)
		}
	}
	if strings.Join(got, ",") != "1,3,4,5" {
		t.Errorf("Christmas Marathon cards on channels %v, want 1,3,4,5: %+v", got, cards)
	}
}

func TestAMarathonCountsEachFilmOnce(t *testing.T) {
	eve := time.Date(2026, 12, 24, 0, 0, 0, 0, cardsLoc)
	var ps []ersatztv.Program
	for i, title := range []string{"Elf", "Home Alone", "Elf", "Home Alone", "The Santa Clause", "Elf"} {
		ps = append(ps, film(title, eve.Add(time.Duration(i)*2*time.Hour), 110*time.Minute))
	}
	g := ersatztv.Guide{Channels: []ersatztv.GuideChannel{{Number: "5", Programs: ps}}}
	cards := standbyCards(g, eve.Add(-5*time.Hour), standbyRules{LaterDays: 7, LaterMax: 5})
	if len(cards) != 1 || cards[0].Meta != "3 films" {
		t.Errorf("cards: %+v", cards)
	}
}
