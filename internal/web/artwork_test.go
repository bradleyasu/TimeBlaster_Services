package web

import (
	"bytes"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"testing"
)

func TestArtworkIsServedFromErsatzTV(t *testing.T) {
	f := newFixture(t)
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	f.media.mu.Lock()
	f.media.artwork = map[string][]byte{
		"/iptv/artwork/posters/A.png":      buf.Bytes(),
		"/iptv/artwork/posters/notimg.jpg": []byte("<html><script>alert(1)</script></html>"),
	}
	f.media.mu.Unlock()

	get := func(src string) *http.Response {
		rec := f.do(t, http.MethodGet, "/api/artwork?src="+url.QueryEscape(src), "")
		return rec.Result()
	}

	r := get("http://127.0.0.1:8409/iptv/artwork/posters/A.png?v=1")
	if r.StatusCode != http.StatusOK || r.Header.Get("Content-Type") != "image/png" ||
		r.Header.Get("Cache-Control") == "" {
		t.Errorf("poster: %d %v", r.StatusCode, r.Header)
	}

	for _, bad := range []string{"", "http://evil.example/x.png", "/iptv/channels.m3u",
		"http://127.0.0.1:8409/iptv/artwork/../channels.m3u"} {
		if r := get(bad); r.StatusCode != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", bad, r.StatusCode)
		}
	}
	// Anything that is not an image is not passed on.
	if r := get("http://127.0.0.1:8409/iptv/artwork/posters/notimg.jpg"); r.StatusCode != http.StatusBadGateway {
		t.Errorf("non-image: status %d, want 502", r.StatusCode)
	}
	if r := get("http://127.0.0.1:8409/iptv/artwork/posters/missing.jpg"); r.StatusCode != http.StatusBadGateway {
		t.Errorf("missing: status %d, want 502", r.StatusCode)
	}
}
