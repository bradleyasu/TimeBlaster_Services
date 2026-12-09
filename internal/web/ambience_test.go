package web

import (
	"net/http"
	"testing"
)

func TestPickingAnAmbienceChannel(t *testing.T) {
	f := newFixture(t)

	// Not in ambience mode: refused, and the app is told why.
	if rec := f.do(t, http.MethodPost, "/api/ambience/select", `{"number":2}`); rec.Code != http.StatusConflict {
		t.Errorf("outside ambience mode: status %d, want 409", rec.Code)
	}

	f.ambience.mu.Lock()
	f.ambience.active = true
	f.ambience.mu.Unlock()
	rec := f.do(t, http.MethodPost, "/api/ambience/select", `{"number":2}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if f.ambience.selected != 2 {
		t.Errorf("selected %d, want 2", f.ambience.selected)
	}

	for body, want := range map[string]int{
		`{"number":9}`:   http.StatusNotFound,
		`{"number":0}`:   http.StatusBadRequest,
		`{"number":"x"}`: http.StatusBadRequest,
	} {
		if rec := f.do(t, http.MethodPost, "/api/ambience/select", body); rec.Code != want {
			t.Errorf("%s: status %d, want %d", body, rec.Code, want)
		}
	}
}
