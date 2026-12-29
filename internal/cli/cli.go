// Package cli holds the connection flags shared by the commands.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"samuelks.com/rfx"
	"samuelks.com/rfx/record"
)

// Connection describes how to reach the device.
type Connection struct {
	// Dev is the serial device; empty finds it by its USB bridge.
	Dev string
	// Baud is the baud rate; zero tries each of rfx.DetectBaudRates.
	Baud int
	// Record, if set, is a file to record the serial traffic to.
	Record string
	// Replay, if set, is a recording to play back instead of a device.
	Replay string

	// openPort and retryDelay are replaced in tests.
	openPort   func(ctx context.Context, path string, opts ...rfx.Option) (*rfx.Device, error)
	retryDelay time.Duration

	mu        sync.Mutex
	dev       *rfx.Device // last device opened
	recording *record.Recording
	closed    bool
}

const (
	// reconnectTimeout bounds each attempt to reconnect.
	reconnectTimeout = 10 * time.Second
	// defaultRetryDelay is the time between attempts to reconnect.
	defaultRetryDelay = time.Second
)

var errClosed = errors.New("connection closed")

// Register adds the connection flags to fs.
func (c *Connection) Register(fs *flag.FlagSet) {
	fs.StringVar(&c.Dev, "dev", os.Getenv("RFX_DEVICE"), "serial device (default $RFX_DEVICE, else found by its USB bridge)")
	fs.IntVar(&c.Baud, "baud", int(rfx.DefaultBaudRate), "serial baud rate; 0 tries 500000, then 115200")
	fs.StringVar(&c.Record, "record", "", "record the serial traffic to this file")
	fs.StringVar(&c.Replay, "replay", "", "play back a recording made with -record instead of using a device; it loops in real time")
}

// Open connects to the device or recording. timeout bounds connecting. Close
// closes the device.
func (c *Connection) Open(ctx context.Context, timeout time.Duration) (*rfx.Device, error) {
	dev, err := c.open(ctx, timeout)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if c.dev == nil && c.recording != nil {
			_ = c.recording.Close() // nothing worth keeping was recorded
			c.recording = nil
		}
		return nil, err
	}
	if c.closed {
		_ = dev.Close() // not used
		return nil, errClosed
	}
	c.dev = dev
	return dev, nil
}

// Reconnect closes the device and tries to open it again until that succeeds
// or ctx is done. It calls report with the reason an attempt failed when that
// changes. A recording made with -record continues in the same file.
func (c *Connection) Reconnect(ctx context.Context, report func(error)) (*rfx.Device, error) {
	c.mu.Lock()
	dev := c.dev
	c.mu.Unlock()
	if dev != nil {
		_ = dev.Close() // the connection is already lost
	}
	delay := c.retryDelay
	if delay == 0 {
		delay = defaultRetryDelay
	}
	var last string
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		dev, err := c.Open(ctx, reconnectTimeout)
		if err == nil || errors.Is(err, errClosed) {
			return dev, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if msg := err.Error(); msg != last {
			last = msg
			report(err)
		}
	}
}

// record returns port with its traffic recorded.
func (c *Connection) record(port io.ReadWriteCloser) (io.ReadWriteCloser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errClosed
	}
	if c.dev == nil {
		// Each baud rate tried for the first connection starts the file over.
		if c.recording != nil {
			_ = c.recording.Close() // replaced
			c.recording = nil
		}
		rec, err := record.Create(c.Record)
		if err != nil {
			return nil, err
		}
		c.recording = rec
	}
	return c.recording.Wrap(port), nil
}

func (c *Connection) open(ctx context.Context, timeout time.Duration) (*rfx.Device, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if c.Replay != "" {
		if c.Record != "" {
			return nil, errors.New("-record and -replay can't be combined")
		}
		player, err := record.Open(c.Replay, record.PlayerOptions{Speed: 1, Loop: true})
		if err != nil {
			return nil, err
		}
		return rfx.New(ctx, player)
	}
	opts := []rfx.Option{rfx.WithBaudRate(rfx.BaudRate(c.Baud))}
	if c.Record != "" {
		opts = append(opts, rfx.WithPortWrapper(c.record))
	}
	openPort := c.openPort
	if openPort == nil {
		openPort = rfx.Open
	}
	dev, err := openPort(ctx, c.Dev, opts...)
	if errors.Is(err, rfx.ErrMultipleDevices) {
		return nil, fmt.Errorf("%w; choose one with -dev", err)
	}
	if err != nil {
		name := c.Dev
		if name == "" {
			name = "RF Explorer"
		}
		return nil, fmt.Errorf("connecting to %s: %w", name, err)
	}
	return dev, nil
}

// Close closes the device last opened. If the recording made with -record is
// incomplete, it adds that to err. Defer it with the function's named result.
func (c *Connection) Close(err *error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.dev != nil {
		_ = c.dev.Close() // a port that fails to close doesn't matter anymore
	}
	if c.recording == nil {
		return
	}
	if rerr := c.recording.Close(); rerr != nil {
		*err = errors.Join(*err, fmt.Errorf("recording to %s: %w", c.Record, rerr))
	}
}
