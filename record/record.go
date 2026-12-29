// Package record captures the serial traffic of an RF Explorer to a file and
// plays it back as a stand-in serial port, so frontends can be developed and
// regressions reproduced without hardware.
//
// A recording starts with the line "RFXREC1\n" followed by one record per
// read or write: a direction byte ('<' from the device, '>' to the device),
// the time since the recording started in nanoseconds and the data length as
// unsigned varints, then the data.
package record

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

const header = "RFXREC1\n"

// Directions of a record.
const (
	FromDevice byte = '<'
	ToDevice   byte = '>'
)

// Recording saves the traffic of serial ports. Several ports may be recorded
// one after another, such as when a device is reconnected.
type Recording struct {
	start time.Time

	mu     sync.Mutex
	w      *bufio.Writer
	c      io.Closer
	closed bool
	err    error
}

// NewRecording starts a recording that is written to w. Closing it closes w
// if that is an io.Closer.
func NewRecording(w io.Writer) (*Recording, error) {
	r := &Recording{start: time.Now(), w: bufio.NewWriter(w)}
	if c, ok := w.(io.Closer); ok {
		r.c = c
	}
	if _, err := r.w.WriteString(header); err != nil {
		return nil, fmt.Errorf("record: writing header: %w", err)
	}
	return r, nil
}

// Create starts a recording in a new file at path.
func Create(path string) (*Recording, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("record: %w", err)
	}
	r, err := NewRecording(f)
	if err != nil {
		_ = f.Close() // reporting the header error
		return nil, err
	}
	return r, nil
}

// Wrap returns port with its traffic recorded. Closing it closes port but not
// the recording.
func (r *Recording) Wrap(port io.ReadWriteCloser) io.ReadWriteCloser {
	return &recordedPort{port: port, rec: r}
}

func (r *Recording) record(dir byte, p []byte) {
	if len(p) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.err != nil {
		return
	}
	var hdr [1 + 2*binary.MaxVarintLen64]byte
	hdr[0] = dir
	n := 1 + binary.PutUvarint(hdr[1:], uint64(time.Since(r.start)))
	n += binary.PutUvarint(hdr[n:], uint64(len(p)))
	if _, err := r.w.Write(hdr[:n]); err != nil {
		r.err = err
		return
	}
	if _, err := r.w.Write(p); err != nil {
		r.err = err
	}
}

func (r *Recording) flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if err := r.w.Flush(); err != nil && r.err == nil {
		r.err = err
	}
}

// Err returns the first error writing the recording.
func (r *Recording) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Close finishes the recording and returns the first error writing it.
// Traffic after that is not recorded.
func (r *Recording) Close() error {
	r.flush()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed && r.c != nil {
		if err := r.c.Close(); err != nil && r.err == nil {
			r.err = err
		}
	}
	r.closed = true
	if r.err != nil {
		return fmt.Errorf("record: %w", r.err)
	}
	return nil
}

// recordedPort is a serial port whose traffic is recorded.
type recordedPort struct {
	port io.ReadWriteCloser
	rec  *Recording
}

func (p *recordedPort) Read(b []byte) (int, error) {
	n, err := p.port.Read(b)
	p.rec.record(FromDevice, b[:n])
	return n, err
}

func (p *recordedPort) Write(b []byte) (int, error) {
	p.rec.record(ToDevice, b)
	return p.port.Write(b)
}

func (p *recordedPort) Close() error {
	err := p.port.Close()
	p.rec.flush()
	return err
}

// Record is one read or write in a recording.
type Record struct {
	Dir  byte
	At   time.Duration
	Data []byte
}

// ReadAll parses a recording. A record cut off at the end, as left by a
// program that was killed, is dropped.
func ReadAll(r io.Reader) ([]Record, error) {
	br := bufio.NewReader(r)
	hdr := make([]byte, len(header))
	if _, err := io.ReadFull(br, hdr); err != nil || string(hdr) != header {
		return nil, errors.New("record: not a recording")
	}
	var recs []Record
	for {
		dir, err := br.ReadByte()
		if errors.Is(err, io.EOF) {
			return recs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("record: %w", err)
		}
		if dir != FromDevice && dir != ToDevice {
			return nil, fmt.Errorf("record: invalid direction %q at record %d", dir, len(recs))
		}
		rec, err := readRecord(br, dir)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return recs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("record: record %d: %w", len(recs), err)
		}
		recs = append(recs, rec)
	}
}

// readRecord reads the rest of a record after its direction.
func readRecord(br *bufio.Reader, dir byte) (Record, error) {
	at, err := binary.ReadUvarint(br)
	if err != nil {
		return Record{}, err
	}
	n, err := binary.ReadUvarint(br)
	if err != nil {
		return Record{}, err
	}
	if n > 1<<24 {
		return Record{}, fmt.Errorf("invalid length %d", n)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(br, data); err != nil {
		return Record{}, err
	}
	return Record{Dir: dir, At: time.Duration(at), Data: data}, nil
}

// minLoopPeriod is the shortest time a timed loop takes, so that a recording
// made in an instant doesn't play back as fast as it can be read.
const minLoopPeriod = 100 * time.Millisecond

// PlayerOptions configures a Player.
type PlayerOptions struct {
	// Speed scales the recorded timing: 1 plays in real time, 2 twice as
	// fast. Zero plays without delays.
	Speed float64
	// Loop restarts the recording at its end instead of reporting io.EOF. A
	// loop takes at least 100 ms unless Speed is zero.
	Loop bool
}

// Player is a serial port that plays back what a device sent in a
// recording. Commands written to it are accepted and ignored, so commands
// that wait for an answer time out.
type Player struct {
	opts    PlayerOptions
	chunks  []Record
	closeCh chan struct{}
	once    sync.Once

	// Read state, used by one reader at a time.
	readMu  sync.Mutex
	next    int
	pending []byte
	start   time.Time
	offset  time.Duration // recording time at start
}

// NewPlayer plays the recording read from r.
func NewPlayer(r io.Reader, opts PlayerOptions) (*Player, error) {
	recs, err := ReadAll(r)
	if err != nil {
		return nil, err
	}
	var chunks []Record
	for _, rec := range recs {
		if rec.Dir == FromDevice {
			chunks = append(chunks, rec)
		}
	}
	if len(chunks) == 0 {
		return nil, errors.New("record: recording has no device data")
	}
	return &Player{opts: opts, chunks: chunks, closeCh: make(chan struct{})}, nil
}

// Open plays the recording in the file at path.
func Open(path string, opts PlayerOptions) (*Player, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("record: %w", err)
	}
	return NewPlayer(bytes.NewReader(data), opts)
}

// Read returns recorded device data once it is due.
func (p *Player) Read(b []byte) (int, error) {
	p.readMu.Lock()
	defer p.readMu.Unlock()
	for len(p.pending) == 0 {
		if p.next == len(p.chunks) {
			if !p.opts.Loop {
				return 0, io.EOF
			}
			if p.opts.Speed > 0 && !p.wait(p.start.Add(minLoopPeriod)) {
				return 0, io.ErrClosedPipe
			}
			p.next = 0
			p.start = time.Time{}
		}
		c := p.chunks[p.next]
		if p.start.IsZero() {
			p.start = time.Now()
			p.offset = c.At
		}
		if p.opts.Speed > 0 {
			if !p.wait(p.start.Add(time.Duration(float64(c.At-p.offset) / p.opts.Speed))) {
				return 0, io.ErrClosedPipe
			}
		}
		select {
		case <-p.closeCh:
			return 0, io.ErrClosedPipe
		default:
		}
		p.pending = c.Data
		p.next++
	}
	n := copy(b, p.pending)
	p.pending = p.pending[n:]
	return n, nil
}

// wait sleeps until due. It returns false if the player is closed first.
func (p *Player) wait(due time.Time) bool {
	d := time.Until(due)
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-p.closeCh:
		return false
	}
}

// Write discards commands.
func (p *Player) Write(b []byte) (int, error) {
	select {
	case <-p.closeCh:
		return 0, io.ErrClosedPipe
	default:
	}
	return len(b), nil
}

// Close stops playback and unblocks Read.
func (p *Player) Close() error {
	p.once.Do(func() { close(p.closeCh) })
	return nil
}
