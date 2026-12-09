package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

type fakeHighlights struct {
	cards []Highlight
	err   error
}

func (f fakeHighlights) Highlights(context.Context) ([]Highlight, error) { return f.cards, f.err }

func TestTheHighlightsAPI(t *testing.T) {
	f := newFixture(t)
	// None wired: an empty list, not an error, so the Home tab shows the TV's card alone.
	rec := f.do(t, http.MethodGet, "/api/highlights", "")
	if rec.Code != http.StatusOK || rec.Body.String() != "{\"cards\":[]}\n" {
		t.Errorf("no service: %d %q", rec.Code, rec.Body)
	}

	now := time.Now()
	f.srv.deps.Highlights = fakeHighlights{cards: []Highlight{
		{Live: true, Channel: "2", ChannelName: "Vibe TV", Title: "The Joy of Painting", Start: now, Stop: now.Add(time.Hour),
			Poster: "http://127.0.0.1:8409/iptv/artwork/posters/P.jpg"},
		{Kind: "MOVIE", Channel: "4", Title: "Backrooms", When: "Tonight 9:00 PM", Start: now.Add(5 * time.Hour)},
	}}
	rec = f.do(t, http.MethodGet, "/api/highlights", "")
	var got struct{ Cards []Highlight }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Cards) != 2 {
		t.Fatalf("%d %s (%v)", rec.Code, rec.Body, err)
	}
	if !got.Cards[0].Live || got.Cards[0].Poster == "" || got.Cards[1].When != "Tonight 9:00 PM" {
		t.Errorf("cards: %+v", got.Cards)
	}

	f.srv.deps.Highlights = fakeHighlights{err: errors.New("ErsatzTV is down")}
	if rec := f.do(t, http.MethodGet, "/api/highlights", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("guide unavailable: status %d, want 503", rec.Code)
	}
}

type countingActivity struct{ n int }

func (c *countingActivity) NoteActivity() { c.n++ }

func TestOpeningTheAppWakesTheTimeblaster(t *testing.T) {
	f := newFixture(t)
	// Not wired: still a quiet success, so the app never shows an error for it.
	if rec := f.do(t, http.MethodPost, "/api/wake", ""); rec.Code != http.StatusNoContent {
		t.Errorf("no service: status %d, want 204", rec.Code)
	}
	act := &countingActivity{}
	f.srv.deps.Activity = act
	if rec := f.do(t, http.MethodPost, "/api/wake", ""); rec.Code != http.StatusNoContent || act.n != 1 {
		t.Errorf("status %d, activity noted %d times", rec.Code, act.n)
	}
}
