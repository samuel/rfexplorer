// Package tui is a terminal spectrum display for an RF Explorer.
package tui

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/gdamore/tcell/v3"
	"github.com/gdamore/tcell/v3/color"
	"samuelks.com/bandplan"
	"samuelks.com/rfx"
	"samuelks.com/rfx/trace"
)

// commandTimeout bounds a device command. Switching modules alone can take
// the device a few seconds.
const commandTimeout = 10 * time.Second

// leftWidth is the width of the information column left of the plot.
const leftWidth = 32

var (
	styleNormal  = tcell.StyleDefault.Foreground(color.White).Background(color.Black)
	styleInverse = tcell.StyleDefault.Foreground(color.Black).Background(color.White)
	styleError   = tcell.StyleDefault.Foreground(color.Red).Background(color.Black)
)

var keyHelp = []string{
	"Keys:",
	" w  WiFi 2.4 GHz channels",
	" v  5.8 GHz FPV channels",
	" m  max hold   r  realtime",
	" h  hold       c  continue",
	" a  average on/off",
	" l  LCD on/off",
	" s  screen dump on/off",
	" q  quit",
}

// Options configures Run.
type Options struct {
	// Logger receives device messages and command failures. Nil discards
	// them.
	Logger *slog.Logger
}

// namedChannel is a channel labeled with its band, such as "A1".
type namedChannel struct {
	bandplan.Channel
	name string
}

// channelsOf flattens a band set into channels named band + channel.
func channelsOf(bs *bandplan.BandSet) []namedChannel {
	var chs []namedChannel
	for _, b := range bs.Bands {
		for _, c := range b.Channels {
			name := c.Name
			if len(bs.Bands) > 1 {
				name = b.Name + c.Name
			}
			chs = append(chs, namedChannel{Channel: c, name: name})
		}
	}
	return chs
}

// overlay is what is shown on top of the spectrum.
type overlay int

const (
	overlayNone overlay = iota
	overlayWiFi         // WiFi 2.4 GHz channel power
	overlayFPV          // names of the FPV channels at the peak
)

// setting is a choice that takes a device command to apply. want is shown at
// once; have is what the device last accepted.
type setting[T comparable] struct {
	want, have T
}

// change sets the wanted value and returns a function to call with the
// command's outcome. A failure goes back to the last accepted value, unless
// the setting has been changed again since.
func (s *setting[T]) change(v T) func(err error) {
	s.want = v
	return func(err error) {
		if err == nil {
			s.have = v
		} else if s.want == v {
			s.want = s.have
		}
	}
}

// command is a device command run by the command worker.
type command struct {
	name string
	dev  *rfx.Device
	run  func(ctx context.Context, dev *rfx.Device) error
	done func(err error) // if set, called on the event loop with the outcome
}

type result struct {
	command
	err error
}

// Reconnect opens the device again after its connection was lost, trying
// until ctx is done. It calls report with the reason attempts fail.
type Reconnect func(ctx context.Context, report func(error)) (*rfx.Device, error)

// link is news from reconnecting: the device, or why an attempt failed.
type link struct {
	dev *rfx.Device
	err error
}

type tui struct {
	dev       *rfx.Device
	reconnect Reconnect
	screen    tcell.Screen
	logger    *slog.Logger

	// cmds holds commands for the worker, which runs them in order and
	// reports on results.
	cmds    chan command
	results chan result

	config     rfx.SweepConfig
	sniffing   bool
	boards     []rfx.Board
	sweep      *rfx.Sweep
	lcd        *rfx.ScreenImage
	maxHold    trace.MaxHold
	averaging  bool
	average    *trace.Average // updated while averaging
	lost       string         // set while disconnected: why, and what is being done
	status     string
	statusErr  bool
	lcdEnabled setting[bool]
	dumping    setting[bool]
	overlay    setting[overlay]

	wifiChannels []namedChannel
	vtxChannels  []namedChannel

	// Scratch buffers for resampling to the plot width.
	cols, heldCols []float32
}

// Run shows the spectrum display until ctx is done or the user quits. When the
// device connection fails, it continues with the device reconnect returns. The terminal is restored before it returns.
func Run(ctx context.Context, dev *rfx.Device, reconnect Reconnect, opts Options) (err error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	screen, err := tcell.NewScreen()
	if err != nil {
		return fmt.Errorf("opening terminal: %w", err)
	}
	if err := screen.Init(); err != nil {
		return fmt.Errorf("initializing terminal: %w", err)
	}
	defer func() {
		// Restore the terminal before a panic is reported.
		p := recover()
		screen.Fini()
		if p != nil {
			panic(p)
		}
	}()
	screen.SetStyle(styleNormal)
	screen.HideCursor()

	_, sniffing := dev.Sniffer()
	t := &tui{
		dev:          dev,
		reconnect:    reconnect,
		average:      trace.NewAverage(trace.DefaultAverageSweeps),
		screen:       screen,
		logger:       logger,
		cmds:         make(chan command, 8),
		results:      make(chan result),
		config:       dev.Config(),
		sniffing:     sniffing,
		boards:       dev.Boards(),
		lcdEnabled:   setting[bool]{want: true, have: true},
		wifiChannels: channelsOf(bandplan.Builtin(bandplan.NameWiFi24)),
		vtxChannels:  channelsOf(bandplan.Builtin(bandplan.NameFPV58)),
	}
	return t.loop(ctx)
}

// restoreTimeout bounds restoring the device's display on exit.
const restoreTimeout = 5 * time.Second

func (t *tui) loop(ctx context.Context) error {
	workCtx, stop := context.WithCancel(context.Background())
	go t.work(workCtx)
	err := t.handleEvents(ctx)
	stop()
	for r := range t.results {
		t.finish(r)
	}
	if err != nil {
		return err
	}
	return t.restore()
}

// work runs commands one at a time until ctx is done.
func (t *tui) work(ctx context.Context) {
	defer close(t.results)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case c := <-t.cmds:
			cmdCtx, cancel := context.WithTimeout(ctx, commandTimeout)
			err := c.run(cmdCtx, c.dev)
			cancel()
			t.results <- result{c, err}
		}
	}
}

// restore turns the device's LCD back on and the screen dump off if they
// were changed.
func (t *tui) restore() error {
	ctx, cancel := context.WithTimeout(context.Background(), restoreTimeout)
	defer cancel()
	var dumpErr, lcdErr error
	if t.dumping.want || t.dumping.have {
		dumpErr = t.dev.SetScreenDump(ctx, false)
	}
	if !t.lcdEnabled.want || !t.lcdEnabled.have {
		lcdErr = t.dev.SetLCD(ctx, true)
	}
	if err := errors.Join(dumpErr, lcdErr); err != nil {
		return fmt.Errorf("restoring the device's display: %w", err)
	}
	return nil
}

// handleEvents runs the display until ctx is done or the user quits. It
// reconnects when the device is lost.
func (t *tui) handleEvents(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sub := t.dev.Subscribe(rfx.SubscribeOptions{})
	defer func() { sub.Close() }()
	messages := sub.C()
	links := make(chan link)
	events := t.screen.EventQ()
	t.draw()
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-messages:
			if ok {
				t.handleMessage(msg)
				break
			}
			messages = nil
			<-t.dev.Done()
			t.setLost("connection lost", t.dev.Err())
			go t.runReconnect(ctx, links)
		case l := <-links:
			if l.err != nil {
				t.setLost("disconnected", l.err)
				break
			}
			sub.Close()
			sub = l.dev.Subscribe(rfx.SubscribeOptions{})
			messages = sub.C()
			t.setDevice(l.dev)
		case ev := <-events:
			switch ev := ev.(type) {
			case *tcell.EventResize:
				t.screen.Sync()
			case *tcell.EventKey:
				if t.handleKey(ev) {
					return nil
				}
			}
		case r := <-t.results:
			t.finish(r)
		}
		t.draw()
	}
}

// runReconnect reconnects and sends the progress to links until ctx is done.
func (t *tui) runReconnect(ctx context.Context, links chan<- link) {
	send := func(l link) {
		select {
		case links <- l:
		case <-ctx.Done():
		}
	}
	dev, err := t.reconnect(ctx, func(err error) { send(link{err: err}) })
	send(link{dev, err})
}

func (t *tui) setLost(what string, err error) {
	t.logger.Error(what, "error", err)
	t.lost = fmt.Sprintf("%s, reconnecting (%v)", what, err)
}

// setDevice continues with a device that was connected again, which may have
// been restarted or be another one.
func (t *tui) setDevice(dev *rfx.Device) {
	t.logger.Info("reconnected")
	t.dev = dev
	t.lost, t.status = "", ""
	t.config, t.boards = dev.Config(), dev.Boards()
	_, t.sniffing = dev.Sniffer()
	t.sweep, t.lcd = nil, nil
	t.maxHold.Reset()
	t.average.Reset()
	if !t.lcdEnabled.want {
		t.command("set LCD", setLCD(false), t.lcdEnabled.change(false))
	}
	if t.dumping.want {
		t.command("set screen dump", setScreenDump(true), t.dumping.change(true))
	}
}

func setLCD(on bool) func(context.Context, *rfx.Device) error {
	return func(ctx context.Context, dev *rfx.Device) error { return dev.SetLCD(ctx, on) }
}

func setScreenDump(on bool) func(context.Context, *rfx.Device) error {
	return func(ctx context.Context, dev *rfx.Device) error { return dev.SetScreenDump(ctx, on) }
}

func setCalculator(mode rfx.CalculatorMode) func(context.Context, *rfx.Device) error {
	return func(ctx context.Context, dev *rfx.Device) error { return dev.SetCalculator(ctx, mode) }
}

func (t *tui) handleMessage(msg rfx.Message) {
	switch msg := msg.(type) {
	case *rfx.SweepConfig:
		t.logger.Info("config", "config", fmt.Sprintf("%+v", *msg))
		t.config = *msg
		t.sniffing = false
		t.boards = t.dev.Boards()
		t.maxHold.Reset()
	case *rfx.SnifferConfig:
		t.logger.Info("sniffer config", "config", fmt.Sprintf("%+v", *msg))
		t.sniffing = true
	case *rfx.Sweep:
		t.sniffing = false
		t.sweep = msg
		t.maxHold.Add(msg)
		if t.averaging {
			t.average.Add(msg)
		}
	case *rfx.CalculatorChange:
		t.logger.Info("calculator", "mode", msg.Mode.String())
		t.config.Calculator = msg.Mode
	case *rfx.ScreenImage:
		t.lcd = msg
	case *rfx.Unhandled:
		t.logger.Info("unhandled frame", "data", hex.EncodeToString(msg.Data))
	default:
		t.logger.Info("message", "kind", msg.Kind().String(), "message", fmt.Sprintf("%+v", msg))
	}
}

// command queues run for the worker and shows its name on the status line.
// done, if set, is called on the event loop with the outcome.
func (t *tui) command(name string, run func(ctx context.Context, dev *rfx.Device) error, done func(err error)) {
	c := command{name: name, dev: t.dev, run: run, done: done}
	select {
	case t.cmds <- c:
		t.status, t.statusErr = name+"...", false
	default:
		t.finish(result{c, errors.New("device busy, try again")})
	}
}

// finish handles the outcome of a command.
func (t *tui) finish(r result) {
	if r.err != nil {
		t.logger.Error(r.name, "error", r.err)
		t.status, t.statusErr = fmt.Sprintf("%s: %s", r.name, r.err), true
	} else if t.status == r.name+"..." {
		t.status = ""
	}
	if r.done != nil {
		r.done(r.err)
	}
}

// toggleOverlay shows o and sets its frequency range, or hides it if it is
// already shown.
func (t *tui) toggleOverlay(o overlay, name string, start, stop rfx.Frequency) {
	if t.overlay.want == o {
		// Queued like the others so that outcomes are handled in order.
		t.command("hide channels", func(context.Context, *rfx.Device) error { return nil }, t.overlay.change(overlayNone))
		return
	}
	t.command(name, setRange(start, stop), t.overlay.change(o))
}

func setRange(start, stop rfx.Frequency) func(context.Context, *rfx.Device) error {
	return func(ctx context.Context, dev *rfx.Device) error {
		_, err := dev.SetSweep(ctx, rfx.SweepRequest{Start: start, Stop: stop, AmpTop: 0, AmpBottom: -120})
		return err
	}
}

// handleKey acts on a key press and reports whether to quit.
func (t *tui) handleKey(ev *tcell.EventKey) bool {
	switch ev.Key() {
	case tcell.KeyEscape, tcell.KeyCtrlC:
		return true
	case tcell.KeyRune:
	default:
		return false
	}
	switch ev.Str() {
	case "q":
		return true
	case "a":
		t.averaging = !t.averaging
		t.average.Reset()
	case "c":
		t.command("continue", func(ctx context.Context, dev *rfx.Device) error {
			_, err := dev.Resume(ctx)
			return err
		}, nil)
	case "h":
		t.command("hold", func(ctx context.Context, dev *rfx.Device) error { return dev.Hold(ctx) }, nil)
	case "l":
		on := !t.lcdEnabled.want
		t.command("set LCD", setLCD(on), t.lcdEnabled.change(on))
	case "m":
		t.command("set max hold", setCalculator(rfx.CalculatorMaxHold), nil)
	case "r":
		t.command("set realtime", setCalculator(rfx.CalculatorNormal), nil)
	case "s":
		on := !t.dumping.want
		t.lcd = nil
		t.command("set screen dump", setScreenDump(on), t.dumping.change(on))
	case "v":
		t.toggleOverlay(overlayFPV, "select FPV range", 5350*rfx.MHz, 5950*rfx.MHz)
	case "w":
		t.toggleOverlay(overlayWiFi, "select WiFi range", 2401*rfx.MHz, 2495*rfx.MHz)
	}
	return false
}

func (t *tui) set(x, y int, r rune) {
	t.screen.SetContent(x, y, r, nil, styleNormal)
}

func (t *tui) put(x, y int, s string) {
	t.screen.PutStrStyled(x, y, s, styleNormal)
}

func (t *tui) draw() {
	t.screen.Clear()
	defer t.screen.Show()

	if t.dumping.want && t.lost == "" {
		if t.lcd != nil {
			t.drawLCD()
		} else {
			t.put(0, 0, "Waiting for screen image...")
		}
		return
	}

	width, height := t.screen.Size()
	t.drawInfo(height)
	if t.lost != "" {
		t.screen.PutStrStyled(leftWidth, 0, t.lost, styleError)
	} else if t.status != "" {
		style := styleNormal
		if t.statusErr {
			style = styleError
		}
		t.screen.PutStrStyled(leftWidth, 0, t.status, style)
	}
	if t.sniffing {
		t.put(leftWidth, 1, "The device is in sniffer mode.")
		t.put(leftWidth, 2, "Leave it from the device's menu, or")
		t.put(leftWidth, 3, "restart it if it's frozen.")
		return
	}
	if t.sweep == nil || len(t.sweep.Samples) == 0 {
		t.put(leftWidth, 1, "Waiting for sweeps...")
		return
	}

	top, bottom := 1, height-2
	left, plotW := leftWidth, width-leftWidth-1
	if plotW < 2 || bottom-top < 4 {
		return
	}

	// Axes
	for x := left; x < left+plotW; x++ {
		t.set(x, bottom, '-')
	}
	for y := top; y < bottom; y++ {
		t.set(left-1, y, '|')
	}
	t.set(left-1, bottom, '+')

	ampTop, ampBottom := float64(t.config.AmpTop), float64(t.config.AmpBottom)
	ampToY := func(amp float32) int {
		if ampTop == ampBottom {
			return bottom
		}
		y := top + int(float64(bottom-top)*(float64(amp)-ampTop)/(ampBottom-ampTop)+0.5)
		return min(max(y, top), bottom)
	}

	s := t.sweep
	if t.averaging && t.average.Count() > 0 {
		avg := t.average.Trace()
		s = &avg
	}
	if t.overlay.want == overlayWiFi {
		t.drawChannels(s, left, plotW, bottom, ampToY)
	} else {
		t.drawTrace(s, left, plotW, bottom, ampToY)
	}

	// Amplitude labels
	label := strconv.Itoa(t.config.AmpTop)
	t.put(left-len(label)-1, top, label)
	label = strconv.Itoa(t.config.AmpBottom)
	t.put(left-len(label)-1, bottom-1, label)

	// Frequency labels
	n := len(s.Samples)
	t.put(left, bottom+1, fmt.Sprintf("%.3f", s.Start.MHz()))
	label = fmt.Sprintf("%.3f", s.FrequencyAt(n/2).MHz())
	t.put(left+plotW/2-len(label)/2, bottom+1, label)
	label = fmt.Sprintf("%.3f", s.FrequencyAt(n-1).MHz())
	t.put(left+plotW-len(label), bottom+1, label)
}

func (t *tui) drawInfo(height int) {
	c := t.config
	lines := []string{
		fmt.Sprintf("Calculator: %s", c.Calculator),
		fmt.Sprintf("Points: %d", c.Points),
		fmt.Sprintf("RBW: %s", c.RBW),
	}
	for _, b := range t.boards {
		mark := " "
		if b.Module == c.Module() {
			mark = "*"
		}
		lines = append(lines, fmt.Sprintf("%s%s", mark, b.Model))
		if b.Known() {
			lines = append(lines, fmt.Sprintf("  %.3f-%.3f", b.Min.MHz(), b.Max.MHz()), fmt.Sprintf("  max span %s", b.MaxSpan))
		}
	}
	if t.averaging {
		lines = append(lines, fmt.Sprintf("Average of %d sweeps", trace.DefaultAverageSweeps))
	}
	lines = append(append(lines, ""), keyHelp...)
	for i, l := range lines {
		if i >= height-3 {
			break
		}
		t.put(0, i, l)
	}
}

// columnOf returns the plot column that trace.Resample maps sample i of n
// into across w columns.
func columnOf(i, n, w int) int {
	x := i * w / n
	for x+1 < w && (x+1)*n/w <= i {
		x++
	}
	return x
}

func (t *tui) drawTrace(s *rfx.Sweep, left, plotW, bottom int, ampToY func(float32) int) {
	if len(t.cols) != plotW {
		t.cols = make([]float32, plotW)
		t.heldCols = make([]float32, plotW)
	}
	trace.Resample(t.cols, s.Samples)
	trace.Resample(t.heldCols, t.maxHold.Trace().Samples)
	held := t.heldCols

	for x, v := range t.cols {
		for y := ampToY(v); y < bottom; y++ {
			t.set(left+x, y, '.')
		}
		y := ampToY(held[x])
		t.set(left+x, y, '#')
		if x > 0 {
			prev := ampToY(held[x-1])
			for yy := y + 1; yy < prev; yy++ {
				t.set(left+x-1, yy, '⎟')
			}
			for yy := y - 1; yy > prev; yy-- {
				t.set(left+x, yy, '|')
			}
		}
	}

	peakIdx, peakAmp := s.Peak()
	peakFreq := s.FrequencyAt(peakIdx)
	x := left + columnOf(peakIdx, len(s.Samples), plotW)
	t.drawMarker(x, ampToY(peakAmp), fmt.Sprintf("%.3f", peakFreq.MHz()), fmt.Sprintf("%.1f", peakAmp))

	if t.overlay.want == overlayFPV {
		var names []string
		for _, c := range t.vtxChannels {
			if c.Contains(bandplan.Frequency(peakFreq)) {
				names = append(names, c.name)
			}
		}
		t.put(0, bottom-1, "Peak: "+strings.Join(names, ", "))
	}
}

func (t *tui) drawChannels(s *rfx.Sweep, left, plotW, bottom int, ampToY func(float32) int) {
	channels := t.wifiChannels
	barWidth := plotW / len(channels)
	if barWidth < 2 {
		return
	}
	best, bestPower := -1, 0.0
	for i, c := range channels {
		startX := left + i*barWidth
		if p, ok := trace.ChannelPower(s, rfx.Frequency(c.Center), rfx.Frequency(c.Width), trace.WindowBlackman); ok {
			if best < 0 || p > bestPower {
				best, bestPower = i, p
			}
			startY := ampToY(float32(p))
			for x := startX; x < startX+barWidth; x++ {
				t.set(x, startY, '-')
			}
			for y := startY; y < bottom; y++ {
				t.set(startX, y, '|')
				t.set(startX+barWidth, y, '|')
			}
			t.set(startX, startY, '+')
			t.set(startX+barWidth, startY, '+')
		}
		t.put(startX+(barWidth-len(c.name))/2, bottom-1, c.name)
	}
	if best >= 0 {
		x := left + best*barWidth + barWidth/2
		t.drawMarker(x, ampToY(float32(bestPower)), "ch "+channels[best].name, fmt.Sprintf("%.1f", bestPower))
	}
}

// drawMarker draws a 'V' above (x, y) with two label lines above it, or beside
// it if there is no room between the peak and the top of the plot.
func (t *tui) drawMarker(x, y int, line1, line2 string) {
	const top = 1 // below the status line
	width, _ := t.screen.Size()
	labelW := max(len(line1), len(line2))
	markerY := max(y-1, top)
	labelX, labelY := x-2, markerY-2
	if labelY < top {
		labelX, labelY = x+2, markerY
		if labelX+labelW > width {
			labelX = x - 1 - labelW
		}
	}
	labelX = max(min(labelX, width-labelW), leftWidth)
	t.set(x, markerY, 'V')
	t.put(labelX, labelY, line1)
	t.put(labelX, labelY+1, line2)
}

// drawLCD draws the device screen using half-block characters, two pixel
// rows per terminal row.
func (t *tui) drawLCD() {
	b := t.lcd.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y += 2 {
		for x := b.Min.X; x < b.Max.X; x++ {
			top := t.lcd.AtGray(x, y).Y != 0
			bot := t.lcd.AtGray(x, y+1).Y != 0
			r, style := ' ', styleNormal
			switch {
			case top && bot:
				style = styleInverse
			case top:
				r, style = '▄', styleInverse
			case bot:
				r, style = '▀', styleInverse
			}
			t.screen.SetContent(x, y/2, r, nil, style)
		}
	}
}
