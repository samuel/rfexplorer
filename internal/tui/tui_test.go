package tui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"samuelks.com/rfx/rfxtest"

	"github.com/gdamore/tcell/v3"
	"github.com/gdamore/tcell/v3/vt"
	"samuelks.com/bandplan"
	"samuelks.com/rfx"
	"samuelks.com/rfx/trace"
)

func newTestTUI(t *testing.T, width, height int) *tui {
	t.Helper()
	scr, err := tcell.NewTerminfoScreenFromTty(vt.NewMockTerm(vt.MockOptSize{X: vt.Col(width), Y: vt.Row(height)}))
	if err != nil {
		t.Fatal(err)
	}
	if err := scr.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scr.Fini)
	return &tui{
		screen:       scr,
		logger:       slog.New(slog.DiscardHandler),
		average:      trace.NewAverage(trace.DefaultAverageSweeps),
		cmds:         make(chan command, 8),
		results:      make(chan result),
		lcdEnabled:   setting[bool]{want: true, have: true},
		config:       rfx.SweepConfig{AmpTop: 0, AmpBottom: -100},
		wifiChannels: channelsOf(bandplan.Builtin(bandplan.NameWiFi24)),
		vtxChannels:  channelsOf(bandplan.Builtin(bandplan.NameFPV58)),
	}
}

func (t *tui) row(y int) string {
	w, _ := t.screen.Size()
	var b strings.Builder
	for x := range w {
		s, _, _ := t.screen.Get(x, y)
		if s == "" {
			s = " "
		}
		b.WriteString(s)
	}
	return b.String()
}

// find returns the position of r in the plot area, right of the info
// column.
func (t *tui) find(r string) (x, y int, ok bool) {
	w, h := t.screen.Size()
	for y := range h {
		for x := leftWidth; x < w; x++ {
			if s, _, _ := t.screen.Get(x, y); s == r {
				return x, y, true
			}
		}
	}
	return 0, 0, false
}

func TestColumnOfMatchesResample(t *testing.T) {
	for _, tc := range []struct{ n, w int }{{3, 2}, {112, 47}, {10, 10}, {3, 8}, {1, 5}, {4096, 100}} {
		for i := range tc.n {
			src := make([]float32, tc.n)
			src[i] = 1
			dst := make([]float32, tc.w)
			trace.Resample(dst, src)
			if x := columnOf(i, tc.n, tc.w); dst[x] != 1 {
				t.Fatalf("n=%d w=%d: sample %d mapped to column %d, which does not contain it", tc.n, tc.w, i, x)
			}
		}
	}
}

func TestDrawTraceScalesToWidth(t *testing.T) {
	tt := newTestTUI(t, 80, 24)
	samples := make([]float32, 112)
	for i := range samples {
		samples[i] = -90
	}
	samples[100] = -20
	tt.sweep = &rfx.Sweep{Start: 2400 * rfx.MHz, Step: rfx.MHz, Samples: samples}
	tt.maxHold.Add(tt.sweep)
	tt.draw()

	plotW := 80 - leftWidth - 1
	x, _, ok := tt.find("V")
	if !ok {
		t.Fatal("no peak marker")
	}
	if want := leftWidth + columnOf(100, len(samples), plotW); x != want {
		t.Fatalf("peak marker at column %d, want %d", x, want)
	}
	if !strings.Contains(tt.row(24-1), "2511.000") {
		t.Fatalf("last frequency label missing: %q", tt.row(23))
	}
	// The axis spans the plot width and no further.
	axis := tt.row(24 - 2)
	if got := strings.Count(axis, "-"); got != plotW {
		t.Fatalf("axis has %d columns, want %d", got, plotW)
	}
}

func TestDrawChannelsMarksStrongest(t *testing.T) {
	tt := newTestTUI(t, 32+14*5+1, 24)
	tt.overlay.want = overlayWiFi
	samples := make([]float32, 100)
	for i := range samples {
		samples[i] = -90
	}
	// Channel 6 is centered on 2437 MHz.
	for i := 34; i <= 40; i++ {
		samples[i] = -30
	}
	tt.sweep = &rfx.Sweep{Start: 2400 * rfx.MHz, Step: rfx.MHz, Samples: samples}
	tt.draw()

	_, y, ok := tt.find("V")
	if !ok {
		t.Fatal("no peak marker in channel mode")
	}
	if !strings.Contains(tt.row(y-2), "ch 6") {
		t.Fatalf("marker label %q, want channel 6", tt.row(y-2))
	}
}

func TestDrawTooSmallDoesNotPanic(t *testing.T) {
	tt := newTestTUI(t, 20, 4)
	tt.sweep = &rfx.Sweep{Start: rfx.MHz, Step: rfx.KHz, Samples: []float32{-50}}
	tt.draw()
	tt.overlay.want = overlayWiFi
	tt.draw()
}

func TestDrawSnifferMode(t *testing.T) {
	tt := newTestTUI(t, 80, 24)
	tt.handleMessage(&rfx.SnifferConfig{})
	tt.draw()
	if !strings.Contains(tt.row(1), "sniffer mode") {
		t.Errorf("no sniffer mode notice: %q", tt.row(1))
	}
	tt.handleMessage(&rfx.Sweep{Start: 2400 * rfx.MHz, Step: rfx.MHz, Samples: make([]float32, 112)})
	tt.draw()
	if strings.Contains(tt.row(1), "sniffer mode") {
		t.Error("sniffer mode notice shown while sweeping")
	}
}

func TestDrawMarkerNearTop(t *testing.T) {
	for _, peak := range []int{0, 50, 111} {
		for _, level := range []float32{0, -2, -8, -50} {
			tt := newTestTUI(t, 80, 24)
			tt.status = "busy..."
			samples := make([]float32, 112)
			for i := range samples {
				samples[i] = -90
			}
			samples[peak] = level
			tt.handleMessage(&rfx.Sweep{Start: 2400 * rfx.MHz, Step: rfx.MHz, Samples: samples})
			tt.draw()
			var plot strings.Builder
			for y := 1; y < 22; y++ {
				plot.WriteString(tt.row(y)[leftWidth:] + "\n")
			}
			for _, want := range []string{fmt.Sprintf("%d.000", 2400+peak), fmt.Sprintf("%.1f", level), "V"} {
				if !strings.Contains(plot.String(), want) {
					t.Errorf("peak %d at %v dBm: %q not shown", peak, level, want)
				}
			}
			if !strings.Contains(tt.row(0), "busy...") {
				t.Errorf("peak %d at %v dBm: status line overwritten: %q", peak, level, tt.row(0))
			}
		}
	}
}

func TestCalculatorChangeShown(t *testing.T) {
	tt := newTestTUI(t, 80, 24)
	tt.handleMessage(&rfx.CalculatorChange{Mode: rfx.CalculatorMaxHold})
	tt.draw()
	if !strings.Contains(tt.row(0), "MaxHold") {
		t.Errorf("got %q", tt.row(0))
	}
}

func TestSettingChange(t *testing.T) {
	errFailed := errors.New("failed")
	s := setting[bool]{want: true, have: true}
	off := s.change(false)
	on := s.change(true)
	off(errFailed)
	if !s.want {
		t.Error("a failure undid a later change")
	}
	on(errFailed)
	if !s.want || !s.have {
		t.Errorf("after two failures: %+v, want the device's value", s)
	}
	off = s.change(false)
	on = s.change(true)
	off(nil)
	on(errFailed)
	if s.want || s.have {
		t.Errorf("after turning on failed: %+v, want off", s)
	}
}

// press sends key presses to the event loop, then waits for n commands to
// reach the device.
func press(t *testing.T, tt *tui, port *rfxtest.Device, keys string, n int) {
	t.Helper()
	for _, k := range keys {
		tt.screen.EventQ() <- tcell.NewEventKey(tcell.KeyRune, string(k), tcell.ModNone)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(port.Commands()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("got %d commands, want %d", len(port.Commands()), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func newTestDevice(t *testing.T) (*rfx.Device, *rfxtest.Device) {
	t.Helper()
	port := rfxtest.NewDevice(func(cmd []byte) []byte {
		switch {
		case string(cmd) == "C0":
			return []byte("#C2-M:006,005,01.34\r\n#C2-F:2400000,0855854,0000,-120,0112,1,000,0015000,2700000,0600000,00510,0000,000\r\n")
		case strings.HasPrefix(string(cmd), "C+"):
			return []byte("#" + string(cmd) + "\r\n")
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dev, err := rfx.New(ctx, port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dev.Close() }) //nolint:errcheck // test cleanup
	return dev, port
}

func TestCommandsInOrderAndRestored(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dev, port := newTestDevice(t)
	tt := newTestTUI(t, 80, 24)
	tt.dev = dev
	n := len(port.Commands())
	done := make(chan error, 1)
	go func() { done <- tt.loop(ctx) }()
	press(t, tt, port, "lmrms", n+5)
	press(t, tt, port, "q", 0)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, cmd := range port.Commands()[n:] {
		got = append(got, string(cmd))
	}
	want := []string{"L0", "C+\x04", "C+\x00", "C+\x04", "D1", "D0", "L1"}
	if !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

func TestFailedOverlayIsUndone(t *testing.T) {
	tt := newTestTUI(t, 80, 24)
	tt.toggleOverlay(overlayWiFi, "select WiFi range", 0, 0)
	if tt.overlay.want != overlayWiFi {
		t.Fatal("overlay not shown at once")
	}
	tt.finish(result{<-tt.cmds, errors.New("failed")})
	if tt.overlay.want != overlayNone || !tt.statusErr {
		t.Errorf("after a failure: overlay %v, status %q", tt.overlay.want, tt.status)
	}
	// A full queue is reported and leaves the overlay alone.
	for range cap(tt.cmds) {
		tt.cmds <- command{}
	}
	tt.toggleOverlay(overlayFPV, "select FPV range", 0, 0)
	if tt.overlay.want != overlayNone || !strings.Contains(tt.status, "busy") {
		t.Errorf("with a full queue: overlay %v, status %q", tt.overlay.want, tt.status)
	}
}

func TestReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dev, port := newTestDevice(t)
	dev2, port2 := newTestDevice(t)
	tt := newTestTUI(t, 120, 24)
	tt.dev = dev
	lost, replug := make(chan struct{}), make(chan struct{})
	tt.reconnect = func(_ context.Context, report func(error)) (*rfx.Device, error) {
		report(rfx.ErrNoDevice)
		close(lost)
		<-replug
		return dev2, nil
	}
	n, n2 := len(port.Commands()), len(port2.Commands())
	done := make(chan error, 1)
	go func() { done <- tt.loop(ctx) }()
	press(t, tt, port, "ls", n+2)
	port.Fail(errors.New("unplugged"))
	<-lost
	close(replug)
	// The display settings are applied to the new connection and undone at
	// the end.
	press(t, tt, port2, "", n2+2)
	press(t, tt, port2, "q", 0)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, cmd := range port2.Commands()[n2:] {
		got = append(got, string(cmd))
	}
	if want := []string{"L0", "D1", "D0", "L1"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

func TestQuitWhileDisconnected(t *testing.T) {
	dev, port := newTestDevice(t)
	tt := newTestTUI(t, 120, 24)
	tt.dev = dev
	waiting := make(chan struct{})
	tt.reconnect = func(ctx context.Context, _ func(error)) (*rfx.Device, error) {
		close(waiting)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan error, 1)
	go func() { done <- tt.loop(context.Background()) }()
	port.Fail(errors.New("unplugged"))
	<-waiting
	press(t, tt, port, "q", 0)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still running")
	}
	if !strings.Contains(tt.row(0), "connection lost, reconnecting") || !strings.Contains(tt.row(0), "unplugged") {
		t.Errorf("shown: %q", tt.row(0))
	}
}

func TestLostShownOverScreenDump(t *testing.T) {
	tt := newTestTUI(t, 120, 24)
	tt.dumping.want = true
	tt.setLost("disconnected", rfx.ErrNoDevice)
	tt.draw()
	if !strings.Contains(tt.row(0), "disconnected, reconnecting") {
		t.Errorf("shown: %q", tt.row(0))
	}
}

func TestAveraging(t *testing.T) {
	tt := newTestTUI(t, 80, 24)
	add := func(level float32) string {
		samples := make([]float32, 112)
		for i := range samples {
			samples[i] = -90
		}
		samples[50] = level
		tt.handleMessage(&rfx.Sweep{Start: 2400 * rfx.MHz, Step: rfx.MHz, Samples: samples})
		tt.draw()
		var b strings.Builder
		for y := range 24 {
			b.WriteString(tt.row(y) + "\n")
		}
		return b.String()
	}
	toggle := func() { tt.handleKey(tcell.NewEventKey(tcell.KeyRune, "a", tcell.ModNone)) }
	add(-40)
	toggle()
	add(-50)
	// The mean power of -50 and -30 dBm.
	if got := add(-30); !strings.Contains(got, "-33.0") || !strings.Contains(got, "Average of 16 sweeps") {
		t.Errorf("averaging:\n%s", got)
	}
	toggle()
	if got := add(-30); !strings.Contains(got, "-30.0") || strings.Contains(got, "Average of") {
		t.Errorf("not averaging:\n%s", got)
	}
}
