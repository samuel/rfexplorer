package rfx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	// ErrClosed is returned by operations on a closed Device.
	ErrClosed = errors.New("rfx: closed")
	// ErrTimeout is returned when the device doesn't answer in time. The
	// error also matches context.DeadlineExceeded.
	ErrTimeout = errors.New("rfx: timed out waiting for the device")
	// ErrUnsupported is returned for operations the connected model doesn't
	// support.
	ErrUnsupported = errors.New("rfx: not supported by this device")
	// ErrNotApplied is returned when the device answers but did not make the
	// requested change. The configuration returned with it is the actual one.
	ErrNotApplied = errors.New("rfx: the device did not apply the change")
	// ErrWrongMode is returned for operations the device ignores in its
	// current mode, WiFi analyzer or sniffer.
	ErrWrongMode = errors.New("rfx: not possible in the device's current mode")

	errSnifferMode = fmt.Errorf("%w: it is in sniffer mode; leave it from the device's menu, or restart it if it's frozen", ErrWrongMode)
	errWifiMode    = fmt.Errorf("%w: it is in WiFi mode", ErrWrongMode)
)

// configEchoTimeout is how long to wait for the device to report a changed
// configuration before asking for it. Echoes arrive within about 200 ms.
var configEchoTimeout = 1500 * time.Millisecond

// Option configures Open.
type Option func(*options)

type options struct {
	baud BaudRate
	wrap func(io.ReadWriteCloser) (io.ReadWriteCloser, error)
}

// WithBaudRate sets the serial baud rate used by Open. The default is
// DefaultBaudRate. Zero tries each of DetectBaudRates; commands sent at the
// wrong rate arrive as garbage and may leave the device's command parser out
// of step, so only detect when the rate is unknown.
func WithBaudRate(baud BaudRate) Option {
	return func(o *options) { o.baud = baud }
}

// WithPortWrapper makes Open wrap the serial port it opens, for example to
// record its traffic with package record. wrap is called for each baud rate
// tried; the port it returns is closed if that attempt fails.
func WithPortWrapper(wrap func(io.ReadWriteCloser) (io.ReadWriteCloser, error)) Option {
	return func(o *options) { o.wrap = wrap }
}

// DetectBaudRates are the rates Open tries with WithBaudRate(0): the
// factory default, then the fastest alternative the device offers.
var DetectBaudRates = []BaudRate{DefaultBaudRate, BaudRate115200}

// detectAttemptTimeout bounds each baud rate attempt when ctx has no
// deadline.
const detectAttemptTimeout = 2 * time.Second

// ctxMutex is a mutex that can be waited for with a context; see Device.lock.
type ctxMutex chan struct{}

func (m ctxMutex) unlock() { <-m }

// Device is a connection to an RF Explorer. Its methods are safe for
// concurrent use.
type Device struct {
	port       io.ReadWriteCloser
	closeCh    chan struct{} // closed by Close
	readerDone chan struct{} // closed when the reader exits
	waiters    waiters
	wg         sync.WaitGroup
	closeOnce  sync.Once
	closeErr   error

	// reqMu serializes commands that wait for a response.
	reqMu ctxMutex
	// presetsLate is set when a preset command wasn't answered in time, so
	// its answer may still arrive. Protected by reqMu.
	presetsLate bool
	// txMu serializes writes to the port.
	txMu ctxMutex
	// txReady is signaled when the device may have room for another command.
	txReady chan struct{}

	flowMu sync.Mutex
	flow   txWindow

	subsMu sync.Mutex
	subs   []*Subscription
	closed bool

	mu          sync.RWMutex
	err         error
	info        DeviceInfo
	boards      [2]Board // indexed by Module
	config      SweepConfig
	sniffer     SnifferConfig
	sniffing    bool
	tracking    bool
	inputStage  InputStage
	calibration []byte
	screenDump  bool
	// maxPoints is the most sweep points the device has reported or been
	// asked for, or zero before its first configuration.
	maxPoints int
}

// Open connects to the RF Explorer on the serial device at path, or on the
// one FindPorts returns if path is empty. If there are several, it returns
// ErrMultipleDevices rather than send commands to a device that may not be an
// RF Explorer. With WithBaudRate(0), each of DetectBaudRates is tried, sharing
// the time left in ctx. See New.
func Open(ctx context.Context, path string, opts ...Option) (*Device, error) {
	o := options{baud: DefaultBaudRate}
	for _, opt := range opts {
		opt(&o)
	}
	if path == "" {
		ports, err := FindPorts()
		if err != nil {
			return nil, err
		}
		if len(ports) > 1 {
			return nil, fmt.Errorf("%w: %s", ErrMultipleDevices, strings.Join(ports, ", "))
		}
		path = ports[0]
	}
	bauds := DetectBaudRates
	if o.baud != 0 {
		bauds = []BaudRate{o.baud}
	}
	var err error
	for i, baud := range bauds {
		var dev *Device
		dev, err = openAt(ctx, path, baud, len(bauds)-i, o.wrap)
		if err == nil || !errors.Is(err, ErrTimeout) || ctx.Err() != nil {
			return dev, err
		}
	}
	return nil, err
}

// openAt connects at baud. When more attempts follow, it gives this one its
// share of the time left in ctx.
func openAt(ctx context.Context, path string, baud BaudRate, attempts int, wrap func(io.ReadWriteCloser) (io.ReadWriteCloser, error)) (*Device, error) {
	port, err := openPort(path, baud)
	if err != nil {
		return nil, err
	}
	if wrap != nil {
		wrapped, err := wrap(port)
		if err != nil {
			_ = port.Close() // reporting the wrap error
			return nil, err
		}
		port = wrapped
	}
	if attempts > 1 {
		limit := detectAttemptTimeout
		if deadline, ok := ctx.Deadline(); ok {
			limit = time.Until(deadline) / time.Duration(attempts)
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	dev, err := New(ctx, port)
	if err != nil {
		return nil, fmt.Errorf("%w (at %d baud)", err, baud)
	}
	return dev, nil
}

// New starts communicating with the RF Explorer connected to port and waits
// for it to report its configuration. ctx bounds that wait. The device may
// be in analyzer or sniffer mode; a signal generator is rejected with
// ErrUnsupported. New takes ownership of port and closes it on failure.
func New(ctx context.Context, port io.ReadWriteCloser) (*Device, error) {
	d := &Device{
		port:       port,
		closeCh:    make(chan struct{}),
		readerDone: make(chan struct{}),
		reqMu:      make(ctxMutex, 1),
		txMu:       make(ctxMutex, 1),
		txReady:    make(chan struct{}, 1),
		info:       DeviceInfo{Main: ModelNone, Expansion: ModelNone},
		boards: [2]Board{
			{Module: ModuleMain, Model: ModelNone},
			{Module: ModuleExpansion, Model: ModelNone},
		},
	}
	d.wg.Add(1)
	go d.readLoop()

	err := d.handshake(ctx)
	if err == nil {
		// The reply is tracked by the reader; see Calibration.
		err = d.SendRaw(ctx, []byte("Cq"))
	}
	if err != nil {
		_ = d.Close() // returning the original error
		if errors.Is(err, ErrUnsupported) {
			return nil, err
		}
		return nil, fmt.Errorf("rfx: no response from device: %w", err)
	}
	return d, nil
}

// handshake asks for the configuration and waits for an analyzer or sniffer
// configuration. A signal generator identifies itself instead.
func (d *Device) handshake(ctx context.Context) error {
	if err := d.lock(ctx, d.reqMu); err != nil {
		return err
	}
	defer d.reqMu.unlock()
	msg, err := d.request(ctx, []byte("C0"), func(msg Message) bool {
		switch msg := msg.(type) {
		case *SweepConfig, *SnifferConfig:
			return true
		case *DeviceInfo:
			return msg.Main.IsGenerator()
		}
		return false
	})
	if err != nil {
		return err
	}
	if info, ok := msg.(*DeviceInfo); ok {
		return fmt.Errorf("%w: %s signal generator", ErrUnsupported, info.Main)
	}
	return nil
}

// Close stops communication and closes the port. Subscriptions are closed
// once Close returns.
func (d *Device) Close() error {
	d.closeOnce.Do(func() {
		d.subsMu.Lock()
		d.closed = true
		d.subsMu.Unlock()
		close(d.closeCh)
		d.closeErr = d.port.Close()
		d.wg.Wait()
	})
	return d.closeErr
}

// Err returns the error that stopped reading from the port, or nil if reading
// is still active or was stopped by Close.
func (d *Device) Err() error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.err
}

// Done returns a channel that is closed when reading from the device stops:
// after Close, or when the connection is lost; see Err.
func (d *Device) Done() <-chan struct{} {
	return d.readerDone
}

// Info returns what is known about the device.
func (d *Device) Info() DeviceInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.info
}

// Config returns the configuration last reported by the device.
func (d *Device) Config() SweepConfig {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.config
}

// ActiveModel returns the model of the selected RF board.
func (d *Device) ActiveModel() Model {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.activeModelLocked()
}

func (d *Device) activeModelLocked() Model {
	return d.boards[d.activeModuleLocked()].Model
}

func (d *Device) activeModuleLocked() Module {
	expansion := d.config.ExpansionActive
	if d.sniffing {
		expansion = d.sniffer.ExpansionActive
	}
	if expansion {
		return ModuleExpansion
	}
	return ModuleMain
}

// Boards returns the installed RF boards, main board first, with the limits
// last reported by the device or else the model's published limits.
func (d *Device) Boards() []Board {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.boardsLocked()
}

func (d *Device) boardsLocked() []Board {
	var boards []Board
	for _, b := range d.boards {
		if b.installed() {
			boards = append(boards, b)
		}
	}
	return boards
}

// BoardFor returns the board that SetSweep would use for the range: the
// active board if it can sweep it, else another board that can. It returns
// a *RangeError if no board can.
func (d *Device) BoardFor(start, stop Frequency) (Board, error) {
	return d.pickBoard(start, stop, func(b Board) bool { return b.Covers(start, stop) })
}

func (d *Device) pickBoard(start, stop Frequency, ok func(Board) bool) (Board, error) {
	d.mu.RLock()
	boards := d.boardsLocked()
	active := d.activeModuleLocked()
	d.mu.RUnlock()
	if b, found := pickBoard(boards, active, ok); found {
		return b, nil
	}
	return Board{}, &RangeError{Start: start, Stop: stop, Boards: boards}
}

// modeError returns errSnifferMode if the device is in sniffer mode or, if
// wifi is true, errWifiMode in WiFi mode.
func (d *Device) modeError(wifi bool) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	switch {
	case d.sniffing:
		return errSnifferMode
	case wifi && d.config.Mode == ModeWifiAnalyzer:
		return errWifiMode
	}
	return nil
}

// useBoard selects b's module if it isn't active. The device ignores module
// changes in WiFi and sniffer mode, so those are errors. reqMu must be held.
func (d *Device) useBoard(ctx context.Context, b Board) error {
	d.mu.RLock()
	active := d.activeModuleLocked()
	wifi := d.config.Mode == ModeWifiAnalyzer
	sniffing := d.sniffing
	d.mu.RUnlock()
	switch {
	case active == b.Module:
		return nil
	case sniffing:
		return fmt.Errorf("%w: the %s board can't be selected in sniffer mode", ErrWrongMode, b.Model)
	case wifi:
		return fmt.Errorf("%w: the %s board can't be selected in WiFi mode", ErrWrongMode, b.Model)
	}
	if _, err := d.selectModuleLocked(ctx, b.Module); err != nil {
		return fmt.Errorf("rfx: selecting the %s board: %w", b.Model, err)
	}
	return nil
}

// Sniffer returns the sniffer configuration the device last reported, and
// whether the device is in sniffer mode.
func (d *Device) Sniffer() (SnifferConfig, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.sniffer, d.sniffing
}

// Tracking reports whether the device last reported being in tracking mode.
func (d *Device) Tracking() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.tracking
}

// InputStage returns the input stage the device last reported.
func (d *Device) InputStage() InputStage {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.inputStage
}

// Calibration returns the embedded amplitude calibration offsets in dB for
// the selected RF board, or nil if the device hasn't reported any. Expansion
// boards store theirs separately, so it is nil for them. The device applies its calibration itself; the offsets are informational.
func (d *Device) Calibration() []float64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.activeModuleLocked() != ModuleMain {
		return nil
	}
	return calibrationOffsetsDB(d.activeModelLocked(), d.calibration)
}

// SupportsHighRes reports whether the number of sweep points can be changed
// in the current mode.
func (d *Device) SupportsHighRes() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.config.Mode == ModeWifiAnalyzer {
		return false
	}
	switch d.activeModelLocked() {
	case ModelWSUB1GPlus, Model4GPlus, Model6GPlus, ModelAudioPro, ModelW5G3G, ModelW5G4G, ModelW5G5G:
		return true
	}
	return d.info.isMWSUB3G()
}

// SupportsInputStage reports whether the selected RF board has a selectable
// input stage.
func (d *Device) SupportsInputStage() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	switch d.activeModelLocked() {
	case ModelWSUB1GPlus, Model2400Plus, Model4GPlus, Model6GPlus, ModelAudioPro:
		return true
	}
	return d.info.isMWSUB3G()
}

// SweepRequest is a frequency and amplitude range to configure.
type SweepRequest struct {
	Start Frequency
	Stop  Frequency
	// AmpTop and AmpBottom are the displayed amplitude range in dBm. They
	// don't affect measurements.
	AmpTop    int
	AmpBottom int
	// RBW is the resolution bandwidth. Zero leaves it to the device.
	RBW Frequency
}

// SetSweep changes the frequency range and displayed amplitude range and
// returns the configuration the device reports afterwards, which may differ
// slightly from the request. It keeps the active board if it can sweep the
// range and otherwise selects one that can (see BoardFor), which takes a few
// seconds.
//
// A range no board can sweep is a *RangeError. ErrNotApplied means the device
// kept a range that is not close to the request. In WiFi and sniffer mode the
// device ignores the command, which is an ErrWrongMode.
func (d *Device) SetSweep(ctx context.Context, req SweepRequest) (SweepConfig, error) {
	if err := req.validate(); err != nil {
		return SweepConfig{}, err
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return SweepConfig{}, err
	}
	defer d.reqMu.unlock()
	return d.setSweepLocked(ctx, req)
}

func (r SweepRequest) validate() error {
	if err := validateRange(r.Start, r.Stop); err != nil {
		return err
	}
	return validateAmplitude(r.AmpTop, r.AmpBottom)
}

// setSweepLocked is SetSweep for a valid request. reqMu must be held.
func (d *Device) setSweepLocked(ctx context.Context, req SweepRequest) (SweepConfig, error) {
	// #<Size>C2-F:<Start_Freq>,<End_Freq>,<Amp_Top>,<Amp_Bottom>[,<RBW_KHZ>]
	// <Start_Freq>, <End_Freq> = 7 ascii digits, decimal kHz
	// <Amp_Top>, <Amp_Bottom> = 4 ascii digits, decimal
	// <RBW_KHZ> = 5 ascii digits, decimal
	req.Start, req.Stop = req.Start.roundKHz(), req.Stop.roundKHz()
	startKHz, stopKHz := int(req.Start/KHz), int(req.Stop/KHz)

	if err := d.modeError(true); err != nil {
		return SweepConfig{}, err
	}
	b, err := d.BoardFor(req.Start, req.Stop)
	if err != nil {
		return SweepConfig{}, err
	}
	if err := d.useBoard(ctx, b); err != nil {
		return SweepConfig{}, err
	}

	var rbw string
	if rbwKHz := int(req.RBW / KHz); rbwKHz >= 3 && rbwKHz <= 670 {
		points := min(max((stopKHz-startKHz+rbwKHz/2)/rbwKHz, 112), MaxSweepPoints)
		rbwKHz = (stopKHz - startKHz + points/2) / points
		if rbwKHz >= 3 && rbwKHz < 620 {
			rbw = fmt.Sprintf(",%05d", rbwKHz)
			d.expectPoints(points)
		}
	}

	cfg := d.Config()
	// The device reports a step size rather than the stop frequency.
	stop := int(cfg.Stop() / KHz)
	changed := rbw != "" || int(cfg.Start/KHz) != startKHz || stop < stopKHz-1 || stop > stopKHz+1 ||
		cfg.AmpTop != req.AmpTop || cfg.AmpBottom != req.AmpBottom
	cmd := fmt.Sprintf("C2-F:%07d,%07d,%04d,%04d%s", startKHz, stopKHz, req.AmpTop, req.AmpBottom, rbw)
	cfg, err = d.configCommand(ctx, []byte(cmd), changed, false, func(c *SweepConfig) bool {
		return int(c.Start/KHz) == startKHz
	})
	if err == nil && !sweepApplied(cfg, req) {
		err = ErrNotApplied
	}
	return cfg, err
}

// widestMinSpan is the largest minimum span of any board. The reference
// client uses 2 MHz for the 2.4G and 6G, and 112 kHz for others.
const widestMinSpan = 2 * MHz

// sweepApplied reports whether cfg is the requested range, allowing for the
// adjustments the device makes: rounding to whole steps, small shifts, and
// widening ranges narrower than its minimum span.
func sweepApplied(cfg SweepConfig, req SweepRequest) bool {
	tol := max(2*cfg.Step, (req.Stop-req.Start)/50, 2*KHz)
	if req.Stop-req.Start < widestMinSpan && cfg.Span() <= widestMinSpan {
		return cfg.Start <= req.Start+tol && cfg.Stop() >= req.Stop-tol
	}
	near := func(a, b Frequency) bool { return max(a-b, b-a) <= tol }
	return near(cfg.Start, req.Start) && near(cfg.Stop(), req.Stop)
}

// SelectModule switches between the main and expansion RF boards and returns
// the configuration of the selected board. The device can't switch boards in
// WiFi or sniffer mode, which is an ErrWrongMode.
func (d *Device) SelectModule(ctx context.Context, m Module) (SweepConfig, error) {
	if m > ModuleExpansion {
		return SweepConfig{}, fmt.Errorf("rfx: invalid module %d", m)
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return SweepConfig{}, err
	}
	defer d.reqMu.unlock()
	return d.selectModuleLocked(ctx, m)
}

// selectModuleLocked switches to module m. reqMu must be held.
func (d *Device) selectModuleLocked(ctx context.Context, m Module) (SweepConfig, error) {
	changed := d.Config().Module() != m
	if err := d.modeError(changed); err != nil {
		return SweepConfig{}, err
	}
	return d.configCommand(ctx, []byte{'C', 'M', byte(m)}, changed, true, func(c *SweepConfig) bool {
		return c.Module() == m
	})
}

// wifiBands are the frequency limits of the WiFi analyzer bands.
var wifiBands = map[WifiMode][2]Frequency{
	Wifi24GHz: {2401 * MHz, 2495 * MHz},
	Wifi5GHz:  {5170 * MHz, 5835 * MHz},
}

// SetWifiMode enables or disables the WiFi analyzer. Enabling it selects a
// board that covers the band if the active one doesn't, which can't be done
// while WiFi mode is already enabled. While it is enabled SetSweep and
// SetCalculator return ErrWrongMode, as does SetWifiMode in sniffer mode.
// ErrNotApplied reports that the device kept its mode or band. Leaving WiFi
// mode does not restore the previous frequency range or calculator mode.
func (d *Device) SetWifiMode(ctx context.Context, mode WifiMode) (SweepConfig, error) {
	if mode > Wifi5GHz {
		return SweepConfig{}, fmt.Errorf("rfx: invalid WiFi mode %d", mode)
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return SweepConfig{}, err
	}
	defer d.reqMu.unlock()
	if err := d.modeError(false); err != nil {
		return SweepConfig{}, err
	}
	band, enable := wifiBands[mode]
	if enable {
		b, err := d.pickBoard(band[0], band[1], func(b Board) bool { return b.Contains(band[0]) && b.Contains(band[1]) })
		if err != nil {
			return SweepConfig{}, err
		}
		if err := d.useBoard(ctx, b); err != nil {
			return SweepConfig{}, err
		}
	}
	match := func(c *SweepConfig) bool {
		if !enable {
			return c.Mode != ModeWifiAnalyzer
		}
		return c.Mode == ModeWifiAnalyzer && c.Start <= band[1] && c.Stop() >= band[0]
	}
	cfg := d.Config()
	// The mode is an ASCII digit. Firmware 1.34 ignores a zero byte, so the
	// raw value can't disable the analyzer.
	return d.configCommand(ctx, []byte{'C', 'W', '0' + byte(mode)}, !match(&cfg), true, match)
}

// SetSweepPoints changes the number of points in a sweep, from 112 to
// MaxSweepPoints. It returns ErrUnsupported on models with a fixed
// resolution and ErrWrongMode in WiFi and sniffer mode.
func (d *Device) SetSweepPoints(ctx context.Context, points int) (SweepConfig, error) {
	if points < 112 || points > MaxSweepPoints {
		return SweepConfig{}, fmt.Errorf("rfx: sweep points %d out of range [112,%d]", points, MaxSweepPoints)
	}
	// CJ takes a count of 16-point blocks up to 4096 points; Cj takes any
	// count.
	cmd := []byte{'C', 'j', byte(points >> 8), byte(points)}
	if points <= 4096 && points%16 == 0 {
		cmd = []byte{'C', 'J', byte((points - 16) / 16)}
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return SweepConfig{}, err
	}
	defer d.reqMu.unlock()
	if err := d.modeError(true); err != nil {
		return SweepConfig{}, err
	}
	if !d.SupportsHighRes() {
		return SweepConfig{}, ErrUnsupported
	}
	d.expectPoints(points)
	cfg := d.Config()
	return d.configCommand(ctx, cmd, cfg.Points != points, true, func(c *SweepConfig) bool {
		return c.Points == points
	})
}

// expectPoints allows for sweeps of n points before the device reports them.
func (d *Device) expectPoints(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.maxPoints > 0 {
		d.maxPoints = max(d.maxPoints, n)
	}
}

// setFrameLimits sets the longest frames f accepts to what the device can
// send in its current configuration.
func (d *Device) setFrameLimits(f *framer) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	f.maxSweep, f.maxRaw = 0, 0
	if d.maxPoints > 0 {
		f.maxSweep = max(d.maxPoints, defaultMaxPayload)
		if !d.sniffing {
			f.maxRaw = defaultMaxPayload
		}
	}
}

// SetAmplitudeOffset sets the offset in dB, from -100 to 100, that the device
// adds to measured levels to account for external attenuators or
// amplifiers, and returns the configuration the device reports. ErrNotApplied
// reports that the device ignored the command. In sniffer mode it returns
// ErrWrongMode.
func (d *Device) SetAmplitudeOffset(ctx context.Context, dB int) (SweepConfig, error) {
	if dB < -100 || dB > 100 {
		return SweepConfig{}, fmt.Errorf("rfx: amplitude offset %d dB out of range [-100,100]", dB)
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return SweepConfig{}, err
	}
	defer d.reqMu.unlock()
	if err := d.modeError(false); err != nil {
		return SweepConfig{}, err
	}
	cfg := d.Config()
	return d.configCommand(ctx, []byte{'C', 'O', byte(int8(dB))}, cfg.AmpOffset != dB, true, func(c *SweepConfig) bool {
		return c.AmpOffset == dB
	})
}

// SetDSP selects the onboard signal processing mode. ErrNotApplied reports
// that the device answered with another mode: a 6G + WSUB3G with firmware 1.34
// accepts all but DSPNoImg. In sniffer mode it returns ErrWrongMode.
func (d *Device) SetDSP(ctx context.Context, mode DSP) error {
	if mode > DSPNoImg {
		return fmt.Errorf("rfx: invalid DSP mode %d", mode)
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return err
	}
	defer d.reqMu.unlock()
	if err := d.modeError(false); err != nil {
		return err
	}
	msg, err := d.request(ctx, []byte{'C', 'p', '0' + byte(mode)}, func(msg Message) bool { return msg.Kind() == KindDSP })
	if err != nil {
		return err
	}
	if msg.(*DSPChange).Mode != mode {
		return ErrNotApplied
	}
	return nil
}

// SetInputStage selects the input attenuator or amplifier on models where
// SupportsInputStage is true. The device reports the stage with "#QA",
// which is how the result is checked; the ASCII digit encoding of the
// command has not been verified against hardware.
func (d *Device) SetInputStage(ctx context.Context, stage InputStage) error {
	if stage > InputStageLNA12dB {
		return fmt.Errorf("rfx: invalid input stage %d", stage)
	}
	if !d.SupportsInputStage() {
		return ErrUnsupported
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return err
	}
	defer d.reqMu.unlock()
	isStage := func(msg Message) bool { return msg.Kind() == KindInputStage }
	msg, err := d.echoCommand(ctx, []byte{'a', '0' + byte(stage)}, func(msg Message) bool {
		c, ok := msg.(*InputStageChange)
		return ok && c.Stage == stage
	}, isStage)
	if err != nil {
		return err
	}
	if msg.(*InputStageChange).Stage != stage {
		return ErrNotApplied
	}
	return nil
}

// SnifferRequest configures sniffer mode.
type SnifferRequest struct {
	// Frequency is the frequency to listen on, in whole kHz.
	Frequency Frequency
	// RBW is the receiver bandwidth, in whole kHz.
	RBW Frequency
	// ThresholdDBm is the level above which an OOK signal counts as on, from
	// -127.5 to 0 dBm in 0.5 dB steps.
	ThresholdDBm float64
	// Delay sets the sample rate; see SnifferConfig.Delay. It ranges from 1
	// to 99999.
	Delay int
}

// SetSniffer switches the device to sniffer mode, in which it sends
// captures as RawData messages, and returns the configuration it reports.
// The command format comes from captures of the reference client.
//
// It selects a board that covers the frequency if the active one doesn't. On
// a 6G + WSUB3G with firmware 1.34 it works only with the WSUB3G; with the
// 6G board active the device ignores it and SetSniffer returns
// ErrNotApplied. In sniffer mode SetSweep, SelectModule and other
// analyzer commands return ErrWrongMode.
//
// In tests with that firmware the device confirmed sniffer mode but then
// froze, including its screen: it sent no captures, even with a transmitter on
// the frequency, and answered no commands until it was restarted.
func (d *Device) SetSniffer(ctx context.Context, req SnifferRequest) (SnifferConfig, error) {
	freqKHz := int(req.Frequency / KHz)
	rbwKHz := int(req.RBW / KHz)
	switch {
	case req.Frequency <= 0 || req.Frequency > maxFreq:
		return SnifferConfig{}, fmt.Errorf("rfx: sniffer frequency %s is invalid", req.Frequency)
	case rbwKHz < 1 || rbwKHz > 99999:
		return SnifferConfig{}, fmt.Errorf("rfx: sniffer RBW %s out of range [1kHz,99999kHz]", req.RBW)
	case req.ThresholdDBm < -127.5 || req.ThresholdDBm > 0 || math.IsNaN(req.ThresholdDBm):
		return SnifferConfig{}, fmt.Errorf("rfx: sniffer threshold %v dBm out of range [-127.5,0]", req.ThresholdDBm)
	case req.Delay < 1 || req.Delay > 99999:
		return SnifferConfig{}, fmt.Errorf("rfx: sniffer delay %d out of range [1,99999]", req.Delay)
	}
	threshold := int(math.Round(-2 * req.ThresholdDBm))
	cmd := fmt.Sprintf("C4-F:%07d,%05d,%03d,%05d", freqKHz, rbwKHz, threshold, req.Delay)
	// A device that stays in analyzer mode answers C0 with its sweep config.
	isMode := func(msg Message) bool { return msg.Kind()&(KindSnifferConfig|KindConfig) != 0 }
	applied := func(c *SnifferConfig) bool {
		return int(c.Start/KHz) == freqKHz && c.Delay == req.Delay
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return SnifferConfig{}, err
	}
	defer d.reqMu.unlock()
	b, err := d.pickBoard(req.Frequency, req.Frequency, func(b Board) bool { return b.Contains(req.Frequency) })
	if err != nil {
		return SnifferConfig{}, err
	}
	if err := d.useBoard(ctx, b); err != nil {
		return SnifferConfig{}, err
	}
	msg, err := d.echoCommand(ctx, []byte(cmd), func(msg Message) bool {
		c, ok := msg.(*SnifferConfig)
		return ok && applied(c)
	}, isMode)
	if err != nil {
		return SnifferConfig{}, err
	}
	cfg, ok := msg.(*SnifferConfig)
	if !ok || !applied(cfg) {
		if ok {
			return *cfg, ErrNotApplied
		}
		return SnifferConfig{}, ErrNotApplied
	}
	return *cfg, nil
}

// Resume asks the device for its configuration, which also restarts sweeps
// after Hold. In sniffer mode the device reports a SnifferConfig instead and
// Resume returns ErrWrongMode; see Sniffer.
func (d *Device) Resume(ctx context.Context) (SweepConfig, error) {
	if err := d.lock(ctx, d.reqMu); err != nil {
		return SweepConfig{}, err
	}
	defer d.reqMu.unlock()
	return d.requestConfig(ctx)
}

// Hold stops the device from sending sweeps until Resume.
func (d *Device) Hold(ctx context.Context) error {
	return d.SendRaw(ctx, []byte("CH"))
}

// SetCalculator changes how the device combines consecutive sweeps. The
// device ignores it in WiFi mode, which is an ErrWrongMode.
func (d *Device) SetCalculator(ctx context.Context, mode CalculatorMode) error {
	if !mode.valid() {
		return fmt.Errorf("rfx: invalid calculator mode %d", int(mode))
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return err
	}
	defer d.reqMu.unlock()
	return d.setCalculatorLocked(ctx, mode)
}

// setCalculatorLocked is SetCalculator for a valid mode. reqMu must be held.
func (d *Device) setCalculatorLocked(ctx context.Context, mode CalculatorMode) error {
	// The reference client also sends this command in sniffer mode.
	if err := d.modeError(true); errors.Is(err, errWifiMode) {
		return err
	}
	_, err := d.request(ctx, []byte{'C', '+', byte(mode)}, func(msg Message) bool {
		c, ok := msg.(*CalculatorChange)
		return ok && c.Mode == mode
	})
	return err
}

// Presets returns the presets stored on the device, including unused slots,
// which have an empty name.
func (d *Device) Presets(ctx context.Context) ([]Preset, error) {
	if err := d.lock(ctx, d.reqMu); err != nil {
		return nil, err
	}
	defer d.reqMu.unlock()
	if err := d.awaitLatePresets(ctx); err != nil {
		return nil, err
	}
	var presets []Preset
	_, err := d.request(ctx, []byte("CP\x00"), func(msg Message) bool {
		switch msg := msg.(type) {
		case *Preset:
			presets = append(presets, *msg)
		case *PresetsEnd:
			return true
		}
		return false
	})
	if err != nil {
		d.presetsLate = true
		return nil, err
	}
	return presets, nil
}

// awaitLatePresets makes sure that the answer to a preset command that timed
// out can't be taken for the answer to the next one. The device answers in
// order, so once it reports its configuration no earlier answer is left.
// reqMu must be held.
func (d *Device) awaitLatePresets(ctx context.Context) error {
	if !d.presetsLate {
		return nil
	}
	if _, err := d.requestConfig(ctx); err != nil && !errors.Is(err, ErrWrongMode) {
		return err
	}
	d.presetsLate = false
	return nil
}

// ApplyPreset selects p's board and sets its frequency range, amplitude range
// and calculator mode, without storing it. The device has no command for the
// iterations and marker. If a step fails, the earlier ones stay in effect.
func (d *Device) ApplyPreset(ctx context.Context, p Preset) (SweepConfig, error) {
	req := SweepRequest{Start: p.Start, Stop: p.Stop, AmpTop: p.AmpTop, AmpBottom: p.AmpBottom}
	if err := req.validate(); err != nil {
		return SweepConfig{}, err
	}
	if !p.Calculator.valid() {
		return SweepConfig{}, fmt.Errorf("rfx: preset calculator mode %d is invalid", int(p.Calculator))
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return SweepConfig{}, err
	}
	defer d.reqMu.unlock()
	if err := d.modeError(true); err != nil {
		return SweepConfig{}, err
	}
	if m := p.module(); d.Config().Module() != m {
		if cfg, err := d.selectModuleLocked(ctx, m); err != nil {
			return cfg, fmt.Errorf("selecting the preset's board: %w", err)
		}
	}
	cfg, err := d.setSweepLocked(ctx, req)
	if err != nil {
		return cfg, err
	}
	if err := d.setCalculatorLocked(ctx, p.Calculator); err != nil {
		return cfg, err
	}
	return d.Config(), nil
}

// WritePreset stores a preset on the device and waits for it to be
// acknowledged. It first checks the preset with CheckPreset.
func (d *Device) WritePreset(ctx context.Context, p Preset) error {
	if err := d.CheckPreset(p); err != nil {
		return err
	}
	return d.writePreset(ctx, &p)
}

// CheckPreset reports whether WritePreset would accept p: it must be valid,
// fit the device's slots, and lie within the limits the device reported
// for its board (a *RangeError otherwise). Published limits are not used
// because they leave out licensed ranges.
func (d *Device) CheckPreset(p Preset) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if err := d.checkPresetIndex(p.Index); err != nil {
		return err
	}
	d.mu.RLock()
	b := d.boards[p.module()]
	d.mu.RUnlock()
	if b.Reported && !b.Covers(p.Start, p.Stop) {
		return &RangeError{Start: p.Start, Stop: p.Stop, Boards: []Board{b}}
	}
	return nil
}

// DeletePreset clears the preset slot at index and waits for it to be
// acknowledged.
func (d *Device) DeletePreset(ctx context.Context, index int) error {
	if err := d.checkPresetIndex(index); err != nil {
		return err
	}
	// A slot with an empty name is unused.
	return d.writePreset(ctx, &Preset{Index: index})
}

func (d *Device) checkPresetIndex(index int) error {
	info := d.Info()
	if n := info.MaxPresets(); index < 0 || index >= n {
		return fmt.Errorf("rfx: preset index %d out of range [0,%d]", index, n-1)
	}
	return nil
}

func (d *Device) writePreset(ctx context.Context, p *Preset) error {
	if err := d.lock(ctx, d.reqMu); err != nil {
		return err
	}
	defer d.reqMu.unlock()
	if err := d.awaitLatePresets(ctx); err != nil {
		return err
	}
	w := d.waiters.add(func(msg Message) bool { return msg.Kind() == KindPresetsEnd })
	if err := d.write(ctx, encodePreset(p)); err != nil {
		d.waiters.remove(w)
		return err
	}
	_, err := d.await(ctx, w)
	d.presetsLate = err != nil
	return err
}

// Screenshot returns an image of the device's LCD.
func (d *Device) Screenshot(ctx context.Context) (*ScreenImage, error) {
	if err := d.lock(ctx, d.reqMu); err != nil {
		return nil, err
	}
	defer d.reqMu.unlock()
	d.mu.RLock()
	dumping := d.screenDump
	d.mu.RUnlock()
	isScreen := func(msg Message) bool { return msg.Kind() == KindScreen }
	if dumping {
		w := d.waiters.add(isScreen)
		msg, err := d.await(ctx, w)
		if err != nil {
			return nil, err
		}
		return msg.(*ScreenImage), nil
	}
	msg, err := d.request(ctx, []byte("D1"), isScreen)
	// Stop the dump even if no screen arrived, without the expired ctx.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commandTimeout)
	defer cancel()
	if stopErr := d.SendRaw(stopCtx, []byte("D0")); err == nil {
		err = stopErr
	}
	if err != nil {
		return nil, err
	}
	return msg.(*ScreenImage), nil
}

// SetScreenDump makes the device send an image of its LCD after every sweep,
// delivered as ScreenImage messages.
func (d *Device) SetScreenDump(ctx context.Context, enabled bool) error {
	cmd := "D0"
	if enabled {
		cmd = "D1"
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return err
	}
	defer d.reqMu.unlock()
	if err := d.SendRaw(ctx, []byte(cmd)); err != nil {
		return err
	}
	d.mu.Lock()
	d.screenDump = enabled
	d.mu.Unlock()
	return nil
}

// SetLCD turns the device's LCD on or off. Sweeps are faster with it off.
func (d *Device) SetLCD(ctx context.Context, enabled bool) error {
	cmd := "L0"
	if enabled {
		cmd = "L1"
	}
	return d.SendRaw(ctx, []byte(cmd))
}

// SerialNumber returns the device serial number.
func (d *Device) SerialNumber(ctx context.Context) (string, error) {
	if sn := d.Info().Serial; sn != "" {
		return sn, nil
	}
	if err := d.lock(ctx, d.reqMu); err != nil {
		return "", err
	}
	defer d.reqMu.unlock()
	msg, err := d.request(ctx, []byte("Cn"), func(msg Message) bool { return msg.Kind() == KindSerialNumber })
	if err != nil {
		return "", err
	}
	return msg.(*SerialNumber).Serial, nil
}

// SetTrackingStep requests the device to jump to a tracking step frequency
// and measure it immediately.
func (d *Device) SetTrackingStep(ctx context.Context, step uint16) error {
	return d.SendRaw(ctx, []byte{'k', byte(step >> 8), byte(step)})
}

// SetBaudRate changes the baud rate of the device. The port must be reopened
// at the new rate afterwards.
func (d *Device) SetBaudRate(ctx context.Context, baud BaudRate) error {
	i := slices.Index([]BaudRate{
		BaudRate500000, BaudRate1200, BaudRate2400, BaudRate4800, BaudRate9600,
		BaudRate19200, BaudRate38400, BaudRate57600, BaudRate115200,
	}, baud)
	if i < 0 {
		return fmt.Errorf("rfx: unsupported baud rate %d", baud)
	}
	return d.SendRaw(ctx, []byte{'c', byte('0' + i)})
}

// Shutdown powers the device off (firmware 1.11+). It has to be turned on
// again by hand. The device doesn't acknowledge the command; it stops sending
// and answering, but the connection stays open.
func (d *Device) Shutdown(ctx context.Context) error {
	return d.SendRaw(ctx, []byte("S"))
}

// SendRaw sends a command without interpreting it. cmd is the command
// without the "#" and length prefix, such as "C0". The device buffers 64
// bytes of commands and handles about one per sweep, so SendRaw blocks when
// more than that is pending. Responses arrive through subscriptions.
func (d *Device) SendRaw(ctx context.Context, cmd []byte) error {
	if len(cmd) > 253 {
		return fmt.Errorf("rfx: command may not exceed a length of 253, got %d", len(cmd))
	}
	buf := make([]byte, 0, 2+len(cmd))
	buf = append(buf, '#', byte(2+len(cmd)))
	buf = append(buf, cmd...)
	return d.write(ctx, buf)
}

// configCommand sends a command that changes the configuration and returns
// the resulting configuration. The device only reports its configuration
// when a command changed it, so if changed is false, or no configuration
// accepted by match arrives, the configuration is requested. If strict, a
// resulting configuration not accepted by match is an error. reqMu must be
// held.
func (d *Device) configCommand(ctx context.Context, cmd []byte, changed, strict bool, match func(*SweepConfig) bool) (SweepConfig, error) {
	if changed {
		w := d.waiters.add(func(msg Message) bool {
			c, ok := msg.(*SweepConfig)
			return ok && match(c)
		})
		if err := d.SendRaw(ctx, cmd); err != nil {
			d.waiters.remove(w)
			return SweepConfig{}, err
		}
		echoCtx, cancel := context.WithTimeout(ctx, configEchoTimeout)
		msg, err := d.await(echoCtx, w)
		cancel()
		if err == nil {
			return *msg.(*SweepConfig), nil
		}
		if ctx.Err() != nil || !errors.Is(err, ErrTimeout) {
			return SweepConfig{}, err
		}
		// No echo: the device adjusted the request or considered it unchanged.
	}
	cfg, err := d.requestConfig(ctx)
	if err == nil && strict && !match(&cfg) {
		err = ErrNotApplied
	}
	return cfg, err
}

// echoCommand sends cmd and waits briefly for the device's answer, accepted
// by echo. Without one it asks for the device's state with C0 and returns
// the first message accepted by report. reqMu must be held.
func (d *Device) echoCommand(ctx context.Context, cmd []byte, echo, report func(Message) bool) (Message, error) {
	w := d.waiters.add(echo)
	if err := d.SendRaw(ctx, cmd); err != nil {
		d.waiters.remove(w)
		return nil, err
	}
	echoCtx, cancel := context.WithTimeout(ctx, configEchoTimeout)
	msg, err := d.await(echoCtx, w)
	cancel()
	if err == nil {
		return msg, nil
	}
	if ctx.Err() != nil || !errors.Is(err, ErrTimeout) {
		return nil, err
	}
	return d.request(ctx, []byte("C0"), report)
}

// requestConfig asks the device for its configuration. In sniffer mode it
// returns ErrWrongMode. reqMu must be held.
func (d *Device) requestConfig(ctx context.Context) (SweepConfig, error) {
	msg, err := d.request(ctx, []byte("C0"), func(msg Message) bool {
		return msg.Kind()&(KindConfig|KindSnifferConfig) != 0
	})
	if err != nil {
		return SweepConfig{}, err
	}
	cfg, ok := msg.(*SweepConfig)
	if !ok {
		return SweepConfig{}, errSnifferMode
	}
	return *cfg, nil
}

// request sends cmd and waits for the message accepted by match. reqMu must
// be held.
func (d *Device) request(ctx context.Context, cmd []byte, match func(Message) bool) (Message, error) {
	w := d.waiters.add(match)
	if err := d.SendRaw(ctx, cmd); err != nil {
		d.waiters.remove(w)
		return nil, err
	}
	return d.await(ctx, w)
}

// await waits for the message w was registered for.
func (d *Device) await(ctx context.Context, w *waiter) (Message, error) {
	defer d.waiters.remove(w)
	select {
	case msg := <-w.ch:
		return msg, nil
	case <-ctx.Done():
		return nil, ctxError(ctx)
	case <-d.readerDone:
		return nil, d.closedError()
	}
}

// ctxError returns the error for a done ctx, marking an expired deadline as
// ErrTimeout.
func ctxError(ctx context.Context) error {
	if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrTimeout, context.DeadlineExceeded)
}

func (d *Device) closedError() error {
	if err := d.Err(); err != nil {
		return err
	}
	return ErrClosed
}

// lock acquires m, giving up when ctx is done or the device is closed.
// Release it with m.unlock.
func (d *Device) lock(ctx context.Context, m ctxMutex) error {
	if ctx.Err() != nil {
		return ctxError(ctx)
	}
	select {
	case m <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctxError(ctx)
	case <-d.closeCh:
		return d.closedError()
	}
}

func (d *Device) write(ctx context.Context, b []byte) error {
	if err := d.lock(ctx, d.txMu); err != nil {
		return err
	}
	defer d.txMu.unlock()
	// Wait for room in the device's receive buffer.
	for {
		d.flowMu.Lock()
		wait, ok := d.flow.reserve(len(b), time.Now())
		d.flowMu.Unlock()
		if ok {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-d.txReady:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctxError(ctx)
		case <-d.closeCh:
			timer.Stop()
			return ErrClosed
		}
		timer.Stop()
	}
	select {
	case <-d.readerDone:
		return d.closedError()
	default:
	}
	if n, err := d.port.Write(b); err != nil {
		return fmt.Errorf("rfx: failed to write to port: %w", err)
	} else if n != len(b) {
		return fmt.Errorf("rfx: expected to write %d bytes but wrote %d", len(b), n)
	}
	return nil
}

// readLoop reads from the port until it fails or is closed. It never blocks
// on subscribers.
func (d *Device) readLoop() {
	defer d.wg.Done()
	defer close(d.readerDone)
	var f framer
	buf := make([]byte, 4096)
	for {
		n, err := d.port.Read(buf)
		f.Write(buf[:n])
		for {
			frame, ok := f.Next()
			if !ok {
				break
			}
			msg, err := decode(frame)
			if err != nil {
				msg = &ProtocolError{Frame: bytes.Clone(frame), Err: err}
			}
			d.updateState(msg)
			d.setFrameLimits(&f)
			d.waiters.deliver(msg)
			d.subsMu.Lock()
			for _, s := range d.subs {
				s.push(msg)
			}
			d.subsMu.Unlock()
		}
		if err != nil {
			select {
			case <-d.closeCh:
			default:
				d.mu.Lock()
				d.err = fmt.Errorf("rfx: failed to read from port: %w", err)
				d.mu.Unlock()
			}
			return
		}
	}
}

func (d *Device) unsubscribe(s *Subscription) {
	d.subsMu.Lock()
	if i := slices.Index(d.subs, s); i >= 0 {
		d.subs = slices.Delete(d.subs, i, i+1)
	}
	d.subsMu.Unlock()
}

// updateState tracks the device state reported by msg and completes messages
// that depend on it.
func (d *Device) updateState(msg Message) {
	switch msg := msg.(type) {
	case *Sweep:
		now := time.Now()
		d.flowMu.Lock()
		d.flow.sweep(now)
		d.flowMu.Unlock()
		select {
		case d.txReady <- struct{}{}:
		default:
		}
		d.mu.Lock()
		msg.Time = now
		msg.Start = d.config.Start
		msg.Step = d.config.Step
		// The device doesn't sweep in sniffer mode.
		d.sniffing = false
		d.mu.Unlock()
	case *SweepConfig:
		d.mu.Lock()
		d.config = *msg
		d.maxPoints = max(d.maxPoints, msg.Points)
		d.sniffing = false
		if msg.MaxFreq > 0 {
			b := &d.boards[msg.Module()]
			b.Min, b.Max, b.MaxSpan, b.Reported = msg.MinFreq, msg.MaxFreq, msg.MaxSpan, true
		}
		d.mu.Unlock()
	case *SnifferConfig:
		d.mu.Lock()
		d.sniffer = *msg
		d.sniffing = true
		d.mu.Unlock()
	case *RawData:
		msg.Time = time.Now()
	case *InputStageChange:
		d.mu.Lock()
		d.inputStage = msg.Stage
		d.mu.Unlock()
	case *TrackingChange:
		d.mu.Lock()
		d.tracking = msg.Enabled
		d.mu.Unlock()
	case *CalculatorChange:
		d.mu.Lock()
		d.config.Calculator = msg.Mode
		d.mu.Unlock()
	case *DeviceInfo:
		d.mu.Lock()
		msg.Serial = d.info.Serial
		d.info = *msg
		if !msg.Main.IsGenerator() {
			d.boards[ModuleMain].setModel(msg.Main)
			d.boards[ModuleExpansion].setModel(msg.Expansion)
		}
		d.mu.Unlock()
	case *SerialNumber:
		d.mu.Lock()
		d.info.Serial = msg.Serial
		d.mu.Unlock()
	case *Calibration:
		d.mu.Lock()
		d.calibration = msg.Data
		d.mu.Unlock()
	}
}
