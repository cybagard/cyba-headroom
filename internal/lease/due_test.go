package lease_test

import (
	"reflect"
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
			b.Settle(d.LeaseID, tc.states, t0)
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
				b.Settle(b.List()[0].ID, nil, t0)
				b.Observe(snap())
				if strings.Contains(log(), "never appeared") {
					t.Errorf("warned of a call that was refused: %s", log())
				}
			}
		})
	}
}

// Only a labelled docker run or create, on the engine the daemon reads,
// whose process exited is asked about.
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

// A lease that binds while its container is looked up is left alone, to be
// asked about again, and so is one another check's lookup kept.
func TestSettlingLeavesABoundOrKeptLease(t *testing.T) {
	b, _, _ := exited(t)
	d := b.Check(call("w1", "run", gib), snap(), cfg)
	b.Due()
	b.ContainerEvent("start", "C", "c", map[string]string{protocol.LeaseLabel: d.LeaseID})
	b.Settle(d.LeaseID, nil, t0)
	if bound := lease.Bound(b, d.LeaseID); !slices.Equal(bound, []string{"container:C"}) {
		t.Errorf("bound = %v, want its container still", bound)
	}
	if due := b.Due(); !slices.Equal(due, []string{d.LeaseID}) {
		t.Errorf("due = %v, want it asked about again (#406)", due)
	}

	b, _, _ = exited(t)
	d = b.Check(call("w1", "run", gib), snap(), cfg)
	b.Settle(d.LeaseID, []string{"running"}, t0)
	b.Settle(d.LeaseID, nil, t0)
	if len(b.List()) != 1 {
		t.Error("a kept lease was ended by another lookup")
	}
}

// Two checks may settle one lease: it ends once, and vouches once.
func TestALeaseEndsOnce(t *testing.T) {
	b, _, log := exited(t)
	b.Observe(snap())
	d := b.Check(call("w1", "run", gib), snap(), cfg)
	b.Settle(d.LeaseID, nil, t0)
	b.Settle(d.LeaseID, nil, t0)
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
	b.Settle(d.LeaseID, nil, t0)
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
	b.Settle(d.LeaseID, []string{"created"}, t0)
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

// boundRun is a docker run's lease in b, bound by its container C's start
// event, and C as a reading lists it.
func boundRun(t *testing.T, b *lease.Book, clk *clock) (id string, c protocol.Container) {
	t.Helper()
	d := b.Check(call("w1", "run", 5*gib), snap(), cfg)
	c = protocol.Container{ID: "C", Name: "c", Labels: map[string]string{protocol.LeaseLabel: d.LeaseID}}
	clk.t = clk.t.Add(time.Second)
	b.ContainerEvent("start", c.ID, c.Name, c.Labels)
	if bound := lease.Bound(b, d.LeaseID); !slices.Equal(bound, []string{"container:C"}) {
		t.Fatalf("bound = %v, want C", bound)
	}
	clk.t = clk.t.Add(time.Second)
	return d.LeaseID, c
}

// A run whose CLI exited is asked about though its container's start bound
// its lease: its die may not have come yet (#406). So is one a reading
// listed since, which drops the start event.
func TestAnExitedBoundRunIsDue(t *testing.T) {
	for _, listed := range []bool{false, true} {
		b, clk, _ := exited(t)
		id, c := boundRun(t, b, clk)
		if listed {
			b.Observe(running(clk, c))
		}
		if due := b.Due(); !slices.Equal(due, []string{id}) {
			t.Errorf("listed %v: due = %v, want %s", listed, due, id)
		}
	}
}

// running is a reading begun now that lists cs beside snap's.
func running(clk *clock, cs ...protocol.Container) *protocol.Snapshot {
	s := snap()
	s.CollectedAt = clk.t
	s.Engines[0].Containers = append(s.Engines[0].Containers, cs...)
	return s
}

// A bound run whose container ended holds no room, before its die comes:
// another worktree's call is allowed at once. One whose container runs, is
// paused or restarts is kept, and its die ends it (#406).
func TestAnEndedBoundRunHoldsNoRoom(t *testing.T) {
	for _, tc := range []struct {
		states []string
		keep   bool
	}{
		{nil, false}, // --rm
		{[]string{"exited"}, false},
		{[]string{"running"}, true},
		{[]string{"paused"}, true},
		{[]string{"restarting"}, true},
	} {
		b, clk, _ := exited(t)
		id, c := boundRun(t, b, clk)
		b.Settle(id, tc.states, clk.t)
		if due := b.Due(); len(due) != 0 {
			t.Errorf("%v: due again: %v", tc.states, due)
		}
		if kept := len(b.List()) == 1; kept != tc.keep {
			t.Errorf("%v: kept = %v, want %v", tc.states, kept, tc.keep)
		}
		if tc.keep {
			b.ContainerEvent("die", c.ID, c.Name, c.Labels)
		}
		if d := b.Check(call("w2", "create", 5*gib), snap(), cfg); !d.Allow {
			t.Errorf("%v: another worktree's create: %+v", tc.states, d)
		}
	}
}

// A run's end by the engine's word is its die's: the die, when it comes,
// changes nothing, and a restart is judged as after the die alone (#406).
func TestTheDieAfterAnEndedRunChangesNothing(t *testing.T) {
	type outcome struct {
		leases, bound int
		ungated       []string
		warned        bool
	}
	for name, restart := range map[string]func(*lease.Book, protocol.Container) string{
		"no restart": func(*lease.Book, protocol.Container) string { return "" },
		"unchecked":  func(*lease.Book, protocol.Container) string { return "" },
		"by docker start": func(b *lease.Book, c protocol.Container) string {
			return b.Check(policy.Request{Worktree: "w2", Kind: "container", Op: "start", Command: "docker start c", Target: "c",
				ContainerID: c.ID, CostBytes: gib, OnEngine: true}, snap(), cfg).LeaseID
		},
	} {
		run := func(settle, die bool) outcome {
			b, clk, log := exited(t)
			b.Observe(snap())
			id, c := boundRun(t, b, clk)
			if settle {
				b.Settle(id, []string{"exited"}, clk.t)
				clk.t = clk.t.Add(time.Millisecond)
			}
			if die {
				b.ContainerEvent("die", c.ID, c.Name, c.Labels)
			}
			clk.t = clk.t.Add(time.Second)
			started := restart(b, c)
			s := snap()
			s.CollectedAt = clk.t
			if name != "no restart" {
				b.ContainerEvent("start", c.ID, c.Name, c.Labels)
				clk.t = clk.t.Add(time.Second)
				s = running(clk, c)
			}
			b.Observe(s)
			var o outcome
			o.leases, o.warned = len(b.List()), strings.Contains(log(), "WARN")
			if started != "" {
				o.bound = len(lease.Bound(b, started))
			}
			for _, u := range b.Ungated() {
				o.ungated = append(o.ungated, u.Name)
			}
			return o
		}
		want := run(false, true)
		if name == "by docker start" && want.bound != 1 {
			t.Fatalf("setup: the start's lease bound %d", want.bound)
		}
		if got := run(true, true); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want as after the die alone: %+v", name, got, want)
		}
	}
}

// A reading begun before a run ended may list its container still: it is
// not ungated, and a call checked since does not bind it (#406).
func TestAReadingBegunBeforeAnEndedRunIsStale(t *testing.T) {
	for _, die := range []bool{false, true} {
		b, clk, log := exited(t)
		b.Observe(snap())
		id, c := boundRun(t, b, clk)
		stale := running(clk, c)
		clk.t = clk.t.Add(time.Second)
		b.Settle(id, nil, clk.t)
		clk.t = clk.t.Add(time.Millisecond)
		if die {
			b.ContainerEvent("die", c.ID, c.Name, c.Labels)
		}
		next := b.Check(policy.Request{Worktree: "w2", Kind: "container", Op: "start", Command: "docker start c", Target: "c",
			CostBytes: gib, OnEngine: true}, snap(), cfg)
		b.Observe(stale)
		if u := b.Ungated(); len(u) != 0 || strings.Contains(log(), "ungated") {
			t.Errorf("die %v: ungated = %+v: %s", die, u, log())
		}
		// Had it bound C, which is gone, it would have ended.
		if bound := lease.Bound(b, next.LeaseID); len(bound) != 0 || len(b.List()) != 1 {
			t.Errorf("die %v: the next call's lease bound %v, open %+v", die, bound, b.List())
		}
	}
}

// An event of its container at or after the ask is newer than the answer,
// even once a reading dropped it: the lease stays, and is asked about again
// (#406).
func TestAnEventSinceTheAskWins(t *testing.T) {
	for name, after := range map[string]time.Duration{"at the ask": 0, "after it": time.Millisecond} {
		for _, states := range [][]string{nil, {"exited"}, {"running"}} {
			b, clk, _ := exited(t)
			id, c := boundRun(t, b, clk)
			asked := clk.t
			clk.t = clk.t.Add(after)
			b.ContainerEvent("start", c.ID, c.Name, c.Labels)
			clk.t = clk.t.Add(time.Millisecond)
			b.Observe(running(clk, c))
			b.Settle(id, states, asked)
			if due := b.Due(); len(b.List()) != 1 || !slices.Equal(due, []string{id}) {
				t.Errorf("%s, %v: leases %+v, due %v, want it open and due", name, states, b.List(), due)
			}
		}
	}
	b, clk, _ := exited(t)
	id, _ := boundRun(t, b, clk)
	asked := clk.t
	b.ContainerEvent("kill", "C", "c", map[string]string{"signal": "15"})
	b.Settle(id, nil, asked)
	if len(b.List()) != 1 {
		t.Error("a kill since the ask did not win")
	}
}

// Not asked about: a run whose CLI runs, a bound create, and a lease that
// bound two containers, adopted its own, or bound it by a reading alone
// (#406).
func TestABoundLeaseThatIsNotDue(t *testing.T) {
	for name, tc := range map[string]struct {
		op    string
		alive bool
		then  func(b *lease.Book, id string)
	}{
		"live process":   {op: "run", alive: true},
		"create":         {op: "create"},
		"two containers": {op: "run", then: func(b *lease.Book, id string) { lease.Bind(b, id, "D", false) }},
		"adopted":        {op: "run", then: func(b *lease.Book, id string) { lease.Bind(b, id, "C", true) }},
	} {
		t.Run(name, func(t *testing.T) {
			b, _, _ := book(t)
			lease.SetAlive(b, func(int) bool { return tc.alive })
			id := b.Check(call("w1", tc.op, gib), snap(), cfg).LeaseID
			b.ContainerEvent("start", "C", "c", map[string]string{protocol.LeaseLabel: id})
			if tc.then != nil {
				tc.then(b, id)
			}
			if due := b.Due(); len(due) != 0 {
				t.Errorf("due = %v, want none", due)
			}
		})
	}
	t.Run("only a reading bound it", func(t *testing.T) {
		b, clk, _ := exited(t)
		b.Observe(snap())
		id := b.Check(call("w1", "run", gib), snap(), cfg).LeaseID
		b.Observe(running(clk, protocol.Container{ID: "C", Name: "c", Labels: map[string]string{protocol.LeaseLabel: id}}))
		if bound := lease.Bound(b, id); len(bound) != 1 {
			t.Fatalf("setup: bound %v", bound)
		}
		if due := b.Due(); len(due) != 0 {
			t.Errorf("due = %v, want none", due)
		}
	})
}
