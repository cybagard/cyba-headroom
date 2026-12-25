// Package suggest learns headroom's thresholds from recorded samples (#23):
// what the host really needs outside every component, what the Docker VM,
// LM Studio and Ollama cost beyond their payload, how much headroom was left
// when memory pressure turned, and how much one worktree uses at its peak.
//
// Only working samples count: at least one agent working and no stale budget
// input. A value with too little evidence is reported as such, never guessed.
package suggest

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cybagard/cyba-headroom/internal/attribution"
	"github.com/cybagard/cyba-headroom/internal/budget"
	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/samples"
)

// Options configure an Aggregator.
type Options struct {
	// Interval is the daemon's sample interval: one sample stands for this
	// much time.
	Interval time.Duration
	// Loc is the time zone days are counted in.
	Loc *time.Location
	// Current are the budget parameters in use, for values that cannot be
	// learned yet.
	Current budget.Params
	// StartBytes is what a start costs in the replay that vetoes values: the
	// default container's cost.
	StartBytes uint64
}

// Minimum evidence.
const (
	minWorkingDays    = 3
	minWorkingPerDay  = time.Hour
	minDockerTime     = time.Hour
	minDockerStarts   = 10
	minLMIdleTime     = 10 * time.Minute
	minOllamaIdleTime = 10 * time.Minute
	minWarnOnsets     = 3
	minWorktreeDays   = 5
	headroomMarginGiB = 1.0
	idleModelAfter    = time.Hour
)

// maxFalseDenies is the share of the working samples at normal pressure in
// which a value may deny a start; above it, the value is not usable (#338).
const maxFalseDenies = 0.01

// Day summarises one local day of samples.
type Day struct {
	Date         string
	Samples      int
	Working      int
	Hours        float64
	WorkingHours float64
	// PeakWorking is the most agents working at once.
	PeakWorking int
	WarnMinutes float64
	CritMinutes float64
	PeakSwap    uint64

	// How much time the samples cover, all and working.
	span, workSpan time.Duration
}

// Value is one suggested setting.
type Value struct {
	Section, Key string
	// OK is false when there was too little evidence; Why says what is
	// missing, and GB is meaningless.
	OK  bool
	GB  float64
	Why string
	// Rule says how GB was derived, with the evidence behind it.
	Rule string
}

// Result is what the samples suggest.
type Result struct {
	Days   []Day
	Values []Value
	Advice []string
	// Samples left out of the budget maths, and why.
	Stale, SwappingOut int
}

// Aggregator streams samples and keeps what the suggestions need.
type Aggregator struct {
	o    Options
	days map[string]*Day
	// order keeps days in the order first seen.
	order []string

	unaccounted     []float64
	stale, swapping int
	// Docker VM footprint − containers at the first sample of each VM start.
	dockerExtra []float64
	// LM Studio's footprint with no model loaded.
	lmIdle []float64
	// Ollama's footprint with no model loaded.
	ollIdle []float64

	// prev is the previous sample, for pressure onsets and sample weights.
	prev *samples.Sample
	// How long the Docker VM ran, and LM Studio and Ollama ran with no model
	// loaded, in working samples.
	dockerSpan, lmIdleSpan, ollIdleSpan time.Duration
	// Samples at which pressure turned warn, or critical, from normal.
	warnOnsets, critOnsets []samples.Sample
	// What the veto replays, at normal pressure and at warn.
	calm, warn []replayed

	// worktreePeak is each worktree's peak use (containers + Tart VMs'
	// configured memory) per day.
	worktreePeak map[worktreeDay]uint64
	matcherKey   string
	matcherFor   *attribution.Matcher

	// For advice: the Docker VM's footprint and largest limit, each model's
	// idle-and-loaded time per day, and the most agents working at normal
	// pressure.
	dockerFootprint []float64
	dockerLimit     uint64
	idleModel       map[modelDay]time.Duration
	modelSize       map[string]uint64
	// Each Ollama model's time loaded with no expiry per day, and its size.
	ollNoExpiry    map[modelDay]time.Duration
	ollSize        map[string]uint64
	maxCalmWorking int
}

type modelDay struct{ key, date string }

type worktreeDay struct{ id, date string }

// New returns an empty Aggregator.
func New(o Options) *Aggregator {
	if o.Loc == nil {
		o.Loc = time.Local
	}
	return &Aggregator{o: o, days: map[string]*Day{}, worktreePeak: map[worktreeDay]uint64{},
		idleModel: map[modelDay]time.Duration{}, modelSize: map[string]uint64{},
		ollNoExpiry: map[modelDay]time.Duration{}, ollSize: map[string]uint64{}}
}

// budgetSources are the inputs to the budget; a stale one makes a sample
// unfit for budget maths.
var budgetSources = []string{"host", "docker", "tart", "podman", "vms", "lmstudio", "ollama"}

// Add takes one sample.
func (a *Aggregator) Add(s samples.Sample) {
	onset := a.onset(s)
	vmStart := a.dockerStart(s)
	dt := a.weight(s)
	a.prev = &s
	day := a.day(s.T)
	day.Samples++
	day.span += dt
	working := countWorking(s)
	if working > 0 {
		day.Working++
		day.workSpan += dt
	}
	day.PeakWorking = max(day.PeakWorking, working)
	if h := s.Host; h != nil {
		switch h.Pressure {
		case "warn":
			day.WarnMinutes += dt.Minutes()
		case "critical":
			day.CritMinutes += dt.Minutes()
		}
		day.PeakSwap = max(day.PeakSwap, h.SwapUsedBytes)
	}
	if working == 0 {
		return
	}
	if slices.ContainsFunc(budgetSources, func(n string) bool { return s.Stale[n] }) {
		a.stale++
		return
	}
	switch onset {
	case "warn":
		a.warnOnsets = append(a.warnOnsets, s)
	case "critical":
		a.warnOnsets = append(a.warnOnsets, s)
		a.critOnsets = append(a.critOnsets, s)
	case "critical-from-warn":
		a.critOnsets = append(a.critOnsets, s)
	}
	if s.Host != nil && s.Host.Pressure == "normal" {
		a.maxCalmWorking = max(a.maxCalmWorking, working)
	}
	if h := s.Host; h != nil {
		switch h.Pressure {
		case "normal":
			a.calm = append(a.calm, a.replayed(s))
		case "warn":
			a.warn = append(a.warn, a.replayed(s))
		}
	}
	if l := s.LMStudio; l != nil {
		for _, m := range l.Models {
			// Loaded, not busy, unused for over an hour, and nothing will
			// unload it.
			if m.TTL == nil && m.Status != "generating" && m.LastUsedAt != nil && s.T.Sub(*m.LastUsedAt) > idleModelAfter {
				a.idleModel[modelDay{m.Key, day.Date}] += dt
				a.modelSize[m.Key] = m.SizeBytes
			}
		}
	}
	// An Ollama model list that could not be read says nothing about what
	// is loaded: such samples are left out of its idle footprint and advice.
	if o := s.Ollama; o != nil && !o.ModelsUnknown {
		for _, m := range o.Models {
			// Loaded, and nothing will unload it (keep_alive < 0). Ollama
			// records no last use, so this is time loaded, not time unused.
			if m.ExpiresAt == nil {
				a.ollNoExpiry[modelDay{m.Name, day.Date}] += dt
				a.ollSize[m.Name] = m.SizeBytes
			}
		}
	}
	if d := desktop(s.Engines); d != nil && d.Running && d.VMRunning {
		a.dockerFootprint = append(a.dockerFootprint, float64(d.VMFootprintBytes))
		a.dockerSpan += dt
		a.dockerLimit = max(a.dockerLimit, d.VMLimitBytes)
		var payload uint64
		for _, c := range d.Containers {
			payload += c.MemoryBytes
		}
		if vmStart {
			a.dockerExtra = append(a.dockerExtra, max(float64(d.VMFootprintBytes)-float64(payload), 0))
		}
	}
	if l := s.LMStudio; l != nil && len(l.Models) == 0 && l.FootprintBytes != nil {
		a.lmIdle = append(a.lmIdle, float64(*l.FootprintBytes))
		a.lmIdleSpan += dt
	}
	if o := s.Ollama; o != nil && !o.ModelsUnknown && len(o.Models) == 0 && o.FootprintBytes != nil {
		a.ollIdle = append(a.ollIdle, float64(*o.FootprintBytes))
		a.ollIdleSpan += dt
	}
	a.addWorktreeUse(s, day.Date)
	if s.Budget != nil && s.Budget.UnaccountedBytes != nil {
		// Footprints may count pages swapped out to disk, so unaccounted
		// memory reads low while swap-outs run.
		if h := s.Host; h != nil && h.SwapoutsPerSec != nil && *h.SwapoutsPerSec > 0 {
			a.swapping++
		} else {
			a.unaccounted = append(a.unaccounted, float64(*s.Budget.UnaccountedBytes))
		}
	}
}

// desktop returns s's first Docker Desktop engine, or nil: the Docker
// overhead and limit advice are about Docker Desktop's VM.
func desktop(engines []samples.Engine) *samples.Engine {
	for i := range engines {
		if engines[i].Kind == protocol.EngineDockerDesktop {
			return &engines[i]
		}
	}
	return nil
}

// running reports whether s's Docker Desktop VM runs.
func running(s samples.Sample) bool {
	d := desktop(s.Engines)
	return d != nil && d.Running && d.VMRunning
}

// dockerStart reports whether s is the first sample of a Docker Desktop VM
// start: the VM runs, and in the previous sample it did not. As with onsets,
// only a sample right after the previous one counts.
func (a *Aggregator) dockerStart(s samples.Sample) bool {
	p := a.prev
	return p != nil && a.contiguous(*p, s) && running(s) && !running(*p)
}

// onset reports whether pressure rose with s: "warn" when it left normal,
// "critical" when it jumped from normal to critical (both onsets at once),
// "critical-from-warn" when it went on from warn to critical. Only a
// sample right after the previous one counts; after a gap, such as sleep,
// what came before is unknown.
func (a *Aggregator) onset(s samples.Sample) string {
	p := a.prev
	if p == nil || p.Host == nil || s.Host == nil || !a.contiguous(*p, s) {
		return ""
	}
	switch {
	case p.Host.Pressure == "normal" && s.Host.Pressure == "critical":
		return "critical"
	case p.Host.Pressure == "normal" && s.Host.Pressure == "warn":
		return "warn"
	case p.Host.Pressure == "warn" && s.Host.Pressure == "critical":
		return "critical-from-warn"
	}
	return ""
}

func (a *Aggregator) day(t time.Time) *Day {
	date := t.In(a.o.Loc).Format("2006-01-02")
	d, ok := a.days[date]
	if !ok {
		d = &Day{Date: date}
		a.days[date] = d
		a.order = append(a.order, date)
	}
	return d
}

func countWorking(s samples.Sample) int {
	n := 0
	for _, w := range s.Worktrees {
		for _, st := range w.Agents {
			if st == "working" {
				n++
			}
		}
	}
	return n
}

// Result computes the suggestions from everything added so far.
func (a *Aggregator) Result() Result {
	r := Result{Stale: a.stale, SwappingOut: a.swapping}
	workDays := 0
	for _, date := range a.sortedDays() {
		d := *a.days[date]
		d.Hours, d.WorkingHours = hours(d.span), hours(d.workSpan)
		r.Days = append(r.Days, d)
		if d.workSpan >= minWorkingPerDay {
			workDays++
		}
	}
	enough := workDays >= minWorkingDays
	gate := func(v Value) Value {
		if !enough {
			v.OK = false
			v.Why = fmt.Sprintf("not enough data: %d day(s) with ≥ 1 h of working agents, need %d", workDays, minWorkingDays)
		}
		return v
	}

	// A value the config would reject is not usable: --write would fail on
	// it, and the replay must not reserve a budget value.
	limit := func(v Value) Value {
		if v.OK && v.GB > config.MaxBudgetGB {
			v.OK = false
			v.Why = fmt.Sprintf("not usable: %s GB is above the config's limit of %d GB", strconv.FormatFloat(v.GB, 'f', -1, 64), config.MaxBudgetGB)
		}
		return v
	}
	for _, v := range []Value{a.hostBaseline(), a.dockerOverhead(), a.lmStudioIdle(), a.ollamaIdle()} {
		r.Values = append(r.Values, limit(gate(v)))
	}
	// A baseline is judged on its own, a floor with the baseline that
	// survived (#338).
	r.Values[0] = a.veto(r.Values[0], a.params(r.Values), 0)
	p := a.params(r.Values)
	floor := limit(gate(a.minHeadroom(p)))
	floor = a.veto(floor, p, config.GiB(floor.GB))
	r.Values = append(r.Values, floor, limit(gate(a.perWorktreeCap())))
	r.Advice = append(r.Advice, a.pressureAdvice()...)
	r.Advice = append(r.Advice, a.concurrencyAdvice()...)
	r.Advice = append(r.Advice, a.dockerAdvice()...)
	r.Advice = append(r.Advice, a.modelAdvice()...)
	r.Advice = append(r.Advice, a.ollamaAdvice()...)
	return r
}

// params are the budget parameters the suggestions make: learned values
// where there was enough evidence, the current ones otherwise.
func (a *Aggregator) params(vs []Value) budget.Params {
	p := a.o.Current
	for _, v := range vs {
		if !v.OK {
			continue
		}
		b := config.GiB(v.GB) // the conversion the daemon applies to config
		switch v.Key {
		case "host_baseline_gb":
			p.HostBaselineBytes = b
		case "docker_overhead_gb":
			p.DockerOverheadBytes = b
		case "lmstudio_idle_gb":
			p.LMStudioIdleBytes = b
		case "ollama_idle_gb":
			p.OllamaIdleBytes = b
		}
	}
	return p
}

// minHeadroom replays each warn onset with the suggested budget: the
// headroom the new config would have shown when pressure turned. A floor at
// their p90, plus a margin, would have held most of them off.
func (a *Aggregator) minHeadroom(p budget.Params) Value {
	v := Value{Section: "policy", Key: "min_headroom_gb"}
	if n := len(a.warnOnsets); n < minWarnOnsets {
		v.Why = fmt.Sprintf("not enough data: pressure turned warn %d time(s) while agents worked, need %d; no evidence for a floor yet", n, minWarnOnsets)
		return v
	}
	var hr []float64
	for _, s := range a.warnOnsets {
		b := budget.Compute(Snapshot(s), p)
		if b.HeadroomBytes != nil {
			hr = append(hr, float64(*b.HeadroomBytes))
		}
	}
	if len(hr) < minWarnOnsets {
		v.Why = "not enough data: host memory unknown at the warn onsets"
		return v
	}
	p90 := percentile(hr, 90) / (1 << 30)
	v.OK, v.GB = true, roundUp(max(p90, 0)+headroomMarginGiB, 0.5)
	v.Rule = fmt.Sprintf("p90 headroom at %d warn onsets, replayed with the suggested budget (%.1f GB), + %.0f GB margin",
		len(hr), p90, headroomMarginGiB)
	return v
}

// concurrencyAdvice reports how many agents worked in parallel before
// pressure turned.
func (a *Aggregator) concurrencyAdvice() []string {
	var out []string
	if a.maxCalmWorking > 0 {
		out = append(out, fmt.Sprintf("Up to %s worked in parallel at normal pressure.", plural(a.maxCalmWorking, "agent")))
	}
	if len(a.warnOnsets) > 0 {
		n := make([]float64, len(a.warnOnsets))
		for i, s := range a.warnOnsets {
			n[i] = float64(countWorking(s))
		}
		out = append(out, fmt.Sprintf("Pressure turned warn with a median of %s working.", plural(int(percentile(n, 50)), "agent")))
	}
	return out
}

// dockerAdvice suggests a smaller Docker Desktop VM when its limit is far
// above what it used. headroom never changes it.
func (a *Aggregator) dockerAdvice() []string {
	if a.dockerSpan < minDockerTime || a.dockerLimit == 0 {
		return nil
	}
	p99 := percentile(a.dockerFootprint, 99)
	if float64(a.dockerLimit) <= 2*p99 {
		return nil
	}
	to := max(roundUp(p99*1.5/(1<<30), 1), 2)
	if to >= float64(a.dockerLimit)/(1<<30) {
		return nil // nothing smaller to suggest
	}
	return []string{fmt.Sprintf("Docker Desktop's memory limit is %.0f GB; its VM used at most %.1f GB (p99) while agents worked. Consider lowering it to %.0f GB in Docker Desktop's settings.",
		float64(a.dockerLimit)/(1<<30), p99/(1<<30), to)}
}

// modelAdvice names LM Studio models that sat loaded and unused for over an
// hour of working time on at least two days, with no TTL to unload them.
func (a *Aggregator) modelAdvice() []string {
	keys, days, total := overTwoDays(a.idleModel)
	var out []string
	for _, k := range keys {
		out = append(out, fmt.Sprintf("LM Studio: %q (%.1f GB) sat loaded and unused for %.1f h on %d days with no TTL; set a TTL so it unloads when idle.",
			k, float64(a.modelSize[k])/(1<<30), total[k].Hours(), days[k]))
	}
	return out
}

// ollamaAdvice names Ollama models that stayed loaded with no expiry for
// over an hour of working time on at least two days.
func (a *Aggregator) ollamaAdvice() []string {
	keys, days, total := overTwoDays(a.ollNoExpiry)
	var out []string
	for _, k := range keys {
		out = append(out, fmt.Sprintf("Ollama: %q (%.1f GB) stayed loaded with no expiry for %.1f h on %d days; set a keep_alive so it unloads when idle.",
			k, float64(a.ollSize[k])/(1<<30), total[k].Hours(), days[k]))
	}
	return out
}

// overTwoDays returns, sorted, the models in m with at least an hour on at
// least two days, with each model's count of such days and its time on them.
func overTwoDays(m map[modelDay]time.Duration) (keys []string, days map[string]int, total map[string]time.Duration) {
	days, total = map[string]int{}, map[string]time.Duration{}
	for k, d := range m {
		if d >= time.Hour {
			days[k.key]++
			total[k.key] += d
		}
	}
	for k, n := range days {
		if n >= 2 {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys, days, total
}

// pressureAdvice reports the free % at which the kernel changed level.
func (a *Aggregator) pressureAdvice() []string {
	var out []string
	for _, o := range []struct {
		level string
		ss    []samples.Sample
	}{{"warn", a.warnOnsets}, {"critical", a.critOnsets}} {
		var free []float64
		for _, s := range o.ss {
			if s.Host != nil {
				free = append(free, float64(s.Host.FreePercent))
			}
		}
		if len(free) > 0 {
			out = append(out, fmt.Sprintf("Memory pressure turned %s at a median of %.0f%% free (%d times).", o.level, percentile(free, 50), len(free)))
		}
	}
	return out
}

// addWorktreeUse attributes s's containers and VMs to its worktrees with the
// same rules the daemon uses (#20), and keeps each worktree's daily peak.
func (a *Aggregator) addWorktreeUse(s samples.Sample, date string) {
	if len(s.Worktrees) == 0 {
		return
	}
	m := a.matcher(s.Worktrees)
	use := map[string]uint64{}
	for _, e := range s.Engines {
		for _, c := range e.Containers {
			if r := m.Match(attribution.Keys{ComposeDir: c.ComposeDir, Mounts: c.Mounts}); r.WorktreeID != "" {
				use[r.WorktreeID] += c.MemoryBytes
			}
		}
	}
	for _, vm := range s.TartVMs {
		if r := m.Match(attribution.Keys{LaunchCwd: vm.LaunchCwd, SharedDirs: vm.SharedDirs, VMName: vm.Name}); r.WorktreeID != "" {
			use[r.WorktreeID] += vm.MemoryBytes
		}
	}
	for id, b := range use {
		if b == 0 { // no figure: a 0-byte day would drag the cap down (#273)
			continue
		}
		k := worktreeDay{id, date}
		a.worktreePeak[k] = max(a.worktreePeak[k], b)
	}
}

// matcher returns a Matcher for wts, rebuilt only when the set changes: it
// rarely does from one sample to the next.
func (a *Aggregator) matcher(wts []samples.Worktree) *attribution.Matcher {
	var b strings.Builder
	for _, w := range wts {
		b.WriteString(w.ID)
		b.WriteByte(0)
		b.WriteString(w.Path)
		b.WriteByte(0)
	}
	if k := b.String(); k != a.matcherKey || a.matcherFor == nil {
		aw := make([]attribution.Worktree, len(wts))
		for i, w := range wts {
			aw[i] = attribution.Worktree{ID: w.ID, Path: w.Path}
		}
		a.matcherKey, a.matcherFor = k, attribution.NewMatcher(aw)
	}
	return a.matcherFor
}

// perWorktreeCap is the p95 of worktrees' daily peaks, with a quarter on top
// so a typical peak day passes.
func (a *Aggregator) perWorktreeCap() Value {
	v := Value{Section: "policy", Key: "per_worktree_cap_gb"}
	if n := len(a.worktreePeak); n < minWorktreeDays {
		v.Why = fmt.Sprintf("not enough data: %d worktree-days with containers or VMs while agents worked, need %d", n, minWorktreeDays)
		return v
	}
	peaks := make([]float64, 0, len(a.worktreePeak))
	for _, b := range a.worktreePeak {
		peaks = append(peaks, float64(b))
	}
	_, p95, top := dist(peaks)
	rule := fmt.Sprintf("p95 of daily per-worktree peaks (containers + Tart VMs) × 1.25 (%d worktree-days; p95 %.1f, max %.1f GB)",
		len(peaks), p95, top)
	// A cap of 0 means "off": the data must never turn it off.
	gb := roundUp(p95*1.25, 1)
	if !(gb > 0) {
		v.Why = "not usable: the " + rule + " is not above 0"
		return v
	}
	v.OK, v.GB, v.Rule = true, gb, rule
	return v
}

// dockerOverhead is the p95 of what the Docker VM costs beyond its
// containers when it starts: guest kernel and dockerd, before page cache
// from builds and pulls grows it to its high-water mark.
func (a *Aggregator) dockerOverhead() Value {
	v := Value{Section: "budget", Key: "docker_overhead_gb"}
	if n := len(a.dockerExtra); n < minDockerStarts {
		v.Why = fmt.Sprintf("not enough data: %d Docker VM starts while agents worked, need %d", n, minDockerStarts)
		return v
	}
	p50, p95, top := dist(a.dockerExtra)
	v.OK, v.GB = true, roundUp(p95, 0.1)
	v.Rule = fmt.Sprintf("p95 of Docker VM footprint − containers at the first sample of each Docker VM start while agents worked (%d starts; p50 %.1f, p95 %.1f, max %.1f GB)",
		len(a.dockerExtra), p50, p95, top)
	return v
}

// lmStudioIdle is the p95 of LM Studio's footprint with no model loaded.
func (a *Aggregator) lmStudioIdle() Value {
	v := Value{Section: "budget", Key: "lmstudio_idle_gb"}
	if have := a.lmIdleSpan.Round(time.Minute); have < minLMIdleTime {
		v.Why = fmt.Sprintf("not enough data: LM Studio ran with no model loaded for %s of working time, need %s", have, minLMIdleTime)
		return v
	}
	p50, p95, top := dist(a.lmIdle)
	v.OK, v.GB = true, roundUp(p95, 0.1)
	v.Rule = fmt.Sprintf("p95 of LM Studio's footprint with no model loaded (%d samples; p50 %.1f, max %.1f GB)", len(a.lmIdle), p50, top)
	return v
}

// ollamaIdle is the p95 of Ollama's footprint with no model loaded.
func (a *Aggregator) ollamaIdle() Value {
	v := Value{Section: "budget", Key: "ollama_idle_gb"}
	if have := a.ollIdleSpan.Round(time.Minute); have < minOllamaIdleTime {
		v.Why = fmt.Sprintf("not enough data: Ollama ran with no model loaded for %s of working time, need %s", have, minOllamaIdleTime)
		return v
	}
	p50, p95, top := dist(a.ollIdle)
	v.OK, v.GB = true, roundUp(p95, 0.1)
	v.Rule = fmt.Sprintf("p95 of Ollama's footprint with no model loaded (%d samples; p50 %.1f, max %.1f GB)", len(a.ollIdle), p50, top)
	return v
}

// maxGap is the longest gap between samples that still counts as one run.
// A longer one (sleep, the daemon stopped) breaks it.
func (a *Aggregator) maxGap() time.Duration { return max(3*a.o.Interval, time.Minute) }

func (a *Aggregator) contiguous(prev, s samples.Sample) bool {
	gap := s.T.Sub(prev.T)
	return gap > 0 && gap <= a.maxGap()
}

// weight is how much time s stands for: the gap since the previous sample,
// as recorded, so samples taken at another interval count right; after a
// break, one configured interval.
func (a *Aggregator) weight(s samples.Sample) time.Duration {
	if a.prev != nil && a.contiguous(*a.prev, s) {
		return s.T.Sub(a.prev.T)
	}
	return a.o.Interval
}

// dist returns the p50, p95 and maximum of xs, in GB.
func dist(xs []float64) (p50, p95, top float64) {
	slices.Sort(xs)
	g := func(b float64) float64 { return b / (1 << 30) }
	p50, p95 = g(percentile(xs, 50)), g(percentile(xs, 95))
	return p50, p95, g(xs[len(xs)-1])
}

// hostBaseline is the p95 of memory in use outside every component.
func (a *Aggregator) hostBaseline() Value {
	v := Value{Section: "budget", Key: "host_baseline_gb"}
	if len(a.unaccounted) == 0 {
		v.Why = "not enough data: no working sample with a known unaccounted figure"
		return v
	}
	p := percentile(a.unaccounted, 95)
	v.OK, v.GB = true, roundUp(max(p, 0)/(1<<30), 0.5)
	v.Rule = fmt.Sprintf("p95 of memory in use outside every component while agents worked (%d samples; %d left out during swap-outs)",
		len(a.unaccounted), a.swapping)
	return v
}

func (a *Aggregator) sortedDays() []string {
	out := slices.Clone(a.order)
	slices.Sort(out)
	return out
}

func hours(d time.Duration) float64 {
	return math.Round(d.Hours()*100) / 100
}

// percentile is the p-th percentile (nearest rank) of xs; xs is sorted in
// place.
func percentile(xs []float64, p float64) float64 {
	slices.Sort(xs)
	i := int(math.Ceil(p/100*float64(len(xs)))) - 1
	return xs[max(i, 0)]
}

// roundUp rounds x up to a multiple of step.
func roundUp(x, step float64) float64 {
	// Round off the float noise of n × step (17 × 0.1 = 1.7000000000000002):
	// these values end up in config.toml.
	return math.Round(math.Ceil(x/step-1e-9)*step*1e6) / 1e6
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
