package samples

import (
	"encoding/json"
	"time"
)

// maxEngines and maxVMs bound a sample's engines and its Podman and other
// VMs, far above what a Mac runs: a replay's budget compares each engine
// with every other, so a crafted line must not hold thousands (#229).
const (
	maxEngines = 64
	maxVMs     = 256
)

// Stats counts what a Read saw.
type Stats struct {
	// Samples passed to the callback.
	Samples int
	// Skipped lines: truncated by a crash, malformed, over the bounds on
	// engines and VMs, or of an unknown schema version.
	Skipped int
	// Outdated samples are of an older schema version, skipped: version 1
	// lacks the engines and VMs a replay needs (#229).
	Outdated int
	// Duplicates were samples seen before for the same day and time: left by
	// a crash mid-gzip, or seen in both files while the daemon gzips a day.
	Duplicates int
	// BadFiles could not be read to the end, such as a corrupt archive.
	// Samples read from them before the damage still count.
	BadFiles int
}

// Read calls fn, in file order, for every sample in dir whose time is in
// [from, to). A missing dir holds no samples. Damage is counted in Stats,
// never fatal: a crash can truncate the last line. An error from fn stops the
// read and is returned.
func Read(dir string, from, to time.Time, fn func(Sample) error) (Stats, error) {
	r := &dayReader{from: from, to: to, fn: fn}
	ds, err := ReadDays(dir, from, to, r.line)
	r.st.Skipped += ds.TooLong
	r.st.BadFiles = ds.BadFiles
	return r.st, err
}

// dayReader decodes a day's lines, dropping repeated samples within a day.
type dayReader struct {
	from, to time.Time
	fn       func(Sample) error
	st       Stats
	day      string
	seen     map[int64]bool
}

// line decodes one of day's lines and hands it to fn if it is new and in range.
func (r *dayReader) line(day string, line []byte) error {
	if day != r.day || r.seen == nil {
		r.day, r.seen = day, map[int64]bool{}
	}
	var s Sample
	if err := json.Unmarshal(line, &s); err != nil || s.V > Version || s.V < 1 ||
		len(s.Engines) > maxEngines || len(s.Podman) > maxVMs || len(s.OtherVMs) > maxVMs {
		r.st.Skipped++
		return nil
	}
	if s.T.Before(r.from) || !s.T.Before(r.to) {
		return nil
	}
	if s.V < Version {
		r.st.Outdated++
		return nil
	}
	key := s.T.UnixNano()
	if r.seen[key] {
		r.st.Duplicates++
		return nil
	}
	r.seen[key] = true
	r.st.Samples++
	return r.fn(s)
}
