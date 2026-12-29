package main

import (
	"context"
	"errors"
	"image"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget/material"
	"samuelks.com/rfx/rfxtest"

	"samuelks.com/rfx"
)

func TestConfigSaver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "ui.json")
	var errs []error
	s := newConfigSaver(path, func(err error) { errs = append(errs, err) })
	cfg := &UIConfig{}
	for i := range 20 {
		cfg.SetBandSetFor(i, "set")
		if err := s.Save(cfg); err != nil {
			t.Fatal(err)
		}
	}
	// Changes after Save must not affect what is written.
	cfg.SetBandSetFor(99, "late")
	s.Close()
	if len(errs) > 0 {
		t.Fatal(errs)
	}

	got, err := loadUIConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.PresetOverlays) != 20 || got.BandSetFor(19) != "set" || got.BandSetFor(99) != "" {
		t.Fatalf("saved %+v", got.PresetOverlays)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func TestMatchPreset(t *testing.T) {
	presets := []rfx.Preset{
		{Index: 0, Start: 2400 * rfx.MHz, Stop: 2500 * rfx.MHz, Mainboard: true},
		{Index: 1, Start: 2400 * rfx.MHz, Stop: 2500 * rfx.MHz, Mainboard: false},
		{Index: 2, Start: 433 * rfx.MHz, Stop: 435 * rfx.MHz, Mainboard: false},
	}
	// 112 points from 2400 MHz with the stop rounded down to a whole step.
	cfg := rfx.SweepConfig{Start: 2400 * rfx.MHz, Step: 900_900, Points: 112, ExpansionActive: true}
	p, ok := matchPreset(presets, cfg)
	if !ok || p.Index != 1 {
		t.Fatalf("matched %v, %v; want preset 1", p.Index, ok)
	}
	cfg.ExpansionActive = false
	if p, ok := matchPreset(presets, cfg); !ok || p.Index != 0 {
		t.Fatalf("matched %v, %v; want preset 0", p.Index, ok)
	}
	cfg.Start += 10 * rfx.MHz
	if _, ok := matchPreset(presets, cfg); ok {
		t.Fatal("matched a preset with a different range")
	}
}

func TestFirstUnusedPresetIndex(t *testing.T) {
	presets := []rfx.Preset{{Index: 0}, {Index: 2}}
	if got := firstUnusedPresetIndex(presets, 3); got != 1 {
		t.Fatalf("got %d, want 1", got)
	}
	if got := firstUnusedPresetIndex(append(presets, rfx.Preset{Index: 1}), 3); got != -1 {
		t.Fatalf("got %d with all slots used, want -1", got)
	}
}

func TestPresetEditorCheck(t *testing.T) {
	e := newPresetEditor(30)
	e.OpenPreset(&rfx.Preset{
		Index: 3, Name: "WiFi", Start: 2400 * rfx.MHz, Stop: 2483_500 * rfx.KHz,
		AmpTop: 0, AmpBottom: -100, Iterations: 4, Calculator: rfx.CalculatorMaxHold,
		Marker: rfx.MarkerMode(200), Mainboard: true,
	}, "")
	if e.markerModeDropdown.Selected != 0 {
		t.Fatalf("out of range marker mode selected %d", e.markerModeDropdown.Selected)
	}
	if got := e.minFreqInput.Text(); got != "2400.000" {
		t.Fatalf("start shown as %q, want MHz", got)
	}
	f := e.check()
	if f.err != nil || !f.canApply {
		t.Fatalf("valid preset: err %v, canApply %v", f.err, f.canApply)
	}
	if f.preset.Stop != 2483_500*rfx.KHz || f.preset.Iterations != 4 || f.preset.Calculator != rfx.CalculatorMaxHold {
		t.Fatalf("preset %+v", f.preset)
	}

	e.maxFreqInput.SetText("24x")
	f = e.check()
	if f.fieldErrs[e.maxFreqInput] == "" || f.err == nil || f.canApply {
		t.Fatalf("bad frequency: %+v", f)
	}

	e.maxFreqInput.SetText("2483.5")
	e.nameInput.SetText("")
	f = e.check()
	if f.err == nil || !strings.Contains(f.err.Error(), "name") || !f.canApply {
		t.Fatalf("empty name: err %v, canApply %v", f.err, f.canApply)
	}

	e.nameInput.SetText("WiFi")
	e.ampBottomInput.SetText("-5")
	if f := e.check(); f.err == nil || f.canApply {
		t.Fatalf("amplitude range too small: err %v, canApply %v", f.err, f.canApply)
	}

	e.ampBottomInput.SetText("-100")
	e.Index = 30
	if f := e.check(); f.err == nil || !f.canApply {
		t.Fatalf("slot beyond device: err %v, canApply %v", f.err, f.canApply)
	}
}

func newTestUI(t *testing.T, handler rfxtest.Handler) *UI {
	t.Helper()
	// Keep the user's configuration out of the test.
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("AppData", dir)
	port := rfxtest.NewDevice(func(cmd []byte) []byte {
		if string(cmd) == "C0" {
			return []byte("#C2-M:006,005,01.34\r\n#C2-F:2400000,0855854,0000,-120,0112,1,000,0015000,2700000,0600000,00510,0000,000\r\n")
		}
		if handler != nil {
			return handler(cmd)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dev, err := rfx.New(ctx, port)
	if err != nil {
		t.Fatal(err)
	}
	ui := NewUI(dev, slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		ui.Close()
		_ = dev.Close() //nolint:errcheck // test cleanup
	})
	return ui
}

// frame lays out w as Gio would for one frame.
func frame(r *input.Router, w func(gtx layout.Context)) {
	gtx := layout.Context{Ops: new(op.Ops), Source: r.Source(), Constraints: layout.Exact(image.Pt(1200, 1024)), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}}
	w(gtx)
	r.Frame(gtx.Ops)
}

// finishCommand ends the oldest queued command with err without running it.
func finishCommand(ui *UI, err error) {
	c := <-ui.cmds
	if c.done != nil {
		c.done(err)
	}
}

func TestFrequencyFieldKeepsInput(t *testing.T) {
	ui := newTestUI(t, nil)
	f := ui.centerFrequencyInput
	f.show(100 * rfx.MHz)
	f.focused = true
	f.show(200 * rfx.MHz)
	if got := f.Text(); got != "200.000" {
		t.Errorf("focused without input: %q", got)
	}
	f.SetText("43")
	f.show(300 * rfx.MHz)
	if got := f.Text(); got != "43" {
		t.Errorf("input replaced by %q", got)
	}

	// Submitting lets the device's answer in.
	var r input.Router
	layoutField := func(gtx layout.Context) {
		if v, ok, err := f.submitted(gtx); ok || err != nil {
			t.Errorf("submitted %v, %v before Enter", v, err)
		}
		layoutEditorField(gtx, ui.Theme, &f.Editor)
	}
	frame(&r, layoutField)
	frame(&r, func(gtx layout.Context) {
		gtx.Execute(key.FocusCmd{Tag: &f.Editor})
		layoutField(gtx)
	})
	r.Queue(key.Event{Name: key.NameReturn, State: key.Press})
	var got rfx.Frequency
	frame(&r, func(gtx layout.Context) {
		var ok bool
		var err error
		if got, ok, err = f.submitted(gtx); !ok || err != nil {
			t.Errorf("Enter not reported: %v, %v", ok, err)
		}
		layoutEditorField(gtx, ui.Theme, &f.Editor)
	})
	if got != 43*rfx.MHz || !f.focused {
		t.Errorf("submitted %s, focused %v", got, f.focused)
	}
	f.show(43*rfx.MHz + rfx.KHz)
	if got := f.Text(); got != "43.001" {
		t.Errorf("after submitting: %q", got)
	}
}

func TestLCDSwitchFollowsDevice(t *testing.T) {
	ui := newTestUI(t, nil)
	set := func(on bool) {
		ui.lcdSwitch.Value = on
		ui.setLCD(on)
	}
	set(false)
	finishCommand(ui, errors.New("failed"))
	if !ui.lcdSwitch.Value {
		t.Error("switch not reverted")
	}
	set(false)
	finishCommand(ui, nil)
	set(true)
	finishCommand(ui, errors.New("failed"))
	if ui.lcdSwitch.Value {
		t.Error("switch doesn't show the last accepted value")
	}
}

func TestPresetEditorActions(t *testing.T) {
	ui := newTestUI(t, nil)
	pe := ui.presetEditor
	p := rfx.Preset{Index: 3, Name: "WiFi", Start: 2400 * rfx.MHz, Stop: 2480 * rfx.MHz, AmpBottom: -100, Iterations: 1}
	set := ui.bandSets[0].Name

	// The overlay only changes once the preset was applied.
	pe.OpenPreset(&p, set)
	for _, err := range []error{errors.New("failed"), nil} {
		pe.PendingApply = true
		if !ui.handleEditor() {
			t.Fatal("apply not handled")
		}
		if ui.ChannelOverview.bandSet != nil {
			t.Fatal("overlay changed before the preset was applied")
		}
		finishCommand(ui, err)
		if shown := ui.ChannelOverview.bandSet != nil; shown != (err == nil) || (ui.uiConfig.BandSetFor(3) == set) != (err == nil) {
			t.Errorf("apply with error %v: overlay shown %v, saved %q", err, shown, ui.uiConfig.BandSetFor(3))
		}
	}

	// Saving closes the editor, but not one opened since.
	for _, reopen := range []bool{false, true} {
		pe.OpenPreset(&p, "")
		pe.PendingSave = true
		ui.handleEditor()
		if reopen {
			pe.OpenNew(4, "")
		}
		finishCommand(ui, nil) // save
		finishCommand(ui, nil) // read presets
		if pe.Active != reopen {
			t.Errorf("reopened %v: editor active %v", reopen, pe.Active)
		}
	}
	if ui.handleEditor() {
		t.Error("reported an action without one")
	}
}

func TestPresetEditorConfirmsDelete(t *testing.T) {
	e := newPresetEditor(30)
	th := material.NewTheme()
	var r input.Router
	show := func() { frame(&r, func(gtx layout.Context) { e.Layout(gtx, th) }) }
	e.OpenPreset(&rfx.Preset{Name: "x"}, "")
	show()
	e.deleteBtn.Click()
	show()
	if e.PendingDelete || !e.confirmDelete {
		t.Fatal("deleted without asking")
	}
	e.keepBtn.Click()
	show()
	if e.PendingDelete || e.confirmDelete {
		t.Fatal("still asking after Keep")
	}
	e.deleteBtn.Click()
	show()
	e.OpenPreset(&rfx.Preset{Name: "y"}, "")
	if e.confirmDelete {
		t.Fatal("still asking about another preset")
	}
	e.deleteBtn.Click()
	show()
	e.deleteBtn.Click()
	show()
	if !e.PendingDelete {
		t.Fatal("not deleted after confirming")
	}
}

func TestHeatMapDecaysAndResets(t *testing.T) {
	sw := NewSpectrumWidget()
	add := func(level float32, n int) {
		for range n {
			sw.Update(&rfx.Sweep{Step: rfx.MHz, Samples: []float32{level}})
		}
	}
	count := func(level float64) float32 {
		return sw.heatMap[int((level+120)/120*(heatMapHeight-1))] / sw.heatMapWeight
	}
	// Long enough to scale the counts down several times.
	add(-120, 30_000)
	old := count(-120)
	if want := float32(heatMapHalfLife / math.Ln2); old < want*0.95 || old > want*1.05 {
		t.Errorf("steady count %v, want about %v", old, want)
	}
	add(0, heatMapHalfLife)
	if got := count(-120); got < old*0.45 || got > old*0.55 {
		t.Errorf("count after a half-life %v, want half of %v", got, old)
	}
	if a, b := count(0), count(-120); a < b*0.9 || a > b*1.1 {
		t.Errorf("new level %v, old level %v, want about equal after a half-life", a, b)
	}

	sw.Reset()
	if count(0) != 0 || count(-120) != 0 || len(sw.maxHold.Trace().Samples) != 0 {
		t.Error("Reset left data")
	}
}

// The whole window lays out in each state without a display.
func TestLayout(t *testing.T) {
	ui := newTestUI(t, nil)
	ui.setConfig(ui.dev.Config())
	var r input.Router
	show := func() { frame(&r, func(gtx layout.Context) { ui.Layout(gtx) }) }
	show()
	ui.handleMessage(&rfx.Sweep{Start: 2400 * rfx.MHz, Step: rfx.MHz, Samples: []float32{-90, -40, -90}})
	ui.maxHoldSwitch.Value = false
	ui.Spectrum.SetMaxHold(false)
	show()
	ui.resetBtn.Click()
	show()
	if len(ui.Spectrum.maxHold.Trace().Samples) != 0 || len(ui.ChannelOverview.maxHold.Trace().Samples) != 0 {
		t.Error("Reset Traces left held levels")
	}
	ui.sniffing = true
	ui.presetEditor.OpenNew(0, "")
	show()
}
