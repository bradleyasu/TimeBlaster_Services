package media

import (
	"context"
	"testing"
	"time"
)

// loads counts the channel streams handed to the player.
func (f *fixture) loads() int { return len(f.player.CallsNamed("loadfile")) }

// tuneInBackground selects channel 1 and reports when SelectChannel returns.
func tuneInBackground(t *testing.T, f *fixture) <-chan error {
	t.Helper()
	if err := f.svc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.svc.SelectBand(context.Background(), 0) }()
	return done
}

// advanceUntil moves the fake clock in steps until done fires, or fails after
// a generous real-time limit -- the warm-up must always finish.
func advanceUntil(t *testing.T, f *fixture, done <-chan error, step time.Duration) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("SelectBand: %v", err)
			}
			return
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the first tune never finished: the warm-up must be bounded")
		}
		f.clock.Advance(step)
		time.Sleep(time.Millisecond)
	}
}

func TestAReadyStreamIsTunedAtOnce(t *testing.T) {
	f := newFixture(t, chans()...)
	done := tuneInBackground(t, f)
	advanceUntil(t, f, done, 0)
	if f.etv.WarmUps() != 1 || f.loads() != 1 {
		t.Errorf("warm-up checks %d, loads %d; want one of each", f.etv.WarmUps(), f.loads())
	}
}

func TestTheFirstTuneWaitsForErsatzTVToServeIt(t *testing.T) {
	f := newFixture(t, chans()...)
	f.etv.WarmUpFailures = 3
	done := tuneInBackground(t, f)
	// Before it is ready, nothing is loaded: the startup screen stays up.
	time.Sleep(20 * time.Millisecond)
	if f.loads() != 0 {
		t.Fatal("tuned before ErsatzTV was serving the channel")
	}
	advanceUntil(t, f, done, 250*time.Millisecond)
	if f.etv.WarmUps() != 4 || f.loads() != 1 {
		t.Errorf("warm-up checks %d, loads %d; want 4 and 1", f.etv.WarmUps(), f.loads())
	}
}

func TestTheFirstTuneGivesUpWaitingAndTunesAnyway(t *testing.T) {
	f := newFixture(t, chans()...)
	f.etv.WarmUpFailures = -1 // never ready
	done := tuneInBackground(t, f)
	advanceUntil(t, f, done, 500*time.Millisecond)
	if f.loads() != 1 {
		t.Errorf("loads %d: a stream that never warms up must still be tuned", f.loads())
	}
	if n := f.etv.WarmUps(); n < 2 || n > int(warmUpLimit/warmUpPause)+1 {
		t.Errorf("%d checks; want a bounded number, at most %d", n, int(warmUpLimit/warmUpPause)+1)
	}
}

func TestOnlyTheFirstTuneWarmsUp(t *testing.T) {
	f := newFixture(t, chans()...)
	done := tuneInBackground(t, f)
	advanceUntil(t, f, done, 0)
	f.etv.WarmUpFailures = -1 // would wait, if it were asked
	if err := f.svc.SelectBand(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if f.etv.WarmUps() != 1 || f.loads() != 2 {
		t.Errorf("warm-up checks %d, loads %d; a later tune must not wait", f.etv.WarmUps(), f.loads())
	}
}
