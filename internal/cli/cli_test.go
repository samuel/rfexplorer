package cli

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"samuelks.com/rfx"
	"samuelks.com/rfx/record"
	"samuelks.com/rfx/rfxtest"
)

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestCloseReportsRecordingFailure(t *testing.T) {
	errFull := errors.New("disk full")
	errCommand := errors.New("command failed")
	for _, c := range []struct {
		name     string
		writeErr error
		err      error
	}{
		{"failed recording", errFull, nil},
		{"failed recording and command", errFull, errCommand},
	} {
		port := rfxtest.NewDevice(func(cmd []byte) []byte {
			if string(cmd) == "C0" {
				return []byte("#C2-M:006,005,01.34\r\n#C2-F:2400000,0855854,0000,-120,0112,1,000,0015000,2700000,0600000,00510,0000,000\r\n")
			}
			return nil
		})
		rec, err := record.NewRecording(failingWriter{c.writeErr})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		dev, err := rfx.New(ctx, rec.Wrap(port))
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		conn := Connection{Record: "session.rfxrec", dev: dev, recording: rec}
		got := c.err
		conn.Close(&got)
		if !errors.Is(got, errFull) || !strings.Contains(got.Error(), "session.rfxrec") {
			t.Errorf("%s: got %v, want the recording error", c.name, got)
		}
		if c.err != nil && !errors.Is(got, c.err) {
			t.Errorf("%s: got %v, lost %v", c.name, got, c.err)
		}
	}
}

const testReply = "#C2-M:006,005,01.34\r\n#C2-F:2400000,0855854,0000,-120,0112,1,000,0015000,2700000,0600000,00510,0000,000\r\n"

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// fakePorts makes c open fake devices that fail with the given errors first.
// The opened devices are sent to the returned channel.
func fakePorts(c *Connection, failures ...error) <-chan *rfxtest.Device {
	ports := make(chan *rfxtest.Device, 8)
	c.retryDelay = time.Millisecond
	var attempt int
	c.openPort = func(ctx context.Context, _ string, _ ...rfx.Option) (*rfx.Device, error) {
		// The first connection succeeds, then the failures follow.
		attempt++
		if i := attempt - 2; i >= 0 && i < len(failures) {
			return nil, failures[i]
		}
		port := rfxtest.NewDevice(func(cmd []byte) []byte {
			if string(cmd) == "C0" {
				return []byte(testReply)
			}
			return nil
		})
		if c.Record == "" {
			ports <- port
			return rfx.New(ctx, port)
		}
		recorded, err := c.record(port)
		if err != nil {
			return nil, err
		}
		ports <- port
		return rfx.New(ctx, recorded)
	}
	return ports
}

func TestReconnect(t *testing.T) {
	conn := &Connection{Record: filepath.Join(t.TempDir(), "session.rfxrec")}
	errBusy := errors.New("port busy")
	ports := fakePorts(conn, rfx.ErrNoDevice, rfx.ErrNoDevice, rfx.ErrMultipleDevices, errBusy)
	first, err := conn.Open(testContext(t), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	(<-ports).Fail(errors.New("unplugged"))
	<-first.Done()

	var reported []error
	second, err := conn.Reconnect(testContext(t), func(err error) { reported = append(reported, err) })
	if err != nil {
		t.Fatal(err)
	}
	if second == first || second.Config().Start != 2400*rfx.MHz {
		t.Errorf("got device %+v", second.Config())
	}
	if len(reported) != 3 || !errors.Is(reported[0], rfx.ErrNoDevice) || !strings.Contains(reported[1].Error(), "-dev") || !errors.Is(reported[2], errBusy) {
		t.Errorf("reported %v, want each reason once", reported)
	}
	conn.Close(&err)
	if err != nil {
		t.Fatal(err)
	}
	<-second.Done()

	// Both connections are in the recording.
	data, err := os.ReadFile(conn.Record)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := record.ReadAll(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	var received []byte
	for _, r := range recs {
		if r.Dir == record.FromDevice {
			received = append(received, r.Data...)
		}
	}
	if n := bytes.Count(received, []byte("#C2-M")); n != 2 {
		t.Errorf("recorded %d connections, want 2", n)
	}
	if !slices.IsSortedFunc(recs, func(a, b record.Record) int { return int(a.At - b.At) }) {
		t.Error("recording goes back in time")
	}

	if _, err := conn.Reconnect(testContext(t), func(error) {}); !errors.Is(err, errClosed) {
		t.Errorf("Reconnect after Close: %v", err)
	}
	if after, err := os.ReadFile(conn.Record); err != nil || !bytes.Equal(after, data) {
		t.Errorf("recording changed after Close: %v", err)
	}
}

func TestReconnectStops(t *testing.T) {
	conn := &Connection{Dev: "/dev/x", retryDelay: time.Millisecond}
	var attempts atomic.Int32
	conn.openPort = func(context.Context, string, ...rfx.Option) (*rfx.Device, error) {
		attempts.Add(1)
		return nil, errors.New("no such file")
	}
	ctx, cancel := context.WithCancel(testContext(t))
	var reports int
	_, err := conn.Reconnect(ctx, func(err error) {
		if reports++; !strings.Contains(err.Error(), "/dev/x") {
			t.Errorf("reported %v", err)
		}
		time.AfterFunc(20*time.Millisecond, cancel)
	})
	if !errors.Is(err, context.Canceled) || reports != 1 || attempts.Load() < 2 {
		t.Errorf("got %v after %d attempts and %d reports", err, attempts.Load(), reports)
	}
}

func TestOpenReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.rfxrec")
	made := &Connection{Record: path}
	fakePorts(made)
	if _, err := made.Open(testContext(t), time.Second); err != nil {
		t.Fatal(err)
	}
	var err error
	made.Close(&err)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("RFX_DEVICE", "/dev/from-env")
	var conn Connection
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	conn.Register(fs)
	if err := fs.Parse([]string{"-replay", path}); err != nil {
		t.Fatal(err)
	}
	if conn.Dev != "/dev/from-env" || conn.Baud != int(rfx.DefaultBaudRate) {
		t.Errorf("defaults %q, %d", conn.Dev, conn.Baud)
	}
	dev, err := conn.Open(testContext(t), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if dev.Info().Main != rfx.Model6G {
		t.Errorf("replayed %+v", dev.Info())
	}
	conn.Close(&err)
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]*Connection{
		"record and replay": {Record: path, Replay: path},
		"missing recording": {Replay: path + ".missing"},
		"missing device":    {Dev: filepath.Join(t.TempDir(), "tty"), Baud: 500000},
	} {
		if _, err := c.Open(testContext(t), time.Second); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}
