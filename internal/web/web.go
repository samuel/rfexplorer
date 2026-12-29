// Package web serves a browser spectrum display for an RF Explorer. Each
// browser connects over a WebSocket and gets its own subscription, so a slow
// client loses sweeps without affecting the others or the device.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"samuelks.com/rfx"
)

//go:embed static
var staticFiles embed.FS

const (
	// commandTimeout bounds a device command requested by a client.
	commandTimeout = 10 * time.Second
	// writeTimeout drops a client that stops reading.
	writeTimeout = 10 * time.Second
	// clientBuffer is the number of messages queued per client before the
	// oldest sweeps are dropped.
	clientBuffer = 16
)

// Server is the HTTP handler for the web UI.
type Server struct {
	logger *slog.Logger
	mux    *http.ServeMux

	mu  sync.RWMutex
	dev *rfx.Device
}

// New returns a server for dev. A nil logger discards messages.
func New(dev *rfx.Device, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{dev: dev, logger: logger, mux: http.NewServeMux()}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err) // the embedded directory always exists
	}
	s.mux.Handle("GET /", http.FileServerFS(static))
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("GET /api/presets", s.handlePresets)
	s.mux.HandleFunc("GET /ws", s.handleStream)
	return s
}

// SetDevice replaces the device after its connection was lost. Clients of the
// lost device are disconnected and get the new one when they connect again.
func (s *Server) SetDevice(dev *rfx.Device) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dev = dev
}

func (s *Server) device() *rfx.Device {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dev
}

// lostError returns why the connection to dev ended, or nil if it is up.
func lostError(dev *rfx.Device) error {
	select {
	case <-dev.Done():
	default:
		return nil
	}
	if err := dev.Err(); err != nil {
		return fmt.Errorf("device disconnected: %w", err)
	}
	return errors.New("device disconnected")
}

// maxCloseReason is the longest reason a WebSocket close frame can hold.
const maxCloseReason = 123

// closeReason shortens err's text to fit a close frame.
func closeReason(err error) string {
	reason := err.Error()
	if len(reason) > maxCloseReason {
		reason = strings.ToValidUTF8(reason[:maxCloseReason], "")
	}
	return reason
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// LocalOnly rejects requests whose Host header isn't a loopback name or
// address. Without it, a website can point its own domain at a server that
// listens on loopback and control it from the visitor's browser.
func LocalOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "this server only accepts requests for localhost", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// isLoopbackHost reports whether a Host header, with or without a port, names
// the local machine.
func isLoopbackHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Messages sent to clients. Frequencies are in Hz.
type (
	infoMsg struct {
		Type       string `json:"type"` // "info"
		Main       string `json:"main"`
		Expansion  string `json:"expansion"`
		Firmware   string `json:"firmware"`
		MaxPresets int    `json:"max_presets"`
	}
	configMsg struct {
		Type       string     `json:"type"` // "config"
		Start      int64      `json:"start"`
		Stop       int64      `json:"stop"`
		Step       int64      `json:"step"`
		Points     int        `json:"points"`
		AmpTop     int        `json:"amp_top"`
		AmpBottom  int        `json:"amp_bottom"`
		RBW        int64      `json:"rbw"`
		Calculator string     `json:"calculator"`
		Module     string     `json:"module"`
		Sniffing   bool       `json:"sniffing"` // in sniffer mode, which sends no sweeps
		Boards     []boardMsg `json:"boards"`
	}
	boardMsg struct {
		Module   string `json:"module"`
		Model    string `json:"model"`
		MinFreq  int64  `json:"min_freq"` // zero if unknown
		MaxFreq  int64  `json:"max_freq"`
		MaxSpan  int64  `json:"max_span"`
		Reported bool   `json:"reported"`
	}
	sweepMsg struct {
		Type    string    `json:"type"` // "sweep"
		Start   int64     `json:"start"`
		Step    int64     `json:"step"`
		Samples []float32 `json:"samples"`
	}
	resultMsg struct {
		Type  string `json:"type"` // "result"
		Cmd   string `json:"cmd"`
		Error string `json:"error,omitempty"`
	}
)

// command is a request from a client.
type command struct {
	Cmd string `json:"cmd"` // "sweep", "calculator", "preset", "hold" or "resume"
	// For "sweep".
	Start     rfx.Frequency `json:"start"`
	Stop      rfx.Frequency `json:"stop"`
	AmpTop    *int          `json:"amp_top"`
	AmpBottom *int          `json:"amp_bottom"`
	// For "calculator".
	Mode rfx.CalculatorMode `json:"mode"`
	// For "preset", in the form /api/presets returns.
	Preset rfx.Preset `json:"preset"`
}

func newInfoMsg(info rfx.DeviceInfo) infoMsg {
	return infoMsg{
		Type:       "info",
		Main:       info.Main.String(),
		Expansion:  info.Expansion.String(),
		Firmware:   info.Firmware,
		MaxPresets: info.MaxPresets(),
	}
}

func newConfigMsg(c rfx.SweepConfig, boards []rfx.Board, sniffing bool) configMsg {
	bm := make([]boardMsg, len(boards))
	for i, b := range boards {
		bm[i] = boardMsg{
			Module:   b.Module.String(),
			Model:    b.Model.String(),
			MinFreq:  int64(b.Min),
			MaxFreq:  int64(b.Max),
			MaxSpan:  int64(b.MaxSpan),
			Reported: b.Reported,
		}
	}
	return configMsg{
		Type:       "config",
		Start:      int64(c.Start),
		Stop:       int64(c.Stop()),
		Step:       int64(c.Step),
		Points:     c.Points,
		AmpTop:     c.AmpTop,
		AmpBottom:  c.AmpBottom,
		RBW:        int64(c.RBW),
		Calculator: c.Calculator.String(),
		Module:     c.Module().String(),
		Sniffing:   sniffing,
		Boards:     bm,
	}
}

// currentConfig describes dev's current configuration.
func currentConfig(dev *rfx.Device) configMsg {
	_, sniffing := dev.Sniffer()
	return newConfigMsg(dev.Config(), dev.Boards(), sniffing)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	dev := s.device()
	if err := lostError(dev); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, struct {
		Info   infoMsg   `json:"info"`
		Config configMsg `json:"config"`
	}{newInfoMsg(dev.Info()), currentConfig(dev)})
}

func (s *Server) handlePresets(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), commandTimeout)
	defer cancel()
	presets, err := s.device().Presets(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	used := []rfx.Preset{}
	for _, p := range presets {
		if p.Name != "" {
			used = append(used, p)
		}
	}
	writeJSON(w, used)
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.logger.Info("websocket upgrade failed", "error", err)
		return
	}
	defer conn.CloseNow() //nolint:errcheck // closing an already failed connection

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	dev := s.device()
	if err := lostError(dev); err != nil {
		conn.Close(websocket.StatusGoingAway, closeReason(err)) //nolint:errcheck // the client may already be gone
		return
	}
	sub := dev.Subscribe(rfx.SubscribeOptions{Kinds: rfx.KindSweep | rfx.KindConfig | rfx.KindSnifferConfig | rfx.KindCalculator, Buffer: clientBuffer})
	defer sub.Close()

	// Results of commands are sent by the writer so writes never overlap.
	results := make(chan resultMsg, 4)
	go func() {
		defer cancel()
		s.readCommands(ctx, conn, dev, results)
	}()

	send := func(v any) error {
		wctx, wcancel := context.WithTimeout(ctx, writeTimeout)
		defer wcancel()
		return wsjson.Write(wctx, conn, v)
	}
	if err := send(newInfoMsg(dev.Info())); err != nil {
		return
	}
	if err := send(currentConfig(dev)); err != nil {
		return
	}
	for {
		var v any
		select {
		case <-ctx.Done():
			conn.Close(websocket.StatusNormalClosure, "") //nolint:errcheck // the client may already be gone
			return
		case res := <-results:
			v = res
		case msg, ok := <-sub.C():
			if !ok {
				// The subscription ends just before the device is done.
				<-dev.Done()
				conn.Close(websocket.StatusGoingAway, closeReason(lostError(dev))) //nolint:errcheck // the client may already be gone
				return
			}
			switch msg := msg.(type) {
			case *rfx.Sweep:
				v = sweepMsg{Type: "sweep", Start: int64(msg.Start), Step: int64(msg.Step), Samples: msg.Samples}
			case *rfx.SweepConfig:
				v = newConfigMsg(*msg, dev.Boards(), false)
			case *rfx.SnifferConfig:
				v = newConfigMsg(dev.Config(), dev.Boards(), true)
			case *rfx.CalculatorChange:
				v = currentConfig(dev)
			default:
				continue
			}
		}
		if err := send(v); err != nil {
			s.logger.Info("websocket write failed", "error", err)
			return
		}
	}
}

// readCommands runs the client's commands one at a time until the
// connection closes.
func (s *Server) readCommands(ctx context.Context, conn *websocket.Conn, dev *rfx.Device, results chan<- resultMsg) {
	for {
		var cmd command
		if err := wsjson.Read(ctx, conn, &cmd); err != nil {
			var closeErr websocket.CloseError
			if !errors.As(err, &closeErr) && ctx.Err() == nil {
				s.logger.Info("websocket read failed", "error", err)
			}
			return
		}
		res := resultMsg{Type: "result", Cmd: cmd.Cmd}
		if err := run(ctx, dev, cmd); err != nil {
			res.Error = err.Error()
		}
		select {
		case results <- res:
		case <-ctx.Done():
			return
		}
	}
}

func run(ctx context.Context, dev *rfx.Device, cmd command) error {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	switch cmd.Cmd {
	case "sweep":
		cfg := dev.Config()
		req := rfx.SweepRequest{Start: cmd.Start, Stop: cmd.Stop, AmpTop: cfg.AmpTop, AmpBottom: cfg.AmpBottom}
		if cmd.AmpTop != nil {
			req.AmpTop = *cmd.AmpTop
		}
		if cmd.AmpBottom != nil {
			req.AmpBottom = *cmd.AmpBottom
		}
		_, err := dev.SetSweep(ctx, req)
		return err
	case "calculator":
		return dev.SetCalculator(ctx, cmd.Mode)
	case "preset":
		_, err := dev.ApplyPreset(ctx, cmd.Preset)
		return err
	case "hold":
		return dev.Hold(ctx)
	case "resume":
		_, err := dev.Resume(ctx)
		return err
	}
	return fmt.Errorf("unknown command %q", cmd.Cmd)
}
