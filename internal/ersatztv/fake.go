package ersatztv

import (
	"context"
	"fmt"
	"sync"
)

// Fake is an in-memory API for tests and for running the daemon on a development
// machine with no ErsatzTV installed.
type Fake struct {
	mu       sync.Mutex
	channels []Channel
	guide    XMLTV
	// Err, when set, is returned by Channels and Ping, simulating a server that
	// is down or still starting.
	Err error
	// Base is reported by BaseURL.
	Base string
	// calls counts Channels invocations so tests can assert on refresh behavior.
	calls int
	// guideReads counts Guide invocations, for the schedule's caching.
	guideReads int
	// artwork is served by Artwork, by request path.
	artwork map[string][]byte
	// WarmUpFailures is how many WarmUp calls fail before they succeed; a
	// negative number fails them all. warmUps counts the calls.
	WarmUpFailures int
	warmUps        int
}

// NewFake returns a fake with the given channels.
func NewFake(channels ...Channel) *Fake {
	return &Fake{channels: channels, Base: "http://fake.ersatztv"}
}

// Channels returns the configured channels.
func (f *Fake) Channels(context.Context) ([]Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.Err != nil {
		return nil, f.Err
	}
	out := append([]Channel(nil), f.channels...)
	SortChannels(out)
	return out, nil
}

// SetChannels replaces the channel list, standing in for a user editing their
// channels in the ErsatzTV web UI.
func (f *Fake) SetChannels(chs ...Channel) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channels = chs
}

// SetError makes subsequent calls fail.
func (f *Fake) SetError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Err = err
}

// CallCount reports how many times Channels has been called.
func (f *Fake) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// StreamURL builds a predictable fake URL.
func (f *Fake) StreamURL(c Channel) string {
	return f.BaseURL() + "/iptv/channel/" + c.Number + ".m3u8"
}

// Guide returns the configured guide.
func (f *Fake) Guide(context.Context) (XMLTV, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.guideReads++
	if f.Err != nil {
		return XMLTV{}, f.Err
	}
	if f.guide.Programs == nil {
		return XMLTV{Programs: map[string][]Program{}, Numbers: map[string]string{}}, nil
	}
	return f.guide, nil
}

// GuideReads reports how many times the schedule has been fetched.
func (f *Fake) GuideReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.guideReads
}

// SetGuide replaces the schedule the fake serves.
func (f *Fake) SetGuide(x XMLTV) {
	f.mu.Lock()
	f.guide = x
	f.mu.Unlock()
}

// WarmUp fails the first WarmUpFailures calls, then succeeds.
func (f *Fake) WarmUp(context.Context, Channel) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.warmUps++
	if f.WarmUpFailures < 0 || f.warmUps <= f.WarmUpFailures {
		return fmt.Errorf("%w: not ready yet", ErrUnavailable)
	}
	return nil
}

// WarmUps reports how many times WarmUp was called.
func (f *Fake) WarmUps() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.warmUps
}

// Artwork serves an image set with SetArtwork.
func (f *Fake) Artwork(_ context.Context, src string) ([]byte, error) {
	path, err := ArtworkRequestPath(src)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	b, ok := f.artwork[path]
	if !ok {
		return nil, fmt.Errorf("%w: no artwork at %s", ErrUnavailable, path)
	}
	return b, nil
}

// SetArtwork makes an image available at an artwork path.
func (f *Fake) SetArtwork(path string, image []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.artwork == nil {
		f.artwork = map[string][]byte{}
	}
	f.artwork[path] = image
}

// Ping reports the configured error.
func (f *Fake) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Err
}

// BaseURL reports the fake address.
func (f *Fake) BaseURL() string {
	if f.Base == "" {
		return "http://fake.ersatztv"
	}
	return f.Base
}

var _ API = (*Fake)(nil)
