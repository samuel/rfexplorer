RF Explorer Handheld Spectrum Analyzer Library and Tools
========================================================

Go library and tools for RF Explorer handheld spectrum analyzers over serial.

Documentation: https://pkg.go.dev/samuelks.com/rfx

- `samuelks.com/rfx` — protocol library (repository root)
- `trace` — UI-independent sweep processing: max hold, linear-power averaging
  and channel power, peak search, waterfall images and color gradients
- `record` — record serial traffic to a file and replay it as a stand-in device
- `cmd/rfxui` — desktop GUI
- `cmd/rfexplorer` — terminal tools: spectrum display, device info,
  screenshots, sniffer captures, preset management and a web display

Usage
-----

```bash
go build ./cmd/rfexplorer
./rfexplorer -dev /dev/ttyUSB0                 # terminal spectrum display (same as "tui")
./rfexplorer tui -log rfx.log                  # also log device messages and errors
./rfexplorer info                              # model, firmware, serial number, configuration
./rfexplorer screenshot -o screen.png          # save the device screen
./rfexplorer sniff -freq 433.92MHz             # print sniffer captures as pulse lengths
./rfexplorer presets list                      # also export, import, set and delete
./rfexplorer serve                             # browser display at http://localhost:8080

go build ./cmd/rfxui && ./rfxui -dev /dev/ttyUSB0
```

The serial device is taken from `-dev`, then the `RFX_DEVICE` environment
variable; without either, the USB serial port using the RF Explorer's CP210x
bridge is used. Many other boards use the same bridge, so if several are
connected you have to choose one with `-dev`. The baud rate defaults to 500000; `-baud 0` tries
500000 and then 115200, but commands sent at the wrong rate can confuse the
device, so prefer giving the rate.

`-record file` saves the serial traffic of a session and `-replay file`
plays it back in a loop instead of using a device, which is handy for
working on the frontends without hardware. A replayed device doesn't answer
commands. A recording that couldn't be written completely, for example
because the disk is full, is reported on exit.

The terminal, desktop and browser displays reconnect on their own when the
device is unplugged and plugged in again, and a recording continues in the
same file. If the LCD was off or the screen mirrored, that is set again.

Neither tool changes the device's settings on startup. `rfxui` can do so on
request: `-maxhold` switches the calculator to max hold and
`-module main|expansion` selects a board.

On a device with two RF boards, a frequency range the active board can't
sweep selects the other board if it can (switching takes a few seconds). A
range neither board covers is reported as an error. `info` lists each board
with its limits, and `rfxui` offers a choice of board.

In the terminal display, `w` shows WiFi 2.4 GHz channel power, `v` names the
5.8 GHz FPV channels at the peak, `m`/`r` switch between max hold and
realtime, `a` averages the last 16 sweeps, `h`/`c` hold and continue, `l`
toggles the LCD, `s` mirrors the device screen, and `q` or Esc quits. Quitting
turns the LCD back on and the screen mirroring off if they were changed.

In `rfxui`, Esc closes the preset editor, or the window when the editor is
not open. Device errors are shown at the bottom of the sidebar. The max hold
trace and the heat map can be hidden, and "Reset Traces" restarts them. The
heat map gives recent sweeps more weight. "Average 16 Sweeps" shows the mean
power of the latest sweeps instead of the last one. The channel overlay chosen
for a preset is saved by the device's serial number in
`<user config dir>/rfexplorer/devices.json`.

`serve` listens on `localhost:8080` by default (`-addr` changes it). The page
shows the spectrum (optionally averaged), max hold and waterfall, and can
change the frequency range and calculator mode and apply presets, so only
listen on other addresses on a trusted network. On a loopback address it only
answers requests for `localhost` or a loopback IP.

`presets` numbers slots from 1 as the device does. Exported JSON uses the
library's `rfx.Preset` form, where `index` is the slot minus 1:

```json
[{"index": 0, "name": "433", "start": "433MHz", "stop": "435MHz", "amp_top": -20,
  "amp_bottom": -100, "calculator": "MaxHold", "iterations": 4, "mainboard": false,
  "marker": "Peak"}]
```

`sniff` switches the device to sniffer mode and prints each capture as runs
of high (`+`) and low (`-`) samples. It is experimental: on a 6G + WSUB3G with
firmware 1.34 the device confirmed the mode but then froze, including its
screen. It sent no captures, even with a 433.92 MHz remote nearby, and answered
no commands until it was restarted. The device ignores the command unless the
WSUB3G is selected; `sniff` selects the board that covers the frequency.

Library
-------

```go
dev, err := rfx.Open(ctx, "/dev/ttyUSB0") // ctx bounds the wait for the device to answer
if err != nil {
	return err
}
defer dev.Close()

info := dev.Info()
fmt.Println(info.Main, info.Expansion, info.Firmware)

sub := dev.Subscribe(rfx.SubscribeOptions{Kinds: rfx.KindSweep})
defer sub.Close()

cfg, err := dev.SetSweep(ctx, rfx.SweepRequest{
	Start:     2400 * rfx.MHz,
	Stop:      2500 * rfx.MHz,
	AmpTop:    0,
	AmpBottom: -120,
})
if err != nil {
	return err
}
fmt.Println("sweeping", cfg.Start, "to", cfg.Stop())

for msg := range sub.C() {
	sweep := msg.(*rfx.Sweep)
	i, level := sweep.Peak()
	fmt.Printf("peak %.1f dBm at %s\n", level, sweep.FrequencyAt(i))
}
return dev.Err() // nil if the subscription ended because of Close
```

- Commands take a context and return the configuration the device reports.
  A wait that runs out returns an error matching `rfx.ErrTimeout`.
  `rfx.ErrNotApplied` means the device answered but kept its settings, and
  `rfx.ErrWrongMode` that it ignores the command in WiFi or sniffer mode.
- `dev.Boards()` lists the installed RF boards with their frequency limits:
  those the device reported once the board has been selected, else the
  model's published limits (`Model.Range`), which leave out licensed ranges.
  `SetSweep`, `SetWifiMode` and `SetSniffer` keep the active board when it
  covers the request and otherwise select one that does. `dev.BoardFor`
  shows the choice without sending anything. A range no board can sweep is
  an `*rfx.RangeError` matching `rfx.ErrOutOfRange`.
- `dev.ApplyPreset` selects a preset's board and sets its range, amplitude and
  calculator mode without storing it.
- Each subscription is buffered independently. A slow subscriber loses its
  oldest sweeps, never device state, and never delays the device.
- Frequencies are `rfx.Frequency` values in hertz. Levels are in dBm.
- Package `rfxtest` provides an in-memory fake device for testing code that
  uses the library without hardware, and package `record` replays captured
  sessions.
- `rfx.Open(ctx, "")` finds the device by its USB bridge.
- `dev.Done()` is closed when the connection is lost, and `dev.Err()` returns
  the reason. To reconnect, close the device and open a new one.

Custom band sets
----------------

`rfxui` merges the built-in band sets with
`<user config dir>/rfexplorer/bands.json`; a set with the same name as a
built-in replaces it. Band sets come from `samuelks.com/bandplan`. Frequencies are
strings with a unit:

```json
[
  {
    "name": "My radios",
    "bands": [
      {
        "name": "UHF",
        "channels": [{"name": "1", "center": "462.5625MHz", "width": "12.5kHz"}]
      }
    ]
  }
]
```

Every set, band and channel needs a name, and centers and widths must be
positive.

Supported hardware
------------------

Developed against a 6G unit with a WSUB3G expansion board on firmware 1.34.
Other spectrum analyzer models use the same protocol but are untested;
high-resolution sweeps (`$s` and `$z` frames) in particular have not been
verified on hardware. Sniffer mode is experimental (see above). Signal
generators are detected and rejected with `rfx.ErrUnsupported`.

`SetInputStage` and the bit order of `RawData` have not been verified on
hardware either. The 6G and WSUB3G boards have no input stage or
high-resolution sweeps to test with.

To check a device after protocol changes, run the smoke test, which changes
the frequency range and calculator and restores them:

```bash
go test -tags hardware -run Hardware -v .
```
