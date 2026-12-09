package app

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg" // ErsatzTV's posters
	_ "image/png"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Posters for the standby card. libass draws only text and shapes, so a poster
// is its own overlay: mpv's overlay-add, which shows a raw BGRA image from a
// file at a position in screen pixels.
//
// Each poster is fetched from ErsatzTV once, scaled to the card at the
// screen's resolution, given the card's rounded corners and written to the
// runtime directory. mpv maps the file while it is on screen, so a file is
// never rewritten: each poster and size gets its own name, and files are
// removed only when nothing shows them.

// posterOverlayID is the standby poster's overlay-add slot. overlay-add's slots
// are separate from osd-overlay's, and nothing else uses them.
const posterOverlayID = 1

// posterRetry is how long a poster that could not be fetched is left before
// trying again.
const posterRetry = 10 * time.Minute

// posterMaxBytes bounds a poster's download and its decoded size.
const (
	posterMaxBytes  = 4 << 20
	posterMaxPixels = 4096 * 4096
)

// posterStyle is how a poster is prepared: its size in screen pixels, the
// radius of its corners, and its brightness as a percentage. The standby card
// and the night screen show the same poster in two styles.
type posterStyle struct {
	w, h, radius, bright int
}

type posterKey struct {
	src   string
	style posterStyle
}

// posterJob is one poster to have ready, in one style.
type posterJob struct {
	src   string
	style posterStyle
}

type posterEntry struct {
	path     string
	failedAt time.Time
}

// posterCache holds the prepared posters.
type posterCache struct {
	dir   string
	fetch func(ctx context.Context, src string) ([]byte, error)
	now   func() time.Time

	mu      sync.Mutex
	entries map[posterKey]*posterEntry
}

func newPosterCache(dir string, fetch func(context.Context, string) ([]byte, error), now func() time.Time) *posterCache {
	// Anything left from a previous run is stale and unreferenced.
	_ = os.RemoveAll(dir)
	return &posterCache{dir: dir, fetch: fetch, now: now, entries: map[posterKey]*posterEntry{}}
}

// lookup reports a poster's state, and its file once it is ready.
func (c *posterCache) lookup(src string, style posterStyle) (string, posterState) {
	if src == "" || style.w <= 0 || style.h <= 0 {
		return "", posterNone
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[posterKey{src, style}]
	switch {
	case !ok:
		return "", posterLoading
	case e.path != "":
		return e.path, posterShown
	}
	return "", posterNone
}

// prepare makes the posters in jobs ready, and forgets the others -- except
// keep, the file on screen now, which mpv still has mapped.
func (c *posterCache) prepare(ctx context.Context, jobs []posterJob, keep string) {
	want := map[posterKey]bool{}
	for _, j := range jobs {
		if j.src != "" && j.style.w > 0 && j.style.h > 0 {
			want[posterKey{j.src, j.style}] = true
		}
	}

	c.mu.Lock()
	for k, e := range c.entries {
		if !want[k] && e.path != keep {
			if e.path != "" {
				_ = os.Remove(e.path)
			}
			delete(c.entries, k)
		}
	}
	var todo []posterKey
	for k := range want {
		e, ok := c.entries[k]
		if !ok || (e.path == "" && c.now().Sub(e.failedAt) >= posterRetry) {
			todo = append(todo, k)
		}
	}
	c.mu.Unlock()

	for _, k := range todo {
		if ctx.Err() != nil {
			return
		}
		path, err := c.make(ctx, k)
		c.mu.Lock()
		if err != nil {
			c.entries[k] = &posterEntry{failedAt: c.now()}
		} else {
			c.entries[k] = &posterEntry{path: path}
		}
		c.mu.Unlock()
	}
}

func (c *posterCache) make(ctx context.Context, k posterKey) (string, error) {
	sum := sha1.Sum([]byte(k.src))
	st := k.style
	path := filepath.Join(c.dir, fmt.Sprintf("%s-%dx%d-r%d-b%d.bgra",
		hex.EncodeToString(sum[:8]), st.w, st.h, st.radius, st.bright))
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	body, err := c.fetch(ctx, k.src)
	if err != nil {
		return "", err
	}
	if len(body) > posterMaxBytes {
		return "", fmt.Errorf("poster %s is too large", k.src)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("poster %s: %w", k.src, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > posterMaxPixels {
		return "", fmt.Errorf("poster %s is %dx%d", k.src, cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("poster %s: %w", k.src, err)
	}
	bright := 1.0
	if st.bright > 0 && st.bright < 100 {
		bright = float64(st.bright) / 100
	}
	data := posterBGRA(img, st.w, st.h, float64(st.radius), bright)

	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(c.dir, ".poster-*")
	if err != nil {
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return path, nil
}

// posterBGRA scales img to fill w x h, cropping the excess evenly, rounds its
// corners, dims it to bright (0-1), and returns it as mpv's overlay format:
// premultiplied BGRA.
func posterBGRA(img image.Image, w, h int, radius, bright float64) []byte {
	b := img.Bounds()
	src := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(src, src.Bounds(), img, b.Min, draw.Src)
	sw, sh := float64(b.Dx()), float64(b.Dy())

	// Cover: scale so the poster fills the box, then center the crop.
	scale := math.Max(float64(w)/sw, float64(h)/sh)
	ox := (sw - float64(w)/scale) / 2
	oy := (sh - float64(h)/scale) / 2

	out := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		fy := oy + (float64(y)+0.5)/scale - 0.5
		for x := 0; x < w; x++ {
			fx := ox + (float64(x)+0.5)/scale - 0.5
			r, g, bl := bilinear(src, fx, fy)
			a := cornerCoverage(float64(x)+0.5, float64(y)+0.5, float64(w), float64(h), radius)
			i := (y*w + x) * 4
			out[i] = byte(bl*bright*a + 0.5)
			out[i+1] = byte(g*bright*a + 0.5)
			out[i+2] = byte(r*bright*a + 0.5)
			out[i+3] = byte(255*a + 0.5)
		}
	}
	return out
}

func bilinear(img *image.RGBA, fx, fy float64) (r, g, b float64) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	fx = math.Max(0, math.Min(fx, float64(w-1)))
	fy = math.Max(0, math.Min(fy, float64(h-1)))
	x0, y0 := int(fx), int(fy)
	x1, y1 := min(x0+1, w-1), min(y0+1, h-1)
	tx, ty := fx-float64(x0), fy-float64(y0)
	px := func(x, y, c int) float64 { return float64(img.Pix[y*img.Stride+x*4+c]) }
	for c, out := range []*float64{&r, &g, &b} {
		top := px(x0, y0, c)*(1-tx) + px(x1, y0, c)*tx
		bot := px(x0, y1, c)*(1-tx) + px(x1, y1, c)*tx
		*out = top*(1-ty) + bot*ty
	}
	return r, g, b
}

// cornerCoverage is how much of the pixel centered at (x, y) lies inside a
// w x h rectangle with corners of the given radius, for smooth edges.
func cornerCoverage(x, y, w, h, radius float64) float64 {
	cx := math.Max(radius, math.Min(x, w-radius))
	cy := math.Max(radius, math.Min(y, h-radius))
	d := math.Hypot(x-cx, y-cy)
	return math.Max(0, math.Min(1, radius-d+0.5))
}
