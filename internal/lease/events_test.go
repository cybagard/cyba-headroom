package lease_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/lease"
	"github.com/cybagard/cyba-headroom/internal/policy"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/source/docker"
)

// docker run --rm alpine true: its container starts and exits between two
// readings. Docker's events bind it, and its exit ends the lease at once,
// with no "never appeared" warning (#67).
func TestAContainerOnlyEventsSawEndsItsLease(t *testing.T) {
	b, c, log := book(t)
	b.Observe(snap())
	d := b.Check(req("w1", 2*gib), snap(), cfg)
	b.ContainerEvent("start", "Q", "quick", map[string]string{protocol.LeaseLabel: d.LeaseID})
	b.ContainerEvent("die", "Q", "quick", map[string]string{protocol.LeaseLabel: d.LeaseID})
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v, want none", l)
	}
	c.t = c.t.Add(3 * 60e9)
	b.Observe(snap())
	if strings.Contains(log.String(), "never appeared") {
		t.Fatalf("log: %s", log)
	}
}

// podman run --rm alpine true, as Podman's /events streams it (recorded,
// testdata/events-podman.jsonl): the same start and die end its lease at
// once, with no "never appeared" warning (#67).
func TestAPodmanRunOnlyEventsSawEndsItsLease(t *testing.T) {
	f, err := os.ReadFile("../source/docker/testdata/events-podman.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	b, c, log := book(t)
	s := podmanSnap()
	b.Observe(s)
	d := b.Check(policy.Request{Worktree: "w1", Kind: "container", Op: "run", Command: "podman run --rm alpine true",
		CostBytes: 2 * gib, Target: "alpine", Labelled: true}, s, cfg)
	if !d.Allow {
		t.Fatalf("check = %+v", d)
	}
	dec := json.NewDecoder(bytes.NewReader(f))
	for {
		var ev struct {
			Action string
			Actor  struct {
				ID         string
				Attributes map[string]string
			}
		}
		if err := dec.Decode(&ev); err != nil {
			break
		}
		if a := ev.Actor.Attributes; a[protocol.LeaseLabel] == "lease-1-2" { // the run --rm's container
			a[protocol.LeaseLabel] = d.LeaseID
			b.ContainerEventAt(time.Time{}, ev.Action, ev.Actor.ID, a["name"], a)
		}
	}
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v, want none", l)
	}
	c.t = c.t.Add(3 * time.Minute)
	b.Observe(podmanSnap())
	if strings.Contains(log.String(), "never appeared") {
		t.Fatalf("log: %s", log)
	}
}

// docker start a b: the lease waits for both, through events too.
func TestEventsEndAStartOfSeveralOnlyWhenEachExited(t *testing.T) {
	b, _, _ := book(t)
	b.Observe(snap())
	b.Check(policy.Request{Worktree: "w1", Kind: "container", Command: "docker start a", Target: "a", ContainerID: "A",
		Others: []policy.Start{{ID: "B"}}}, snap(), cfg)
	b.ContainerEvent("start", "A", "a", nil)
	b.ContainerEvent("die", "A", "a", nil)
	if len(b.List()) != 1 {
		t.Fatal("the lease ended before b started")
	}
	b.ContainerEvent("start", "B", "b", nil)
	b.ContainerEvent("die", "B", "b", nil)
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v, want none", l)
	}
}

// A container a reading already holds (a restart policy's restart) binds a
// lease only by an exact key: a lease keyed by its name is another's.
func TestAnEventOfAKnownContainerBindsNoNamedLease(t *testing.T) {
	b, _, _ := book(t)
	s := addContainer(snap(), protocol.Container{ID: "R", Name: "db", MemoryBytes: gib / 4}, "w1")
	b.Observe(s)
	b.Observe(s)
	b.Check(policy.Request{Worktree: "w1", Kind: "container", Command: "docker run --name db x", Name: "db"}, s, cfg)
	b.ContainerEvent("die", "R", "db", nil)
	b.ContainerEvent("start", "R", "db", nil)
	b.ContainerEvent("die", "R", "db", nil) // would end the lease had it bound
	if l := b.List(); len(l) != 1 {
		t.Fatalf("leases = %+v, want the run's, unbound", l)
	}
}

// A container that appears with no check is still found ungated by the
// next reading: an event only ever binds.
func TestAnEventBindsNothingUnchecked(t *testing.T) {
	b, _, _ := book(t)
	b.Observe(snap())
	b.ContainerEvent("start", "U", "u", nil)
	b.Observe(addContainer(snap(), protocol.Container{ID: "U", Name: "u"}, "w1"))
	if got := ungatedKeys(b); len(got) != 1 {
		t.Fatalf("ungated = %v", got)
	}
}

// read is a snapshot whose Docker reading began at began.
func read(s *protocol.Snapshot, began time.Time) *protocol.Snapshot {
	s.Sources = map[string]protocol.SourceStatus{"docker": {At: began.Add(3 * time.Second), Took: time.Second, Began: began}}
	return s
}

// A reading begun before a container's start event may lack it: that does
// not end the lease the event bound.
func TestAReadingOlderThanTheStartKeepsTheLease(t *testing.T) {
	b, c, _ := book(t)
	b.Observe(read(snap(), t0))
	d := b.Check(req("w1", 2*gib), snap(), cfg)
	c.t = t0.Add(2 * time.Second)
	b.ContainerEvent("start", "X", "x", map[string]string{protocol.LeaseLabel: d.LeaseID})
	b.Observe(read(snap(), t0.Add(time.Second)))
	if len(b.List()) != 1 {
		t.Fatal("a reading from before the start ended the lease")
	}
	c.t = t0.Add(10 * time.Second)
	b.Observe(read(snap(), t0.Add(5*time.Second)))
	// Missing from one later reading is not gone (#87): a second ends it.
	c.t = t0.Add(15 * time.Second)
	b.Observe(read(snap(), t0.Add(10*time.Second)))
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v: later readings without x end it", l)
	}
}

// restartOf is w2's docker start of containers ids, stopped, by their IDs.
func restartOf(cost uint64, ids ...string) policy.Request {
	r := policy.Request{Worktree: "w2", Kind: "container", Op: "start", Command: "docker start " + strings.Join(ids, " "),
		Target: ids[0], ContainerID: ids[0], CostBytes: cost, OnEngine: true}
	for _, id := range ids[1:] {
		r.Others = append(r.Others, policy.Start{ID: id})
	}
	return r
}

// ranBefore are the ways container C came to run before it ended: a run's
// start event bound it, only a reading did, or it ran before headroom.
// Each returns C as a reading lists it.
var ranBefore = map[string]func(*testing.T, *lease.Book, *clock) protocol.Container{
	"bound by its start event": func(t *testing.T, b *lease.Book, clk *clock) protocol.Container {
		b.Observe(snap())
		_, c := boundRun(t, b, clk)
		return c
	},
	"bound by a reading": func(t *testing.T, b *lease.Book, clk *clock) protocol.Container {
		b.Observe(snap())
		id := b.Check(call("w1", "run", 5*gib), snap(), cfg).LeaseID
		c := protocol.Container{ID: "C", Name: "c", Labels: map[string]string{protocol.LeaseLabel: id}}
		clk.t = clk.t.Add(time.Second)
		b.Observe(running(clk, c))
		if got := lease.Bound(b, id); !slices.Equal(got, []string{"container:C"}) {
			t.Fatalf("setup: bound = %v, want C", got)
		}
		return c
	},
	"since before headroom": func(_ *testing.T, b *lease.Book, clk *clock) protocol.Container {
		c := protocol.Container{ID: "C", Name: "c"}
		b.Observe(running(clk, c))
		return c
	},
}

// A reading begun before a container ended, or a stale one, still lists it:
// that binds no docker start of it checked since. The start's lease holds
// its room until the container runs again, by its start event or a later
// reading (#411).
func TestAReadingOlderThanTheEndBindsNoStartOfIt(t *testing.T) {
	for name, ran := range ranBefore {
		for _, stale := range []bool{false, true} {
			for _, event := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, stale %v, start event %v", name, stale, event), func(t *testing.T) {
					b, clk, _ := book(t)
					c := ran(t, b, clk)
					clk.t = clk.t.Add(time.Second)
					older := running(clk, c)
					if stale {
						older.Sources = map[string]protocol.SourceStatus{"docker": {Began: clk.t, Stale: true}}
					}
					clk.t = clk.t.Add(time.Second)
					b.ContainerEvent("die", c.ID, c.Name, c.Labels)
					clk.t = clk.t.Add(time.Second)
					id := b.Check(restartOf(5*gib, "C"), snap(), cfg).LeaseID
					if id == "" {
						t.Fatal("setup: the start took no lease")
					}
					b.Observe(older)
					if l, bound := b.List(), lease.Bound(b, id); len(l) != 1 || l[0].ID != id || len(bound) != 0 {
						t.Fatalf("leases = %+v, bound %v, want the start's, unbound", l, bound)
					}
					if d := b.Check(call("w1", "create", 5*gib), snap(), cfg); d.Allow {
						t.Fatalf("another worktree's create took the start's room: %+v", d)
					}
					clk.t = clk.t.Add(time.Second)
					if event {
						b.ContainerEvent("start", c.ID, c.Name, c.Labels)
					} else {
						b.Observe(running(clk, c))
					}
					if got := lease.Bound(b, id); !slices.Equal(got, []string{"container:C"}) {
						t.Fatalf("bound = %v once it runs again, want C", got)
					}
				})
			}
		}
	}
}

// The same when the older reading is the first to list the container, as it
// ran with no lease, or as headroom has just started. Without a start of it,
// that reading judges it as any new container: ungated, or, as the first
// reading, there before (#411).
func TestAnOlderReadingFirstToListAContainerBindsNoStartOfIt(t *testing.T) {
	for _, first := range []bool{false, true} { // the older reading is headroom's first
		for _, event := range []bool{true, false} { // C's own start event came
			for _, restart := range []bool{true, false} {
				t.Run(fmt.Sprintf("first reading %v, start event %v, restart %v", first, event, restart), func(t *testing.T) {
					b, clk, _ := book(t)
					if !first {
						b.Observe(snap())
					}
					c := protocol.Container{ID: "C", Name: "c"}
					clk.t = clk.t.Add(time.Second)
					if event {
						b.ContainerEvent("start", c.ID, c.Name, nil)
					}
					clk.t = clk.t.Add(time.Second)
					older := running(clk, c)
					clk.t = clk.t.Add(time.Second)
					b.ContainerEvent("die", c.ID, c.Name, nil)
					clk.t = clk.t.Add(time.Second)
					if !restart {
						b.Observe(older)
						if got := slices.Contains(ungatedKeys(b), "container:C"); got == first {
							t.Fatalf("ungated = %v, want %v", got, !first)
						}
						return
					}
					id := b.Check(restartOf(5*gib, "C"), snap(), cfg).LeaseID
					b.Observe(older)
					if l, bound := b.List(), lease.Bound(b, id); len(l) != 1 || l[0].ID != id || len(bound) != 0 {
						t.Fatalf("leases = %+v, bound %v, want the start's, unbound", l, bound)
					}
					clk.t = clk.t.Add(time.Second)
					b.ContainerEvent("start", c.ID, c.Name, nil)
					clk.t = clk.t.Add(time.Second)
					b.Observe(running(clk, c))
					if got := lease.Bound(b, id); !slices.Equal(got, []string{"container:C"}) {
						t.Fatalf("bound = %v once it runs again, want C", got)
					}
					if u := ungatedKeys(b); len(u) != 0 {
						t.Fatalf("ungated = %v: its start was checked", u)
					}
				})
			}
		}
	}
}

// docker start a b, a ended since the reading began: a's start event binds
// it, not that reading, and the lease ends only once both have ended (#411).
func TestAReadingOlderThanTheEndBindsNoStartOfSeveral(t *testing.T) {
	b, clk, _ := book(t)
	a, o := protocol.Container{ID: "A", Name: "a"}, protocol.Container{ID: "B", Name: "b"}
	b.Observe(running(clk, a))
	clk.t = clk.t.Add(time.Second)
	older := running(clk, a)
	clk.t = clk.t.Add(time.Second)
	b.ContainerEvent("die", a.ID, a.Name, nil)
	clk.t = clk.t.Add(time.Second)
	id := b.Check(restartOf(gib, "A", "B"), snap(), cfg).LeaseID
	b.Observe(older)
	if got := lease.Bound(b, id); len(got) != 0 {
		t.Fatalf("bound = %v by the older reading, want none", got)
	}
	clk.t = clk.t.Add(time.Second)
	b.ContainerEvent("start", a.ID, a.Name, nil)
	if got := lease.Bound(b, id); !slices.Equal(got, []string{"container:A"}) {
		t.Fatalf("bound = %v after a's start event, want A", got)
	}
	b.ContainerEvent("start", o.ID, o.Name, nil)
	clk.t = clk.t.Add(time.Second)
	b.ContainerEvent("die", a.ID, a.Name, nil)
	if len(b.List()) != 1 {
		t.Fatal("the lease ended while b ran")
	}
	b.ContainerEvent("die", o.ID, o.Name, nil)
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v, want none: both ended", l)
	}
}

// Stopped and started within one reading, its start event lost: the next
// reading, begun after its die, binds the start by its ID (#411).
func TestAStopAndStartWithinAReadingBindsByID(t *testing.T) {
	b, clk, _ := book(t)
	c := protocol.Container{ID: "C", Name: "c"}
	b.Observe(running(clk, c))
	clk.t = clk.t.Add(time.Second)
	b.ContainerEvent("die", c.ID, c.Name, nil)
	clk.t = clk.t.Add(time.Second)
	id := b.Check(restartOf(gib, "C"), snap(), cfg).LeaseID
	clk.t = clk.t.Add(time.Second)
	b.Observe(running(clk, c))
	if got := lease.Bound(b, id); !slices.Equal(got, []string{"container:C"}) {
		t.Fatalf("bound = %v, want C", got)
	}
}

// A container that never runs again after a reading older than its end: the
// start's lease holds to its timeout, and says so (#411).
func TestAStartNeverSeenAfterAnOlderReadingEndsAtItsTimeout(t *testing.T) {
	b, clk, log := book(t)
	c := protocol.Container{ID: "C", Name: "c"}
	b.Observe(running(clk, c))
	clk.t = clk.t.Add(time.Second)
	older := running(clk, c)
	clk.t = clk.t.Add(time.Second)
	b.ContainerEvent("die", c.ID, c.Name, nil)
	b.Check(restartOf(gib, "C"), snap(), cfg)
	checked := clk.t
	b.Observe(older)
	clk.t = checked.Add(2*time.Minute - time.Second)
	b.Observe(running(clk))
	if len(b.List()) != 1 || strings.Contains(log.String(), "never appeared") {
		t.Fatalf("leases = %+v before the timeout, want the start's: %s", b.List(), log)
	}
	clk.t = checked.Add(2 * time.Minute)
	b.Observe(running(clk))
	if l := b.List(); len(l) != 0 || !strings.Contains(log.String(), "never appeared") {
		t.Fatalf("leases = %+v at the timeout, want none and the warning: %s", l, log)
	}
}

// A die after a reading began is kept: with its sibling's, it ends the lease.
func TestADieNewerThanTheReadingIsKept(t *testing.T) {
	b, c, _ := book(t)
	b.Observe(read(snap(), t0))
	b.Check(policy.Request{Worktree: "w1", Kind: "container", Command: "docker start a", Target: "a", ContainerID: "A",
		Others: []policy.Start{{ID: "B"}}}, snap(), cfg)
	both := addContainer(addContainer(snap(), protocol.Container{ID: "A", Name: "a"}, "w1"), protocol.Container{ID: "B", Name: "b"}, "w1")
	c.t = t0.Add(5 * time.Second)
	b.Observe(read(both, t0.Add(4*time.Second)))
	c.t = t0.Add(10 * time.Second)
	b.ContainerEvent("die", "A", "a", nil)
	b.Observe(read(both, t0.Add(9*time.Second))) // began before a's die
	b.ContainerEvent("die", "B", "b", nil)
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v, want none: both exited", l)
	}
}

// Two worktrees bring up one project name: an event cannot tell whose
// container it is, so the reading's attribution binds it.
func TestAnEventLeavesATieToTheReading(t *testing.T) {
	b, _, _ := book(t)
	b.Observe(snap())
	up := policy.Request{Worktree: "w1", Kind: "compose", Command: "docker compose up", CostBytes: 2 * gib, Target: "app"}
	b.Check(up, snap(), cfg)
	up.Worktree = "w2"
	b.Check(up, snap(), cfg)
	b.ContainerEvent("start", "web", "web", map[string]string{protocol.ComposeProjectLabel: "app"})
	b.Observe(withComposeContainer(snap(), "web", "w2", gib/2))
	for _, l := range b.List() {
		if want := map[string]uint64{"w1": 2 * gib, "w2": 2*gib - gib/2}[l.Worktree]; l.Bytes != want {
			t.Errorf("%s holds %d MiB, want %d", l.Worktree, l.Bytes>>20, want>>20)
		}
	}
}

// A failed Docker read keeps the last good reading: it drops no event.
func TestAStaleReadingDropsNoEvent(t *testing.T) {
	b, c, _ := book(t)
	b.Observe(read(snap(), t0))
	b.Check(policy.Request{Worktree: "w1", Kind: "container", Command: "docker start a", Target: "a", ContainerID: "A",
		Others: []policy.Start{{ID: "B"}}}, snap(), cfg)
	both := func() *protocol.Snapshot {
		return addContainer(addContainer(snap(), protocol.Container{ID: "A", Name: "a"}, "w1"), protocol.Container{ID: "B", Name: "b"}, "w1")
	}
	c.t = t0.Add(5 * time.Second)
	b.Observe(read(both(), t0.Add(4*time.Second)))
	c.t = t0.Add(7 * time.Second)
	b.ContainerEvent("die", "A", "a", nil)
	stale := read(both(), t0.Add(9*time.Second)) // the last good reading, kept
	st := stale.Sources["docker"]
	st.Stale = true
	stale.Sources["docker"] = st
	c.t = t0.Add(10 * time.Second)
	b.Observe(stale)
	b.ContainerEvent("die", "B", "b", nil)
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v, want none: both exited", l)
	}
}

// docker compose stop && docker compose up -d before a reading: Docker's
// stop and start events say the containers really started again, so they
// bind the up's lease.
func TestAStopThenUpWithinATickBinds(t *testing.T) {
	b, c, log := book(t)
	lbl := map[string]string{protocol.ComposeProjectLabel: "app", "com.docker.compose.service": "db"}
	s := addContainer(snap(), protocol.Container{ID: "db", Name: "db", Labels: lbl}, "w1")
	b.Observe(s)
	b.Observe(s)
	b.ContainerEvent("stop", "db", "db", lbl)
	b.ContainerEvent("die", "db", "db", lbl)
	b.Check(policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", Target: "app", OnEngine: true}, s, cfg)
	b.ContainerEvent("start", "db", "db", lbl)
	c.t = c.t.Add(3 * time.Minute)
	b.Observe(s)
	if strings.Contains(log.String(), "never appeared") {
		t.Fatalf("log: %s", log)
	}
}

// A restart policy's restart (die, start, no stop) binds no named lease:
// see TestAnEventOfAKnownContainerBindsNoNamedLease.

// docker compose kill && docker compose up -d before a reading: a kill is a
// stop as much as docker stop is.
func TestAKillThenUpWithinATickBinds(t *testing.T) {
	b, c, log := book(t)
	lbl := map[string]string{protocol.ComposeProjectLabel: "app", "com.docker.compose.service": "db"}
	s := addContainer(snap(), protocol.Container{ID: "db", Name: "db", Labels: lbl}, "w1")
	b.Observe(s)
	b.Observe(s)
	b.ContainerEvent("kill", "db", "db", map[string]string{protocol.ComposeProjectLabel: "app", "com.docker.compose.service": "db", "signal": "9"})
	b.ContainerEvent("die", "db", "db", lbl)
	b.Check(policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", Target: "app", OnEngine: true}, s, cfg)
	b.ContainerEvent("start", "db", "db", lbl)
	c.t = c.t.Add(3 * time.Minute)
	b.Observe(s)
	if strings.Contains(log.String(), "never appeared") {
		t.Fatalf("log: %s", log)
	}
}

// podmanEvents streams events, Podman's compat ones, through a Podman
// engine's Events to b, as a follower feeds a live stream: each dated when
// it comes (#335). between runs after each event b took.
func podmanEvents(t *testing.T, b *lease.Book, events []string, between func(action string)) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "podman.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != docker.PodmanEventsPath {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, strings.Join(events, "\n")+"\n")
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	_ = docker.NewKind(sock, protocol.EnginePodman).Events(context.Background(), 0, 0, func(action, id string, _ int64, attrs map[string]string) {
		b.ContainerEventAt(time.Time{}, action, id, attrs["name"], attrs)
		between(action)
	})
}

// podmanEvent is a container event as Podman's compat /events sends it,
// with labels and these attributes.
func podmanEvent(action, id string, labels map[string]string, attrs ...string) string {
	a := maps.Clone(labels)
	for i := 0; i+1 < len(attrs); i += 2 {
		a[attrs[i]] = attrs[i+1]
	}
	b, _ := json.Marshal(map[string]any{"Type": "container", "Action": action, "Actor": map[string]any{"ID": id, "Attributes": a}})
	return string(b)
}

// podman compose stop && up, and compose kill && up, before a reading:
// Podman sends no stop, and its kill no signal, but its events still bind
// the up's lease, as Docker's do (TestAStopThenUpWithinATickBinds), whoever
// the container is attributed to: the up's worktree, none, or another. Its
// die comes before the stop made up at the start, and the stop explains it
// (#335).
func TestAPodmanStopThenUpWithinATickBinds(t *testing.T) {
	lbl := map[string]string{protocol.ComposeProjectLabel: "app", "com.docker.compose.service": "db", "name": "db"}
	for name, stop := range map[string][]string{
		"stop": {podmanEvent("die", "db", lbl, "exitCode", "137")},
		"kill": {podmanEvent("kill", "db", lbl), podmanEvent("die", "db", lbl, "exitCode", "137")},
	} {
		for _, owner := range []string{"w1", "", "w2"} {
			t.Run(name+"/owner "+owner, func(t *testing.T) {
				b, c, log := book(t)
				s := addContainer(snap(), protocol.Container{ID: "db", Name: "db", Labels: lbl}, owner)
				b.Observe(s)
				b.Observe(s)
				podmanEvents(t, b, append(stop, podmanEvent("start", "db", lbl)), func(action string) {
					if action == "die" {
						b.Check(policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "podman compose up", Target: "app", OnEngine: true}, s, cfg)
					}
				})
				c.t = c.t.Add(3 * time.Minute)
				b.Observe(s)
				if strings.Contains(log.String(), "never appeared") {
					t.Fatalf("log: %s", log)
				}
			})
		}
	}
}

// docker compose stop && up before a reading, with a stop signal other
// than 9 or 15 (SIGINT, an image's STOPSIGNAL), or a kill Docker names no
// signal of: the kill does not say it stops, so its die comes first, then
// the stop, which explains it: the up's lease binds, whoever the container
// is attributed to (#335).
func TestADockerStopBySignalThenUpWithinATickBinds(t *testing.T) {
	lbl := map[string]string{protocol.ComposeProjectLabel: "app", "com.docker.compose.service": "db"}
	for _, sig := range []string{"2", ""} {
		for _, owner := range []string{"w1", "", "w2"} {
			t.Run("signal "+sig+"/owner "+owner, func(t *testing.T) {
				b, c, log := book(t)
				s := addContainer(snap(), protocol.Container{ID: "db", Name: "db", Labels: lbl}, owner)
				b.Observe(s)
				b.Observe(s)
				kill := maps.Clone(lbl)
				if sig != "" {
					kill["signal"] = sig
				}
				b.ContainerEvent("kill", "db", "db", kill)
				b.ContainerEvent("die", "db", "db", lbl)
				b.ContainerEvent("stop", "db", "db", lbl)
				b.Check(policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", Target: "app", OnEngine: true}, s, cfg)
				b.ContainerEvent("start", "db", "db", lbl)
				c.t = c.t.Add(3 * time.Minute)
				b.Observe(s)
				if strings.Contains(log.String(), "never appeared") {
					t.Fatalf("log: %s", log)
				}
			})
		}
	}
}

// A crash, with no stop, then an up before a reading: the restart binds the
// up's lease only if the container is the up's worktree's (bindsAfterCrash).
// Another's, or one attributed to none, binds nothing, and the lease ends
// "never appeared"; a stop between would have bound it (#335).
func TestACrashThenUpWithinATickBindsOnlyTheUpsWorktrees(t *testing.T) {
	lbl := map[string]string{protocol.ComposeProjectLabel: "app", "com.docker.compose.service": "db"}
	for _, tc := range []struct {
		owner         string
		stopped, want bool // a stop between the die and the up; whether the start binds
	}{
		{"w1", false, true}, {"", false, false}, {"w2", false, false},
		{"", true, true}, {"w2", true, true},
	} {
		t.Run(fmt.Sprintf("owner %s stopped %v", tc.owner, tc.stopped), func(t *testing.T) {
			b, c, log := book(t)
			s := addContainer(snap(), protocol.Container{ID: "db", Name: "db", Labels: lbl}, tc.owner)
			b.Observe(s)
			b.Observe(s)
			step := func() { c.t = c.t.Add(10 * time.Millisecond) }
			b.ContainerEvent("die", "db", "db", lbl)
			if tc.stopped {
				b.ContainerEvent("stop", "db", "db", lbl)
			}
			step()
			b.Check(policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", Target: "app", OnEngine: true}, s, cfg)
			step()
			b.ContainerEvent("start", "db", "db", lbl)
			c.t = c.t.Add(3 * time.Minute)
			b.Observe(s)
			if bound := !strings.Contains(log.String(), "never appeared"); bound != tc.want {
				t.Fatalf("bound = %v, want %v: log %s", bound, tc.want, log)
			}
		})
	}
}

// A Podman restart policy's restart (die, restart, start) binds no named
// lease, as Docker's (die, start) does not:
// TestAnEventOfAKnownContainerBindsNoNamedLease.
func TestAPodmanRestartPolicyRestartBindsNoNamedLease(t *testing.T) {
	b, _, _ := book(t)
	s := addContainer(snap(), protocol.Container{ID: "R", Name: "db", MemoryBytes: gib / 4}, "w1")
	b.Observe(s)
	b.Observe(s)
	b.Check(policy.Request{Worktree: "w1", Kind: "container", Command: "podman run --name db x", Name: "db"}, s, cfg)
	lbl := map[string]string{"name": "db"}
	podmanEvents(t, b, []string{
		podmanEvent("die", "R", lbl, "exitCode", "1"),
		podmanEvent("restart", "R", lbl),
		podmanEvent("start", "R", lbl),
		podmanEvent("die", "R", lbl, "exitCode", "1"), // would end the lease had it bound
	}, func(string) {})
	if l := b.List(); len(l) != 1 {
		t.Fatalf("leases = %+v, want the run's, unbound", l)
	}
}

// An idle up that took nothing over reserves nothing, so it covers no
// start (#320). A guessed up of app holds c3 and c4 until they use its
// cost; the idle up adopts neither and takes nothing over; c3 crashes, and
// its restart policy starts it again, which binds the idle up's lease;
// compose stop; docker start c3 is checked and leased one container's
// cost, which the next reading, c3 warming, still holds.
func TestAnIdleUpCoversNoStart(t *testing.T) {
	b, c, _ := book(t)
	lbl := func(svc string) map[string]string {
		return map[string]string{protocol.ComposeProjectLabel: "app", "com.docker.compose.service": svc}
	}
	ctr := func(id, svc string, mem uint64) protocol.Container {
		return protocol.Container{ID: id, Name: id, MemoryBytes: mem, Labels: lbl(svc)}
	}
	b.Observe(snap())
	b.Check(guessed("w1", "app"), snap(), cfg)
	c.t = c.t.Add(5 * time.Second)
	b.Observe(addContainer(addContainer(snap(), ctr("c3", "db", gib/4), "w1"), ctr("c4", "web", gib/4), "w1")) // the guess hits
	// A reading that attributes neither: they use the guess's cost, so it
	// ends, and the idle up finds no stack of w1's to adopt.
	s := addContainer(addContainer(snap(), ctr("c3", "db", gib/2), ""), ctr("c4", "web", gib/2), "")
	c.t = c.t.Add(5 * time.Second)
	b.Observe(s)
	if d := b.Check(policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", Target: "app", Idle: true, OnEngine: true}, s, cfg); !d.Allow {
		t.Fatalf("up: %+v", d)
	}
	b.ContainerEvent("die", "c3", "c3", lbl("db")) // c3 crashes
	c.t = c.t.Add(5 * time.Second)
	b.Observe(addContainer(snap(), ctr("c4", "web", gib/2), "w1"))
	// c3's restart policy starts it: it binds the idle up's lease. Then
	// compose stop.
	b.ContainerEvent("start", "c3", "c3", lbl("db"))
	for _, x := range []struct{ id, svc string }{{"c3", "db"}, {"c4", "web"}} {
		b.ContainerEvent("stop", x.id, x.id, lbl(x.svc))
		b.ContainerEvent("die", x.id, x.id, lbl(x.svc))
	}
	d := b.Check(policy.Request{Worktree: "w1", Kind: "container", Command: "docker start c3", Target: "c3", ContainerID: "c3"}, s, cfg)
	if !d.Allow || d.LeaseID == "" {
		t.Fatalf("start: %+v, want a lease of its own", d)
	}
	if got := reserved(b); got != cfg.DefaultContainerBytes {
		t.Fatalf("reserved %d MiB, want one container's %d", got>>20, cfg.DefaultContainerBytes>>20)
	}
	c.t = c.t.Add(5 * time.Second)
	b.Observe(addContainer(snap(), ctr("c3", "db", 0), "w1")) // c3 warms
	if got := reserved(b); got != cfg.DefaultContainerBytes {
		t.Errorf("reserved %d MiB at the next reading, c3 warming: want one container's %d (leases %+v)", got>>20, cfg.DefaultContainerBytes>>20, b.List())
	}
}

// docker kill -s HUP web reloads it: it still runs, so a start lease
// holding web and api does not end when api exits.
func TestAKillThatStopsNothingIsNoStop(t *testing.T) {
	b, _, _ := book(t)
	b.Observe(snap())
	b.Check(policy.Request{Worktree: "w1", Kind: "container", Command: "docker start web", Target: "web", ContainerID: "web",
		Others: []policy.Start{{ID: "api"}}}, snap(), cfg)
	b.ContainerEvent("start", "web", "web", nil)
	b.ContainerEvent("start", "api", "api", nil)
	b.ContainerEvent("kill", "web", "web", map[string]string{"signal": "1"})
	b.ContainerEvent("die", "api", "api", nil)
	if len(b.List()) != 1 {
		t.Fatal("the lease ended while web still runs")
	}
}

// A die newer than a reading that still shows the container is gone, not
// back: it binds no lease checked since. A compose run's one-off that
// exited must not take the next run's place from that run's own one-off.
func TestADieNewerThanTheReadingBindsNoNewRun(t *testing.T) {
	b, c, log := book(t)
	r := func(id string) func(*protocol.Snapshot) *protocol.Snapshot {
		return func(s *protocol.Snapshot) *protocol.Snapshot {
			return addContainer(s, protocol.Container{ID: id, Name: id, MemoryBytes: gib / 4,
				Labels: map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True"}}, "w1")
		}
	}
	b.Observe(read(snap(), t0))
	b.Check(run("w1", "p"), snap(), cfg)
	c.t = t0.Add(5 * time.Second)
	b.Observe(read(r("r1")(snap()), t0.Add(4*time.Second)))
	c.t = t0.Add(9 * time.Second)
	b.Check(run("w1", "p"), snap(), cfg) // the next compose run
	c.t = t0.Add(11 * time.Second)
	b.ContainerEvent("die", "r1", "r1", map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True"})
	b.Observe(read(r("r1")(snap()), t0.Add(10*time.Second))) // began before r1's die
	c.t = t0.Add(16 * time.Second)
	b.Observe(read(r("r2")(snap()), t0.Add(15*time.Second)))
	if strings.Contains(log.String(), "ungated") {
		t.Fatalf("the run's own one-off was warned ungated: %s", log)
	}
}

// The same for a one-off no reading showed yet: its start event bound it,
// so a reading begun before its die that lists it does not make it new.
func TestADieNewerThanTheReadingBindsNoNewRunNeverRead(t *testing.T) {
	b, c, log := book(t)
	lab := map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True"}
	b.Observe(read(snap(), t0))
	b.Check(run("w1", "p"), snap(), cfg)
	c.t = t0.Add(2 * time.Second)
	b.ContainerEvent("start", "r1", "r1", lab)
	c.t = t0.Add(5 * time.Second)
	b.Check(run("w1", "p"), snap(), cfg) // the next compose run
	c.t = t0.Add(6 * time.Second)
	b.ContainerEvent("die", "r1", "r1", lab)
	c.t = t0.Add(7 * time.Second)
	b.Observe(read(oneoff("r1", "p", "w1")(snap()), t0.Add(3*time.Second))) // began before r1's die
	c.t = t0.Add(16 * time.Second)
	b.Observe(read(oneoff("r2", "p", "w1")(snap()), t0.Add(15*time.Second)))
	if strings.Contains(log.String(), "ungated") {
		t.Fatalf("the run's own one-off was warned ungated: %s", log)
	}
	if ls := b.List(); len(ls) != 1 || ls[0].Bytes != gib-gib/4 {
		t.Fatalf("leases = %+v, want the next run's, bound to r2", ls)
	}
}

// A SIGTERM kill between the start and the die (docker stop) keeps the
// mark the start event set: the dead one-off still binds no new run.
func TestAKillBeforeTheDieBindsNoNewRunNeverRead(t *testing.T) {
	b, c, log := book(t)
	lab := map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True"}
	b.Observe(read(snap(), t0))
	b.Check(run("w1", "p"), snap(), cfg)
	c.t = t0.Add(2 * time.Second)
	b.ContainerEvent("start", "r1", "r1", lab)
	c.t = t0.Add(5 * time.Second)
	b.Check(run("w1", "p"), snap(), cfg) // the next compose run
	c.t = t0.Add(5500 * time.Millisecond)
	b.ContainerEvent("kill", "r1", "r1", map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True", "signal": "15"})
	c.t = t0.Add(6 * time.Second)
	b.ContainerEvent("die", "r1", "r1", lab)
	c.t = t0.Add(7 * time.Second)
	b.Observe(read(oneoff("r1", "p", "w1")(snap()), t0.Add(3*time.Second))) // began before r1's die
	c.t = t0.Add(16 * time.Second)
	b.Observe(read(oneoff("r2", "p", "w1")(snap()), t0.Add(15*time.Second)))
	if strings.Contains(log.String(), "ungated") {
		t.Fatalf("the run's own one-off was warned ungated: %s", log)
	}
	if ls := b.List(); len(ls) != 1 || ls[0].Bytes != gib-gib/4 {
		t.Fatalf("leases = %+v, want the next run's, bound to r2", ls)
	}
}

// A start resets the mark: a one-off its start event bound in one life,
// started again as a tie (w1 and w2 each run p) and dead after a reading
// began that lists it, is the reading's to bind, as when no event bound it.
func TestATiedRestartOfAnEventBoundOneoffThatDiesDuringTheReadingBinds(t *testing.T) {
	b, c, log := book(t)
	lab := map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True"}
	b.Observe(read(snap(), t0))
	b.Check(run("w1", "p"), snap(), cfg)
	c.t = t0.Add(1 * time.Second)
	b.ContainerEvent("start", "r1", "r1", lab)
	c.t = t0.Add(2 * time.Second)
	b.ContainerEvent("die", "r1", "r1", lab)
	if ls := b.List(); len(ls) != 0 {
		t.Fatalf("leases = %+v, want none", ls)
	}
	b.Check(run("w1", "p"), snap(), cfg)
	b.Check(run("w2", "p"), snap(), cfg)
	c.t = t0.Add(3 * time.Second)
	b.ContainerEvent("start", "r1", "r1", lab) // a tie: not bound
	c.t = t0.Add(5 * time.Second)
	b.ContainerEvent("die", "r1", "r1", lab)
	c.t = t0.Add(6 * time.Second)
	b.Observe(read(oneoff("r1", "p", "w1")(snap()), t0.Add(4*time.Second))) // began before r1's die
	c.t = t0.Add(3 * time.Minute)
	b.Observe(read(snap(), c.t.Add(-time.Second)))
	if strings.Contains(log.String(), "never appeared") && strings.Contains(log.String(), "worktree=w1") {
		t.Errorf("w1's run warned never appeared: %s", log)
	}
}

// A start that finds the container still bound to a lease is its start
// event binding it too: w1's compose run binds db and a one-off by their
// start events, and db's restart policy starts it again while the run's
// lease holds it. A compose up checked after the one-off exits starts
// nothing; db then dies after a reading began that lists it. The reading
// does not bind dead db to the up's lease, which ends as never appeared
// (#147).
func TestARestartOfABoundServiceThatDiesDuringTheReadingKeepsNeverAppeared(t *testing.T) {
	b, c, log := book(t)
	svc := map[string]string{"com.docker.compose.project": "p"}
	one := map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True"}
	b.Observe(read(snap(), t0))
	b.Check(run("w1", "p"), snap(), cfg)
	c.t = t0.Add(1 * time.Second)
	b.ContainerEvent("start", "db", "db", svc)
	c.t = t0.Add(2 * time.Second)
	b.ContainerEvent("start", "r1", "r1", one)
	c.t = t0.Add(3 * time.Second)
	b.ContainerEvent("die", "db", "db", svc) // a crash
	c.t = t0.Add(3500 * time.Millisecond)
	b.ContainerEvent("start", "db", "db", svc) // its restart policy's: still bound
	c.t = t0.Add(4 * time.Second)
	b.ContainerEvent("die", "r1", "r1", one)
	c.t = t0.Add(5 * time.Second)
	b.Check(composeUp("w1", "p"), snap(), cfg)
	c.t = t0.Add(7 * time.Second)
	b.ContainerEvent("die", "db", "db", svc) // ends the run's lease
	c.t = t0.Add(8 * time.Second)
	b.Observe(read(service("db", "p", "w1")(snap()), t0.Add(6*time.Second))) // began before db's die
	ls := b.List()
	c.t = t0.Add(3 * time.Minute)
	b.Observe(read(snap(), c.t.Add(-time.Second)))
	if len(ls) == 1 && ls[0].Bytes != gib {
		t.Errorf("the up's lease bound dead db: %+v", ls)
	}
	if !strings.Contains(log.String(), "never appeared") {
		t.Errorf("no never appeared for an up that started nothing: %s", log)
	}
}

// A second die with no start between says the events lost a start (a
// reconnect): the life it ends is one no event bound, so the first life's
// mark does not keep docker start x from binding x1 from the reading.
func TestADieAfterALostStartBindsFromTheReading(t *testing.T) {
	b, c, log := book(t)
	b.Observe(read(snap(), t0))
	b.Check(named("w1", "x", "alpine"), snap(), cfg)
	c.t = t0.Add(1 * time.Second)
	b.ContainerEvent("start", "x1", "x", nil)
	c.t = t0.Add(2 * time.Second)
	b.ContainerEvent("die", "x1", "x", nil)
	if ls := b.List(); len(ls) != 0 {
		t.Fatalf("leases = %+v, want none", ls)
	}
	c.t = t0.Add(3 * time.Second)
	b.Check(startOf("w1", "x"), snap(), cfg)
	// x1's second start is lost.
	c.t = t0.Add(5 * time.Second)
	b.ContainerEvent("die", "x1", "x", nil)
	c.t = t0.Add(6 * time.Second)
	b.Observe(read(withNamed(snap(), "x1", "x", "alpine", "w1"), t0.Add(4*time.Second))) // began before x1's die
	if ls := b.List(); len(ls) != 0 {
		t.Errorf("leases = %+v, want docker start x bound to x1 and ended", ls)
	}
	c.t = t0.Add(3 * time.Minute)
	b.Observe(read(snap(), c.t.Add(-time.Second)))
	if strings.Contains(log.String(), "never appeared") {
		t.Errorf("w1's docker start warned never appeared: %s", log)
	}
}

// w1 and w2 each run a one-off of project p, so its start event is a
// tie and the reading binds it. A one-off the reading lists that exits
// (--rm) after the reading began ends w1's lease at once, not at its
// timeout with "never appeared".
func TestATiedOneoffThatDiesDuringTheReadingEndsItsLease(t *testing.T) {
	b, c, log := book(t)
	lab := map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True"}
	b.Observe(read(snap(), t0))
	b.Check(run("w1", "p"), snap(), cfg)
	b.Check(run("w2", "p"), snap(), cfg)
	c.t = t0.Add(2 * time.Second)
	b.ContainerEvent("start", "r1", "r1", lab) // a tie: not bound
	c.t = t0.Add(6 * time.Second)
	b.ContainerEvent("die", "r1", "r1", lab)
	c.t = t0.Add(7 * time.Second)
	b.Observe(read(oneoff("r1", "p", "w1")(snap()), t0.Add(3*time.Second))) // began before r1's die
	for _, l := range b.List() {
		if l.Worktree == "w1" {
			t.Errorf("w1's lease still holds %d MiB after its one-off ran and exited", l.Bytes>>20)
		}
	}
	c.t = t0.Add(3 * time.Minute)
	b.Observe(read(snap(), c.t.Add(-time.Second)))
	if strings.Contains(log.String(), "never appeared") && strings.Contains(log.String(), "worktree=w1") {
		t.Errorf("w1's run warned never appeared: %s", log)
	}
}

// A tied start newer than the reading is no die: a one-off judged in an
// earlier run, gone since, and started again while w1 and w2 each run one
// of project p, binds w1's lease from the reading that lists it.
func TestATiedStartDuringTheReadingOfAJudgedOneoffBindsItsLease(t *testing.T) {
	b, c, _ := book(t)
	lab := map[string]string{"com.docker.compose.project": "p", "com.docker.compose.oneoff": "True"}
	b.Observe(read(snap(), t0))
	b.Check(run("w1", "p"), snap(), cfg)
	c.t = t0.Add(5 * time.Second)
	b.Observe(read(oneoff("r1", "p", "w1")(snap()), t0.Add(4*time.Second))) // judged: its run's
	for i := range 3 {
		c.t = t0.Add(time.Duration(10+5*i) * time.Second)
		b.Observe(read(snap(), c.t.Add(-time.Second))) // gone: its lease ends
	}
	if ls := b.List(); len(ls) != 0 {
		t.Fatalf("leases = %+v, want none", ls)
	}
	b.Check(run("w1", "p"), snap(), cfg)
	b.Check(run("w2", "p"), snap(), cfg)
	c.t = t0.Add(32 * time.Second)
	b.ContainerEvent("start", "r1", "r1", lab) // a tie: not bound
	c.t = t0.Add(33 * time.Second)
	b.Observe(read(oneoff("r1", "p", "w1")(snap()), t0.Add(31*time.Second))) // began before r1's start
	ls := b.List()
	i := slices.IndexFunc(ls, func(l protocol.Lease) bool { return l.Worktree == "w1" })
	if i < 0 || ls[i].Bytes != gib-gib/4 {
		t.Fatalf("leases = %+v, want w1's bound to r1", ls)
	}
}

// The same for a compose up checked after a service died: the up that
// starts nothing still logs never appeared.
func TestADieNewerThanTheReadingKeepsNeverAppeared(t *testing.T) {
	b, c, log := book(t)
	app := func(s *protocol.Snapshot) *protocol.Snapshot {
		return addContainer(s, protocol.Container{ID: "A1", Name: "app-db-1", MemoryBytes: gib / 2,
			Labels: map[string]string{"com.docker.compose.project": "app", protocol.ComposeWorkingDirLabel: "/Users/dev/src/a"}}, "w1")
	}
	b.Observe(read(app(snap()), t0))
	c.t = t0.Add(5 * time.Second)
	b.Observe(read(app(snap()), t0.Add(4*time.Second)))
	c.t = t0.Add(10 * time.Second)
	lab := map[string]string{"com.docker.compose.project": "app"}
	b.ContainerEvent("stop", "A1", "app-db-1", lab)
	b.ContainerEvent("die", "A1", "app-db-1", lab)
	c.t = t0.Add(11 * time.Second)
	b.Check(policy.Request{Worktree: "w1", Kind: "compose", Command: "docker compose up", CostBytes: gib, Target: "app"}, snap(), cfg)
	c.t = t0.Add(12 * time.Second)
	b.Observe(read(app(snap()), t0.Add(9*time.Second))) // began before the die
	for i := 0; i < 40; i++ {
		c.t = c.t.Add(5 * time.Second)
		b.Observe(read(snap(), c.t.Add(-time.Second)))
	}
	if !strings.Contains(log.String(), "never appeared") {
		t.Fatalf("no never appeared for an up that started nothing: %s", log)
	}
}

// composeUp is a compose up whose project the shim read.
func composeUp(wt, project string) policy.Request {
	return policy.Request{Worktree: wt, Kind: "compose", Command: "docker compose up", CostBytes: gib, Target: project}
}

// stopped runs A1, a service of project app, in a reading, then compose
// stop: two readings without it make it gone. Its verdict is kept.
func stopped(b *lease.Book, c *clock) {
	lab := map[string]string{"com.docker.compose.project": "app"}
	b.Observe(read(snap(), t0))
	c.t = t0.Add(5 * time.Second)
	b.Observe(read(service("A1", "app", "w1")(snap()), t0.Add(4*time.Second)))
	c.t = t0.Add(10 * time.Second)
	b.ContainerEvent("stop", "A1", "A1", lab)
	b.ContainerEvent("die", "A1", "A1", lab)
	for range 2 {
		c.t = c.t.Add(5 * time.Second)
		b.Observe(read(snap(), c.t.Add(-time.Second)))
	}
}

// diesDuringTheReading starts A1 again, and it exits (a one-shot
// service) after a reading began that lists it.
func diesDuringTheReading(b *lease.Book, c *clock) {
	lab := map[string]string{"com.docker.compose.project": "app"}
	c.t = c.t.Add(2 * time.Second)
	b.ContainerEvent("start", "A1", "A1", lab)
	began := c.t.Add(time.Second)
	c.t = c.t.Add(3 * time.Second)
	b.ContainerEvent("die", "A1", "A1", lab)
	c.t = c.t.Add(time.Second)
	b.Observe(read(service("A1", "app", "w1")(snap()), began))
}

// w1 and w2 each run compose up of project app, so the start event of
// A1, stopped since its last reading, is a tie. A1 exits during the
// reading that lists it: the reading binds it to w1's up, as for a new
// service. The verdict kept from its last life is not its start event's.
func TestATiedUpOfAStoppedServiceThatDiesDuringTheReadingBinds(t *testing.T) {
	b, c, log := book(t)
	stopped(b, c)
	log.Reset()
	b.Check(composeUp("w1", "app"), snap(), cfg)
	b.Check(composeUp("w2", "app"), snap(), cfg)
	diesDuringTheReading(b, c)
	if u := b.Ungated(); len(u) != 0 {
		t.Errorf("A1, started by a checked up, is listed ungated: %+v", u)
	}
	c.t = c.t.Add(4 * time.Minute)
	b.Observe(read(snap(), c.t.Add(-time.Second)))
	if strings.Contains(log.String(), "never appeared") && strings.Contains(log.String(), "worktree=w1") {
		t.Errorf("w1's up warned never appeared: %s", log)
	}
}

// The same with no earlier life: the tied start binds nothing, and the
// reading binds A1.
func TestATiedUpOfANewServiceThatDiesDuringTheReadingBinds(t *testing.T) {
	b, c, log := book(t)
	b.Observe(read(snap(), t0))
	b.Check(composeUp("w1", "app"), snap(), cfg)
	b.Check(composeUp("w2", "app"), snap(), cfg)
	diesDuringTheReading(b, c)
	c.t = c.t.Add(4 * time.Minute)
	b.Observe(read(snap(), c.t.Add(-time.Second)))
	if strings.Contains(log.String(), "never appeared") && strings.Contains(log.String(), "worktree=w1") {
		t.Errorf("w1's up warned never appeared: %s", log)
	}
}

// The same when w1's up started A1 in its last life: its gated verdict,
// kept since compose stop, is not this start event's either.
func TestATiedUpOfAGatedStoppedServiceThatDiesDuringTheReadingBinds(t *testing.T) {
	b, c, log := book(t)
	lab := map[string]string{"com.docker.compose.project": "app"}
	b.Observe(read(snap(), t0))
	b.Check(composeUp("w1", "app"), snap(), cfg)
	c.t = t0.Add(2 * time.Second)
	b.ContainerEvent("start", "A1", "A1", lab) // binds w1's up: gated
	for c.t.Before(t0.Add(130 * time.Second)) {
		c.t = c.t.Add(5 * time.Second)
		b.Observe(read(service("A1", "app", "w1")(snap()), c.t.Add(-time.Second)))
	}
	if ls := b.List(); len(ls) != 0 {
		t.Fatalf("leases = %+v, want none", ls)
	}
	c.t = c.t.Add(2 * time.Second)
	b.ContainerEvent("stop", "A1", "A1", lab)
	b.ContainerEvent("die", "A1", "A1", lab)
	for range 2 {
		c.t = c.t.Add(5 * time.Second)
		b.Observe(read(snap(), c.t.Add(-time.Second)))
	}
	log.Reset()
	b.Check(composeUp("w1", "app"), snap(), cfg)
	b.Check(composeUp("w2", "app"), snap(), cfg)
	diesDuringTheReading(b, c)
	c.t = c.t.Add(4 * time.Minute)
	b.Observe(read(snap(), c.t.Add(-time.Second)))
	if strings.Contains(log.String(), "never appeared") && strings.Contains(log.String(), "worktree=w1") {
		t.Errorf("w1's up warned never appeared: %s", log)
	}
}

// A guessed up in one worktree: the start event's container has no
// worktree, so the guess keys no lease. A1, stopped since its last
// reading, exits during the reading that lists it: the reading binds it to
// w1's up and judges it gated.
func TestAGuessedUpOfAStoppedServiceThatDiesDuringTheReadingBinds(t *testing.T) {
	b, c, _ := book(t)
	stopped(b, c)
	b.Check(guessed("w1", "app"), snap(), cfg)
	diesDuringTheReading(b, c)
	if ls := b.List(); len(ls) != 1 || ls[0].Bytes != gib-gib/4 {
		t.Errorf("leases = %+v, want w1's bound to A1", ls)
	}
	if u := b.Ungated(); len(u) != 0 {
		t.Errorf("A1, started by w1's checked up, is listed ungated: %+v", u)
	}
}

// A container gated in its last life, stopped, then started through the
// socket with no check, that exits during the reading that lists it: it
// keeps its verdict, so it is not warned.
func TestAGatedContainerRestartedUngatedThatDiesDuringTheReadingKeepsItsVerdict(t *testing.T) {
	b, c, log := book(t)
	b.Observe(read(snap(), t0))
	b.Check(policy.Request{Worktree: "w1", Kind: "container", Command: "docker run", CostBytes: gib, Name: "x"}, snap(), cfg)
	c.t = t0.Add(5 * time.Second)
	b.Observe(read(withContainerMem(snap(), "x", "w1", gib/2), t0.Add(4*time.Second)))
	c.t = t0.Add(10 * time.Second)
	b.ContainerEvent("stop", "x", "x", nil)
	b.ContainerEvent("die", "x", "x", nil)
	for range 2 {
		c.t = c.t.Add(5 * time.Second)
		b.Observe(read(snap(), c.t.Add(-time.Second)))
	}
	log.Reset()
	c.t = c.t.Add(2 * time.Second)
	b.ContainerEvent("start", "x", "x", nil)
	began := c.t.Add(time.Second)
	c.t = c.t.Add(3 * time.Second)
	b.ContainerEvent("die", "x", "x", nil)
	c.t = c.t.Add(time.Second)
	b.Observe(read(withContainerMem(snap(), "x", "w1", gib/2), began))
	if strings.Contains(log.String(), "ungated") {
		t.Errorf("x was warned ungated: %s", log)
	}
	if u := b.Ungated(); len(u) != 0 {
		t.Errorf("ungated = %+v, want none", u)
	}
}

// x1's die and its second start come only when the events stream
// reconnects, replayed and dated then (#146). The die that follows ends
// docker start x, with no "never appeared" (#131's F1, which lost them).
func TestAReplayedDieAndStartEndTheStartThatRanAgain(t *testing.T) {
	b, c, log := book(t)
	b.Observe(read(snap(), t0))
	b.Check(named("w1", "x", "alpine"), snap(), cfg)
	c.t = t0.Add(1 * time.Second)
	b.ContainerEvent("start", "x1", "x", nil)
	c.t = t0.Add(3 * time.Second)
	b.Check(startOf("w1", "x"), snap(), cfg)
	c.t = t0.Add(5 * time.Second) // the reconnect
	b.ContainerEvent("die", "x1", "x", nil)
	b.ContainerEvent("start", "x1", "x", nil)
	b.ContainerEvent("die", "x1", "x", nil)
	c.t = t0.Add(6 * time.Second)
	b.Observe(read(snap(), t0.Add(5500*time.Millisecond)))
	if ls := b.List(); len(ls) != 0 {
		t.Errorf("leases = %+v, want docker start x bound to x1 and ended", ls)
	}
	c.t = t0.Add(3 * time.Minute)
	b.Observe(read(snap(), c.t.Add(-time.Second)))
	if strings.Contains(log.String(), "never appeared") {
		t.Errorf("warned never appeared: %s", log)
	}
}

// A crash, then compose up, then its start, the crash and the start
// replayed after the up: the crash is dated before the up, so the up was
// checked since, and its start binds db. The up then reserves only what db
// does not use yet, rather than count db twice (#146).
func TestAReplayedCrashBeforeAnUpBindsTheStart(t *testing.T) {
	b, c, _ := book(t)
	lab := map[string]string{protocol.ComposeProjectLabel: "app"}
	s := read(withComposeContainer(snap(), "db", "w1", gib), c.t)
	b.Observe(s)
	b.Observe(s)
	crash := c.t.Add(time.Second)
	c.t = c.t.Add(2 * time.Second)
	b.Check(policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", CostBytes: gib, Target: "app", OnEngine: true}, s, cfg)
	start := c.t.Add(time.Second)
	c.t = c.t.Add(2 * time.Second) // the reconnect
	b.ContainerEventAt(crash, "die", "db", "db", lab)
	b.ContainerEventAt(start, "start", "db", "db", lab)
	observe(b, c, withComposeContainer(snap(), "db", "w1", gib/4))
	if r := reserved(b); r != gib-gib/4 {
		t.Fatalf("reserved %d MiB once db is back, want 768", r>>20)
	}
}

// docker start c1 c2, then c1 crashes and a compose up starts it, the
// crash and the start replayed after the up: the up was checked between
// them, so it takes c1 (deaths.takenBy, #146).
func TestAReplayedDeathOfAStartOfSeveralIsTakenByTheUpBetween(t *testing.T) {
	b, c, log, p1, up := p1Started(t)
	lab := map[string]string{protocol.ComposeProjectLabel: "p1"}
	crash := c.t.Add(time.Second)
	c.t = c.t.Add(2 * time.Second)
	d := b.Check(up, p1(0, gib/8), cfg)
	start := c.t.Add(time.Second)
	c.t = c.t.Add(2 * time.Second) // the reconnect
	b.ContainerEventAt(crash, "die", "c1", "c1", lab)
	b.ContainerEventAt(start, "start", "c1", "c1", lab)
	for range 30 {
		c.t = c.t.Add(5 * time.Second)
		b.Observe(p1(gib, gib/8))
	}
	if slices.ContainsFunc(b.List(), func(l protocol.Lease) bool { return l.ID == d.LeaseID }) || strings.Contains(log.String(), "never appeared\" lease="+d.LeaseID) {
		t.Fatalf("w1's up %s never took c1: leases = %+v\n%s", d.LeaseID, b.List(), log)
	}
}

// A container started between two readings, before a compose up's check
// that did not see it running, joins the up held at the next reading, as
// one the check found running does: its use is not what the up waits for,
// so the up keeps its reservation (#190). One started after the check,
// bound by that reading, is the call's, as before.
func TestAStartBeforeAnUpsCheckBindsHeld(t *testing.T) {
	lab := map[string]string{protocol.ComposeProjectLabel: "app"}
	for _, tc := range []struct {
		name        string
		guessed     bool
		startFirst  bool
		bindings    string
		reservedMiB uint64
	}{
		{"started before an up's check", false, true, " (adopted)", 2048},
		{"started after a guessed up's check", true, false, "", 2048 - 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c, _ := book(t)
			b.Observe(read(snap(), t0))
			up := policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", CostBytes: 2 * gib,
				Target: "app", OnEngine: true, Guessed: tc.guessed}
			c.t = t0.Add(2 * time.Second)
			if tc.startFirst {
				b.ContainerEvent("start", "db", "db", lab) // no lease open: it binds none
				c.t = t0.Add(3 * time.Second)
			}
			d := b.Check(up, snap(), cfg) // the last reading does not show db
			if !tc.startFirst {
				c.t = t0.Add(3 * time.Second)
				b.ContainerEvent("start", "db", "db", lab) // a guess keys no event
			}
			c.t = t0.Add(5 * time.Second)
			b.Observe(read(service("db", "app", "w1")(snap()), t0.Add(4*time.Second)))
			if got, want := lease.Bindings(b, "db"), []string{d.LeaseID + tc.bindings}; !slices.Equal(got, want) {
				t.Errorf("db is bound by %q, want %q", got, want)
			}
			if r := reserved(b); r != tc.reservedMiB<<20 {
				t.Errorf("reserved %d MiB, want %d", r>>20, tc.reservedMiB)
			}
		})
	}
}

// A container missing from two readings, with no event, is gone; back
// after a compose up's check, it ran all along, so it joins the up held and
// the up keeps its reservation (#190's rule b2). With a die between, the
// book knows it stopped: the reading binds it as the call's, as before.
func TestAContainerBackAfterMissedReadingsBindsHeld(t *testing.T) {
	lab := map[string]string{protocol.ComposeProjectLabel: "app"}
	for _, tc := range []struct {
		name        string
		die         bool
		bindings    string
		reservedMiB uint64
	}{
		{"no event", false, " (adopted)", 2048},
		{"a die between", true, "", 2048 - 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c, _ := book(t)
			b.Observe(read(snap(), t0))
			c.t = t0.Add(5 * time.Second)
			b.Observe(read(service("db", "app", "w1")(snap()), t0.Add(4*time.Second)))
			if tc.die {
				c.t = t0.Add(7 * time.Second)
				b.ContainerEvent("die", "db", "db", lab)
			}
			for range 2 { // db missing from two readings: gone
				c.t = c.t.Add(5 * time.Second)
				b.Observe(read(snap(), c.t.Add(-time.Second)))
			}
			c.t = c.t.Add(time.Second)
			d := b.Check(policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", CostBytes: 2 * gib,
				Target: "app", OnEngine: true}, snap(), cfg)
			c.t = c.t.Add(5 * time.Second)
			b.Observe(read(service("db", "app", "w1")(snap()), c.t.Add(-time.Second)))
			if got, want := lease.Bindings(b, "db"), []string{d.LeaseID + tc.bindings}; !slices.Equal(got, want) {
				t.Errorf("db is bound by %q, want %q", got, want)
			}
			if r := reserved(b); r != tc.reservedMiB<<20 {
				t.Errorf("reserved %d MiB, want %d", r>>20, tc.reservedMiB)
			}
		})
	}
}

// createOf is a docker create through the shim: its container carries its
// lease.
func createOf(wt string, cost uint64) policy.Request {
	return policy.Request{Worktree: wt, Kind: "container", Op: "create", Command: "docker create x", CostBytes: cost, Labelled: true}
}

// docker create, cp, rm: the removal releases the create's lease at once,
// open or lapsed, with nothing logged above Debug (#376).
func TestARemovalReleasesACreatesLease(t *testing.T) {
	b, c, log := book(t)
	b.Observe(snap())
	d := b.Check(createOf("w1", 2*gib), snap(), cfg)
	if len(b.List()) != 1 {
		t.Fatalf("leases = %+v, want the create's", b.List())
	}
	c.t = c.t.Add(time.Second)
	b.ContainerEvent("destroy", "Q", "q", map[string]string{protocol.LeaseLabel: d.LeaseID})
	if l := b.List(); len(l) != 0 {
		t.Fatalf("leases = %+v, want none", l)
	}
	c.t = c.t.Add(3 * time.Minute)
	b.Observe(snap())
	if log.Len() != 0 {
		t.Fatalf("log: %s", log)
	}
}

// A create never started or removed holds its cost to the timeout, then
// lapses quietly, container or compose; a run whose container never
// appears still warns (#376).
func TestOnlyACreateLapsesQuietly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		r     policy.Request
		warns bool
	}{
		{"docker create", createOf("w1", 2*gib), false},
		{"compose create", policy.Request{Worktree: "w1", Kind: "compose", Op: "create", Command: "docker compose create", CostBytes: 2 * gib, Target: "app"}, false},
		{"docker run", policy.Request{Worktree: "w1", Kind: "container", Op: "run", Command: "docker run x", CostBytes: 2 * gib, Labelled: true}, true},
		{"compose up", policy.Request{Worktree: "w1", Kind: "compose", Op: "up", Command: "docker compose up", CostBytes: 2 * gib, Target: "app"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c, log := book(t)
			b.Observe(snap())
			b.Check(tc.r, snap(), cfg)
			c.t = c.t.Add(2*time.Minute - time.Second)
			b.Observe(snap())
			if r := reserved(b); r != 2*gib {
				t.Fatalf("reserved %d MiB before the timeout, want 2048", r>>20)
			}
			c.t = c.t.Add(time.Second)
			b.Observe(snap())
			if l := b.List(); len(l) != 0 {
				t.Fatalf("leases = %+v past the timeout, want none", l)
			}
			if warned := strings.Contains(log.String(), "never appeared"); warned != tc.warns || !tc.warns && log.Len() != 0 {
				t.Fatalf("warned %v, want %v: %s", warned, tc.warns, log)
			}
		})
	}
}

// A lapsed create's container is removed: a start naming its lease finds
// nothing to take over, and costs its own (#376).
func TestARemovalDropsALapsedCreatesLease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		removed bool
		want    uint64
	}{{"kept", false, 4 * gib}, {"removed", true, gib}} {
		t.Run(tc.name, func(t *testing.T) {
			b, c, _ := book(t)
			b.Observe(snap())
			d := b.Check(createOf("w1", 4*gib), snap(), cfg)
			c.t = c.t.Add(3 * time.Minute)
			b.Observe(snap())
			if tc.removed {
				b.ContainerEvent("destroy", "Q", "q", map[string]string{protocol.LeaseLabel: d.LeaseID})
			}
			st := startOf("w1", "q")
			st.ContainerID, st.TakesOver = "Q", d.LeaseID
			b.Check(st, snap(), cfg)
			if r := reserved(b); r != tc.want {
				t.Fatalf("the start reserves %d MiB, want %d", r>>20, tc.want>>20)
			}
		})
	}
}

// A removal frees a run's lease whose container never started, and leaves
// one that bound its container to its die (#376).
func TestARemovalChangesNothingForABoundLease(t *testing.T) {
	b, c, log := book(t)
	b.Observe(snap())
	run := b.Check(req("w1", 2*gib), snap(), cfg)
	other := b.Check(req("w1", gib), snap(), cfg)
	lab := map[string]string{protocol.LeaseLabel: run.LeaseID}
	b.ContainerEvent("start", "Q", "q", lab)
	b.ContainerEvent("destroy", "Q", "q", lab)
	b.ContainerEvent("destroy", "Z", "z", nil) // no label: no lease's
	if got := worktrees(b); len(got) != 2 {
		t.Fatalf("leases = %+v, want both", b.List())
	}
	b.ContainerEvent("die", "Q", "q", lab)
	b.ContainerEvent("destroy", "Q", "q", lab)
	if l := b.List(); len(l) != 1 || l[0].ID != other.LeaseID {
		t.Fatalf("leases = %+v, want the other run's", l)
	}
	b.ContainerEvent("destroy", "O", "o", map[string]string{protocol.LeaseLabel: other.LeaseID})
	c.t = c.t.Add(3 * time.Minute)
	b.Observe(snap())
	if l := b.List(); len(l) != 0 || log.Len() != 0 {
		t.Fatalf("leases = %+v, log: %s", l, log)
	}
}

// Room for one: the second worktree's create is denied, and allowed right
// after the first's container is removed (#376, R10).
func TestARemovalMakesRoomForAnotherWorktreesCreate(t *testing.T) {
	b, _, _ := book(t)
	b.Observe(snap()) // 8 GiB
	first := b.Check(createOf("w1", 5*gib), snap(), cfg)
	if !first.Allow {
		t.Fatalf("first create: %+v", first)
	}
	if d := b.Check(createOf("w2", 5*gib), snap(), cfg); d.Allow {
		t.Fatalf("second create allowed beside the first: %+v", d)
	}
	b.ContainerEvent("destroy", "Q", "q", map[string]string{protocol.LeaseLabel: first.LeaseID})
	if d := b.Check(createOf("w2", 5*gib), snap(), cfg); !d.Allow {
		t.Fatalf("second create after the removal: %+v", d)
	}
}

// A container that ran while its lease was lapsed bound nothing, and is
// removed while a reading that lists it is in flight: the removal leaves
// the lease, which vouches for it (#376).
func TestARemovalKeepsTheLapsedLeaseOfOneThatRan(t *testing.T) {
	run := createOf("w1", 2*gib)
	run.Op, run.Command = "run", "docker run --rm x"
	for _, tc := range []struct {
		name   string
		r      policy.Request
		events []string // after its start
	}{
		{"docker create", createOf("w1", 2*gib), []string{"die", "destroy"}},
		{"docker run --rm", run, []string{"die", "destroy"}},
		{"a stop after the die", createOf("w1", 2*gib), []string{"die", "stop", "destroy"}},
		{"removed before the die is told", createOf("w1", 2*gib), []string{"destroy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c, log := book(t)
			b.Observe(read(snap(), t0))
			d := b.Check(tc.r, snap(), cfg)
			lab := map[string]string{protocol.LeaseLabel: d.LeaseID}
			c.t = t0.Add(150 * time.Second)
			b.Observe(read(snap(), c.t.Add(-time.Second)))
			if l := b.List(); len(l) != 0 {
				t.Fatalf("leases = %+v, want the call's lapsed", l)
			}
			c.t = c.t.Add(3 * time.Second)
			b.ContainerEvent("start", "Q", "q", lab)
			began := c.t.Add(500 * time.Millisecond)
			c.t = c.t.Add(time.Second)
			for _, a := range tc.events {
				b.ContainerEvent(a, "Q", "q", lab)
			}
			c.t = c.t.Add(time.Second)
			b.Observe(read(withLabel(snap(), "Q", "x", d.LeaseID, "w1"), began))
			if u := ungatedKeys(b); len(u) != 0 || strings.Contains(log.String(), "ungated") {
				t.Fatalf("ungated %v, log: %s", u, log)
			}
		})
	}
}

// A run whose start event was lost dies and is removed before a reading
// that lists it settles: the removal leaves its open lease for that
// reading to bind (#376).
func TestARemovalKeepsTheOpenLeaseOfOneWhoseStartWasLost(t *testing.T) {
	b, c, log := book(t)
	b.Observe(read(snap(), t0))
	d := b.Check(req("w1", 2*gib), snap(), cfg)
	lab := map[string]string{protocol.LeaseLabel: d.LeaseID}
	c.t = t0.Add(5 * time.Second)
	b.ContainerEvent("die", "Q", "q", lab)
	b.ContainerEvent("destroy", "Q", "q", lab)
	b.Observe(read(withLabel(snap(), "Q", "x", d.LeaseID, "w1"), t0.Add(4*time.Second)))
	if u := ungatedKeys(b); len(u) != 0 || strings.Contains(log.String(), "ungated") {
		t.Fatalf("ungated %v, log: %s", u, log)
	}
}
