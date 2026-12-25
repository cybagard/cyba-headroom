package suggest

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/cybagard/cyba-headroom/internal/budget"
	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/samples"
	"github.com/cybagard/cyba-headroom/internal/units"
)

// replayed is what the veto keeps of a sample: its headroom as a function of
// the budget parameters suggest learns, which are known only after the last
// sample. Weeks of whole samples would not fit in memory.
type replayed struct {
	total uint64
	// fixed is what the components reserve that no learned parameter moves.
	fixed uint64
	parts []part
}

// part is one component's reservation as its learned parameter x varies:
// max(floor, rest + x). budget.Compute reserves an engine's VM, LM Studio and
// Ollama so.
type part struct {
	param       param
	floor, rest int64
}

type param uint8

const (
	dockerOverhead param = iota
	lmStudioIdle
	ollamaIdle
)

// replayed computes s's budget with each learned parameter at 0, which gives
// a part's floor, and at the config's limit, which gives its rest.
func (a *Aggregator) replayed(s samples.Sample) replayed {
	snap := Snapshot(s)
	p := a.o.Current
	p.HostBaselineBytes, p.DockerOverheadBytes, p.LMStudioIdleBytes, p.OllamaIdleBytes = 0, 0, 0, 0
	low := budget.Compute(snap, p)
	top := config.GiB(config.MaxBudgetGB)
	p.DockerOverheadBytes, p.LMStudioIdleBytes, p.OllamaIdleBytes = top, top, top
	high := budget.Compute(snap, p)
	out := replayed{total: low.TotalBytes}
	for i, c := range low.Components {
		if high.Components[i].ReservedBytes == c.ReservedBytes {
			out.fixed = units.AddSat(out.fixed, c.ReservedBytes)
			continue
		}
		// Only the engines, LM Studio and Ollama can move.
		which := dockerOverhead
		switch c.Name {
		case "lmstudio":
			which = lmStudioIdle
		case "ollama":
			which = ollamaIdle
		}
		out.parts = append(out.parts, part{which, int64(c.ReservedBytes), int64(high.Components[i].ReservedBytes) - int64(top)})
	}
	return out
}

// headroom is the headroom budget.Compute gives the sample with p.
func (r replayed) headroom(p budget.Params) int64 {
	reserved := r.fixed
	for _, c := range r.parts {
		x := p.DockerOverheadBytes
		switch c.param {
		case lmStudioIdle:
			x = p.LMStudioIdleBytes
		case ollamaIdle:
			x = p.OllamaIdleBytes
		}
		reserved = units.AddSat(reserved, uint64(max(c.floor, c.rest+int64(x))))
	}
	return int64(r.total) - int64(units.AddSat(reserved, p.HostBaselineBytes))
}

// denied is the share of rs in which the headroom rule (policy.Decide)
// denies a start with p and the floor minHeadroom, no lease open; 0 if rs is
// empty.
func (a *Aggregator) denied(rs []replayed, p budget.Params, minHeadroom uint64) float64 {
	if len(rs) == 0 {
		return 0
	}
	n := 0
	for _, r := range rs {
		if r.headroom(p)-int64(a.o.StartBytes) < int64(minHeadroom) {
			n++
		}
	}
	return float64(n) / float64(len(rs))
}

// veto makes v not usable if, with p and minHeadroom, a start would be denied
// in more than maxFalseDenies of the working samples at normal pressure.
// Otherwise it adds the shares at normal and at warn to v's rule.
func (a *Aggregator) veto(v Value, p budget.Params, minHeadroom uint64) Value {
	if !v.OK {
		return v
	}
	start := strconv.FormatFloat(float64(a.o.StartBytes)/(1<<30), 'f', -1, 64)
	calm := a.denied(a.calm, p, minHeadroom)
	if calm > maxFalseDenies {
		v.OK = false
		v.Why = fmt.Sprintf("not usable: %s GB would deny a %s GB start in %.1f%% of the working time at normal pressure",
			strconv.FormatFloat(v.GB, 'f', -1, 64), start, 100*calm)
		return v
	}
	v.Rule += fmt.Sprintf("; would deny a %s GB start in %.1f%% of the working time at normal pressure", start, 100*calm)
	if len(a.warn) > 0 {
		v.Rule += fmt.Sprintf(" and %.1f%% at warn", 100*a.denied(a.warn, p, minHeadroom))
	}
	return v
}

// Snapshot rebuilds the budget inputs of a recorded sample, so budget.Compute
// can replay it with other parameters: the headroom a new config would have
// shown at that moment. A section the sample lacks is "not running", unless
// the recorded budget listed its source as unknown.
func Snapshot(s samples.Sample) *protocol.Snapshot {
	out := &protocol.Snapshot{CollectedAt: s.T}
	var unknown []string
	if s.Budget != nil {
		unknown = s.Budget.Unknown
	}
	known := func(name string) bool { return !slices.Contains(unknown, name) }

	if h := s.Host; h != nil {
		out.Host = &protocol.Host{
			TotalBytes: h.TotalBytes, UsedBytes: h.UsedBytes,
			CompressorBytes: h.CompressorBytes, CompressedBytes: h.CompressedBytes,
			Pressure: h.Pressure, FreePercent: h.FreePercent, SwapUsedBytes: h.SwapUsedBytes,
		}
	}
	if known("docker") {
		out.Engines = []protocol.Engine{}
		for _, se := range s.Engines {
			e := protocol.Engine{Kind: se.Kind, Socket: se.Socket, Machine: se.Machine, Running: se.Running, VMRunning: se.VMRunning,
				VMLimitBytes: se.VMLimitBytes, VMFootprintBytes: se.VMFootprintBytes, VMSwappedBytes: se.VMSwappedBytes}
			if se.VMUnknown {
				e.VMError = "unknown when recorded"
			}
			for _, c := range se.Containers {
				e.Containers = append(e.Containers, protocol.Container{Name: c.Name, MemoryBytes: c.MemoryBytes})
			}
			out.Engines = append(out.Engines, e)
		}
	}
	// The podman and vms sections are absent while none runs, so, as in
	// budget.Compute, only a source never read makes them unknown.
	for _, name := range []string{"podman", "vms"} {
		if !known(name) {
			if out.Sources == nil {
				out.Sources = map[string]protocol.SourceStatus{}
			}
			out.Sources[name] = protocol.SourceStatus{}
		}
	}
	if len(s.Podman) > 0 {
		out.Podman = &protocol.Podman{}
		for _, vm := range s.Podman {
			out.Podman.VMs = append(out.Podman.VMs, protocol.PodmanVM{Machine: vm.Machine, PID: vm.PID, FootprintBytes: vm.FootprintBytes, SwappedBytes: vm.SwappedBytes})
		}
	}
	if len(s.OtherVMs) > 0 {
		out.VMs = &protocol.VMs{}
		for _, vm := range s.OtherVMs {
			out.VMs.Other = append(out.VMs.Other, protocol.OtherVM{PID: vm.PID, Name: vm.Name, FootprintBytes: vm.FootprintBytes, SwappedBytes: vm.SwappedBytes})
		}
	}
	if known("tart") {
		out.Tart = &protocol.Tart{Installed: true}
		for _, vm := range s.TartVMs {
			out.Tart.VMs = append(out.Tart.VMs, protocol.TartVM{Name: vm.Name, MemoryBytes: vm.MemoryBytes, FootprintBytes: vm.FootprintBytes, SwappedBytes: vm.SwappedBytes})
		}
	}
	if known("lmstudio") {
		out.LMStudio = &protocol.LMStudio{}
		if l := s.LMStudio; l != nil {
			out.LMStudio = &protocol.LMStudio{Installed: true, Running: true, FootprintBytes: l.FootprintBytes}
			for _, m := range l.Models {
				out.LMStudio.Models = append(out.LMStudio.Models, protocol.LoadedModel{Key: m.Key, SizeBytes: m.SizeBytes})
			}
		}
	}
	if known("ollama") {
		out.Ollama = &protocol.Ollama{}
		if o := s.Ollama; o != nil {
			out.Ollama = &protocol.Ollama{Installed: true, Running: true, FootprintBytes: o.FootprintBytes}
			if o.ModelsUnknown {
				out.Ollama.ModelsError = "unknown when recorded"
			}
			for _, m := range o.Models {
				out.Ollama.Models = append(out.Ollama.Models, protocol.OllamaModel{Name: m.Name, SizeBytes: m.SizeBytes})
			}
		}
	}
	return out
}
