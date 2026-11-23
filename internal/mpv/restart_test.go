package mpv

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for mpv: run with
// TIMEBLASTER_FAKE_MPV=1, it opens the IPC socket it is given and holds it
// until killed, which is all the supervisor asks of a healthy mpv.
func TestMain(m *testing.M) {
	if os.Getenv("TIMEBLASTER_FAKE_MPV") == "1" {
		runFakeMPVProcess()
		return
	}
	os.Exit(m.Run())
}

func runFakeMPVProcess() {
	var socket string
	for _, arg := range os.Args[1:] {
		if v, ok := strings.CutPrefix(arg, "--input-ipc-server="); ok {
			socket = v
		}
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		os.Exit(2)
	}
	for {
		conn, err := ln.Accept()
		if err != nil {
			os.Exit(0)
		}
		go func() { _, _ = io.Copy(io.Discard, conn) }()
	}
}

func TestSupervisorRestartReplacesALiveProcessAtOnce(t *testing.T) {
	t.Setenv("TIMEBLASTER_FAKE_MPV", "1")

	var connects atomic.Int32
	s := NewSupervisor(Options{
		Name:           "tv",
		Binary:         os.Args[0],
		Socket:         tempSocket(t),
		StartupTimeout: 5 * time.Second,
		CommandTimeout: time.Second,
		// A crash would wait this long; a requested restart must not.
		MinBackoff: time.Hour,
		MaxBackoff: time.Hour,
		OnConnect:  func(context.Context, *Client) { connects.Add(1) },
	}, testLogger())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	waitFor("the first start", func() bool { return connects.Load() == 1 && s.Alive() })
	s.Restart("test")
	waitFor("the restart", func() bool { return connects.Load() == 2 && s.Alive() })
	if st := s.Status(); st.Restarts != 2 || st.LastError != "" {
		t.Errorf("after one requested restart: %+v, want 2 starts and no error", st)
	}

	// Requests arriving together are one restart, not a run of them.
	s.Restart("one")
	s.Restart("two")
	waitFor("the second restart", func() bool { return connects.Load() == 3 && s.Alive() })
	time.Sleep(200 * time.Millisecond)
	if got := connects.Load(); got != 3 {
		t.Errorf("two requests together made %d starts in all, want 3", got)
	}
}

func TestSupervisorRestartIgnoredWhileDown(t *testing.T) {
	s := NewSupervisor(Options{Name: "tv", Binary: "mpv", Socket: "/tmp/nope.sock"}, testLogger())
	s.Restart("nothing running")
	select {
	case <-s.restartReq:
		t.Error("a restart was queued for an mpv that is not running")
	default:
	}
}
