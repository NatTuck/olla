package usage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Record is one completed proxied request. It is the line shape of the raw day
// files, and the source of every field the summaries aggregate.
//
// Key is the *name* of the credential that made the request, never the token:
// the usage log is readable by the operator and by report tooling, and a token
// in it would be a leaked credential.
type Record struct {
	TS               time.Time `json:"ts"`
	Instance         string    `json:"instance"`
	Key              string    `json:"key"`
	Model            string    `json:"model"`
	Endpoint         string    `json:"endpoint"`
	EndpointType     string    `json:"endpoint_type,omitempty"`
	Status           int       `json:"status"`
	Stream           bool      `json:"stream"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	TotalTokens      int       `json:"total_tokens"`
	DurationMS       int64     `json:"duration_ms"`
	RequestID        string    `json:"request_id,omitempty"`
}

// Counters is a running total for one key over the current day. It backs quota
// checks; the durable record is the day file plus its summary.
type Counters struct {
	Requests int64
	Tokens   int64
}

// Recorder accepts completed requests. Implementations must be safe for
// concurrent use: the proxy handler records from many goroutines.
//
// Record is deliberately error-free. A usage write failure must never fail a
// request that the backend already served, so errors are logged (deduplicated)
// instead of propagated.
type Recorder interface {
	Record(Record)
	// Today returns the running counters for key on the current UTC day. It
	// backs quota enforcement; a recorder that is disabled always reports zero.
	Today(key string) Counters
	Flush() error
	Close() error
}

// Logger is the subset of the application logger the recorder and the
// summariser use. Both *slog.Logger and the app's StyledLogger satisfy it, so
// the adapter does not depend on the logger package.
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// Nop returns a recorder that discards everything. Used when usage logging is
// disabled so call sites never branch on configuration.
func Nop() Recorder { return nopRecorder{} }

type nopRecorder struct{}

func (nopRecorder) Record(Record)         {}
func (nopRecorder) Today(string) Counters { return Counters{} }
func (nopRecorder) Flush() error          { return nil }
func (nopRecorder) Close() error          { return nil }

// Options configures the JSONL recorder.
type Options struct {
	// Dir holds the day files, the summary file and the .summarized markers.
	Dir string
	// Instance is stamped on every record, overriding whatever the caller set.
	Instance string
	// RetentionDays is how long raw day files are kept. Zero disables the sweep.
	RetentionDays int
	// FlushInterval bounds how long a record can sit in the buffered writer.
	FlushInterval time.Duration
	// Logger receives write/rotation errors. Nil silences them.
	Logger Logger
	// Now is the clock. Nil means time.Now; tests inject a fixed clock.
	Now func() time.Time
}

// jsonlRecorder appends one JSON line per request to a per-UTC-day file and
// rotates at the day boundary. Rotation also writes the finished day's summary,
// so a process that stays up never needs a separate summariser cron.
type jsonlRecorder struct {
	opts Options
	now  func() time.Time

	mu       sync.Mutex
	file     *os.File
	w        *bufio.Writer
	day      string // YYYY-MM-DD of the open file; "" until first open
	counters map[string]*Counters
	lastErr  string // deduplicates repeated write errors
	closed   bool
	stop     chan struct{}
	done     chan struct{}
}

// New creates a recorder and opens (or creates) today's day file.
func New(opts Options) (Recorder, error) {
	if opts.Dir == "" {
		return nil, fmt.Errorf("usage: dir must not be empty")
	}
	if opts.Instance == "" {
		return nil, fmt.Errorf("usage: instance must not be empty")
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = 5 * time.Second
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("usage: create dir %s: %w", opts.Dir, err)
	}
	// A group/other-writable usage directory lets a local user replace the day
	// files with symlinks (or read other tenants' rows), so refuse it.
	if info, err := os.Stat(opts.Dir); err == nil {
		if mode := info.Mode().Perm(); mode&0o022 != 0 {
			return nil, fmt.Errorf("usage: %s has mode %04o; it must not be group- or world-writable (chmod 700)", opts.Dir, mode)
		}
	}
	r := &jsonlRecorder{
		opts:     opts,
		now:      now,
		counters: make(map[string]*Counters),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	if opts.RetentionDays <= 0 && opts.Logger != nil {
		opts.Logger.Warn("usage: retention_days is 0; raw day files are kept forever (about 250 bytes per request)")
	}
	if err := r.openDay(dayString(now())); err != nil {
		return nil, err
	}
	go r.flushLoop()
	return r, nil
}

// Record appends one request line. Rotation is checked per record, so an idle
// process that wakes up after midnight starts the new day on the next write.
func (r *jsonlRecorder) Record(rec Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}

	ts := rec.TS
	if ts.IsZero() {
		ts = r.now()
	}
	day := dayString(ts)
	if day != r.day {
		if err := r.rotateLocked(day); err != nil {
			r.logErrLocked(err)
			return
		}
	}

	rec.Instance = r.opts.Instance
	if rec.TS.IsZero() {
		rec.TS = ts
	}

	line, err := json.Marshal(rec)
	if err != nil {
		r.logErrLocked(fmt.Errorf("usage: encode record: %w", err))
		return
	}
	line = append(line, '\n')
	if _, err := r.w.Write(line); err != nil {
		r.logErrLocked(fmt.Errorf("usage: write record: %w", err))
		return
	}

	c := r.counters[rec.Key]
	if c == nil {
		c = &Counters{}
		r.counters[rec.Key] = c
	}
	c.Requests++
	c.Tokens += int64(rec.TotalTokens)
}

// Today returns the running counters for key on the current day. Quota checks
// use it; after a restart the counters start empty, so the first day can
// under-count until the next rotation. That is documented and accepted.
func (r *jsonlRecorder) Today(key string) Counters {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.counters[key]; c != nil {
		return *c
	}
	return Counters{}
}

// Flush writes buffered lines to disk.
func (r *jsonlRecorder) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.w == nil {
		return nil
	}
	return r.w.Flush()
}

// Close stops the flush ticker, flushes and closes the current day file. It is
// safe to call more than once.
func (r *jsonlRecorder) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	close(r.stop)
	r.mu.Unlock()

	<-r.done

	r.mu.Lock()
	defer r.mu.Unlock()
	var err error
	if r.w != nil {
		err = r.w.Flush()
	}
	if r.file != nil {
		if cerr := r.file.Close(); err == nil {
			err = cerr
		}
	}
	r.w, r.file = nil, nil
	return err
}

// openDay opens the file for day (appending, never truncating) and resets the
// daily counters, which belong to the day being left behind.
func (r *jsonlRecorder) openDay(day string) error {
	path := filepath.Join(r.opts.Dir, rawFileName(day))
	// O_NOFOLLOW: never append through a symlink planted in the usage directory.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("usage: open %s: %w", path, err)
	}
	if r.file != nil {
		_ = r.file.Close()
	}
	r.file = f
	r.w = bufio.NewWriter(f)
	r.day = day
	r.counters = make(map[string]*Counters)
	return nil
}

// rotateLocked finishes the day being left behind (flush, close, summarise) and
// opens the new one. A summarise error is logged, never fatal: the raw file is
// still on disk, so a later CatchUp can redo it.
func (r *jsonlRecorder) rotateLocked(nextDay string) error {
	prevDay := r.day
	if r.w != nil {
		if err := r.w.Flush(); err != nil {
			r.logErrLocked(fmt.Errorf("usage: flush before rotation: %w", err))
		}
	}
	if r.file != nil {
		if err := r.file.Close(); err != nil {
			r.logErrLocked(fmt.Errorf("usage: close before rotation: %w", err))
		}
	}
	r.w, r.file = nil, nil

	if prevDay != "" && prevDay != nextDay {
		if err := SummarizeDay(r.opts.Dir, prevDay, r.opts.Logger); err != nil {
			r.logErrLocked(fmt.Errorf("usage: summarise %s: %w", prevDay, err))
		}
		Sweep(r.opts.Dir, r.opts.RetentionDays, r.now(), r.opts.Logger)
	}
	return r.openDay(nextDay)
}

// flushLoop bounds how long a record can sit in the buffer, so a crash loses at
// most FlushInterval of usage rather than everything since the last rotation.
func (r *jsonlRecorder) flushLoop() {
	defer close(r.done)
	t := time.NewTicker(r.opts.FlushInterval)
	defer t.Stop()
	// Sweep from the flush loop as well as from rotation: a process that never
	// crosses midnight with traffic would otherwise never remove expired files.
	sweep := time.NewTicker(time.Hour)
	defer sweep.Stop()
	for {
		select {
		case <-t.C:
			if err := r.Flush(); err != nil {
				r.mu.Lock()
				r.logErrLocked(err)
				r.mu.Unlock()
			}
		case <-sweep.C:
			Sweep(r.opts.Dir, r.opts.RetentionDays, r.now(), r.opts.Logger)
		case <-r.stop:
			return
		}
	}
}

// logErrLocked logs a usage error once per distinct message: a full disk would
// otherwise emit one line per request. The caller holds r.mu.
func (r *jsonlRecorder) logErrLocked(err error) {
	if r.opts.Logger == nil {
		return
	}
	msg := err.Error()
	if msg == r.lastErr {
		return
	}
	r.lastErr = msg
	r.opts.Logger.Error("usage log error", "error", err, "dir", r.opts.Dir)
}
