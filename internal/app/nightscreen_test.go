package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bradsheets/timeblaster/internal/alarm"
	"github.com/bradsheets/timeblaster/internal/config"
	"github.com/bradsheets/timeblaster/internal/input"
)

const nightBlack = "m -200 -200 l 2120 -200 2120 1280 -200 1280"

func drawnStandby(h *harness) string {
	h.app.standbyMu.Lock()
	defer h.app.standbyMu.Unlock()
	return h.app.standbyDrawn
}

func onStandby(t *testing.T, h *harness) {
	t.Helper()
	h.syncChannels(t)
	time.Sleep(50 * time.Millisecond) // let the knob's standby request land
	if err := h.app.media.ShowNoChannel(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.app.updateStandbyInfo(context.Background())
	if !h.app.media.ShowingNoChannelScreen() || drawnStandby(h) == "" {
		t.Fatal("the standby screen is not up")
	}
}

func TestTheStandbyScreenDimsAfterThirtyIdleMinutes(t *testing.T) {
	h := newHarness(t, nil)
	onStandby(t, h)
	ctx := context.Background()

	h.clock.Advance(29 * time.Minute)
	h.app.updateStandbyInfo(ctx)
	if strings.Contains(drawnStandby(h), nightBlack) {
		t.Fatal("dimmed after 29 minutes")
	}

	h.clock.Advance(2 * time.Minute)
	h.app.updateStandbyInfo(ctx)
	if !strings.Contains(drawnStandby(h), nightBlack) {
		t.Fatalf("not dimmed after 31 minutes:\n%s", drawnStandby(h))
	}

	// Any control wakes it.
	h.app.OnModeSelect(input.ModeSelect{Band: int(h.app.wantMode.Load())})
	h.app.updateStandbyInfo(ctx)
	if strings.Contains(drawnStandby(h), nightBlack) {
		t.Error("still dim after a knob was turned")
	}
}

func TestAPlayingChannelNeverCountsTowardDimming(t *testing.T) {
	h := newHarness(t, nil)
	onAChannel(t, h)
	ctx := context.Background()
	h.app.updateStandbyInfo(ctx)

	// Hours of television, untouched.
	h.clock.Advance(3 * time.Hour)
	h.app.updateStandbyInfo(ctx)

	// Then the standby screen: it starts bright, with the full wait ahead.
	if err := h.app.media.ShowNoChannel(ctx); err != nil {
		t.Fatal(err)
	}
	h.app.updateStandbyInfo(ctx)
	if d := drawnStandby(h); d == "" || strings.Contains(d, nightBlack) {
		t.Fatalf("standby after a long program is dim or missing:\n%s", d)
	}
	h.clock.Advance(31 * time.Minute)
	h.app.updateStandbyInfo(ctx)
	if !strings.Contains(drawnStandby(h), nightBlack) {
		t.Error("did not dim after 31 minutes on standby")
	}
}

func TestDimAfterZeroNeverDims(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Standby.DimAfter = config.Dur(0) })
	onStandby(t, h)
	h.clock.Advance(10 * time.Hour)
	h.app.updateStandbyInfo(context.Background())
	if strings.Contains(drawnStandby(h), nightBlack) {
		t.Error("dimmed with dim_after = 0")
	}
}

func TestNightASS(t *testing.T) {
	now := at(8, 2, 47)
	card := standbyCard{Live: true, Channel: "1", Title: "Criminal Minds", When: "22 min left"}
	in := standbyInfo{Now: now, Dim: true, DimLevel: 0.8, Cards: []standbyCard{card}, Poster: posterShown,
		Next: &alarm.Upcoming{At: at(8, 6, 30)}}
	got := standbyASS(in)
	for _, want := range []string{nightBlack, "}2:47\n", "}AM\n", "Alarm 6:30 AM", "ON NOW · CH 1", "Criminal Minds", "22 min left"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// Dimmed: the clock's white at 80% is C2BECC, as ASS's BGR.
	if !strings.Contains(got, `\c&HCCBEC2&`) {
		t.Errorf("the clock is not at 80%%:\n%s", got)
	}
	for _, gone := range []string{"Wi-Fi", "Next alarm", "LATER"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q is on the night screen", gone)
		}
	}

	// No alarm: no alarm line. A later card says when and where.
	in.Next = nil
	in.Cards = []standbyCard{{Kind: "MOVIE", Channel: "4", Title: "Backrooms", When: "Tonight 9:00 PM"}}
	got = standbyASS(in)
	if strings.Contains(got, "Alarm") {
		t.Error("an alarm line with no alarm set")
	}
	for _, want := range []string{"LATER · MOVIE", "Tonight 9:00 PM · Ch 4"} {
		if !strings.Contains(got, want) {
			t.Errorf("later card: missing %q", want)
		}
	}
}

func TestTheNightScreenDriftsAndStaysOnScreen(t *testing.T) {
	start := at(8, 0, 0)
	seen := map[[2]int]bool{}
	for s := 0; s < int(nightDriftPeriod/time.Second); s += 7 {
		x, y := nightPosition(start.Add(time.Duration(s) * time.Second))
		if x < nightMarginX || y < nightMarginY || x+nightW > standbyResX-nightMarginX || y+nightH > standbyResY-nightMarginY {
			t.Fatalf("at %ds the group is at %d,%d, off the safe area", s, x, y)
		}
		seen[[2]int{x, y}] = true
	}
	if len(seen) < 300 {
		t.Errorf("only %d distinct positions in an hour", len(seen))
	}
	x1, y1 := nightPosition(start)
	x2, y2 := nightPosition(start.Add(500 * time.Millisecond))
	if x1 != x2 || y1 != y2 {
		t.Error("moved within a second")
	}
}

func TestOpeningTheAppWakesTheNightScreen(t *testing.T) {
	h := newHarness(t, nil)
	onStandby(t, h)
	ctx := context.Background()
	h.clock.Advance(31 * time.Minute)
	h.app.updateStandbyInfo(ctx)
	if !strings.Contains(drawnStandby(h), nightBlack) {
		t.Fatal("not dimmed after 31 minutes")
	}
	h.app.NoteActivity()
	h.app.updateStandbyInfo(ctx)
	if strings.Contains(drawnStandby(h), nightBlack) {
		t.Error("still dim after the app was opened")
	}
}
