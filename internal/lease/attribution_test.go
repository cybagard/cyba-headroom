package lease_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/attribution"
	"github.com/cybagard/cyba-headroom/internal/lease"
	"github.com/cybagard/cyba-headroom/internal/policy"
	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// A container a worktree's docker run started, with no mount or compose
// dir to say whose it is, is placed under that worktree by its lease (#74).
func TestObservePlacesALeasedContainerUnderItsWorktree(t *testing.T) {
	b, _, _ := book(t)
	const w = "repo::/Users/dev/w/project-a"
	tick := func(cs ...protocol.Container) *protocol.Snapshot {
		s := snap()
		s.Orca.Worktrees = []protocol.Worktree{{ID: w, Path: "/Users/dev/w/project-a", Name: "A"}}
		s.Engines[0].Containers = cs
		a := attribution.Attribute(s)
		s.Attribution = &a
		b.Observe(s)
		return s
	}
	tick()
	d := b.Check(req(w, gib), snap(), cfg)
	if !d.Allow {
		t.Fatalf("check = %+v", d)
	}
	s := tick(protocol.Container{ID: "c1", Name: "app", MemoryBytes: gib / 2,
		Labels: map[string]string{protocol.LeaseLabel: d.LeaseID}})
	cs := s.Attribution.Worktrees[0].Containers
	if len(cs) != 1 || cs[0].ID != "c1" || cs[0].By != attribution.ByLease || s.Attribution.Worktrees[0].ContainerMemoryBytes != gib/2 ||
		len(s.Attribution.Unattributed.Containers) != 0 {
		t.Fatalf("attribution = %+v", s.Attribution)
	}
}

// A stack placed under its worktree only by its lease is not that
// worktree's to the book: an up of it again, once the lease ended, holds
// and binds nothing it would not without the lease (#74, B1).
func TestALeasePlacedStackIsNotHeldByTheNextUp(t *testing.T) {
	b, c, _ := book(t)
	const w = "repo::/Users/dev/w/project-a"
	tick := func(cs ...protocol.Container) *protocol.Snapshot {
		s := snap()
		s.Orca.Worktrees = []protocol.Worktree{{ID: w, Path: "/Users/dev/w/project-a", Name: "A",
			Agents: []protocol.Agent{{State: "working"}}}}
		s.Engines[0].Containers = cs
		a := attribution.Attribute(s)
		s.Attribution = &a
		b.Observe(read(s, c.t))
		return s
	}
	up := policy.Request{Worktree: w, Kind: "compose", Op: "up", Command: "docker compose up", CostBytes: gib, Target: "app", OnEngine: true}
	db := protocol.Container{ID: "db", Name: "db", MemoryBytes: gib, Labels: map[string]string{
		protocol.ComposeProjectLabel: "app", protocol.ComposeWorkingDirLabel: "/Users/dev/elsewhere"}}
	tick()
	if d := b.Check(up, snap(), cfg); !d.Allow {
		t.Fatalf("first up = %+v", d)
	}
	c.t = c.t.Add(5 * time.Second)
	s := tick(db) // it uses the cost: the lease ends
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v", l)
	}
	if cs := s.Attribution.Worktrees[0].Containers; len(cs) != 1 || cs[0].By != attribution.ByLease {
		t.Fatalf("db not placed by its lease: %+v", s.Attribution)
	}
	d := b.Check(up, snap(), cfg)
	if !d.Allow {
		t.Fatalf("second up = %+v", d)
	}
	if k := lease.Bound(b, d.LeaseID); len(k) != 0 {
		t.Fatalf("second up's lease bound %v at its check", k)
	}
	c.t = c.t.Add(5 * time.Second)
	tick(db)
	if k := lease.Bound(b, d.LeaseID); len(k) != 0 {
		t.Fatalf("second up's lease bound %v", k)
	}
}

// A container docker create made and docker start started, with no mount or
// compose dir to say whose it is, is its maker's: the worktree whose
// create's lease the start inherits (#404). A start by ID claims nothing
// for its own worktree (#89), and evidence decides before any lease.
func TestObservePlacesACreatedContainerUnderItsMaker(t *testing.T) {
	const a, z = "repo::/Users/dev/w/project-a", "repo::/Users/dev/w/project-b"
	type made struct {
		by     string // the worktree that creates it, "" for a manual create
		mount  string // a bind mount's source
		forgot bool   // the book no longer knows the create's lease
		want   string // where it is placed, "" for unattributed
	}
	for name, tc := range map[string]struct {
		starter string
		wait    time.Duration // from the creates to the start
		made    []made
	}{
		"started by its maker":           {starter: a, made: []made{{by: a, want: a}}},
		"started by another worktree":    {starter: z, made: []made{{by: a, want: a}}},
		"a manual create":                {starter: a, made: []made{{by: "", want: ""}}},
		"a start that inherits no lease": {starter: a, made: []made{{by: a, forgot: true, want: ""}}},
		"a mount in another worktree":    {starter: a, made: []made{{by: a, mount: "/Users/dev/w/project-b/data", want: z}}},
		"two makers, one start":          {starter: a, made: []made{{by: a, want: a}, {by: z, want: z}}},
		"the create's lease lapsed":      {starter: z, wait: 3 * time.Minute, made: []made{{by: a, want: a}}},
	} {
		for _, evented := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/start event %v", name, evented), func(t *testing.T) {
				b, c, _ := book(t)
				tick := func(cs ...protocol.Container) *protocol.Snapshot {
					s := snap()
					s.Orca.Worktrees = []protocol.Worktree{{ID: a, Path: "/Users/dev/w/project-a", Name: "A"}, {ID: z, Path: "/Users/dev/w/project-b", Name: "B"}}
					s.Engines[0].Containers = cs
					at := attribution.Attribute(s)
					s.Attribution = &at
					b.Observe(read(s, c.t))
					return s
				}
				tick()
				var cs []protocol.Container
				var xs []*mcont
				for i, m := range tc.made {
					cr := req(m.by, gib)
					cr.Op, cr.Command = "create", "docker create x"
					d := b.Check(cr, snap(), cfg)
					if !d.Allow || d.LeaseID == "" {
						t.Fatalf("create = %+v", d)
					}
					id := fmt.Sprintf("c%d", i+1)
					x := protocol.Container{ID: id, Name: id, MemoryBytes: gib / 4, Labels: map[string]string{protocol.LeaseLabel: d.LeaseID}}
					if m.mount != "" {
						x.Mounts = []string{m.mount}
					}
					cs = append(cs, x)
					xs = append(xs, &mcont{id: id, labels: x.Labels})
					if m.forgot && !b.Release(d.LeaseID) {
						t.Fatal("the create's lease was not open")
					}
				}
				if tc.wait > 0 {
					c.t = c.t.Add(tc.wait)
					tick()
				}
				c.t = c.t.Add(time.Second)
				if d := b.Check(startReq(tc.starter, xs...), snap(), cfg); !d.Allow || d.LeaseID == "" {
					t.Fatalf("start = %+v", d)
				}
				c.t = c.t.Add(time.Second)
				if evented {
					for _, x := range cs {
						b.ContainerEvent("start", x.ID, x.Name, x.Labels)
					}
				}
				c.t = c.t.Add(time.Second)
				got := placedIn(tick(cs...))
				for i, m := range tc.made {
					if w := got[cs[i].ID]; w != m.want {
						t.Errorf("%s is placed under %q, want %q", cs[i].ID, w, m.want)
					}
				}
			})
		}
	}
}

// placedIn maps each container s attributes to its worktree.
func placedIn(s *protocol.Snapshot) map[string]string {
	in := map[string]string{}
	for _, w := range s.Attribution.Worktrees {
		for _, c := range w.Containers {
			in[c.ID] = w.ID
		}
	}
	return in
}

// A created container that crashes after its start stays its maker's when
// it runs again, and only its maker's compose lease may bind it then
// (Book.bindsAfterCrash): not the one of the worktree that started it.
func TestACreatedContainerBackAfterACrashIsItsMakers(t *testing.T) {
	for up, binds := range map[string]bool{"": false, "w1": true, "w2": false} {
		t.Run("up in "+up, func(t *testing.T) {
			b, c, _ := book(t)
			tick := func(cs ...protocol.Container) *protocol.Snapshot {
				c.t = c.t.Add(time.Second)
				s := snap()
				s.Engines[0].Containers = cs
				b.Observe(read(s, c.t))
				return s
			}
			tick()
			cr := req("w1", gib)
			cr.Op, cr.Command = "create", "docker create -l com.docker.compose.project=app x"
			made := b.Check(cr, snap(), cfg)
			x := protocol.Container{ID: "c1", Name: "c1", MemoryBytes: gib / 4,
				Labels: map[string]string{protocol.LeaseLabel: made.LeaseID, protocol.ComposeProjectLabel: "app"}}
			b.Check(startReq("w2", &mcont{id: "c1", labels: x.Labels}), snap(), cfg)
			b.ContainerEvent("start", x.ID, x.Name, x.Labels)
			tick(x)
			c.t = c.t.Add(time.Second)
			b.ContainerEvent("die", x.ID, x.Name, x.Labels) // no stop before it: a crash
			var id string
			if up != "" {
				c.t = c.t.Add(time.Second)
				d := b.Check(policy.Request{Worktree: up, Kind: "compose", Op: "up", Command: "docker compose -p app up -d", CostBytes: gib, Target: "app", OnEngine: true}, snap(), cfg)
				if id = d.LeaseID; id == "" {
					t.Fatalf("up = %+v", d)
				}
			}
			c.t = c.t.Add(time.Second)
			b.ContainerEvent("start", x.ID, x.Name, x.Labels)
			s := tick(x)
			if got := len(lease.Bound(b, id)) > 0; got != binds {
				t.Errorf("the up's lease binds it: %v, want %v", got, binds)
			}
			if got := placedIn(s)["c1"]; got != "w1" {
				t.Errorf("c1 is placed under %q, want its maker w1", got)
			}
			if u := b.Ungated(); len(u) != 0 {
				t.Errorf("ungated = %+v, want none: its start was checked", u)
			}
		})
	}
}
