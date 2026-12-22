package hardware

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bradsheets/timeblaster/internal/protocol"
	"github.com/bradsheets/timeblaster/internal/serialport"
	"github.com/bradsheets/timeblaster/internal/system"
)

// stuckTransport reads normally but never finishes a write -- a Nano that has
// stopped taking USB input -- until it is unplugged, by Close or a reset.
type stuckTransport struct {
	*serialport.Pipe
	once    sync.Once
	gone    chan struct{}
	writing atomic.Bool
}

func newStuckTransport(p *serialport.Pipe) *stuckTransport {
	return &stuckTransport{Pipe: p, gone: make(chan struct{})}
}

func (s *stuckTransport) Write([]byte) (int, error) {
	s.writing.Store(true)
	<-s.gone
	return 0, errors.New("port closed")
}

func (s *stuckTransport) unplug() { s.once.Do(func() { close(s.gone) }) }

func (s *stuckTransport) Close() error {
	s.unplug()
	return s.Pipe.Close()
}

type recordingRecovery struct {
	calls atomic.Int32
	stuck *stuckTransport
}

func (r *recordingRecovery) ResetNano(context.Context) error {
	r.calls.Add(1)
	r.stuck.unplug() // a USB reset ends the port, freeing the stuck write
	return nil
}

func TestAStuckWriteResetsTheNanoAndReconnects(t *testing.T) {
	piStuck, nanoStuck := serialport.NewPipePair()
	piGood, nanoGood := serialport.NewPipePair()
	stuck := newStuckTransport(piStuck)

	clk := system.NewFakeClock(time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC))
	cfg := DefaultConfig()
	link := NewLink(cfg, Deps{
		Opener: serialport.NewPipeOpener(stuck, piGood), Clock: clk, Logger: testLogger(),
		Observer: newRecordingObserver(), Lifecycle: newRecordingLifecycle(),
	})
	rec := &recordingRecovery{stuck: stuck}
	link.SetRecovery(rec)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = link.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("link Run did not stop")
		}
	})

	// The Nano keeps talking, so only the stuck write can end the session.
	nano := newNanoSide(t, nanoStuck)
	waitUntil(t, "the first write to start", stuck.writing.Load)
	deadline := time.Now().Add(5 * time.Second)
	for rec.calls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a write stuck for well over the limit never reset the Nano")
		}
		nano.send(protocol.Ping(1, time.Second))
		clk.Advance(500 * time.Millisecond)
		time.Sleep(2 * time.Millisecond)
	}

	// Then it reconnects, after its usual short delay, and the state goes
	// out on the new connection.
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				clk.Advance(100 * time.Millisecond)
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	good := newNanoSide(t, nanoGood)
	good.expect(protocol.TypeTime, 3*time.Second)
	close(stop)
	if n := rec.calls.Load(); n != 1 {
		t.Errorf("reset %d times, want once", n)
	}
}

func TestResetsAreRateLimited(t *testing.T) {
	clk := system.NewFakeClock(time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC))
	link := NewLink(DefaultConfig(), Deps{Clock: clk, Logger: testLogger()})
	piStuck, _ := serialport.NewPipePair()
	rec := &recordingRecovery{stuck: newStuckTransport(piStuck)}
	link.SetRecovery(rec)

	link.recoverStuckNano()
	link.recoverStuckNano() // straight after: refused
	clk.Advance(recoveryInterval + time.Second)
	link.recoverStuckNano()
	if n := rec.calls.Load(); n != 2 {
		t.Errorf("reset %d times, want 2", n)
	}
}

func TestLinkRecordsTheNanosReceiveCounts(t *testing.T) {
	f, nanos := newLinkFixture(t, DefaultConfig(), 1)
	nano := newNanoSide(t, nanos[0])
	waitUntil(t, "connection", f.link.Connected)
	nano.send(protocol.Message{Type: protocol.TypeHello, Args: []string{"abc1234", "nano-esp32", "rx-recovery"}})
	nano.send(protocol.Message{Type: protocol.TypePing, Args: []string{"5000", "0", "abc1234", "8123", "2"}})
	waitUntil(t, "the receive counts", func() bool {
		st := f.link.Status()
		return st.FirmwareRxBytes == 8123 && st.FirmwareRxOverflows == 2 && st.LastResetReason == "rx-recovery"
	})
	// Older firmware sends neither, and that is not an error.
	nano.send(protocol.Message{Type: protocol.TypePing, Args: []string{"6000", "0", "abc1234"}})
}
