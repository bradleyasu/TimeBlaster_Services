package web

import (
	"net/http"
	"testing"
)

type fakePower struct {
	err   error
	calls []string
}

func (f *fakePower) PowerOffNow() error { f.calls = append(f.calls, "off"); return f.err }
func (f *fakePower) RebootNow() error   { f.calls = append(f.calls, "reboot"); return f.err }

func TestShutdownAndRestartFromTheApp(t *testing.T) {
	f := newFixture(t)
	if rec := f.do(t, http.MethodPost, "/api/system/shutdown", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no power service: status %d, want 503", rec.Code)
	}

	p := &fakePower{}
	f.srv.deps.Power = p
	if rec := f.do(t, http.MethodPost, "/api/system/shutdown", ""); rec.Code != http.StatusAccepted {
		t.Errorf("shutdown: status %d, want 202", rec.Code)
	}
	if rec := f.do(t, http.MethodPost, "/api/system/restart", ""); rec.Code != http.StatusAccepted {
		t.Errorf("restart: status %d, want 202", rec.Code)
	}
	if len(p.calls) != 2 || p.calls[0] != "off" || p.calls[1] != "reboot" {
		t.Errorf("calls: %v", p.calls)
	}

	for err, want := range map[error]int{
		ErrAlarmRinging:     http.StatusConflict,
		ErrFirmwareUpdating: http.StatusConflict,
		ErrNoHelper:         http.StatusServiceUnavailable,
	} {
		f.srv.deps.Power = &fakePower{err: err}
		if rec := f.do(t, http.MethodPost, "/api/system/restart", ""); rec.Code != want {
			t.Errorf("%v: status %d, want %d", err, rec.Code, want)
		}
	}
	if rec := f.do(t, http.MethodGet, "/api/system/shutdown", ""); rec.Code == http.StatusAccepted {
		t.Error("a GET shut the Timeblaster down")
	}
}
