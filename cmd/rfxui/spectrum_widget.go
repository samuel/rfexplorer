package main

import (
	"fmt"
	"image"
	"image/color"
	"math"

	"gioui.org/f32"
	"gioui.org/io/event"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/widget/material"
	"samuelks.com/rfx"
	"samuelks.com/rfx/trace"
)

const (
	heatMapHeight = 256
	// heatMapHalfLife is the number of sweeps after which a level counts half
	// as much, so signals that appear later still show up.
	heatMapHalfLife = 500
	// heatMapMaxWeight is when the counts are scaled down, well within the
	// precision of a float32.
	heatMapMaxWeight = 1 << 20
)

// heatMapGrowth is how much more each sweep counts than the one before it.
var heatMapGrowth = float32(math.Exp2(1.0 / heatMapHalfLife))

// bandBaseColors is the color palette used to distinguish bands in an overlay.
// Each entry is an RGB triple; alpha is applied separately for fills vs labels.
var bandBaseColors = [][3]uint8{
	{0xff, 0x80, 0x00}, // orange
	{0x00, 0xcc, 0x44}, // green
	{0xcc, 0x44, 0xff}, // purple
	{0x00, 0xcc, 0xcc}, // cyan
	{0xff, 0xff, 0x00}, // yellow
	{0xff, 0x44, 0x44}, // red
	{0x44, 0x88, 0xff}, // blue
	{0x88, 0xff, 0x44}, // lime
}

func bandFillColor(i int) color.NRGBA {
	c := bandBaseColors[i%len(bandBaseColors)]
	return color.NRGBA{R: c[0], G: c[1], B: c[2], A: 0x28}
}

func bandLabelColor(i int) color.NRGBA {
	c := bandBaseColors[i%len(bandBaseColors)]
	return color.NRGBA{R: c[0], G: c[1], B: c[2], A: 0xff}
}

// SpectrumWidget draws the latest sweep, its max hold and a heat map of how
// often each level was seen. It is used only from the UI goroutine.
type SpectrumWidget struct {
	hoverX         int
	gradient       trace.Gradient
	min, max       float64
	sweep          rfx.Sweep
	maxHold        trace.MaxHold
	maxHoldEnabled bool
	average        *trace.Average // updated while averaging
	averaging      bool
	heatMapEnabled bool
	heatMap        []float32 // how often each level was seen, weighted by age
	heatMapWeight  float32   // weight of the next sweep
	heatMapImg     *image.RGBA
	heatMapOp      paint.ImageOp
	heatMapDirty   bool
	highlightLo    rfx.Frequency
	highlightHi    rfx.Frequency
}

func NewSpectrumWidget() *SpectrumWidget {
	sw := &SpectrumWidget{
		min:            -120,
		max:            0,
		maxHoldEnabled: true,
		average:        trace.NewAverage(trace.DefaultAverageSweeps),
		heatMapEnabled: true,
		hoverX:         -1,
		heatMapWeight:  1,
		gradient:       trace.DefaultGradient(),
	}
	return sw
}

// Reset restarts the max hold, the average and the heat map.
func (sw *SpectrumWidget) Reset() {
	sw.maxHold.Reset()
	sw.average.Reset()
	sw.resetHeatMap()
}

func (sw *SpectrumWidget) resetHeatMap() {
	clear(sw.heatMap)
	sw.heatMapWeight = 1
	sw.heatMapDirty = true
}

// SetMaxHold shows or hides the max hold trace.
func (sw *SpectrumWidget) SetMaxHold(enabled bool) {
	sw.maxHoldEnabled = enabled
}

// SetAveraging switches between showing the latest sweep and the average of
// the sweeps from now on.
func (sw *SpectrumWidget) SetAveraging(enabled bool) {
	sw.averaging = enabled
	sw.average.Reset()
}

// level returns the sweep to show: the latest or the average.
func (sw *SpectrumWidget) level() rfx.Sweep {
	if sw.averaging && sw.average.Count() > 0 {
		return sw.average.Trace()
	}
	return sw.sweep
}

// SetHeatMap shows or hides the heat map. Sweeps are counted either way.
func (sw *SpectrumWidget) SetHeatMap(enabled bool) {
	sw.heatMapEnabled = enabled
}

// SetAmplitude updates the displayed amplitude range, resetting accumulated
// data if it changed.
func (sw *SpectrumWidget) SetAmplitude(bottom, top int) {
	if float64(bottom) == sw.min && float64(top) == sw.max {
		return
	}
	sw.min = float64(bottom)
	sw.max = float64(top)
	sw.Reset()
}

func (sw *SpectrumWidget) Update(s *rfx.Sweep) {
	n := len(s.Samples)
	if len(sw.sweep.Samples) != n || sw.sweep.Start != s.Start || sw.sweep.Step != s.Step {
		// A new frequency axis invalidates the heat map. MaxHold restarts
		// on its own.
		if len(sw.heatMap) != n*heatMapHeight {
			sw.heatMap = make([]float32, n*heatMapHeight)
		}
		sw.resetHeatMap()
	}
	sw.sweep.Time, sw.sweep.Start, sw.sweep.Step = s.Time, s.Start, s.Step
	sw.sweep.Samples = append(sw.sweep.Samples[:0], s.Samples...)
	sw.maxHold.Add(s)
	if sw.averaging {
		sw.average.Add(s)
	}
	if sw.max == sw.min {
		return
	}
	for i, v := range s.Samples {
		a := min(max((float64(v)-sw.min)/(sw.max-sw.min), 0), 1)
		o := int(a*(heatMapHeight-1))*n + i
		sw.heatMap[o] += sw.heatMapWeight
	}
	// Raising the weight of new sweeps decays the old ones without touching
	// every count.
	sw.heatMapWeight *= heatMapGrowth
	if sw.heatMapWeight > heatMapMaxWeight {
		for i := range sw.heatMap {
			sw.heatMap[i] /= sw.heatMapWeight
		}
		sw.heatMapWeight = 1
	}
	sw.heatMapDirty = true
}

// renderHeatMap redraws the heat map image for n sweep points.
func (sw *SpectrumWidget) renderHeatMap(n int) {
	sw.heatMapDirty = false
	if sw.heatMapImg == nil || sw.heatMapImg.Bounds().Dx() != n {
		sw.heatMapImg = image.NewRGBA(image.Rect(0, 0, n, heatMapHeight))
	}
	var highest float32
	for _, v := range sw.heatMap {
		highest = max(highest, v)
	}
	for y := range heatMapHeight {
		row := sw.heatMapImg.Pix[y*sw.heatMapImg.Stride:]
		for x := range n {
			var v float64
			if highest > 0 {
				v = float64(sw.heatMap[((heatMapHeight-1)-y)*n+x] / highest)
			}
			c := sw.gradient.At(v)
			row[x*4], row[x*4+1], row[x*4+2], row[x*4+3] = c.R, c.G, c.B, c.A
		}
	}
	sw.heatMapOp = paint.NewImageOp(sw.heatMapImg)
}

// SetHighlight marks a frequency range to highlight in the spectrum.
func (sw *SpectrumWidget) SetHighlight(lo, hi rfx.Frequency) {
	sw.highlightLo = lo
	sw.highlightHi = hi
}

// ClearHighlight removes any active frequency highlight.
func (sw *SpectrumWidget) ClearHighlight() {
	sw.SetHighlight(0, 0)
}

// sampleX returns the pixel column of sample i of n across width w.
func sampleX(i, n, w int) int {
	if n <= 1 {
		return 0
	}
	return i * (w - 1) / (n - 1)
}

// levelY returns the pixel row of level v across height h for the range
// [lo, hi], clamped to the widget.
func levelY(v, lo, hi float64, h int) int {
	a := 0.0
	if hi != lo {
		a = min(max((v-lo)/(hi-lo), 0), 1)
	}
	return (h - 1) - int(float64(h-1)*a)
}

const (
	markerTriHalf = 8
	markerTriH    = 10
	markerGap     = 3
	markerLabelW  = 220
)

// drawMarker draws a downward-pointing triangle at (pixelX, tipY) and a label
// to the right (or left if near the edge). widgetW is the full widget width in
// pixels.
func drawMarker(gtx layout.Context, th *material.Theme, pixelX, tipY, widgetW int, label string, col color.NRGBA) {
	triTip := tipY - markerGap
	triBase := triTip - markerTriH

	var tpath clip.Path
	tpath.Begin(gtx.Ops)
	tpath.MoveTo(f32.Pt(float32(pixelX), float32(triTip)))
	tpath.LineTo(f32.Pt(float32(pixelX-markerTriHalf), float32(triBase)))
	tpath.LineTo(f32.Pt(float32(pixelX+markerTriHalf), float32(triBase)))
	tpath.Close()
	paint.FillShape(gtx.Ops, col, clip.Outline{Path: tpath.End()}.Op())

	labelX := pixelX + markerTriHalf + 4
	if labelX+markerLabelW > widgetW {
		labelX = pixelX - markerTriHalf - 4 - markerLabelW
	}
	labelY := max(triBase-2-50, 0)

	bgRect := image.Rectangle{
		Min: image.Pt(labelX-2, labelY-2),
		Max: image.Pt(labelX+markerLabelW+2, labelY+34),
	}
	paint.FillShape(gtx.Ops, color.NRGBA{A: 0xb0}, clip.Rect(bgRect).Op())

	stack := op.Offset(image.Pt(labelX, labelY)).Push(gtx.Ops)
	gtxLabel := gtx
	gtxLabel.Constraints.Min.X = 0
	gtxLabel.Constraints.Max.X = markerLabelW
	l := material.Body2(th, label)
	l.Color = col
	l.Layout(gtxLabel)
	stack.Pop()
}

func (sw *SpectrumWidget) Layout(gtx layout.Context, th *material.Theme) layout.Dimensions {
	w, h := gtx.Constraints.Max.X, gtx.Constraints.Max.Y

	// Register pointer input over the full widget area.
	hitArea := clip.Rect(image.Rectangle{Max: image.Pt(w, h)}).Push(gtx.Ops)
	event.Op(gtx.Ops, sw)
	hitArea.Pop()

	// Process pointer events to track hover position.
	for {
		ev, ok := gtx.Event(pointer.Filter{
			Target: sw,
			Kinds:  pointer.Move | pointer.Enter | pointer.Leave | pointer.Cancel,
		})
		if !ok {
			break
		}
		switch e := ev.(type) {
		case pointer.Event:
			switch e.Kind {
			case pointer.Move, pointer.Enter:
				sw.hoverX = int(e.Position.X)
			case pointer.Leave, pointer.Cancel:
				sw.hoverX = -1
			}
		}
	}

	n := len(sw.sweep.Samples)

	if sw.heatMapEnabled && n > 0 {
		if sw.heatMapDirty || sw.heatMapImg == nil {
			sw.renderHeatMap(n)
		}
		imgBounds := sw.heatMapImg.Bounds()
		trans := f32.Affine2D{}.Scale(f32.Point{}, f32.Pt(float32(w)/float32(imgBounds.Dx()), float32(h)/float32(imgBounds.Dy())))
		aff := op.Affine(trans).Push(gtx.Ops)
		sw.heatMapOp.Add(gtx.Ops)
		paint.PaintOp{}.Add(gtx.Ops)
		aff.Pop()
	}

	for i := 1; i < 10; i++ {
		var path clip.Path
		path.Begin(gtx.Ops)
		path.MoveTo(f32.Pt(float32(i*(w-1)/10), 0))
		path.LineTo(f32.Pt(float32(i*(w-1)/10), float32(h-1)))
		paint.FillShape(gtx.Ops, color.NRGBA{R: 0x50, G: 0x50, B: 0x50, A: 0x50},
			clip.Stroke{
				Path:  path.End(),
				Width: 1,
			}.Op())
	}
	for i := 1; i <= 5; i++ {
		var path clip.Path
		path.Begin(gtx.Ops)
		path.MoveTo(f32.Pt(0, float32(i*(h-1)/5)))
		path.LineTo(f32.Pt(float32(w-1), float32(i*(h-1)/5)))
		paint.FillShape(gtx.Ops, color.NRGBA{R: 0x50, G: 0x50, B: 0x50, A: 0x50},
			clip.Stroke{
				Path:  path.End(),
				Width: 1,
			}.Op())
	}

	// Amplitude Y-axis labels at the top and each horizontal grid line.
	labelColor := color.NRGBA{R: 0xaa, G: 0xaa, B: 0xaa, A: 0xff}
	labelH := gtx.Sp(11)
	for i := range 6 {
		dbm := sw.max - float64(i)*(sw.max-sw.min)/5.0
		gridY := i * (h - 1) / 5
		labelY := gridY + 2
		if labelY+labelH > h {
			labelY = h - labelH - 2
		}
		stack := op.Offset(image.Pt(4, labelY)).Push(gtx.Ops)
		gtxL := gtx
		gtxL.Constraints.Min.X = 0
		gtxL.Constraints.Max.X = 80
		l := material.Caption(th, fmt.Sprintf("%.0f", dbm))
		l.Color = labelColor
		l.Layout(gtxL)
		stack.Pop()
	}

	// Highlight rect: draw a translucent overlay for the selected channel range.
	if sw.highlightLo != sw.highlightHi && sw.sweep.Step > 0 && n > 1 {
		span := sw.sweep.Step * rfx.Frequency(n-1)
		freqToPixel := func(f rfx.Frequency) int {
			return int((f - sw.sweep.Start) * rfx.Frequency(w-1) / span)
		}
		leftX := max(freqToPixel(sw.highlightLo), 0)
		rightX := min(freqToPixel(sw.highlightHi), w)
		if leftX < rightX {
			paint.FillShape(gtx.Ops, color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0x28},
				clip.Rect(image.Rectangle{
					Min: image.Pt(leftX, 0),
					Max: image.Pt(rightX, h),
				}).Op())
		}
	}

	maxTrace := sw.maxHold.Trace()
	strokeTrace := func(samples []float32, width float32, col color.NRGBA) {
		if len(samples) == 0 {
			return
		}
		var path clip.Path
		path.Begin(gtx.Ops)
		for i, v := range samples {
			pt := f32.Pt(float32(sampleX(i, len(samples), w)), float32(levelY(float64(v), sw.min, sw.max, h)))
			if i == 0 {
				path.MoveTo(pt)
			} else {
				path.LineTo(pt)
			}
		}
		paint.FillShape(gtx.Ops, col, clip.Stroke{Path: path.End(), Width: width}.Op())
	}
	if sw.maxHoldEnabled {
		strokeTrace(maxTrace.Samples, 2, color.NRGBA{R: 0xa0, G: 0, B: 0, A: 0xff})
	}
	level := sw.level()
	strokeTrace(level.Samples, 4, color.NRGBA{R: 0x80, G: 0x80, B: 0xff, A: 0xff})

	// Peak marker at the highest level shown.
	peakTrace := &level
	if sw.maxHoldEnabled && len(maxTrace.Samples) > 0 {
		peakTrace = &maxTrace
	}
	if peakIdx, peakVal := peakTrace.Peak(); peakIdx >= 0 && peakTrace.Step > 0 {
		peakX := sampleX(peakIdx, len(peakTrace.Samples), w)
		peakY := levelY(float64(peakVal), sw.min, sw.max, h)
		label := fmt.Sprintf("%.3f MHz\n%.1f dBm", peakTrace.FrequencyAt(peakIdx).MHz(), peakVal)
		drawMarker(gtx, th, peakX, peakY, w, label, color.NRGBA{R: 0xff, G: 0xe0, B: 0x00, A: 0xff})
	}

	// Hover marker: show frequency and power at the cursor position.
	if sw.hoverX >= 0 && n > 0 && sw.sweep.Step > 0 {
		hoverIdx := 0
		if w > 1 {
			hoverIdx = min(max(sw.hoverX*(n-1)/(w-1), 0), n-1)
		}
		hoverVal := level.Samples[hoverIdx]
		hoverPixX := sampleX(hoverIdx, n, w)
		hoverPixY := levelY(float64(hoverVal), sw.min, sw.max, h)
		label := fmt.Sprintf("%.3f MHz\n%.1f dBm", sw.sweep.FrequencyAt(hoverIdx).MHz(), hoverVal)
		drawMarker(gtx, th, hoverPixX, hoverPixY, w, label, color.NRGBA{R: 0x00, G: 0xff, B: 0xff, A: 0xff})
	}

	return layout.Dimensions{Size: gtx.Constraints.Max}
}
