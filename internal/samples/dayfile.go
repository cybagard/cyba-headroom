package samples

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// dayLayout names a day's file: 2026-10-07.jsonl, gzipped once the day is
// over.
const dayLayout = "2006-01-02"

// DayWriter appends records of T to one JSONL file per local day: the
// samples, and the audit log (#35). Offer queues one; one goroutine (Run)
// does all marshalling and file work, so a slow or failing disk never delays
// the caller.
type DayWriter[T any] struct {
	name      string // begins its log lines
	record    func(T) (line any, at time.Time)
	dir       string
	retention time.Duration
	log       *slog.Logger
	loc       *time.Location
	now       func() time.Time

	ch      chan T
	dropped atomic.Uint64

	// Housekeeping (gzip, retention) runs on its own goroutine, so a day's
	// gzip never delays a write. One run at a time; a request while one runs
	// makes it run again for the newest day.
	hk              sync.WaitGroup
	hkBusy, hkAgain atomic.Bool
	beforeHousekeep func() // test hook

	// mu makes switching to a day file and gzipping a day file exclusive, so
	// housekeeping never gzips the file being written.
	mu      sync.Mutex
	current string
	openAt  time.Time // when current became so; retention counts from it

	// Owned by the Run goroutine.
	f           *os.File
	day         string
	lastErr     string
	lastDropped uint64
}

// NewDayWriter returns a writer into dir that keeps retention's worth of
// days and queues up to buffer records. record gives what a T's line holds
// and the time that picks its day; name begins the writer's log lines.
func NewDayWriter[T any](name, dir string, retention time.Duration, buffer int, record func(T) (line any, at time.Time), log *slog.Logger) *DayWriter[T] {
	return &DayWriter[T]{
		name: name, record: record, dir: dir, retention: retention, log: log, loc: time.Local, now: time.Now,
		ch: make(chan T, buffer),
	}
}

// Offer queues v for writing without blocking. If the queue is full, v is
// dropped and counted.
func (w *DayWriter[T]) Offer(v T) {
	select {
	case w.ch <- v:
	default:
		w.dropped.Add(1)
	}
}

// dayCheck is how often Run looks whether the day is over, for a day whose
// next record is long in coming.
const dayCheck = time.Hour

// Run writes offered records until ctx ends, then writes any still queued,
// closes the file and waits for housekeeping.
func (w *DayWriter[T]) Run(ctx context.Context) {
	defer w.close()
	tick := time.NewTicker(dayCheck)
	defer tick.Stop()
	for {
		select {
		case v := <-w.ch:
			w.write(v)
		case <-tick.C:
			w.endDay()
		case <-ctx.Done():
			for {
				select {
				case v := <-w.ch:
					w.write(v)
				default:
					return
				}
			}
		}
	}
}

// write appends one record, opening the day's file as needed.
func (w *DayWriter[T]) write(v T) {
	rec, at := w.record(v)
	line, err := json.Marshal(rec)
	if err == nil {
		err = w.open(at.In(w.loc).Format(dayLayout))
	}
	if err == nil {
		if _, err = w.f.Write(append(line, '\n')); err != nil {
			// The write may have stopped mid-line (disk full). Reopening
			// ends that line before the next record.
			w.closeFile()
		}
	}
	w.report(err)
}

// open makes day's file the current one.
func (w *DayWriter[T]) open(day string) error {
	if w.f != nil && w.day == day {
		return nil
	}
	w.closeFile()
	if err := os.MkdirAll(w.dir, 0o700); err != nil {
		return err
	}
	w.mu.Lock()
	w.current, w.openAt = day, w.now()
	f, err := os.OpenFile(filepath.Join(w.dir, day+".jsonl"), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	w.mu.Unlock()
	if err != nil {
		return err
	}
	if err := endPartialLine(f); err != nil {
		_ = f.Close()
		return err
	}
	w.f, w.day = f, day
	w.startHousekeeping()
	return nil
}

// endDay closes the file of a day that is over and starts housekeeping, as
// the new day's first record would: without one, the day would stay
// uncompressed and nothing would reach the end of its retention.
func (w *DayWriter[T]) endDay() {
	now := w.now()
	today := now.In(w.loc).Format(dayLayout)
	if today == w.day {
		return
	}
	w.closeFile()
	w.mu.Lock()
	w.current, w.openAt = today, now
	w.mu.Unlock()
	w.day = today
	w.startHousekeeping()
}

// startHousekeeping runs housekeep in the background, or asks a run in
// progress to go again.
func (w *DayWriter[T]) startHousekeeping() {
	if !w.hkBusy.CompareAndSwap(false, true) {
		w.hkAgain.Store(true)
		return
	}
	w.hk.Go(func() {
		defer w.hkBusy.Store(false)
		if w.beforeHousekeep != nil {
			w.beforeHousekeep()
		}
		for {
			w.housekeep()
			if !w.hkAgain.Swap(false) {
				return
			}
		}
	})
}

// endPartialLine ends a line a crash left unfinished, so the next record
// starts on its own line; the reader skips the broken one.
func endPartialLine(f *os.File) error {
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return err
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, fi.Size()-1); err != nil {
		return err
	}
	if last[0] != '\n' {
		_, err = f.Write([]byte{'\n'})
	}
	return err
}

// housekeep deletes days past retention and gzips every other day but the
// current one: at start (days left by an earlier run) and on each new day.
// Failures are logged; they never stop the current day's writes.
func (w *DayWriter[T]) housekeep() {
	entries, err := os.ReadDir(w.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return // nothing written yet
	}
	if err != nil {
		w.log.Warn(w.name+": housekeeping failed", "dir", w.dir, "err", err)
		return
	}
	for _, e := range entries {
		// Only Run writes here, so any temp file is left over from a crash.
		if strings.HasSuffix(e.Name(), ".tmp") && strings.Contains(e.Name(), ".jsonl.gz.") {
			_ = os.Remove(filepath.Join(w.dir, e.Name()))
			continue
		}
		day, gz, ok := parseName(e.Name())
		if !ok {
			continue
		}
		path := filepath.Join(w.dir, e.Name())
		start, err := time.ParseInLocation(dayLayout, day, w.loc)
		if err != nil {
			continue
		}
		w.mu.Lock()
		switch {
		case day == w.current:
		case !start.AddDate(0, 0, 1).After(w.openAt.Add(-w.retention)):
			err = os.Remove(path)
		case !gz:
			err = compress(path)
		}
		w.mu.Unlock()
		if err != nil {
			w.log.Warn(w.name+": housekeeping failed", "file", path, "err", err)
		}
	}
}

// parseName splits a day file's name: 2026-10-07.jsonl or 2026-10-07.jsonl.gz.
func parseName(name string) (day string, gz bool, ok bool) {
	base, gz := strings.CutSuffix(name, ".gz")
	day, ok = strings.CutSuffix(base, ".jsonl")
	if !ok || len(day) != len(dayLayout) {
		return "", false, false
	}
	if _, err := time.Parse(dayLayout, day); err != nil {
		return "", false, false
	}
	return day, gz, true
}

// compress moves path into path.gz, streaming, so a day's size never sits in
// memory. An existing archive is kept and the new lines are appended as a
// further gzip member, which readers see as one stream. The archive is
// replaced by rename, so it is always whole. A crash between that rename and
// removing path leaves both, and the next run appends path again; readers
// drop the repeated records (see Read).
func compress(path string) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst := path + ".gz"
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(dst)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	err = tmp.Chmod(0o600)
	if err == nil {
		err = copyFile(tmp, dst)
	}
	if err == nil {
		zw := gzip.NewWriter(tmp)
		if _, err = io.Copy(zw, src); err == nil {
			err = zw.Close()
		}
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return err
	}
	return os.Remove(path)
}

// copyFile appends the file at path to w; a missing file adds nothing.
func copyFile(w io.Writer, path string) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(w, f)
	return err
}

// close closes the current file and waits for housekeeping to finish.
func (w *DayWriter[T]) close() {
	w.closeFile()
	w.hk.Wait()
}

func (w *DayWriter[T]) closeFile() {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}

// report logs a write error once per change, and drops once per new count.
func (w *DayWriter[T]) report(err error) {
	if err != nil {
		if msg := err.Error(); msg != w.lastErr {
			w.log.Warn(w.name+": write failed", "dir", w.dir, "err", err)
			w.lastErr = msg
		}
		return
	}
	if w.lastErr != "" {
		w.log.Info(w.name+": writing again", "dir", w.dir)
		w.lastErr = ""
	}
	if d := w.dropped.Load(); d != w.lastDropped {
		w.log.Warn(w.name+": dropped while the writer was busy", "total", d)
		w.lastDropped = d
	}
}
