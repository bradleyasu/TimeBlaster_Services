package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bradsheets/timeblaster/internal/alarm"
)

func TestStandbyASSShowsTheClockAlarmAndWiFi(t *testing.T) {
	loc := time.FixedZone("EST", -5*3600)
	now := time.Date(2026, 12, 8, 21, 41, 0, 0, loc) // a Tuesday
	in := standbyInfo{Now: now, WiFi: true,
		Next: &alarm.Upcoming{Label: "Work", At: time.Date(2026, 12, 9, 6, 45, 0, 0, loc)}}

	got := standbyASS(in)
	for _, want := range []string{"Tuesday, December 8", "}9:41{", " PM", "Tomorrow, 6:45 AM · Work", "Wi-Fi connected"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	in.Clock24h = true
	in.WiFi = false
	in.Next = nil
	got = standbyASS(in)
	for _, want := range []string{"}21:41\n", "None set", "Wi-Fi offline"} {
		if !strings.Contains(got, want) {
			t.Errorf("24-hour, offline, no alarm: missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, " PM") {
		t.Error("a 24-hour clock still says PM")
	}
}

func TestStandbyASSEscapesAlarmLabels(t *testing.T) {
	// A label is typed by the user; braces in it must not become ASS markup.
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	got := standbyASS(standbyInfo{Now: now,
		Next: &alarm.Upcoming{Label: `{\fs200}Big`, At: now.Add(time.Hour)}})
	if strings.Contains(got, `{\fs200}`) {
		t.Errorf("a label's markup reached the overlay unescaped:\n%s", got)
	}
}

func TestDescribeNextAlarm(t *testing.T) {
	now := time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC) // Tuesday
	for _, tc := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 12, 8, 23, 30, 0, 0, time.UTC), "Today, 11:30 PM"},
		{time.Date(2026, 12, 9, 6, 45, 0, 0, time.UTC), "Tomorrow, 6:45 AM"},
		{time.Date(2026, 12, 11, 7, 0, 0, 0, time.UTC), "Friday, 7:00 AM"},
	} {
		if got := describeNextAlarm(now, tc.at, false); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.at, got, tc.want)
		}
	}
	if got := describeNextAlarm(now, time.Date(2026, 12, 9, 6, 45, 0, 0, time.UTC), true); got != "Tomorrow, 06:45" {
		t.Errorf("24-hour: %q", got)
	}
}

func TestStandbyInfoIsDrawnOnTheNoChannelScreenOnly(t *testing.T) {
	h := newHarness(t, nil)
	h.syncChannels(t)
	ctx := context.Background()
	overlays := func() []string {
		var out []string
		for _, c := range h.player.CallsNamed("osd-overlay") {
			if id, _ := c.Args[1].(int); id == standbyOverlayID {
				kind, _ := c.Args[2].(string)
				out = append(out, kind)
			}
		}
		return out
	}

	// Nothing on screen yet: nothing to draw.
	h.app.updateStandbyInfo(ctx)
	if got := overlays(); len(got) != 0 {
		t.Fatalf("drew before the no-channel screen was up: %v", got)
	}

	if err := h.app.media.ShowNoChannel(ctx); err != nil {
		t.Fatal(err)
	}
	h.app.updateStandbyInfo(ctx)
	h.app.updateStandbyInfo(ctx) // unchanged: not sent again
	if got := overlays(); len(got) != 1 || got[0] != "ass-events" {
		t.Fatalf("on the no-channel screen: %v, want one draw", got)
	}

	if err := h.app.media.SelectBand(ctx, 0); err != nil {
		t.Fatal(err)
	}
	h.app.updateStandbyInfo(ctx)
	if got := overlays(); len(got) != 2 || got[1] != "none" {
		t.Errorf("after a channel was chosen: %v, want it taken down", got)
	}
}
