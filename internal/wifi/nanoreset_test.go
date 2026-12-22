package wifi

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bradsheets/timeblaster/internal/config"
	"github.com/bradsheets/timeblaster/internal/system"
)

func fakeUSBDevice(t *testing.T, root, name, vendor, product, bus, dev string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, v := range map[string]string{"idVendor": vendor, "idProduct": product, "busnum": bus, "devnum": dev} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResetNanoResetsOnlyTheNano(t *testing.T) {
	root := t.TempDir()
	fakeUSBDevice(t, root, "1-2", "1d6b", "0002", "1", "1") // a hub
	fakeUSBDevice(t, root, "1-1", "2341", "0070", "1", "2") // the Nano
	oldRoot, oldReset := sysfsUSB, resetUSBDevice
	t.Cleanup(func() { sysfsUSB, resetUSBDevice = oldRoot, oldReset })
	sysfsUSB = root
	var got []string
	resetUSBDevice = func(node string) error { got = append(got, node); return nil }

	s := NewServer(config.Default().WiFi, system.NewFakeRunner(), system.NewFakeClock(time.Now()), testLogger())
	s.EnableFirmwareFlashing(config.Default().Firmware, system.NewFakeRunner())
	resp := s.handle(context.Background(), Request{Version: ProtocolVersion, Op: OpResetNano})
	if !resp.OK {
		t.Fatalf("reset: %+v", resp)
	}
	if len(got) != 1 || got[0] != "/dev/bus/usb/001/002" {
		t.Errorf("reset %v, want only the Nano at /dev/bus/usb/001/002", got)
	}
}

func TestResetNanoWithNoNanoConnected(t *testing.T) {
	oldRoot := sysfsUSB
	t.Cleanup(func() { sysfsUSB = oldRoot })
	sysfsUSB = t.TempDir()
	s := NewServer(config.Default().WiFi, system.NewFakeRunner(), system.NewFakeClock(time.Now()), testLogger())
	s.EnableFirmwareFlashing(config.Default().Firmware, system.NewFakeRunner())
	if err := s.ResetNano(context.Background()); err == nil {
		t.Error("reported success with no Nano connected")
	}
}
