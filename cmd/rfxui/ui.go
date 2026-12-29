package main

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"path/filepath"
	"strconv"
	"time"

	"gioui.org/app"
	"gioui.org/gesture"
	"gioui.org/io/key"
	"gioui.org/io/system"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
	"samuelks.com/bandplan"
	"samuelks.com/rfx"
	"samuelks.com/rfx/trace"
)

// defaultMargin is a margin applied in multiple places to give
// widgets room to breathe.
var defaultMargin = unit.Dp(10)

var errorColor = color.NRGBA{R: 0xc0, G: 0x10, B: 0x10, A: 0xff}

// commandTimeout bounds a device command. Switching modules alone can take
// the device a few seconds.
const commandTimeout = 10 * time.Second

// firstUnusedPresetIndex returns the lowest of the device's slots not already
// used by any preset, or -1 if all are used.
func firstUnusedPresetIndex(presets []rfx.Preset, slots int) int {
	used := make(map[int]bool, len(presets))
	for _, p := range presets {
		used[p.Index] = true
	}
	for i := range slots {
		if !used[i] {
			return i
		}
	}
	return -1
}

// matchPreset returns the preset whose range and board match cfg, allowing
// for the device rounding the range to whole sweep steps.
func matchPreset(presets []rfx.Preset, cfg rfx.SweepConfig) (rfx.Preset, bool) {
	tol := max(cfg.Step, rfx.KHz)
	near := func(a, b rfx.Frequency) bool { return max(a-b, b-a) <= tol }
	for _, p := range presets {
		if p.Mainboard == !cfg.ExpansionActive && near(p.Start, cfg.Start) && near(p.Stop, cfg.Stop()) {
			return p, true
		}
	}
	return rfx.Preset{}, false
}

// layoutEditorField renders an editor inside a bordered, padded box.
func layoutEditorField(gtx layout.Context, th *material.Theme, ed *widget.Editor) layout.Dimensions {
	borderColor := color.NRGBA{R: 0x99, G: 0x99, B: 0x99, A: 0xff}
	if gtx.Focused(ed) {
		borderColor = th.ContrastBg
	}
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			rr := gtx.Dp(4)
			rect := image.Rectangle{Max: gtx.Constraints.Min}
			paint.FillShape(gtx.Ops, color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff},
				clip.UniformRRect(rect, rr).Op(gtx.Ops))
			border := clip.Stroke{
				Path:  clip.UniformRRect(rect, rr).Path(gtx.Ops),
				Width: float32(gtx.Dp(1)),
			}.Op()
			paint.FillShape(gtx.Ops, borderColor, border)
			return layout.Dimensions{Size: gtx.Constraints.Min}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			return layout.UniformInset(unit.Dp(6)).Layout(gtx,
				material.Editor(th, ed, "").Layout)
		}),
	)
}

// freqField is a frequency input that follows the device's configuration
// except while the user is typing in it.
type freqField struct {
	widget.Editor
	shown   string // text last set from the configuration or submitted
	focused bool
}

func newFreqField() *freqField {
	return &freqField{SingleLine: true, Submit: true}
}

// show sets the field to f unless it holds unsubmitted input.
func (ff *freqField) show(f rfx.Frequency) {
	if ff.focused && ff.Text() != ff.shown {
		return
	}
	ff.shown = formatMHz(f)
	if ff.Text() != ff.shown {
		ff.SetText(ff.shown)
	}
}

// submitted returns the frequency entered since the last call, if any.
func (ff *freqField) submitted(gtx layout.Context) (f rfx.Frequency, ok bool, err error) {
	ff.focused = gtx.Focused(&ff.Editor)
	for {
		e, more := ff.Update(gtx)
		if !more {
			return f, ok, err
		}
		if e, isSubmit := e.(widget.SubmitEvent); isSubmit {
			f, err = parseMHz(e.Text)
			ok = err == nil
			if ok {
				// The device's answer replaces the text.
				ff.shown = e.Text
			}
		}
	}
}

// command is a device command run by the command worker.
type command struct {
	name string
	dev  *rfx.Device
	run  func(ctx context.Context, dev *rfx.Device) error
	// done, if set, runs on the UI goroutine with the result.
	done func(err error)
}

// reconnectFunc opens the device again after its connection was lost, trying
// until ctx is done. It calls report with the reason attempts fail.
type reconnectFunc func(ctx context.Context, report func(error)) (*rfx.Device, error)

// UI is the desktop application. All of its state is owned by the goroutine
// that runs Run: other goroutines hand it work through post.
type UI struct {
	Theme           *material.Theme
	Waterfall       *WaterfallWidget
	Spectrum        *SpectrumWidget
	ChannelOverview *ChannelOverviewWidget

	dev       *rfx.Device
	reconnect reconnectFunc
	logger    *slog.Logger
	window    *app.Window
	updates   chan func()
	cmds      chan command
	stop      chan struct{}

	lost      string // set while disconnected: why, and what is being done
	status    string
	statusErr bool

	config               rfx.SweepConfig
	sniffing             bool
	centerFrequencyInput *freqField
	frequencySpanInput   *freqField
	presets              []rfx.Preset
	presetsLoaded        bool
	presetList           *widget.List
	presetClicks         []gesture.Click
	lcdSwitch            *widget.Bool
	lcdOn                bool // what the device last accepted
	maxHoldSwitch        *widget.Bool
	averageSwitch        *widget.Bool
	heatMapSwitch        *widget.Bool
	resetBtn             widget.Clickable
	boardEnum            *widget.Enum // value is the selected Module's name
	presetEditor         *presetEditor
	addPresetBtn         widget.Clickable
	bandSets             []*bandplan.BandSet
	uiConfig             *UIConfig
	serial               string        // empty if unknown
	deviceConfig         *DeviceConfig // not saved while the serial number is unknown
	saver                *configSaver
	leftBg, leftFg       color.NRGBA
}

func NewUI(dev *rfx.Device, reconnect reconnectFunc, logger *slog.Logger) *UI {
	theme := material.NewTheme()
	theme.Palette = material.Palette{
		Fg:         color.NRGBA{R: 0x00, G: 0x00, B: 0x00, A: 0xff},
		Bg:         color.NRGBA{R: 0xef, G: 0xef, B: 0xef, A: 0xff},
		ContrastBg: color.NRGBA{R: 0x3f, G: 0x51, B: 0xb5, A: 0xff},
		ContrastFg: color.NRGBA{R: 0xef, G: 0xef, B: 0xef, A: 0xff},
	}

	ui := &UI{
		Theme:           theme,
		Waterfall:       NewWaterfallWidget(256),
		Spectrum:        NewSpectrumWidget(),
		ChannelOverview: NewChannelOverviewWidget(),

		dev:       dev,
		reconnect: reconnect,
		logger:    logger,
		updates:   make(chan func(), 64),
		cmds:      make(chan command, 8),
		stop:      make(chan struct{}),

		// The LCD state can't be read from the device; it starts on.
		lcdSwitch:            &widget.Bool{Value: true},
		lcdOn:                true,
		maxHoldSwitch:        &widget.Bool{Value: true},
		averageSwitch:        &widget.Bool{},
		heatMapSwitch:        &widget.Bool{Value: true},
		boardEnum:            &widget.Enum{},
		presetEditor:         newPresetEditor(dev.Info().MaxPresets()),
		centerFrequencyInput: newFreqField(),
		frequencySpanInput:   newFreqField(),
		presetList:           &widget.List{Axis: layout.Vertical},
		uiConfig:             &UIConfig{},
		deviceConfig:         &DeviceConfig{},
		leftBg:               color.NRGBA{R: 0x00, G: 0x00, B: 0x00, A: 0xff},
		leftFg:               color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff},
	}

	// Load band sets: builtins merged with any user-defined sets.
	var customSets []*bandplan.BandSet
	if cfgDir, err := configDir(); err != nil {
		ui.setStatus(fmt.Errorf("finding config directory: %w", err))
	} else {
		path := filepath.Join(cfgDir, "devices.json")
		ui.saver = newConfigSaver(path, func(err error) {
			ui.post(func() { ui.setStatus(err) })
		})
		if custom, err := bandplan.LoadFile(filepath.Join(cfgDir, "bands.json")); err != nil {
			ui.setStatus(fmt.Errorf("loading custom band sets: %w", err))
		} else {
			customSets = custom
		}
		if cfg, err := loadUIConfig(path); err != nil {
			ui.setStatus(err)
		} else {
			ui.uiConfig = cfg
		}
	}
	ui.bandSets = bandplan.MergeSets(bandplan.Builtins(), customSets)
	ui.presetEditor.SetBandSets(ui.bandSets)
	return ui
}

// Close writes any pending config save. Call it after Run returns.
func (ui *UI) Close() {
	if ui.saver != nil {
		ui.saver.Close()
	}
}

// post runs f on the UI goroutine before the next frame. It is dropped once
// Run has returned.
func (ui *UI) post(f func()) {
	select {
	case ui.updates <- f:
		ui.window.Invalidate()
	case <-ui.stop:
	}
}

// setStatus shows err in the status line, or clears it if err is nil.
func (ui *UI) setStatus(err error) {
	if err == nil {
		ui.status, ui.statusErr = "", false
		return
	}
	ui.logger.Error(err.Error())
	ui.status, ui.statusErr = err.Error(), true
}

// do queues a device command for the command worker so the UI never waits
// on the device. It runs on the device connected now.
func (ui *UI) do(name string, run func(ctx context.Context, dev *rfx.Device) error, done func(err error)) {
	select {
	case ui.cmds <- command{name: name, dev: ui.dev, run: run, done: done}:
		ui.status, ui.statusErr = name+"...", false
	default:
		err := fmt.Errorf("%s: device busy, try again", name)
		ui.setStatus(err)
		if done != nil {
			done(err)
		}
	}
}

// runCommands executes queued commands one at a time.
func (ui *UI) runCommands() {
	for {
		select {
		case <-ui.stop:
			return
		case c := <-ui.cmds:
			ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
			err := c.run(ctx, c.dev)
			cancel()
			ui.post(func() {
				if err != nil {
					ui.setStatus(fmt.Errorf("%s: %w", c.name, err))
				} else if ui.status == c.name+"..." {
					ui.setStatus(nil)
				}
				if c.done != nil {
					c.done(err)
				}
			})
		}
	}
}

// receive forwards messages from dev to the UI goroutine, and reconnects when
// the device is lost, until ctx is done.
func (ui *UI) receive(ctx context.Context, dev *rfx.Device) {
	for {
		sub := dev.Subscribe(rfx.SubscribeOptions{Kinds: rfx.KindSweep | rfx.KindConfig | rfx.KindSnifferConfig})
		connected := dev
		ui.post(func() { ui.setDevice(connected) })
		for msg := range sub.C() {
			ui.post(func() { ui.handleMessage(msg) })
		}
		<-dev.Done()
		err := dev.Err()
		ui.post(func() { ui.setLost("connection lost", err) })
		next, err := ui.reconnect(ctx, func(err error) {
			ui.post(func() { ui.setLost("disconnected", err) })
		})
		if err != nil {
			return // the window was closed
		}
		dev = next
	}
}

func (ui *UI) setLost(what string, err error) {
	ui.logger.Error(what, "error", err)
	ui.lost = fmt.Sprintf("%s, reconnecting (%v)", what, err)
}

// setDevice starts using dev, which was just connected. After reconnecting it
// may have been restarted or be another device.
func (ui *UI) setDevice(dev *rfx.Device) {
	ui.dev = dev
	ui.lost = ""
	ui.setConfig(dev.Config())
	_, ui.sniffing = dev.Sniffer()
	ui.presetEditor.MaxPresets = dev.Info().MaxPresets()
	if !ui.lcdOn {
		ui.setLCD(false)
	}
	var serial string
	ui.do("read serial number", func(ctx context.Context, dev *rfx.Device) error {
		var err error
		serial, err = dev.SerialNumber(ctx)
		return err
	}, func(err error) {
		if err == nil {
			ui.setSerial(rfx.FormatSerialNumber(serial))
			return
		}
		select {
		case <-dev.Done(): // asked again once reconnected
		default:
			ui.setSerial("")
		}
	})
	ui.refreshPresets(nil)
}

// setSerial switches to the settings of the device with the given serial
// number. It is empty if the device didn't report one.
func (ui *UI) setSerial(serial string) {
	if serial == ui.serial {
		return
	}
	if ui.serial != "" {
		// The editor and list show another device's presets.
		ui.presetEditor.Active = false
		ui.presets, ui.presetClicks = nil, nil
	}
	ui.serial = serial
	ui.deviceConfig = &DeviceConfig{}
	if serial != "" {
		ui.deviceConfig = ui.uiConfig.Device(serial)
	}
	ui.presetsLoaded = false
	ui.setOverlay("")
}

func (ui *UI) handleMessage(msg rfx.Message) {
	switch msg := msg.(type) {
	case *rfx.Sweep:
		ui.sniffing = false
		ui.Waterfall.Update(msg)
		ui.Spectrum.Update(msg)
		ui.ChannelOverview.Update(msg)
	case *rfx.SweepConfig:
		ui.sniffing = false
		ui.setConfig(*msg)
	case *rfx.SnifferConfig:
		ui.sniffing = true
	}
}

func (ui *UI) setConfig(cfg rfx.SweepConfig) {
	ui.config = cfg
	ui.boardEnum.Value = cfg.Module().String()
	ui.Spectrum.SetAmplitude(cfg.AmpBottom, cfg.AmpTop)
	ui.ChannelOverview.SetAmplitude(cfg.AmpBottom, cfg.AmpTop)
	ui.Waterfall.SetAmplitude(cfg.AmpBottom, cfg.AmpTop)
	ui.centerFrequencyInput.show(cfg.Center())
	ui.frequencySpanInput.show(cfg.Span())
}

// saveUIConfig queues the UI config to be written. Settings of a device
// without a known serial number aren't saved.
func (ui *UI) saveUIConfig() {
	if ui.saver == nil || ui.serial == "" {
		return
	}
	if err := ui.saver.Save(ui.uiConfig); err != nil {
		ui.setStatus(err)
	}
}

// setOverlay shows the named band set, or none if name is empty.
func (ui *UI) setOverlay(name string) {
	ui.ChannelOverview.SetBandSet(bandplan.Find(ui.bandSets, name))
}

// formatMHz formats a frequency in MHz to the nearest kHz.
func formatMHz(f rfx.Frequency) string {
	return strconv.FormatFloat(f.MHz(), 'f', 3, 64)
}

// parseMHz parses a frequency entered in MHz.
func parseMHz(s string) (rfx.Frequency, error) {
	f, err := rfx.ParseFrequency(s + "MHz")
	if err != nil {
		return 0, fmt.Errorf("invalid frequency %q", s)
	}
	return f, nil
}

// refreshPresets reads the presets from the device. done, if set, runs
// after they have been shown.
func (ui *UI) refreshPresets(done func()) {
	var presets []rfx.Preset
	ui.do("read presets", func(ctx context.Context, dev *rfx.Device) error {
		var err error
		presets, err = dev.Presets(ctx)
		return err
	}, func(err error) {
		if err != nil {
			return
		}
		ui.setPresets(presets)
		if done != nil {
			done()
		}
	})
}

// setPresets replaces the preset list with the used slots of presets. The
// first time, it also restores the overlay of the preset matching the
// device's configuration.
func (ui *UI) setPresets(presets []rfx.Preset) {
	used := make([]rfx.Preset, 0, len(presets))
	for _, p := range presets {
		if p.Name != "" {
			used = append(used, p)
		}
	}
	ui.presets = used
	ui.presetClicks = make([]gesture.Click, len(used))
	if !ui.presetsLoaded {
		ui.presetsLoaded = true
		if p, ok := matchPreset(used, ui.config); ok {
			ui.setOverlay(ui.deviceConfig.BandSetFor(p.Index))
		}
	}
}

func (ui *UI) setSweep(start, stop rfx.Frequency) {
	req := rfx.SweepRequest{Start: start, Stop: stop, AmpTop: ui.config.AmpTop, AmpBottom: ui.config.AmpBottom}
	ui.do("set frequency range", func(ctx context.Context, dev *rfx.Device) error {
		_, err := ui.dev.SetSweep(ctx, req)
		return err
	}, nil)
}

// setLCD turns the device's LCD on or off. If that fails, the switch goes back
// to what the device last accepted, unless it was changed again since.
func (ui *UI) setLCD(on bool) {
	ui.do("set LCD", func(ctx context.Context, dev *rfx.Device) error { return dev.SetLCD(ctx, on) }, func(err error) {
		if err == nil {
			ui.lcdOn = on
		} else if ui.lcdSwitch.Value == on {
			ui.lcdSwitch.Value = ui.lcdOn
		}
	})
}

// Run handles window events and renders the application until the window
// is closed or ctx is done.
func (ui *UI) Run(ctx context.Context, w *app.Window) error {
	ui.window = w
	defer close(ui.stop)

	recvCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go ui.receive(recvCtx, ui.dev)
	go ui.runCommands()

	var ops op.Ops
	var shown bool
	for {
		switch e := w.Event().(type) {
		case app.FrameEvent:
			if !shown {
				// The window can't be closed from another goroutine before
				// it exists.
				shown = true
				go func() {
					select {
					case <-ctx.Done():
						w.Perform(system.ActionClose)
					case <-ui.stop:
					}
				}()
			}
			ui.drainUpdates()
			gtx := app.NewContext(&ops, e)
			ui.Layout(gtx)
			if ui.handleEditor() {
				// Show the result even if no sweeps cause another frame.
				gtx.Execute(op.InvalidateCmd{})
			}
			e.Frame(gtx.Ops)
		case app.DestroyEvent:
			return e.Err
		}
	}
}

// drainUpdates runs the work other goroutines posted since the last frame.
func (ui *UI) drainUpdates() {
	for {
		select {
		case f := <-ui.updates:
			f()
		default:
			return
		}
	}
}

// handleEditor acts on the preset editor's buttons that were clicked during
// layout, and reports whether there were any.
func (ui *UI) handleEditor() bool {
	pe := ui.presetEditor
	handled := pe.PendingCancel || pe.PendingApply || pe.PendingSave || pe.PendingDelete
	opened := pe.Opened
	if pe.PendingCancel {
		pe.PendingCancel = false
		pe.Active = false
	}
	if pe.PendingApply {
		pe.PendingApply = false
		p := pe.Preset()
		bandSetName, isNew := pe.SelectedBandSetName(), pe.IsNew
		ui.do("apply preset", func(ctx context.Context, dev *rfx.Device) error {
			_, err := ui.dev.ApplyPreset(ctx, p)
			return err
		}, func(err error) {
			if err != nil {
				return
			}
			ui.setOverlay(bandSetName)
			if !isNew {
				ui.deviceConfig.SetBandSetFor(p.Index, bandSetName)
				ui.saveUIConfig()
			}
		})
	}
	if pe.PendingSave {
		pe.PendingSave = false
		p := pe.Preset()
		bandSetName := pe.SelectedBandSetName()
		ui.do("save preset", func(ctx context.Context, dev *rfx.Device) error {
			return dev.WritePreset(ctx, p)
		}, func(err error) {
			if err != nil {
				return
			}
			ui.deviceConfig.SetBandSetFor(p.Index, bandSetName)
			ui.saveUIConfig()
			ui.setOverlay(bandSetName)
			ui.refreshPresets(func() { pe.CloseIf(opened) })
		})
	}
	if pe.PendingDelete {
		pe.PendingDelete = false
		index := pe.Index
		ui.do("delete preset", func(ctx context.Context, dev *rfx.Device) error {
			return dev.DeletePreset(ctx, index)
		}, func(err error) {
			if err != nil {
				return
			}
			ui.deviceConfig.SetBandSetFor(index, "")
			ui.saveUIConfig()
			ui.refreshPresets(func() { pe.CloseIf(opened) })
		})
	}
	return handled
}

func (ui *UI) Layout(gtx layout.Context) layout.Dimensions {
	// Esc closes the preset editor, or the window if it is not open.
	for {
		ev, ok := gtx.Event(key.Filter{Name: key.NameEscape})
		if !ok {
			break
		}
		if e, ok := ev.(key.Event); ok && e.State == key.Press {
			if ui.presetEditor.Active {
				ui.presetEditor.Active = false
			} else {
				ui.window.Perform(system.ActionClose)
			}
		}
	}

	// Sync the channel selection highlight to the spectrum.
	if lo, hi, ok := ui.ChannelOverview.SelectedRange(); ok {
		ui.Spectrum.SetHighlight(lo, hi)
	} else {
		ui.Spectrum.ClearHighlight()
	}

	return ui.LayoutMain(ui.Theme, gtx)
}

// handleControls acts on the sidebar inputs.
func (ui *UI) handleControls(gtx layout.Context) {
	if center, ok, err := ui.centerFrequencyInput.submitted(gtx); err != nil {
		ui.setStatus(err)
	} else if ok {
		span := ui.config.Span()
		ui.setSweep(center-span/2, center+span/2)
	}
	if span, ok, err := ui.frequencySpanInput.submitted(gtx); err != nil {
		ui.setStatus(err)
	} else if ok {
		center := ui.config.Center()
		ui.setSweep(center-span/2, center+span/2)
	}
	if ui.maxHoldSwitch.Update(gtx) {
		ui.Spectrum.SetMaxHold(ui.maxHoldSwitch.Value)
	}
	if ui.averageSwitch.Update(gtx) {
		ui.Spectrum.SetAveraging(ui.averageSwitch.Value)
	}
	if ui.heatMapSwitch.Update(gtx) {
		ui.Spectrum.SetHeatMap(ui.heatMapSwitch.Value)
	}
	if ui.resetBtn.Clicked(gtx) {
		ui.Spectrum.Reset()
		ui.ChannelOverview.Reset()
	}
	if ui.lcdSwitch.Update(gtx) {
		ui.setLCD(ui.lcdSwitch.Value)
	}
	if ui.boardEnum.Update(gtx) {
		module := rfx.ModuleMain
		if ui.boardEnum.Value == rfx.ModuleExpansion.String() {
			module = rfx.ModuleExpansion
		}
		ui.do("switch board", func(ctx context.Context, dev *rfx.Device) error {
			_, err := ui.dev.SelectModule(ctx, module)
			return err
		}, func(err error) {
			if err != nil {
				ui.boardEnum.Value = ui.config.Module().String()
			}
		})
	}
	for i := range ui.presetClicks {
		for {
			e, ok := ui.presetClicks[i].Update(gtx.Source)
			if !ok {
				break
			}
			if e.Kind == gesture.KindClick {
				p := &ui.presets[i]
				ui.presetEditor.OpenPreset(p, ui.deviceConfig.BandSetFor(p.Index))
			}
		}
	}
}

func (ui *UI) LayoutMain(th *material.Theme, gtx layout.Context) layout.Dimensions {
	paint.Fill(gtx.Ops, ui.Theme.Bg)
	ui.handleControls(gtx)

	freqLabel := func(f rfx.Frequency, align text.Alignment) layout.FlexChild {
		return layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			l := material.Body1(ui.Theme, formatMHz(f))
			l.Color = ui.leftFg
			l.Alignment = align
			return l.Layout(gtx)
		})
	}

	return layout.Flex{}.Layout(gtx,
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			pr := clip.Rect(image.Rectangle{Max: gtx.Constraints.Max}).Push(gtx.Ops)
			paint.Fill(gtx.Ops, ui.leftBg)
			pr.Pop()
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return ui.Spectrum.Layout(gtx, th)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return ui.ChannelOverview.Layout(gtx, th)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{}.Layout(gtx,
						freqLabel(ui.config.Start, text.Start),
						freqLabel(ui.config.Center(), text.Middle),
						freqLabel(ui.config.Stop(), text.End))
				}),
				layout.Flexed(3, ui.Waterfall.Layout),
			)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Max.X = gtx.Dp(240)
			gtx.Constraints.Min.X = gtx.Dp(240)
			return layout.UniformInset(defaultMargin).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return ui.layoutSidebar(gtx, th)
			})
		}),
	)
}

// layoutBoards shows a choice of RF board when the device has two.
func (ui *UI) layoutBoards(gtx layout.Context, th *material.Theme) layout.Dimensions {
	boards := ui.dev.Boards()
	if len(boards) < 2 {
		return layout.Dimensions{}
	}
	children := []layout.FlexChild{layout.Rigid(material.Body2(th, "RF Board").Layout)}
	for _, b := range boards {
		children = append(children, layout.Rigid(material.RadioButton(th, ui.boardEnum, b.Module.String(), boardLabel(b)).Layout))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
}

// boardLabel names a board and its frequency range, such as
// "6G 4850–6100 MHz".
func boardLabel(b rfx.Board) string {
	if !b.Known() {
		return b.Model.String()
	}
	return fmt.Sprintf("%s %s–%s MHz", b.Model, strconv.FormatFloat(b.Min.MHz(), 'f', -1, 64), strconv.FormatFloat(b.Max.MHz(), 'f', -1, 64))
}

func (ui *UI) layoutSidebar(gtx layout.Context, th *material.Theme) layout.Dimensions {
	switchRow := func(sw *widget.Bool, label string) layout.Widget {
		return func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(material.Switch(th, sw, label).Layout),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Rigid(material.Body1(th, label).Layout),
			)
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(material.Body2(th, "Center Frequency (MHz)").Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layoutEditorField(gtx, th, &ui.centerFrequencyInput.Editor)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
		layout.Rigid(material.Body2(th, "Frequency Span (MHz)").Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layoutEditorField(gtx, th, &ui.frequencySpanInput.Editor)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
		layout.Rigid(switchRow(ui.lcdSwitch, "LCD On")),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
		layout.Rigid(switchRow(ui.maxHoldSwitch, "Max Hold")),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
		layout.Rigid(switchRow(ui.averageSwitch, fmt.Sprintf("Average %d Sweeps", trace.DefaultAverageSweeps))),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
		layout.Rigid(switchRow(ui.heatMapSwitch, "Heat Map")),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
		layout.Rigid(material.Button(th, &ui.resetBtn, "Reset Traces").Layout),
		layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return ui.layoutBoards(gtx, th)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if ui.presetEditor.Active {
				return ui.presetEditor.Layout(gtx, th)
			}
			return ui.layoutPresetList(gtx, th)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if !ui.sniffing {
				return layout.Dimensions{}
			}
			l := material.Caption(th, "The device is in sniffer mode and sends no sweeps. Leave it from the device's menu, or restart it if it's frozen.")
			l.Color = errorColor
			return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, l.Layout)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			status, isErr := ui.status, ui.statusErr
			if ui.lost != "" {
				status, isErr = ui.lost, true
			}
			if status == "" {
				return layout.Dimensions{}
			}
			l := material.Caption(th, status)
			if isErr {
				l.Color = errorColor
			}
			return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, l.Layout)
		}),
	)
}

func (ui *UI) layoutPresetList(gtx layout.Context, th *material.Theme) layout.Dimensions {
	next := firstUnusedPresetIndex(ui.presets, ui.presetEditor.MaxPresets)
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(material.Body2(th, "Presets").Layout),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return material.List(ui.Theme, ui.presetList).Layout(gtx, len(ui.presets), func(gtx layout.Context, index int) layout.Dimensions {
				bgColor := color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
				if ui.presetClicks[index].Hovered() {
					bgColor = color.NRGBA{R: 0xe0, G: 0xe8, B: 0xff, A: 0xff}
				}
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Stack{}.Layout(gtx,
					layout.Expanded(func(gtx layout.Context) layout.Dimensions {
						paint.FillShape(gtx.Ops, bgColor,
							clip.Rect(image.Rectangle{Max: gtx.Constraints.Min}).Op())
						return layout.Dimensions{Size: gtx.Constraints.Min}
					}),
					layout.Stacked(func(gtx layout.Context) layout.Dimensions {
						gtx.Constraints.Min.X = gtx.Constraints.Max.X
						dims := layout.UniformInset(unit.Dp(8)).Layout(gtx,
							material.Body1(ui.Theme, ui.presets[index].Name).Layout)
						pr := clip.Rect(image.Rectangle{Max: dims.Size}).Push(gtx.Ops)
						ui.presetClicks[index].Add(gtx.Ops)
						pr.Pop()
						return dims
					}),
				)
			})
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			label := "Add Preset"
			if next < 0 {
				gtx = gtx.Disabled()
				label = "All preset slots used"
			} else if ui.addPresetBtn.Clicked(gtx) {
				ui.presetEditor.OpenNew(next, "")
			}
			return material.Button(th, &ui.addPresetBtn, label).Layout(gtx)
		}),
	)
}
