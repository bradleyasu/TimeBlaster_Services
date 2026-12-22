package wifi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// usbdevfsReset is USBDEVFS_RESET, _IO('U', 20): reset a USB device's port,
// which makes it reconnect as though it had been unplugged and plugged in.
const usbdevfsReset = 'U'<<8 | 20

// sysfsUSB is where the kernel lists USB devices; a variable for tests.
var sysfsUSB = "/sys/bus/usb/devices"

// resetUSBDevice resets the device node; a variable for tests.
var resetUSBDevice = func(node string) error {
	fd, err := unix.Open(node, unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.IoctlSetInt(fd, usbdevfsReset, 0)
}

// ResetNano resets the Nano's USB connection: what clears a Nano that has
// stopped taking input over USB while still sending, short of unplugging it.
//
// Like the other operations here the request carries no fields: the device is
// found by the Nano's own vendor:product from the helper's configuration, so
// nothing the daemon sends can name another device.
func (s *Server) ResetNano(context.Context) error {
	if s.flasher == nil {
		return errors.New("wifi: the Nano's USB ID is not configured")
	}
	node, err := findUSBDevice(s.flasher.cfg.USBID)
	if err != nil {
		return err
	}
	s.log.Warn("resetting the Nano's USB connection at the daemon's request", "device", node)
	if err := resetUSBDevice(node); err != nil {
		return fmt.Errorf("wifi: resetting %s: %w", node, err)
	}
	return nil
}

// findUSBDevice finds the /dev/bus/usb node of the device with this
// vendor:product.
func findUSBDevice(id string) (string, error) {
	vendor, product, ok := strings.Cut(strings.ToLower(strings.TrimSpace(id)), ":")
	if !ok || vendor == "" || product == "" {
		return "", fmt.Errorf("wifi: %q is not a vendor:product USB ID", id)
	}
	dirs, err := os.ReadDir(sysfsUSB)
	if err != nil {
		return "", fmt.Errorf("wifi: listing USB devices: %w", err)
	}
	read := func(dir, name string) string {
		b, _ := os.ReadFile(filepath.Join(sysfsUSB, dir, name))
		return strings.ToLower(strings.TrimSpace(string(b)))
	}
	for _, d := range dirs {
		if read(d.Name(), "idVendor") != vendor || read(d.Name(), "idProduct") != product {
			continue
		}
		bus, err1 := strconv.Atoi(read(d.Name(), "busnum"))
		dev, err2 := strconv.Atoi(read(d.Name(), "devnum"))
		if err1 != nil || err2 != nil {
			continue
		}
		return fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, dev), nil
	}
	return "", fmt.Errorf("wifi: no USB device %s is connected", id)
}
