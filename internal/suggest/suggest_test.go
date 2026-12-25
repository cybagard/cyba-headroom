package suggest_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/budget"
	"github.com/cybagard/cyba-headroom/internal/samples"
	"github.com/cybagard/cyba-headroom/internal/suggest"
)

// aggregate suggests for a container that costs 1 GiB by default.
func aggregate(ss ...[]samples.Sample) suggest.Result {
	a := suggest.New(suggest.Options{Interval: tick, Loc: time.UTC, Current: budget.Params{}, StartBytes: gib})
	for _, s := range ss {
		for _, x := range s {
			a.Add(x)
		}
	}
	return a.Result()
}

func value(t *testing.T, r suggest.Result, key string) suggest.Value {
	t.Helper()
	for _, v := range r.Values {
		if v.Key == key {
			return v
		}
	}
	t.Fatalf("no value %q in %+v", key, r.Values)
	return suggest.Value{}
}

func TestDaysTable(t *testing.T) {
	idle := series(day0.Add(8*time.Hour), 720, func(_ int, at time.Time) samples.Sample {
		return sample(at, []string{"done"}, 5*gib)
	})
	two := series(day0.Add(10*time.Hour), 360, func(_ int, at time.Time) samples.Sample {
		s := sample(at, []string{"working"}, 5*gib)
		s.Worktrees = append(s.Worktrees, samples.Worktree{ID: "w2", Agents: []string{"working", "waiting"}})
		return s
	})
	r := aggregate(idle, two)
	if len(r.Days) != 1 {
		t.Fatalf("days = %+v", r.Days)
	}
	d := r.Days[0]
	if d.Date != "2026-10-08" || d.Samples != 1080 || d.Working != 360 || d.PeakWorking != 2 ||
		d.Hours != 1.5 || d.WorkingHours != 0.5 {
		t.Fatalf("day = %+v", d)
	}
}

func TestTooFewWorkingDaysMeansNoValues(t *testing.T) {
	r := aggregate(workingHours(0, 2, 5*gib), workingHours(1, 2, 5*gib))
	for _, v := range r.Values {
		if v.OK || !strings.Contains(v.Why, "not enough data") {
			t.Errorf("%s: %+v", v.Key, v)
		}
	}
	// A day with under an hour of work does not count toward the three.
	r = aggregate(workingHours(0, 2, 5*gib), workingHours(1, 2, 5*gib), workingHours(2, 0.5, 5*gib))
	if v := value(t, r, "host_baseline_gb"); v.OK {
		t.Fatalf("counted a half-hour day: %+v", v)
	}
}

func TestIdleSamplesAreLeftOut(t *testing.T) {
	work := append(append(workingHours(0, 2, 5*gib), workingHours(1, 2, 5*gib)...), workingHours(2, 2, 5*gib)...)
	// Idle evenings with far more unaccounted memory must not move the value.
	idle := series(day0.Add(20*time.Hour), 2000, func(_ int, at time.Time) samples.Sample {
		return sample(at, nil, 30*gib)
	})
	v := value(t, aggregate(work, idle), "host_baseline_gb")
	if !v.OK || v.GB != 5 {
		t.Fatalf("baseline = %+v, want 5 from working samples only", v)
	}
}

// threeDays is three days of 2 h work each, built by f from the plain sample.
func threeDays(f func(s *samples.Sample, i int)) []samples.Sample {
	var out []samples.Sample
	for d := 0; d < 3; d++ {
		for i, s := range workingHours(d, 2, 5*gib) {
			f(&s, i)
			out = append(out, s)
		}
	}
	return out
}

func TestHostBaselineIsP95RoundedUp(t *testing.T) {
	// 90% of samples at 5 GiB, 10% at 9.2 GiB: p95 is 9.2, rounded up to 9.5.
	ss := threeDays(func(s *samples.Sample, i int) {
		if i%10 == 0 {
			un := int64(9*gib + gib/5)
			s.Budget.UnaccountedBytes = &un
		}
	})
	v := value(t, aggregate(ss), "host_baseline_gb")
	if !v.OK || v.GB != 9.5 || !strings.Contains(v.Rule, "p95") {
		t.Fatalf("baseline = %+v", v)
	}
	// Dropping the 9.2 GiB samples entirely gives 5.
	ss = threeDays(func(*samples.Sample, int) {})
	if v := value(t, aggregate(ss), "host_baseline_gb"); v.GB != 5 {
		t.Fatalf("baseline = %+v", v)
	}
}

func TestSwapOutsAndStaleInputsAreLeftOut(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, i int) {
		switch i % 10 {
		case 0: // swapping out: footprints may count swapped pages
			s.Host.SwapoutsPerSec = f64(50)
			un := int64(1 * gib)
			s.Budget.UnaccountedBytes = &un
		case 1: // stale Docker reading
			s.Stale = map[string]bool{"docker": true}
			un := int64(40 * gib)
			s.Budget.UnaccountedBytes = &un
		}
	})
	r := aggregate(ss)
	if v := value(t, r, "host_baseline_gb"); v.GB != 5 {
		t.Fatalf("baseline = %+v", v)
	}
	if r.SwappingOut == 0 || r.Stale == 0 {
		t.Fatalf("left-out counts: swapping %d, stale %d", r.SwappingOut, r.Stale)
	}
}

func TestStaleOllamaIsLeftOut(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, i int) {
		if i%10 == 1 {
			s.Stale = map[string]bool{"ollama": true}
			un := int64(40 * gib)
			s.Budget.UnaccountedBytes = &un
		}
	})
	r := aggregate(ss)
	if v := value(t, r, "host_baseline_gb"); v.GB != 5 || r.Stale == 0 {
		t.Fatalf("baseline = %+v, stale %d", v, r.Stale)
	}
}

// A Docker VM that sits at its high-water mark (page cache from builds and
// pulls) for hours says nothing about what it costs when it starts.
func TestDockerOverheadIgnoresTheHighWaterMark(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, _ int) {
		s.Engines = desktopVM(21*gib, 20*gib, samples.Container{Name: "db", MemoryBytes: gib / 2})
	})
	if v := value(t, aggregate(ss), "docker_overhead_gb"); v.OK || !strings.Contains(v.Why, "not enough data") {
		t.Fatalf("docker overhead = %+v", v)
	}
}

// vmStarts is threeDays with the Docker VM started perDay times a day. Each
// start's first sample has overhead(k) beyond a 0.5 GiB container, k
// counting starts; after it the VM grows to its 20 GiB high-water mark.
func vmStarts(perDay int, overhead func(k int) uint64) []samples.Sample {
	return threeDays(func(s *samples.Sample, i int) {
		cycle, j := i/200, i%200
		db := samples.Container{Name: "db", MemoryBytes: gib / 2}
		s.Engines = desktopVM(21*gib, 20*gib, db)
		switch {
		case cycle >= perDay || j < 10: // stopped by Resource Saver
			s.Engines[0].VMRunning, s.Engines[0].VMFootprintBytes = false, 0
		case j == 10:
			k := s.T.Sub(day0).Hours() / 24 // day index, then cycle
			s.Engines[0].VMFootprintBytes = overhead(int(k)*perDay+cycle) + db.MemoryBytes
		}
	})
}

func TestDockerOverheadIsP95AtVMStarts(t *testing.T) {
	// 21 starts at 1.0, 1.1, … 3.0 GiB of overhead: p95 is the 20th, 2.9.
	v := value(t, aggregate(vmStarts(7, func(k int) uint64 { return gib + uint64(k)*gib/10 })), "docker_overhead_gb")
	if !v.OK || v.GB != 2.9 || !strings.Contains(v.Rule, "first sample of each Docker VM start") || !strings.Contains(v.Rule, "21 starts") {
		t.Fatalf("docker overhead = %+v", v)
	}
}

func TestDockerOverheadNeedsTenStarts(t *testing.T) {
	// 3 days × 3 starts = 9.
	v := value(t, aggregate(vmStarts(3, func(int) uint64 { return gib })), "docker_overhead_gb")
	if v.OK || !strings.Contains(v.Why, "not enough data") || !strings.Contains(v.Why, "9 Docker VM starts") || !strings.Contains(v.Why, "need 10") {
		t.Fatalf("docker overhead = %+v", v)
	}
}

// After a gap in sampling, such as sleep, the VM may have run all along.
func TestDockerVMRunningAfterAGapIsNotAStart(t *testing.T) {
	ss := vmStarts(3, func(int) uint64 { return gib }) // 9 starts
	stopped := sample(day0.AddDate(0, 0, 3).Add(9*time.Hour), []string{"working"}, 5*gib)
	stopped.Engines = desktopVM(21*gib, 0)
	stopped.Engines[0].VMRunning = false
	ss = append(ss, stopped)
	ss = append(ss, series(stopped.T.Add(10*time.Minute), 10, func(_ int, at time.Time) samples.Sample {
		s := sample(at, []string{"working"}, 5*gib)
		s.Engines = desktopVM(21*gib, 20*gib)
		return s
	})...)
	if v := value(t, aggregate(ss), "docker_overhead_gb"); v.OK || !strings.Contains(v.Why, "9 Docker VM starts") {
		t.Fatalf("docker overhead = %+v", v)
	}
}

func TestLMStudioIdle(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, i int) {
		s.LMStudio = &samples.LMStudio{FootprintBytes: u64(gib / 2)}
		if i%2 == 0 { // a model loaded: not the idle footprint
			s.LMStudio.Models = []samples.Model{{Key: "m", SizeBytes: 8 * gib}}
			s.LMStudio.FootprintBytes = u64(9 * gib)
		}
	})
	v := value(t, aggregate(ss), "lmstudio_idle_gb")
	if !v.OK || v.GB != 0.5 {
		t.Fatalf("lmstudio idle = %+v", v)
	}
	if v := value(t, aggregate(threeDays(func(*samples.Sample, int) {})), "lmstudio_idle_gb"); v.OK {
		t.Fatalf("no LM Studio at all: %+v", v)
	}
}

func TestPerWorktreeCap(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, i int) {
		d := uint64(s.T.Sub(day0).Hours() / 24)
		s.Worktrees = []samples.Worktree{
			{ID: "a", Path: "/Users/dev/w/project-a", Agents: []string{"working"}},
			{ID: "b", Path: "/Users/dev/w/project-b", Agents: []string{"waiting"}},
		}
		// project-a peaks at 2, 3, 4 GiB of containers on days 0..2, but
		// only in the last sample of each day.
		mem := gib
		if i == 1439 {
			mem = (2 + d) * gib
		}
		s.Engines = desktopVM(0, 0,
			samples.Container{Name: "db", MemoryBytes: mem, Mounts: []string{"/Users/dev/w/project-a/data"}},
			samples.Container{Name: "stray", MemoryBytes: 30 * gib}, // unattributed: not a worktree's
		)
		s.TartVMs = []samples.TartVM{{Name: "ci", MemoryBytes: 8 * gib, LaunchCwd: "/Users/dev/w/project-b"}}
	})
	v := value(t, aggregate(ss), "per_worktree_cap_gb")
	// Worktree-day peaks: a 2, 3, 4; b 8, 8, 8. p95 8 × 1.25 = 10.
	if !v.OK || v.GB != 10 || !strings.Contains(v.Rule, "6 worktree-days") || !strings.Contains(v.Rule, "max 8.0") {
		t.Fatalf("cap = %+v", v)
	}
}

func TestPerWorktreeCapNeedsWorktreeDays(t *testing.T) {
	v := value(t, aggregate(threeDays(func(*samples.Sample, int) {})), "per_worktree_cap_gb")
	if v.OK || !strings.Contains(v.Why, "worktree-days") {
		t.Fatalf("cap = %+v", v)
	}
}

// worktreeDays is two hours of working samples on each of n days, with
// project-a's container at mem(d) on day d.
func worktreeDays(n int, mem func(d int) uint64) []samples.Sample {
	var out []samples.Sample
	for d := 0; d < n; d++ {
		for _, s := range workingHours(d, 2, 5*gib) {
			s.Engines = desktopVM(0, 0, samples.Container{Name: "db", MemoryBytes: mem(d), Mounts: []string{"/Users/dev/w/project-a/data"}})
			out = append(out, s)
		}
	}
	return out
}

// A worktree-day whose containers report 0 bytes is not counted (#273): it
// must not turn the cap off.
func TestPerWorktreeCapLeavesOutZeroByteDays(t *testing.T) {
	v := value(t, aggregate(worktreeDays(6, func(int) uint64 { return 0 })), "per_worktree_cap_gb")
	if v.OK || !strings.Contains(v.Why, "not enough data: 0 worktree-days") {
		t.Fatalf("cap from zero-byte days = %+v", v)
	}
}

// Zero-byte days don't count toward the worktree-days the cap needs.
func TestPerWorktreeCapZeroByteDaysAreNotData(t *testing.T) {
	v := value(t, aggregate(worktreeDays(6, func(d int) uint64 {
		if d == 5 {
			return 4 * gib
		}
		return 0
	})), "per_worktree_cap_gb")
	if v.OK || !strings.Contains(v.Why, "not enough data: 1 worktree-days") {
		t.Fatalf("cap from five zero-byte days and one real one = %+v", v)
	}
}

func advice(r suggest.Result) string { return strings.Join(r.Advice, "\n") }

func TestDockerLimitAdvice(t *testing.T) {
	withVM := func(limit uint64) []samples.Sample {
		return threeDays(func(s *samples.Sample, _ int) {
			s.Engines = desktopVM(limit, 4*gib)
		})
	}
	if a := advice(aggregate(withVM(31 * gib))); !strings.Contains(a, "Docker Desktop's memory limit is 31 GB") || !strings.Contains(a, "lowering it to 6 GB") {
		t.Fatalf("advice = %s", a)
	}
	if a := advice(aggregate(withVM(8 * gib))); strings.Contains(a, "Docker Desktop") {
		t.Fatalf("advice for a fitting limit: %s", a)
	}
}

func TestIdleModelWithoutTTLAdvice(t *testing.T) {
	model := func(ttl *time.Duration, status string) []samples.Sample {
		return threeDays(func(s *samples.Sample, _ int) {
			last := s.T.Add(-2 * time.Hour) // unused for 2 h at every sample
			s.LMStudio = &samples.LMStudio{FootprintBytes: u64(13 * gib), Models: []samples.Model{
				{Key: "big-model", SizeBytes: 12 * gib, Status: status, TTL: ttl, LastUsedAt: &last}}}
		})
	}
	if a := advice(aggregate(model(nil, "idle"))); !strings.Contains(a, `"big-model" (12.0 GB) sat loaded and unused`) || !strings.Contains(a, "set a TTL") {
		t.Fatalf("advice = %s", a)
	}
	hour := time.Hour
	if a := advice(aggregate(model(&hour, "idle"))); strings.Contains(a, "big-model") {
		t.Fatalf("advice despite a TTL: %s", a)
	}
	if a := advice(aggregate(model(nil, "generating"))); strings.Contains(a, "big-model") {
		t.Fatalf("advice for a busy model: %s", a)
	}
}

func TestConcurrencyAdvice(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, i int) {
		s.Worktrees = []samples.Worktree{{ID: "a", Agents: []string{"working", "working", "working"}}}
		if i == 100 { // four working agents, and pressure turns
			s.Worktrees[0].Agents = append(s.Worktrees[0].Agents, "working")
			s.Host.Pressure = "warn"
		}
	})
	a := advice(aggregate(ss))
	if !strings.Contains(a, "Up to 3 agents worked in parallel at normal pressure") || !strings.Contains(a, "a median of 4 agents working") {
		t.Fatalf("advice = %s", a)
	}
}

func TestValuesHaveNoFloatNoise(t *testing.T) {
	// 1.63 GiB of overhead rounds up to 1.7, which 17 × 0.1 gets wrong.
	ss := vmStarts(4, func(int) uint64 { return gib * 163 / 100 })
	if v := value(t, aggregate(ss), "docker_overhead_gb"); v.GB != 1.7 || fmt.Sprint(v.GB) != "1.7" {
		t.Fatalf("docker overhead = %v", v.GB)
	}
}

func TestNoAdviceToLowerDockerToWhatItIs(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, _ int) {
		s.Engines = desktopVM(2*gib, gib*9/10)
	})
	if a := advice(aggregate(ss)); strings.Contains(a, "Docker Desktop") {
		t.Fatalf("advice = %s", a)
	}
}

func TestSamplesCountForTheTimeTheyCover(t *testing.T) {
	// Recorded every 30 s, read with a 5 s interval configured: 2 h of
	// samples are 2 h, not 20 min.
	ss := series(day0.Add(9*time.Hour), 240, func(_ int, at time.Time) samples.Sample {
		return sample(at, []string{"working"}, 5*gib)
	})
	for i := range ss {
		ss[i].T = day0.Add(9*time.Hour + time.Duration(i)*30*time.Second)
	}
	d := aggregate(ss).Days[0]
	if d.WorkingHours < 1.9 || d.WorkingHours > 2.1 {
		t.Fatalf("working hours = %v, want 2", d.WorkingHours)
	}
	// A long gap (sleep) counts as one interval, not as the gap.
	ss = append(workingHours(0, 1, 5*gib), workingHours(0, 1, 5*gib)...)
	for i := len(ss) / 2; i < len(ss); i++ {
		ss[i].T = ss[i].T.Add(8 * time.Hour)
	}
	if d := aggregate(ss).Days[0]; d.WorkingHours > 2.1 {
		t.Fatalf("a gap was counted: %v h", d.WorkingHours)
	}
}

func TestOllamaIdle(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, i int) {
		s.Ollama = &samples.Ollama{FootprintBytes: u64(gib / 4)}
		if i%2 == 0 { // a model loaded: not the idle footprint
			s.Ollama.Models = []samples.OllamaModel{{Name: "m", SizeBytes: 4 * gib}}
			s.Ollama.FootprintBytes = u64(5 * gib)
		}
	})
	v := value(t, aggregate(ss), "ollama_idle_gb")
	if !v.OK || v.GB != 0.3 {
		t.Fatalf("ollama idle = %+v", v)
	}
	// Under 10 minutes of it idle is not enough.
	short := threeDays(func(s *samples.Sample, i int) {
		if i < 30 { // 3 × 30 samples = 7.5 min
			s.Ollama = &samples.Ollama{FootprintBytes: u64(gib / 4)}
		}
	})
	if v := value(t, aggregate(short), "ollama_idle_gb"); v.OK || !strings.Contains(v.Why, "not enough data") {
		t.Fatalf("ollama idle = %+v", v)
	}
}

// The suggested ollama_idle_gb is the one the min_headroom replay uses.
func TestMinHeadroomReplaysTheSuggestedOllamaIdle(t *testing.T) {
	withIdle := func(idle bool) []samples.Sample {
		return threeDays(func(s *samples.Sample, i int) {
			if idle && i%2 == 0 {
				s.Ollama = &samples.Ollama{FootprintBytes: u64(3 * gib)}
			}
			if i%100 == 1 && i < 500 { // warn onsets, a 10 GiB model loaded
				s.Host.Pressure = "warn"
				s.Ollama = &samples.Ollama{FootprintBytes: u64(10 * gib), Models: []samples.OllamaModel{{Name: "m", SizeBytes: 10 * gib}}}
			}
		})
	}
	with, without := value(t, aggregate(withIdle(true)), "min_headroom_gb"), value(t, aggregate(withIdle(false)), "min_headroom_gb")
	// Reserved at the onsets: 3 + 10 GiB with the suggested idle, 10 GiB
	// with the current 0.
	if !with.OK || !without.OK || without.GB-with.GB != 3 {
		t.Fatalf("min headroom with idle Ollama %+v, without %+v", with, without)
	}
}

func TestOllamaModelWithoutExpiryAdvice(t *testing.T) {
	// The model stays loaded 2 h on each day, with no expiry on the days
	// noExpiry says, and expiring in 5 minutes on the others.
	model := func(noExpiry func(day int) bool) []samples.Sample {
		return threeDays(func(s *samples.Sample, _ int) {
			m := samples.OllamaModel{Name: "big-model", SizeBytes: 12 * gib}
			if !noExpiry(int(s.T.Sub(day0).Hours() / 24)) {
				exp := s.T.Add(5 * time.Minute)
				m.ExpiresAt = &exp
			}
			s.Ollama = &samples.Ollama{FootprintBytes: u64(13 * gib), Models: []samples.OllamaModel{m}}
		})
	}
	a := advice(aggregate(model(func(d int) bool { return d < 2 })))
	if !strings.Contains(a, `Ollama: "big-model" (12.0 GB) stayed loaded with no expiry for 4.0 h on 2 days`) || !strings.Contains(a, "keep_alive") {
		t.Fatalf("advice = %s", a)
	}
	if a := advice(aggregate(model(func(int) bool { return false }))); strings.Contains(a, "big-model") {
		t.Fatalf("advice despite an expiry: %s", a)
	}
	if a := advice(aggregate(model(func(d int) bool { return d == 0 }))); strings.Contains(a, "big-model") {
		t.Fatalf("advice for one day: %s", a)
	}
}

func TestOllamaModelsUnknownAreLeftOut(t *testing.T) {
	// Half the samples could not read the model list: Ollama's 6 GiB
	// footprint then is not its idle one.
	ss := threeDays(func(s *samples.Sample, i int) {
		s.Ollama = &samples.Ollama{FootprintBytes: u64(gib / 4)}
		if i%2 == 1 {
			s.Ollama = &samples.Ollama{FootprintBytes: u64(6 * gib), ModelsUnknown: true}
		}
	})
	if v := value(t, aggregate(ss), "ollama_idle_gb"); !v.OK || v.GB != 0.3 {
		t.Fatalf("ollama idle = %+v", v)
	}
	// A model list marked unknown is not evidence of a model without expiry.
	ss = threeDays(func(s *samples.Sample, _ int) {
		s.Ollama = &samples.Ollama{FootprintBytes: u64(13 * gib), ModelsUnknown: true,
			Models: []samples.OllamaModel{{Name: "big-model", SizeBytes: 12 * gib}}}
	})
	if a := advice(aggregate(ss)); strings.Contains(a, "big-model") {
		t.Fatalf("advice from an unknown model list: %s", a)
	}
}

// idleOn is threeDays with one model idle for the first minutes(day) of
// each day's 2 h: LM Studio's unused with no TTL, and Ollama's loaded with
// no expiry.
func idleOn(minutes func(day int) int) []samples.Sample {
	return threeDays(func(s *samples.Sample, i int) {
		if i >= minutes(int(s.T.Sub(day0).Hours()/24))*12 { // 12 samples a minute
			return
		}
		last := s.T.Add(-2 * time.Hour)
		s.LMStudio = &samples.LMStudio{FootprintBytes: u64(13 * gib), Models: []samples.Model{
			{Key: "big-model", SizeBytes: 12 * gib, Status: "idle", LastUsedAt: &last}}}
		s.Ollama = &samples.Ollama{FootprintBytes: u64(13 * gib), Models: []samples.OllamaModel{{Name: "big-model", SizeBytes: 12 * gib}}}
	})
}

// A day counts toward the model advice from one hour of it.
func TestModelAdviceNeedsAnHourADay(t *testing.T) {
	for _, c := range []struct {
		minutes []int
		named   bool
	}{
		{[]int{120, 60, 0}, true},
		{[]int{120, 59, 0}, false},
		{[]int{120, 30, 0}, false},
	} {
		a := advice(aggregate(idleOn(func(d int) int { return c.minutes[d] })))
		for _, tool := range []string{`LM Studio: "big-model"`, `Ollama: "big-model"`} {
			if strings.Contains(a, tool) != c.named {
				t.Errorf("%v min a day: %s named = %v, want %v; advice:\n%s", c.minutes, tool, !c.named, c.named, a)
			}
		}
	}
}

// The advice's hours are those of the days that counted.
func TestModelAdviceCountsTheHoursOfCountedDays(t *testing.T) {
	a := advice(aggregate(idleOn(func(d int) int { return []int{120, 120, 30}[d] })))
	for _, want := range []string{"unused for 4.0 h on 2 days", "no expiry for 4.0 h on 2 days"} {
		if !strings.Contains(a, want) {
			t.Errorf("advice lacks %q:\n%s", want, a)
		}
	}
}

// A value the config would reject is not usable: --write leaves it out, and
// the min_headroom replay keeps the current one.
func TestValueAboveTheConfigLimitIsNotUsable(t *testing.T) {
	withIdle := func(footprint uint64) []samples.Sample {
		return threeDays(func(s *samples.Sample, i int) {
			if i >= 500 {
				return
			}
			switch n := i % 100; {
			case n == 1: // warn onsets, a model loaded
				s.Host.Pressure = "warn"
				s.Ollama = &samples.Ollama{FootprintBytes: u64(10 * gib), Models: []samples.OllamaModel{{Name: "m", SizeBytes: 10 * gib}}}
			case n > 1 && n < 12: // still at warn, the model unloaded
				s.Host.Pressure = "warn"
				if footprint > 0 {
					s.Ollama = &samples.Ollama{FootprintBytes: u64(footprint)}
				}
			}
		})
	}
	r := aggregate(withIdle(1 << 62))
	if v := value(t, r, "ollama_idle_gb"); v.OK || !strings.Contains(v.Why, "not usable") || !strings.Contains(v.Why, "above the config's limit of 1024 GB") {
		t.Fatalf("ollama idle = %+v", v)
	}
	with, without := value(t, r, "min_headroom_gb"), value(t, aggregate(withIdle(0)), "min_headroom_gb")
	if !with.OK || !without.OK || with.GB != without.GB {
		t.Fatalf("min headroom with the absurd idle %+v, without %+v", with, without)
	}
}

// A [policy] value the config would reject is not usable either.
func TestPolicyValueAboveTheConfigLimitIsNotUsable(t *testing.T) {
	const absurd = 1 << 52
	host := aggregate(threeDays(func(s *samples.Sample, i int) {
		if i%100 == 1 && i < 500 { // warn onsets on an absurd host
			s.Host.Pressure = "warn"
			s.Host.TotalBytes = absurd
		}
	}))
	var big []samples.Sample // five days of one worktree's absurd container
	for d := 0; d < 5; d++ {
		for _, s := range workingHours(d, 2, 5*gib) {
			s.Engines = desktopVM(0, 0, samples.Container{Name: "db", MemoryBytes: absurd, Mounts: []string{"/Users/dev/w/project-a/data"}})
			big = append(big, s)
		}
	}
	for _, v := range []suggest.Value{value(t, host, "min_headroom_gb"), value(t, aggregate(big), "per_worktree_cap_gb")} {
		if v.OK || !strings.Contains(v.Why, "not usable") || !strings.Contains(v.Why, "above the config's limit of 1024 GB") {
			t.Errorf("%s = %+v", v.Key, v)
		}
	}
}
