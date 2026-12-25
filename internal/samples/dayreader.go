package samples

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// maxLine bounds one line; a sample is a few KB, an audit record less.
const maxLine = 4 << 20

// DayStats counts the damage a ReadDays saw.
type DayStats struct {
	// TooLong lines were over maxLine and skipped.
	TooLong int
	// BadFiles could not be read to the end, such as a corrupt archive.
	// Lines read from them before the damage still count.
	BadFiles int
}

type dayFile struct {
	day  string
	gz   bool
	path string
}

// ReadDays calls fn, in file order, for every non-blank line of the day
// files in dir (a DayWriter's) that may hold times in [from, to); day is the
// file's. A missing dir holds none. Damage is counted, never fatal. An error
// from fn stops the read and is returned.
func ReadDays(dir string, from, to time.Time, fn func(day string, line []byte) error) (DayStats, error) {
	var st DayStats
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	var files []dayFile
	for _, e := range entries {
		day, gz, ok := parseName(e.Name())
		if !ok || !mayOverlap(day, from, to) {
			continue
		}
		files = append(files, dayFile{day, gz, filepath.Join(dir, e.Name())})
	}
	// By day; an archive holds a day's earlier lines, so it goes first.
	slices.SortFunc(files, func(a, b dayFile) int {
		if a.day != b.day {
			if a.day < b.day {
				return -1
			}
			return 1
		}
		switch {
		case a.gz == b.gz:
			return 0
		case a.gz:
			return -1
		}
		return 1
	})
	br := bufio.NewReaderSize(nil, maxLine)
	for _, f := range files {
		if err := f.read(br, &st, fn); err != nil {
			return st, err
		}
	}
	return st, nil
}

// mayOverlap reports whether a file named for day (a local date) can hold
// samples in [from, to). A day is padded on both sides, so this holds in any
// time zone.
func mayOverlap(day string, from, to time.Time) bool {
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return false
	}
	return start.AddDate(0, 0, -1).Before(to) && start.AddDate(0, 0, 2).After(from)
}

// read reads one day file. Only an error from fn is returned; damage is
// counted.
func (f dayFile) read(br *bufio.Reader, st *DayStats, fn func(string, []byte) error) error {
	file, err := os.Open(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // gzipped away since the listing
	}
	if err != nil {
		st.BadFiles++
		return nil
	}
	defer func() { _ = file.Close() }()
	var src io.Reader = file
	if f.gz {
		zr, err := gzip.NewReader(file)
		if err != nil {
			st.BadFiles++
			return nil
		}
		defer func() { _ = zr.Close() }()
		src = zr
	}
	br.Reset(src)
	for {
		line, tooLong, err := readLine(br)
		if tooLong {
			st.TooLong++
		} else if len(bytes.TrimSpace(line)) > 0 {
			if ferr := fn(f.day, line); ferr != nil {
				return ferr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			st.BadFiles++
			return nil
		}
	}
}

// readLine returns the next line. A line longer than the reader's buffer is
// consumed and reported as tooLong, so one bad line costs only itself.
func readLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	line, err = br.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return line, false, err
	}
	for errors.Is(err, bufio.ErrBufferFull) {
		_, err = br.ReadSlice('\n')
	}
	return nil, true, err
}
