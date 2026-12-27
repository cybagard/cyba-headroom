package lease_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/lease"
	"github.com/cybagard/cyba-headroom/internal/policy"
	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// call is a docker run or create (op) through the shim, as process 20, on
// the engine the daemon reads.
func call(wt, op string, cost uint64) policy.Request {
	r := req(wt, cost)
	r.Op, r.Command, r.PID, r.OnEngine = op, "docker "+op+" x", 20, true
	return r
}

// exited is a book whose calls' processes have all exited.
func exited(t *testing.T) (*lease.Book, *clock, func() string) {
	t.Helper()
	b, clk, log := book(t)
	lease.SetAlive(b, func(int) bool { return false })
	return b, clk, log.String
}

// Once its docker CLI has exited, what the engine says of its container
// keeps or ends a run's or create's lease, as measured on Docker 29.10.2
// (#397): one that will not start holds no room.
func TestAnExitedCallsContainerSettlesItsLease(t *testing.T) {
	for _, tc := range []struct {
		name, op string
		states   []string
		keep     bool
	}{
		{"create that worked", "create", []string{"created"}, true},
		{"create started and ended since", "create", []string{"exited"}, true},
		{"create refused: name taken, no image, unknown flag", "create", nil, false},
		{"run -d that worked", "run", []string{"running"}, true},
		{"run whose CLI was killed", "run", []string{"running"}, true},
		{"run paused", "run", []string{"paused"}, true},
		{"run restarting", "run", []string{"restarting"}, true},
		{"run --rm that ended; run refused: name taken, no image, bad mount", "run", nil, false},
		{"run: command not found, port taken, no such network", "run", []string{"created"}, false},
		{"run that ended", "run", []string{"exited"}, false},
		{"run whose container is dead", "run", []string{"dead"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, clk, log := exited(t)
			d := b.Check(call("w1", tc.op, 5*gib), snap(), cfg)
			if due := b.Due(); !slices.Equal(due, []string{d.LeaseID}) {
				t.Fatalf("due = %v, want %s", due, d.LeaseID)
			}
			b.Settle(d.LeaseID, tc.states)
			if due := b.Due(); len(due) != 0 {
				t.Errorf("due again: %v", due)
			}
			if kept := len(b.List()) == 1; kept != tc.keep {
				t.Errorf("kept = %v, want %v", kept, tc.keep)
			}
			// Room for one: 8 GiB, 5 of it the first's while it is held.
			if next := b.Check(call("w2", "create", 5*gib), snap(), cfg); next.Allow == tc.keep {
				t.Errorf("another worktree's create: %+v", next)
			}
			if !tc.keep {
				clk.t = t0.Add(3 * time.Minute)
				b.Settle(b.List()[0].ID, nil)
				b.Observe(snap())
				if strings.Contains(log(), "never appeared") {
					t.Errorf("warned of a call that was refused: %s", log())
				}
			}
		})
	}
}

// Only a labelled docker run or create, on the engine the daemon reads,
// that has bound nothing and whose process exited is asked about.
func TestOnlyAnExitedRunOrCreateIsDue(t *testing.T) {
	for name, change := range map[string]func(*policy.Request){
		"still running (a slow pull)": func(r *policy.Request) { r.PID = 30 },
		"no PID (an older shim)":      func(r *policy.Request) { r.PID = 0 },
		"not labelled":                func(r *policy.Request) { r.Labelled = false },
		"another engine":              func(r *policy.Request) { r.OnEngine = false },
		"tart run":                    func(r *policy.Request) { r.Kind, r.Op, r.Labelled, r.Target = "tart", "", false, "vm" },
	} {
		t.Run(name, func(t *testing.T) {
			b, _, _ := book(t)
			lease.SetAlive(b, func(pid int) bool { return pid == 30 })
			r := call("w1", "run", gib)
			change(&r)
			d := b.Check(r, snap(), cfg)
			if d.LeaseID == "" {
				t.Fatalf("no lease: %+v", d)
			}
			if due := b.Due(); len(due) != 0 {
				t.Errorf("due = %v, want none", due)
			}
		})
	}
}

// A lease that binds while its container is looked up is left alone, and so
// is one another check's lookup kept.
func TestSettlingLeavesABoundOrKeptLease(t *testing.T) {
	b, _, _ := exited(t)
	d := b.Check(call("w1", "run", gib), snap(), cfg)
	b.Due()
	b.ContainerEvent("start", "C", "c", map[string]string{protocol.LeaseLabel: d.LeaseID})
	b.Settle(d.LeaseID, nil)
	if bound := lease.Bound(b, d.LeaseID); !slices.Equal(bound, []string{"container:C"}) {
		t.Errorf("bound = %v, want its container still", bound)
	}
	if due := b.Due(); len(due) != 0 {
		t.Errorf("a bound lease is due: %v", due)
	}

	b, _, _ = exited(t)
	d = b.Check(call("w1", "run", gib), snap(), cfg)
	b.Settle(d.LeaseID, []string{"running"})
	b.Settle(d.LeaseID, nil)
	if len(b.List()) != 1 {
		t.Error("a kept lease was ended by another lookup")
	}
}

// Two checks may settle one lease: it ends once, and vouches once.
func TestALeaseEndsOnce(t *testing.T) {
	b, _, log := exited(t)
	b.Observe(snap())
	d := b.Check(call("w1", "run", gib), snap(), cfg)
	b.Settle(d.LeaseID, nil)
	b.Settle(d.LeaseID, nil)
	s := snap()
	s.Engines[0].Containers = append(s.Engines[0].Containers,
		protocol.Container{ID: "C", Name: "c", Labels: map[string]string{protocol.LeaseLabel: d.LeaseID}},
		protocol.Container{ID: "D", Name: "d", Labels: map[string]string{protocol.LeaseLabel: d.LeaseID}})
	b.Observe(s)
	if u := b.Ungated(); len(u) != 1 {
		t.Errorf("ungated = %+v, want one of the two: %s", u, log())
	}
}

// A container that comes after its lease ended is its call's, not ungated.
func TestAnEndedLeaseVouchesForItsContainer(t *testing.T) {
	b, _, log := exited(t)
	b.Observe(snap())
	d := b.Check(call("w1", "run", gib), snap(), cfg)
	b.Settle(d.LeaseID, nil)
	s := snap()
	s.Engines[0].Containers = append(s.Engines[0].Containers,
		protocol.Container{ID: "C", Name: "c", Labels: map[string]string{protocol.LeaseLabel: d.LeaseID}})
	b.Observe(s)
	if u := b.Ungated(); len(u) != 0 || strings.Contains(log(), "ungated") {
		t.Errorf("ungated = %+v: %s", u, log())
	}
}

// docker start of a run's container that did not start (its port was
// taken) takes the ended lease over, at the larger of the two costs.
func TestAStartTakesAnEndedLeaseOver(t *testing.T) {
	b, _, _ := exited(t)
	d := b.Check(call("w1", "run", 5*gib), snap(), cfg)
	b.Settle(d.LeaseID, []string{"created"})
	start := policy.Request{Worktree: "w1", Kind: "container", Op: "start", Command: "docker start c", Target: "c",
		ContainerID: "C", TakesOver: d.LeaseID, OnEngine: true}
	if d := b.Check(start, snap(), cfg); !d.Allow || d.CostBytes != 5*gib {
		t.Fatalf("start = %+v, want the run's 5 GiB", d)
	}
}

// An unlabelled call has no more of a key for its PID: its lease ends
// quietly at its timeout.
func TestAPIDIsNoContainersKey(t *testing.T) {
	b, clk, log := exited(t)
	r := call("w1", "run", gib)
	r.Labelled = false
	b.Check(r, snap(), cfg)
	clk.t = t0.Add(3 * time.Minute)
	b.Observe(snap())
	if strings.Contains(log(), "never appeared") {
		t.Errorf("warned: %s", log())
	}
}
