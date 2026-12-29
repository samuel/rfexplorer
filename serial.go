package rfx

import (
	"errors"
	"fmt"
	"io"

	"samuelks.com/serial"
)

// The RF Explorer connects through a Silicon Labs CP210x USB to UART bridge.
const (
	cp210xVID = 0x10c4
	cp210xPID = 0xea60
)

// ErrNoDevice is returned by FindPorts and Open when no RF Explorer is
// connected.
var ErrNoDevice = errors.New("rfx: no RF Explorer found")

// ErrMultipleDevices is returned by Open without a path when more than one
// connected device could be an RF Explorer.
var ErrMultipleDevices = errors.New("rfx: more than one possible RF Explorer found")

// FindPorts returns the serial ports of connected USB devices that use the
// RF Explorer's CP210x USB bridge, one port for each device. Other devices using the same bridge are
// included too. It returns ErrNoDevice if there are none.
func FindPorts() ([]string, error) {
	ports, err := listPorts()
	if err != nil {
		return nil, fmt.Errorf("rfx: listing serial ports: %w", err)
	}
	// With the vendor's driver installed, macOS lists a port from each driver
	// for the same device.
	type device struct{ location, serial string }
	seen := make(map[device]bool)
	var names []string
	for _, p := range ports {
		if p.USB == nil || p.USB.VendorID != cp210xVID || p.USB.ProductID != cp210xPID {
			continue
		}
		dev := device{p.USB.Location, p.USB.SerialNumber}
		if dev.location != "" && seen[dev] {
			continue
		}
		seen[dev] = true
		names = append(names, p.Path)
	}
	if len(names) == 0 {
		return nil, ErrNoDevice
	}
	return names, nil
}

// Tests replace these.
var (
	openPort  = openSerial
	listPorts = serial.Ports
)

// openSerial opens the serial device an RF Explorer is connected to.
func openSerial(device string, baud BaudRate) (io.ReadWriteCloser, error) {
	port, err := serial.Open(device, serial.Mode{BaudRate: int(baud)})
	if err != nil {
		return nil, fmt.Errorf("rfx: failed to open %s: %w", device, err)
	}
	return port, nil
}
