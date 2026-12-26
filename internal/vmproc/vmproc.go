// Package vmproc finds the host processes of Apple Virtualization VMs, tells
// Docker Desktop's VM from Tart VMs and Podman machines, and reads what each
// costs the host.
//
// Every VM runs as a com.apple.Virtualization.VirtualMachine XPC service with
// parent PID 1, so neither name nor parent tells them apart (spike #9). The
// files each one holds open do: Docker's VM has Docker.app's linuxkit image and
// com.docker.docker data open, a Tart VM its ~/.tart/vms/<name>/disk.img, a
// Podman machine its disk under ~/.local/share/containers/podman/machine/.
package vmproc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// Kind is who owns a VM process.
type Kind string

// VM kinds.
const (
	Docker  Kind = "docker"
	Tart    Kind = "tart"
	Podman  Kind = "podman"
	Unknown Kind = "unknown"
)

// VM is one running VM process.
type VM struct {
	PID  int
	Kind Kind
	// Name is the Tart VM name, the Podman machine name, or for an unknown VM
	// its command name (its executable's base name, printable characters
	// only); empty for Docker's.
	Name string
	// FootprintBytes is phys_footprint: what the host pays, as Activity
	// Monitor shows it.
	FootprintBytes uint64
	// SwappedBytes is the part of the footprint macOS has compressed, at full
	// size; nil when footprint(1) has not reported it for swappedMaxAge.
	SwappedBytes *uint64
	// CPUPercent is CPU use since the previous List, 100 = one core, as ps
	// and docker stats count; nil on a process's first List or when its CPU
	// time could not be read.
	CPUPercent *float64
}

// Process is a process with its executable and full argument list.
type Process struct {
	PID, PPID int
	// Comm is the kernel's short name (at most 16 bytes).
	Comm string
	// Exec is the executable's path; argv[0] (Args[0]) may differ.
	Exec string
	Args []string
	// ArgsErr is why Exec and Args could not be read (another user's
	// process); nil when they were.
	ArgsErr error
}

// System is the OS access vmproc needs. The darwin implementation is Host.
type System interface {
	// VMPIDs lists the PIDs of Virtualization.framework VM processes.
	VMPIDs() ([]int, error)
	// KernelFootprint returns a process's phys_footprint from the kernel, or
	// ESRCH once the process has exited.
	KernelFootprint(pid int) (uint64, error)
	// Run runs a command and returns its standard output.
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

const (
	lsofPath      = "/usr/sbin/lsof"
	footprintPath = "/usr/bin/footprint"
	psPath        = "/bin/ps"
)

const (
	// swappedWait is how long a listing waits for the swapped shares, for all
	// VMs together.
	swappedWait = time.Second
	// swappedMaxAge is how old a swapped share may be, and so how long its
	// run may take.
	swappedMaxAge = time.Minute
)

// Finder lists VMs. A process's kind never changes, so it is classified once
// per PID.
type Finder struct {
	sys System
	// dirs reads the Tart home.
	dirs dirs
	// tartHome is the Tart home (TartHome); empty without one.
	tartHome string
	// now is the clock CPU readings are timed by.
	now func() time.Time

	mu    sync.Mutex
	known map[int]identity
	// cpu is each process's previous CPU reading.
	cpu map[int]cpuReading
	// swapped is each VM's swapped share.
	swapped map[int]*swappedShare
	// scan is the Tart location scan in progress; nil when none is.
	scan *tartScan
}

// tartScan is one run of tartLocations; locs is set when done is closed.
type tartScan struct {
	done chan struct{}
	locs []tartLocation
}

// cpuReading is a process's CPU time, in seconds, at a moment.
type cpuReading struct {
	at  time.Time
	cpu float64
}

// swappedShare is a VM's last swapped share, and the footprint run in
// flight for the next one. Finder.mu guards it.
type swappedShare struct {
	// at is when the run that read bytes began.
	at    time.Time
	bytes *uint64
	// done is closed when the run in flight ends; nil when none is.
	done chan struct{}
}

type identity struct {
	kind Kind
	name string
}

// New returns a Finder over sys.
func New(sys System) *Finder {
	return &Finder{sys: sys, dirs: osDirs{}, now: time.Now, known: map[int]identity{}, cpu: map[int]cpuReading{}, swapped: map[int]*swappedShare{}}
}

// dirs is the directory reads the Tart location scan makes.
type dirs interface {
	ReadDir(name string) ([]fs.DirEntry, error)
	EvalSymlinks(path string) (string, error)
}

type osDirs struct{}

func (osDirs) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(name) }
func (osDirs) EvalSymlinks(path string) (string, error)   { return filepath.EvalSymlinks(path) }

// TartHome is the folder Tart keeps its VMs and OCI cache in, as tart picks
// it: TART_HOME if it is absolute, else ~/.tart; empty if neither is known.
func TartHome(getenv func(string) string) string {
	if h := getenv("TART_HOME"); path.IsAbs(h) {
		return h
	}
	if h := getenv("HOME"); h != "" {
		return path.Join(h, ".tart")
	}
	return ""
}

// WithTartHome makes f also recognise Tart VMs under home (TartHome): local
// VMs in vms/<name>/. An empty or relative home is ignored, as tart's shim
// ignores it.
func (f *Finder) WithTartHome(home string) *Finder {
	if path.IsAbs(home) {
		f.tartHome = home
	}
	return f
}

// tartLocation is a folder whose open files mark a Tart VM, as lsof prints
// it: resolved, with a trailing slash.
type tartLocation struct {
	dir string
	// name is the local VM's name.
	name string
	// nameFromPath takes the name from the folder after dir instead: the
	// vms folder itself, for a VM folder not read from it.
	nameFromPath bool
}

// tartLocations lists the Tart home's VM folders. lsof prints resolved paths
// and a symlink can sit at any level under the home (the home, vms/, one VM's
// folder), so each location is resolved itself; one that can't be is used as
// given. The VM folders are read afresh on each scan, since VMs come and go;
// the vms folder itself comes last, for one that can't be read.
//
// The OCI cache (cache/OCIs/) is not a location: Tart 2.40.1 never runs a VM
// from it. run and get take local names only, and --disk with a remote name
// copies the disk to tmp/ first. A VM with files only there is Unknown.
func (f *Finder) tartLocations() []tartLocation {
	if f.tartHome == "" {
		return nil
	}
	resolve := func(p string) string {
		if r, err := f.dirs.EvalSymlinks(p); err == nil {
			p = r
		}
		return path.Clean(p) + "/"
	}
	var locs []tartLocation
	vms := path.Join(f.tartHome, "vms")
	entries, _ := f.dirs.ReadDir(vms) // none yet: no local VM to match
	for _, e := range entries {
		locs = append(locs, tartLocation{dir: resolve(path.Join(vms, e.Name())), name: e.Name()})
	}
	return append(locs, tartLocation{dir: resolve(vms), nameFromPath: true})
}

// scanTart returns tartLocations, or an error once ctx ends: the reads take
// no context, and a Tart home on a stalled volume would block them, and every
// source sharing the VM listing with them. A scan still running is waited on
// rather than started again, so a stalled volume holds one goroutine.
func (f *Finder) scanTart(ctx context.Context) ([]tartLocation, error) {
	if f.tartHome == "" {
		return nil, nil
	}
	f.mu.Lock()
	s := f.scan
	if s == nil {
		s = &tartScan{done: make(chan struct{})}
		f.scan = s
		go func() {
			locs := f.tartLocations()
			f.mu.Lock()
			s.locs = locs
			f.scan = nil
			close(s.done)
			f.mu.Unlock()
		}()
	}
	f.mu.Unlock()
	select {
	case <-s.done:
		return s.locs, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("vmproc: reading the Tart home: %w", ctx.Err())
	}
}

// List returns the running VMs, in PID order of the system listing. A process
// that exits while being read is left out; a VM that is still running but
// cannot be read is an error, since dropping it would under-report its cost.
func (f *Finder) List(ctx context.Context) ([]VM, error) {
	pids, err := f.sys.VMPIDs()
	if err != nil {
		return nil, fmt.Errorf("vmproc: listing processes: %w", err)
	}
	f.forgetExited(pids)
	tart, err := f.scanTart(ctx)
	if err != nil {
		return nil, err
	}
	vms := make([]VM, 0, len(pids))
	for _, pid := range pids {
		id, err := f.identify(ctx, pid, tart)
		var fp uint64
		if err == nil {
			fp, err = ReadFootprint(ctx, f.sys, pid)
		}
		if err != nil {
			if f.exited(pid) {
				continue
			}
			return nil, fmt.Errorf("vmproc: reading VM %d: %w", pid, err)
		}
		vms = append(vms, VM{PID: pid, Kind: id.kind, Name: id.name, FootprintBytes: fp})
	}
	setSwapped := f.readSwapped(ctx, vms)
	f.readCPU(ctx, vms)
	setSwapped()
	return vms, nil
}

// readSwapped starts a footprint run for each VM's swapped share, unless its
// last one is still running, and returns a function that waits for them and
// sets each VM's SwappedBytes. They get swappedWait from now, or half of what
// ctx has left if that is less. A run that is slower is not stopped: its
// share is for a later listing. A VM whose run did not answer keeps its last
// share up to swappedMaxAge; then it is unknown, which the budget gives no
// credit for (#389).
func (f *Finder) readSwapped(ctx context.Context, vms []VM) func() {
	wait := swappedWait
	if end, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(end)/2)
	}
	timeout := time.After(wait)
	shares := make([]*swappedShare, len(vms))
	runs := make([]chan struct{}, len(vms))
	f.mu.Lock()
	for i, vm := range vms {
		s := f.swapped[vm.PID]
		if s == nil {
			s = &swappedShare{}
			f.swapped[vm.PID] = s
		}
		if s.done == nil {
			s.done = make(chan struct{})
			go f.runSwapped(s, vm.PID, f.now())
		}
		shares[i], runs[i] = s, s.done
	}
	f.mu.Unlock()
	return func() {
	waiting:
		for _, done := range runs {
			select {
			case <-done:
			case <-timeout:
				break waiting
			case <-ctx.Done():
				break waiting
			}
		}
		now := f.now().Round(0) // the monotonic clock stops while the Mac sleeps
		f.mu.Lock()
		defer f.mu.Unlock()
		for i, s := range shares {
			if age := now.Sub(s.at.Round(0)); s.bytes != nil && age >= 0 && age <= swappedMaxAge {
				b := min(*s.bytes, vms[i].FootprintBytes)
				vms[i].SwappedBytes = &b
			}
		}
	}
}

// runSwapped reads pid's swapped share into s; the run began at began.
func (f *Finder) runSwapped(s *swappedShare, pid int, began time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), swappedMaxAge)
	defer cancel()
	b, err := f.swappedBytes(ctx, pid)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && b != nil {
		s.at, s.bytes = began, b
	}
	close(s.done)
	s.done = nil
}

// readCPU sets each VM's CPUPercent from one ps run: CPU time used since its
// previous reading over the wall time between them. A failed run, or a
// missing or unparsable line, leaves a VM's CPU unknown: memory is what
// gates, and it must not fail over CPU.
func (f *Finder) readCPU(ctx context.Context, vms []VM) {
	if len(vms) == 0 {
		return
	}
	pids := make([]string, len(vms))
	for i, vm := range vms {
		pids[i] = strconv.Itoa(vm.PID)
	}
	out, err := f.sys.Run(ctx, psPath, "-o", "pid=,cputime=", "-p", strings.Join(pids, ","))
	if err != nil {
		return
	}
	now := f.now()
	cur := parseCPUTimes(out)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, vm := range vms {
		c, ok := cur[vm.PID]
		if !ok {
			continue
		}
		prev, seen := f.cpu[vm.PID]
		f.cpu[vm.PID] = cpuReading{at: now, cpu: c}
		if wall := now.Sub(prev.at).Seconds(); seen && c >= prev.cpu && wall > 0 {
			p := (c - prev.cpu) / wall * 100
			vms[i].CPUPercent = &p
		}
	}
}

// parseCPUTimes reads ps -o pid=,cputime= output: a PID and its CPU time,
// in seconds, per line. macOS ps prints CPU time as minutes:seconds.fraction,
// minutes unbounded (250:43.69); a line in any other shape is left out.
func parseCPUTimes(out []byte) map[int]float64 {
	times := map[int]float64{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		if t, ok := parseCPUTime(fields[1]); ok {
			times[pid] = t
		}
	}
	return times
}

// parseCPUTime parses minutes:seconds.fraction, as 0:00.00 or 250:43.69.
func parseCPUTime(s string) (float64, bool) {
	m, rest, ok := strings.Cut(s, ":")
	if !ok {
		return 0, false
	}
	sec, frac, ok := strings.Cut(rest, ".")
	if !ok || !digits(m) || len(sec) != 2 || !digits(sec) || !digits(frac) || sec >= "60" {
		return 0, false
	}
	mins, err1 := strconv.ParseUint(m, 10, 32)
	secs, err2 := strconv.ParseFloat(sec+"."+frac, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return float64(mins)*60 + secs, true
}

// digits reports whether s is one or more ASCII digits.
func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// exited reports whether pid is no longer a VM process.
func (f *Finder) exited(pid int) bool {
	pids, err := f.sys.VMPIDs()
	return err == nil && !slices.Contains(pids, pid)
}

// forgetExited drops classifications, CPU readings and swapped shares of
// PIDs no longer listed, so a reused PID is read afresh.
func (f *Finder) forgetExited(live []int) {
	alive := make(map[int]bool, len(live))
	for _, pid := range live {
		alive[pid] = true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for pid := range f.known {
		if !alive[pid] {
			delete(f.known, pid)
		}
	}
	for pid := range f.cpu {
		if !alive[pid] {
			delete(f.cpu, pid)
		}
	}
	for pid := range f.swapped {
		if !alive[pid] {
			delete(f.swapped, pid)
		}
	}
}

func (f *Finder) identify(ctx context.Context, pid int, tart []tartLocation) (identity, error) {
	f.mu.Lock()
	id, ok := f.known[pid]
	f.mu.Unlock()
	if ok {
		return id, nil
	}
	out, err := f.sys.Run(ctx, lsofPath, "-a", "-p", strconv.Itoa(pid), "-d", "txt,0-999", "-Fn")
	if err != nil {
		return identity{}, err
	}
	id = classify(out, tart)
	// Unknown is not cached: a VM caught while booting has not opened its
	// image yet and is classified once it has.
	if id.kind != Unknown {
		f.mu.Lock()
		f.known[pid] = id
		f.mu.Unlock()
	}
	return id, nil
}

// classify reads lsof -Fn output: an "f<fd>" line, then an "n<path>" line,
// per open file. The first txt file is the executable. tart is the Tart
// home's locations.
func classify(lsof []byte, tart []tartLocation) identity {
	var fd, command string
	sc := bufio.NewScanner(bytes.NewReader(lsof))
	for sc.Scan() {
		if f, ok := strings.CutPrefix(sc.Text(), "f"); ok {
			fd = f
			continue
		}
		p, ok := strings.CutPrefix(sc.Text(), "n")
		if !ok {
			continue
		}
		if fd == "txt" && command == "" {
			command = printable(path.Base(p))
		}
		if strings.Contains(p, "/Docker.app/") || strings.Contains(p, "/com.docker.docker/") {
			return identity{kind: Docker}
		}
		for _, l := range tart {
			if rest, ok := strings.CutPrefix(p, l.dir); ok {
				name := l.name
				if l.nameFromPath {
					name, _, _ = strings.Cut(rest, "/")
				}
				return identity{kind: Tart, name: name}
			}
		}
		if _, rest, ok := strings.Cut(p, "/.tart/vms/"); ok {
			name, _, _ := strings.Cut(rest, "/")
			return identity{kind: Tart, name: name}
		}
		// A Podman machine also holds its EFI store open there: only the
		// disk, <machine>-<arch>.raw, names it (spike #49).
		if strings.Contains(p, "/.local/share/containers/podman/machine/") {
			if disk, ok := strings.CutSuffix(path.Base(p), ".raw"); ok {
				if i := strings.LastIndex(disk, "-"); i > 0 {
					return identity{kind: Podman, name: disk[:i]}
				}
			}
		}
	}
	return identity{kind: Unknown, name: command}
}

// printable drops the characters a terminal would interpret, so a command
// name is safe to show.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
}

// swappedBytes reads the compressed share of a VM's footprint, which only the
// per-category table of footprint --swapped gives (#311); nil without it.
func (f *Finder) swappedBytes(ctx context.Context, pid int) (*uint64, error) {
	out, err := f.sys.Run(ctx, footprintPath, "--swapped", "-f", "bytes", "-p", strconv.Itoa(pid))
	if err != nil {
		return nil, err
	}
	_, sum, err := ParseFootprint(out)
	if err != nil {
		return nil, fmt.Errorf("footprint %d: %w", pid, err)
	}
	return sum.SwappedBytes, nil
}

// ReadFootprint returns a process's phys_footprint: what it costs the host,
// as Activity Monitor shows it. No sudo for own processes.
func ReadFootprint(ctx context.Context, sys System, pid int) (uint64, error) {
	return ReadFootprints(ctx, sys, pid)
}

// ReadFootprints returns the summed phys_footprint of pids, from the kernel.
// A pid that has exited is skipped; it is an error only if none could be
// read. If the kernel call fails for a process that is still running, one
// footprint(1) run reads them all instead: the call is not a documented
// interface and may change (#389).
func ReadFootprints(ctx context.Context, sys System, pids ...int) (uint64, error) {
	var sum uint64
	read := false
	for _, pid := range pids {
		n, err := sys.KernelFootprint(pid)
		switch {
		case err == nil:
			sum += n
			read = true
		case !errors.Is(err, syscall.ESRCH):
			return toolFootprints(ctx, sys, pids...)
		}
	}
	if !read {
		return 0, fmt.Errorf("vmproc: footprint %v: %w", pids, syscall.ESRCH)
	}
	return sum, nil
}

// toolFootprints is ReadFootprints by one footprint(1) run, which only warns
// about a pid that has exited.
func toolFootprints(ctx context.Context, sys System, pids ...int) (uint64, error) {
	args := make([]string, 0, 2*len(pids)+3)
	for _, pid := range pids {
		args = append(args, "-p", strconv.Itoa(pid))
	}
	out, err := sys.Run(ctx, footprintPath, append(args, "-f", "bytes", "--noCategories")...)
	if err != nil {
		return 0, err
	}
	_, sum, err := ParseFootprint(out)
	if err != nil {
		return 0, fmt.Errorf("vmproc: footprint %v: %w", pids, err)
	}
	return sum.Bytes, nil
}

// Footprint is what footprint(1) reads of one process, or of several summed.
type Footprint struct {
	// Bytes is phys_footprint.
	Bytes uint64
	// DirtyBytes is the TOTAL row's Dirty column; 0 without the table
	// (--noCategories).
	DirtyBytes uint64
	// SwappedBytes is the part of Dirty macOS has compressed, at full size:
	// the (Swapped) column, which only --swapped prints; nil without it.
	SwappedBytes *uint64
}

// footprintHeader is a process section's first line:
// "com.apple.Virtualization.VirtualMachine [1234]: 64-bit    Footprint: 22627058136 B (…)".
var footprintHeader = regexp.MustCompile(`\[(\d+)\]: .*Footprint: \d+ B`)

// ParseFootprint reads footprint -f bytes output: each process's
// phys_footprint and TOTAL row, and their sum. With several processes, each
// one's TOTAL leaves out what it shares with the others and the Summary
// section's TOTAL counts that once, so the sum's Dirty and Swapped are that
// row's. It is an error if no phys_footprint line was read.
func ParseFootprint(out []byte) (map[int]Footprint, Footprint, error) {
	per := map[int]Footprint{}
	var sum, summary Footprint
	var cols []string
	// pid is the process whose section this is, 0 in the summary; shared is
	// a part of it that lists what processes share, whose TOTAL is left out.
	var pid int
	inSummary, shared, found := false, false, false
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "Summary Footprint:"):
			pid, inSummary, shared = 0, true, false
		case strings.HasPrefix(line, "Shared "):
			shared = true
		case footprintHeader.MatchString(line):
			pid, _ = strconv.Atoi(footprintHeader.FindStringSubmatch(line)[1])
			per[pid] = Footprint{}
			shared = false
		case strings.HasPrefix(line, "Dirty"):
			cols = strings.Fields(line)
		case strings.HasSuffix(line, "TOTAL") && !shared:
			var row Footprint
			if err := readTotal(&row, line, cols); err != nil {
				return nil, Footprint{}, err
			}
			if inSummary {
				summary = row
			} else {
				f := per[pid]
				f.DirtyBytes, f.SwappedBytes = row.DirtyBytes, row.SwappedBytes
				per[pid] = f
			}
		case strings.HasPrefix(line, "phys_footprint:") && !inSummary:
			v := strings.TrimSpace(strings.TrimPrefix(line, "phys_footprint:"))
			n, err := strconv.ParseUint(strings.TrimSuffix(v, " B"), 10, 64)
			if err != nil {
				return nil, Footprint{}, err
			}
			f := per[pid]
			f.Bytes = n
			per[pid] = f
			sum.Bytes += n
			found = true
		}
	}
	if !found {
		return nil, Footprint{}, errors.New("no phys_footprint line")
	}
	if inSummary {
		sum.DirtyBytes, sum.SwappedBytes = summary.DirtyBytes, summary.SwappedBytes
	} else if len(per) == 1 {
		sum.DirtyBytes, sum.SwappedBytes = per[pid].DirtyBytes, per[pid].SwappedBytes
	}
	return per, sum, nil
}

// readTotal sets f's Dirty and Swapped from a TOTAL row, "22627058136 B
// 1116258304 B 3358720 B 114688 B 3931 TOTAL", whose byte columns cols (the
// header row: Dirty (Swapped) Clean Reclaimable Regions Category) names.
func readTotal(f *Footprint, line string, cols []string) error {
	fields := strings.Fields(line)
	col := 0
	for i := 0; i+1 < len(fields) && col < len(cols); i++ {
		if fields[i+1] != "B" {
			continue
		}
		n, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			return fmt.Errorf("TOTAL row %q: %w", line, err)
		}
		switch cols[col] {
		case "Dirty":
			f.DirtyBytes = n
		case "(Swapped)":
			f.SwappedBytes = &n
		}
		col++
		i++
	}
	return nil
}
