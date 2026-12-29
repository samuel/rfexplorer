package cli

import (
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
		rec, err := record.NewRecorder(port, failingWriter{c.writeErr})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		dev, err := rfx.New(ctx, rec)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		conn := Connection{Record: "session.rfxrec", recorder: rec}
		got := c.err
		conn.Close(dev, &got)
		if !errors.Is(got, errFull) || !strings.Contains(got.Error(), "session.rfxrec") {
			t.Errorf("%s: got %v, want the recording error", c.name, got)
		}
		if c.err != nil && !errors.Is(got, c.err) {
			t.Errorf("%s: got %v, lost %v", c.name, got, c.err)
		}
	}
}
