package suggest_test

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/budget"
	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/samples"
	"github.com/cybagard/cyba-headroom/internal/suggest"
)

// A snapshot recorded as a sample and replayed gives the budget the daemon
// computed from the original.
func TestReplayGivesTheDaemonsBudget(t *testing.T) {
	p := budget.Params{HostBaselineBytes: 8 * gib, DockerOverheadBytes: 2 * gib, PodmanOverheadBytes: gib, LMStudioIdleBytes: gib / 2, OllamaIdleBytes: gib / 8}
	snaps := map[string]*protocol.Snapshot{
		"everything running": {
			Host: &protocol.Host{TotalBytes: 64 * gib, UsedBytes: u64(30 * gib), CompressorBytes: u64(gib), CompressedBytes: u64(3 * gib)},
			Engines: []protocol.Engine{{Kind: protocol.EngineDockerDesktop, Running: true, VMRunning: true, VMLimitBytes: 31 * gib, VMFootprintBytes: 6 * gib,
				VMSwappedBytes: u64(gib), Containers: []protocol.Container{{Name: "db", MemoryBytes: 5 * gib}}}},
			Tart: &protocol.Tart{Installed: true, VMs: []protocol.TartVM{{Name: "ci", MemoryBytes: 8 * gib, FootprintBytes: u64(9 * gib), SwappedBytes: u64(2 * gib)}}},
			LMStudio: &protocol.LMStudio{Installed: true, Running: true, FootprintBytes: u64(13 * gib),
				Models: []protocol.LoadedModel{{Key: "m", SizeBytes: 12 * gib}}},
			Ollama: &protocol.Ollama{Installed: true, Running: true, FootprintBytes: u64(3 * gib),
				Models: []protocol.OllamaModel{{Name: "o", SizeBytes: 2 * gib}}},
		},
		"nothing running": {
			Host:    &protocol.Host{TotalBytes: 64 * gib, UsedBytes: u64(18 * gib), CompressorBytes: u64(0), CompressedBytes: u64(0)},
			Engines: []protocol.Engine{}, Tart: &protocol.Tart{Installed: true}, LMStudio: &protocol.LMStudio{Installed: true},
			Ollama: &protocol.Ollama{Installed: true},
		},
		"sources unknown": {
			Host: &protocol.Host{TotalBytes: 64 * gib},
		},
		"docker VM unreadable": {
			Host: &protocol.Host{TotalBytes: 64 * gib},
			Engines: []protocol.Engine{{Kind: protocol.EngineDockerDesktop, Running: true, VMLimitBytes: 31 * gib, VMError: "lsof: timed out",
				Containers: []protocol.Container{{Name: "db", MemoryBytes: 3 * gib}}}},
			Tart: &protocol.Tart{}, LMStudio: &protocol.LMStudio{}, Ollama: &protocol.Ollama{},
		},
		"docker VM stopped by Resource Saver": {
			Host:    &protocol.Host{TotalBytes: 64 * gib},
			Engines: []protocol.Engine{{Kind: protocol.EngineDockerDesktop, Running: true, VMLimitBytes: 31 * gib}},
			Tart:    &protocol.Tart{}, LMStudio: &protocol.LMStudio{}, Ollama: &protocol.Ollama{},
		},
		"engines, Podman VMs and other VMs": {
			Host: &protocol.Host{TotalBytes: 64 * gib, UsedBytes: u64(40 * gib), CompressorBytes: u64(gib), CompressedBytes: u64(3 * gib)},
			Engines: []protocol.Engine{
				{Kind: protocol.EngineDockerDesktop, Socket: "/Users/dev/.docker/run/docker.sock", Running: true, VMRunning: true,
					VMLimitBytes: 16 * gib, VMFootprintBytes: 6 * gib, Containers: []protocol.Container{{Name: "db", MemoryBytes: 5 * gib}}},
				{Kind: protocol.EnginePodman, Socket: "/Users/dev/.local/share/containers/podman/machine/dev.sock", Machine: "dev",
					Running: true, VMRunning: true, VMLimitBytes: 4 * gib, VMFootprintBytes: 3 * gib,
					Containers: []protocol.Container{{Name: "cache", MemoryBytes: gib}}},
				{Kind: protocol.EngineDocker, Socket: "/var/run/docker.sock"},
				{Kind: protocol.EngineDocker, Socket: "/Users/dev/.colima/docker.sock", Running: true, VMError: "unknown VM",
					Containers: []protocol.Container{{Name: "web", MemoryBytes: 2 * gib}}},
			},
			// dev's VM is its engine's; ci's has no engine, so it counts here.
			Podman: &protocol.Podman{VMs: []protocol.PodmanVM{{Machine: "dev", PID: 30, FootprintBytes: 3 * gib}, {Machine: "ci", PID: 31, FootprintBytes: 2 * gib, SwappedBytes: u64(gib)}}},
			VMs:    &protocol.VMs{Other: []protocol.OtherVM{{PID: 40, Name: "qemu-system-aarch64", FootprintBytes: 5 * gib, SwappedBytes: u64(gib)}}},
			Tart:   &protocol.Tart{Installed: true}, LMStudio: &protocol.LMStudio{}, Ollama: &protocol.Ollama{},
		},
		"podman and vms unknown": {
			Host:    &protocol.Host{TotalBytes: 64 * gib, UsedBytes: u64(18 * gib), CompressorBytes: u64(0), CompressedBytes: u64(0)},
			Sources: map[string]protocol.SourceStatus{"podman": {}, "vms": {}},
			Engines: []protocol.Engine{}, Tart: &protocol.Tart{}, LMStudio: &protocol.LMStudio{}, Ollama: &protocol.Ollama{},
		},
		"podman and vms read, none running": {
			Host:    &protocol.Host{TotalBytes: 64 * gib, UsedBytes: u64(18 * gib), CompressorBytes: u64(0), CompressedBytes: u64(0)},
			Sources: map[string]protocol.SourceStatus{"podman": {At: day0}, "vms": {At: day0}},
			Engines: []protocol.Engine{}, Tart: &protocol.Tart{}, LMStudio: &protocol.LMStudio{}, Ollama: &protocol.Ollama{},
		},
		"ollama models unknown": {
			Host:    &protocol.Host{TotalBytes: 64 * gib},
			Engines: []protocol.Engine{}, Tart: &protocol.Tart{}, LMStudio: &protocol.LMStudio{},
			Ollama: &protocol.Ollama{Installed: true, Running: true, ModelsError: "remote", FootprintBytes: u64(5 * gib)},
		},
	}
	for name, s := range snaps {
		t.Run(name, func(t *testing.T) {
			want := budget.Compute(s, p)
			s.Budget = &want
			got := budget.Compute(suggest.Snapshot(samples.FromSnapshot(s)), p)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("replayed budget\n%+v\nwant\n%+v", got, want)
			}
		})
	}
}

// warnAt makes the sample at index i of each day a warn onset, with the
// Docker VM holding footprint GiB then.
// Samples recorded before the Ollama source existed replay as Ollama not
// running, not as unknown: their unaccounted memory stays known.
func TestReplayOfASampleWithoutOllama(t *testing.T) {
	s := samples.Sample{Host: &samples.Host{TotalBytes: 64 * gib, UsedBytes: u64(20 * gib), CompressorBytes: u64(0), CompressedBytes: u64(0)},
		Budget: &protocol.Budget{}}
	b := budget.Compute(suggest.Snapshot(s), budget.Params{})
	if b.UnaccountedBytes == nil {
		t.Fatalf("unaccounted unknown; unknown = %v", b.Unknown)
	}
}

func TestMinHeadroomFromWarnOnsets(t *testing.T) {
	onset := map[int]uint64{100: 10, 200: 11, 300: 12, 400: 13}
	ss := threeDays(func(s *samples.Sample, i int) {
		s.Engines = desktopVM(0, 0) // running throughout: no VM start
		if fp, ok := onset[i]; ok {
			s.Host.Pressure, s.Host.FreePercent = "warn", 38
			s.Engines = desktopVM(0, fp*gib)
		}
	})
	r := aggregate(ss)
	v := value(t, r, "min_headroom_gb")
	// Replayed with the suggested 5 GiB baseline: headroom at the onsets is
	// 64 − 5 − 10..13 = 49..46 GiB. p90 49 + 1 GiB margin.
	if !v.OK || v.GB != 50 || !strings.Contains(v.Rule, "12 warn onsets") {
		t.Fatalf("min headroom = %+v", v)
	}
	if !strings.Contains(strings.Join(r.Advice, "\n"), "warn at a median of 38% free") {
		t.Errorf("advice = %v", r.Advice)
	}
}

func TestMinHeadroomNeedsOnsets(t *testing.T) {
	v := value(t, aggregate(threeDays(func(*samples.Sample, int) {})), "min_headroom_gb")
	if v.OK || !strings.Contains(v.Why, "warn") {
		t.Fatalf("min headroom = %+v", v)
	}
}

func TestAnOnsetNeedsANormalSampleJustBefore(t *testing.T) {
	// Warn right after a gap (the Mac slept) is not an onset: what came
	// before is unknown.
	ss := threeDays(func(s *samples.Sample, i int) {
		if i >= 100 {
			s.T = s.T.Add(time.Hour)
		}
		if i == 100 {
			s.Host.Pressure = "warn"
		}
	})
	if v := value(t, aggregate(ss), "min_headroom_gb"); v.OK {
		t.Fatalf("counted onsets after a gap: %+v", v)
	}
}

func TestCriticalOnsetsFromWarnAndFromNormal(t *testing.T) {
	ss := threeDays(func(s *samples.Sample, i int) {
		switch i {
		case 100: // normal → warn → critical
			s.Host.Pressure, s.Host.FreePercent = "warn", 38
		case 101:
			s.Host.Pressure, s.Host.FreePercent = "critical", 12
		case 200: // normal → critical
			s.Host.Pressure, s.Host.FreePercent = "critical", 12
		}
	})
	adv := strings.Join(aggregate(ss).Advice, "\n")
	if !strings.Contains(adv, "turned critical at a median of 12% free (6 times)") {
		t.Fatalf("advice = %s", adv)
	}
}

// A warn onset recorded on 2026-10-18 (docs/baseline.md, "Warn onsets"): 47%
// free, nothing swapping, two 16 GiB Tart VMs and the Docker VM at its
// high-water mark. Replayed with the host baseline suggest learned then
// (23 GiB), today's rule gives a negative headroom (#311). The sample has no
// per-VM compressed share, so the test gives one: the VMs hold all the
// compressor's content but what it held before they booted, 3 GB
// compressed (docs/baseline.md, "An episode looks the same each time"),
// split between them by footprint.
func TestReplayedOnsetHasHeadroomOnceVMCompressionIsCredited(t *testing.T) {
	raw, err := os.ReadFile("testdata/onset-2026-10-18.json")
	if err != nil {
		t.Fatal(err)
	}
	var s samples.Sample
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	p := config.Defaults("/tmp").BudgetParams()
	p.HostBaselineBytes = 23 * gib
	headroom := func(s samples.Sample) int64 {
		b := budget.Compute(suggest.Snapshot(s), p)
		if b.HeadroomBytes == nil {
			t.Fatalf("headroom unknown; unknown = %v", b.Unknown)
		}
		return *b.HeadroomBytes
	}
	before := headroom(s)
	if h := before; h >= 0 {
		t.Fatalf("uncredited headroom %.1f GB, want negative as recorded", float64(h)/1e9)
	}

	ratio := float64(*s.Host.CompressedBytes) / float64(*s.Host.CompressorBytes)
	inVMs := float64(*s.Host.CompressedBytes) - 3e9*ratio
	fp := float64(s.Engines[0].VMFootprintBytes)
	for _, vm := range s.TartVMs {
		fp += float64(*vm.FootprintBytes)
	}
	share := func(footprint uint64) *uint64 { return u64(uint64(float64(footprint) / fp * inVMs)) }
	s.Engines[0].VMSwappedBytes = share(s.Engines[0].VMFootprintBytes)
	for i, vm := range s.TartVMs {
		s.TartVMs[i].SwappedBytes = share(*vm.FootprintBytes)
	}
	h := headroom(s)
	if h < 0 || s.Host.FreePercent != 47 {
		t.Fatalf("credited headroom %.1f GB at %d%% free, want ≥ 0", float64(h)/1e9, s.Host.FreePercent)
	}
	t.Logf("headroom %.1f GB uncredited, %.1f GB credited", float64(before)/1e9, float64(h)/1e9)
}

// vmRunning is threeDays with unaccounted GiB in use outside every component
// and a Docker VM limited to 31 GiB in a quarter of the samples. In two of
// them a day pressure is warn, and most of the VM is compressed: headroom is
// higher at warn than at normal pressure with the VM running (#338). Of the
// 1,438 samples a day at normal pressure, 358 have the VM.
func vmRunning(unaccounted uint64) []samples.Sample {
	return threeDays(func(s *samples.Sample, i int) {
		s.Budget.UnaccountedBytes = i64(int64(unaccounted * gib))
		if i%4 != 0 {
			return
		}
		s.Engines = desktopVM(31*gib, 8*gib)
		if i == 100 || i == 200 {
			s.Host.Pressure = "warn"
			s.Host.CompressorBytes, s.Host.CompressedBytes = u64(5*gib), u64(20*gib)
			s.Engines = desktopVM(31*gib, 24*gib)
			s.Engines[0].VMSwappedBytes = u64(20 * gib)
		}
	})
}

// Headroom at warn is above headroom at normal: no value separates them, so
// neither is usable (#338).
func TestValuesThatDenyAtNormalPressureAreNotUsable(t *testing.T) {
	r := aggregate(vmRunning(36))
	// 64 − 36 − 31 < 0 with the VM at normal pressure: 358 of 1,438 denied.
	if v := value(t, r, "host_baseline_gb"); v.OK ||
		v.Why != "not usable: 36 GB would deny a 1 GB start in 24.9% of the working time at normal pressure" {
		t.Errorf("baseline = %+v", v)
	}
	// Replayed without the vetoed baseline, headroom at the onsets is
	// 64 − (31 − 15 saved by compression) = 48, + 1 GiB margin.
	if v := value(t, r, "min_headroom_gb"); v.OK ||
		v.Why != "not usable: 49 GB would deny a 1 GB start in 24.9% of the working time at normal pressure" {
		t.Errorf("min headroom = %+v", v)
	}
}

// The baseline passes, and the floor learned with it does not (#338).
func TestABaselineThatPassesIsKeptWhenItsFloorFails(t *testing.T) {
	r := aggregate(vmRunning(5))
	if v := value(t, r, "host_baseline_gb"); !v.OK || v.GB != 5 ||
		!strings.HasSuffix(v.Rule, "; would deny a 1 GB start in 0.0% of the working time at normal pressure and 0.0% at warn") {
		t.Errorf("baseline = %+v", v)
	}
	// Headroom at the onsets is 64 − 5 − 16 = 43, + 1; with the VM at normal
	// pressure it is 64 − 5 − 31 = 28.
	if v := value(t, r, "min_headroom_gb"); v.OK ||
		v.Why != "not usable: 44 GB would deny a 1 GB start in 24.9% of the working time at normal pressure" {
		t.Errorf("min headroom = %+v", v)
	}
}

// modelLoads is threeDays with an LM Studio model of 45 GiB loaded in the
// samples at warn, ten a day from one onset, and in the first calm samples
// of each day's 1,430 at normal pressure.
func modelLoads(calm int) []samples.Sample {
	return threeDays(func(s *samples.Sample, i int) {
		warn := i >= 1000 && i < 1010
		if warn {
			s.Host.Pressure = "warn"
		}
		if warn || i < calm {
			s.LMStudio = &samples.LMStudio{FootprintBytes: u64(45 * gib), Models: []samples.Model{{Key: "big-model", SizeBytes: 45 * gib}}}
		}
	})
}

// When a component drives the onsets, headroom at warn is below headroom at
// normal pressure: the floor is kept, with what it costs and gains (#338).
func TestAFloorFromAComponentsOnsetsIsKept(t *testing.T) {
	// Headroom with the model is 64 − 5 − 45 = 14, + 1. 14 of 1,430 is 0.98%.
	v := value(t, aggregate(modelLoads(14)), "min_headroom_gb")
	if !v.OK || v.GB != 15 ||
		!strings.HasSuffix(v.Rule, "; would deny a 1 GB start in 1.0% of the working time at normal pressure and 100.0% at warn") {
		t.Errorf("min headroom = %+v", v)
	}
	// 15 of 1,430 is 1.05%, over the limit of 1%.
	if v := value(t, aggregate(modelLoads(15)), "min_headroom_gb"); v.OK || !strings.Contains(v.Why, "not usable: 15 GB") {
		t.Errorf("min headroom = %+v", v)
	}
}

// Without a sample at warn, the rule gives the share at normal pressure only.
func TestTheRuleOfAMacNeverAtWarn(t *testing.T) {
	v := value(t, aggregate(threeDays(func(*samples.Sample, int) {})), "host_baseline_gb")
	if !v.OK || !strings.HasSuffix(v.Rule, "; would deny a 1 GB start in 0.0% of the working time at normal pressure") {
		t.Fatalf("baseline = %+v", v)
	}
}

// The veto replays with the suggested overhead and idle sizes, not the
// current ones. Each case learns 30 GiB while a server or VM holds nothing,
// and in another quarter of the samples it holds 30 GiB of payload: with the
// learned size 64 − 5 − 60 < 0, without it 29 GiB is left.
func TestTheVetoReplaysTheSuggestedSizes(t *testing.T) {
	for key, c := range map[string]struct{ idle, loaded func(*samples.Sample) }{
		"docker_overhead_gb": {
			func(s *samples.Sample) { s.Engines = desktopVM(0, 30*gib) },
			func(s *samples.Sample) {
				s.Engines = desktopVM(0, 30*gib, samples.Container{Name: "db", MemoryBytes: 30 * gib})
			},
		},
		"lmstudio_idle_gb": {
			func(s *samples.Sample) { s.LMStudio = &samples.LMStudio{FootprintBytes: u64(30 * gib)} },
			func(s *samples.Sample) {
				s.LMStudio = &samples.LMStudio{FootprintBytes: u64(30 * gib), Models: []samples.Model{{Key: "m", SizeBytes: 30 * gib}}}
			},
		},
		"ollama_idle_gb": {
			func(s *samples.Sample) { s.Ollama = &samples.Ollama{FootprintBytes: u64(30 * gib)} },
			func(s *samples.Sample) {
				s.Ollama = &samples.Ollama{FootprintBytes: u64(30 * gib), Models: []samples.OllamaModel{{Name: "m", SizeBytes: 30 * gib}}}
			},
		},
	} {
		t.Run(key, func(t *testing.T) {
			r := aggregate(threeDays(func(s *samples.Sample, i int) {
				switch i % 4 {
				case 0:
					c.idle(s)
				case 1:
					c.loaded(s)
				}
			}))
			if v := value(t, r, key); !v.OK || v.GB != 30 {
				t.Fatalf("%s = %+v", key, v)
			}
			if v := value(t, r, "host_baseline_gb"); v.OK || !strings.Contains(v.Why, "in 25.0% of the working time") {
				t.Fatalf("baseline = %+v", v)
			}
		})
	}
}
