package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/lease"
	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// labelEngine is an Inspector whose containers a test sets by lease.
type labelEngine struct {
	states func(ctx context.Context, lease string) ([]string, error)
	start  func(ctx context.Context) (id string, labels map[string]string, err error)
}

func (e labelEngine) LeaseStates(ctx context.Context, lease string) ([]string, error) {
	return e.states(ctx, lease)
}

func (e labelEngine) Inspect(ctx context.Context, _ string) (string, map[string]string, bool, error) {
	id, labels, err := e.start(ctx)
	return id, labels, false, err
}

// hang is an engine that does not answer.
func hang(ctx context.Context, _ string) ([]string, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func none(context.Context, string) ([]string, error) { return nil, nil }

// dead is the PID of a process that has exited.
func dead(t *testing.T) int {
	t.Helper()
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

// roomForOne is a snapshot with 64 GiB of headroom: 40 and 40 do not fit.
func roomForOne() *protocol.Snapshot {
	headroom := int64(64 << 30)
	return &protocol.Snapshot{Host: &protocol.Host{TotalBytes: 64 << 30, Pressure: "normal"},
		Budget: &protocol.Budget{TotalBytes: 64 << 30, HeadroomBytes: &headroom}, Engines: []protocol.Engine{{Kind: protocol.EngineDockerDesktop, Running: true}}, Tart: &protocol.Tart{}}
}

// dockerCall is worktree wt's docker op of 40 GiB, by process pid.
func dockerCall(wt, op string, pid int) *protocol.CheckRequest {
	return &protocol.CheckRequest{Worktree: wt, Kind: "container", Op: op, Command: "docker " + op + " x", CostBytes: 40 << 30, Labelled: true,
		PID: pid, Engine: "unix:///s.sock"}
}

// A docker create or run that was refused holds no room: another
// worktree's next call, at once, is allowed. One still running (a slow
// pull), or whose container is there, holds it (#397).
func TestARefusedCallHoldsNoRoom(t *testing.T) {
	gone := dead(t)
	for _, tc := range []struct {
		name, op string
		pid      int
		states   []string
		allow    bool
	}{
		{"create refused", "create", gone, nil, true},
		{"run refused", "run", gone, nil, true},
		{"run whose port was taken", "run", gone, []string{"created"}, true},
		{"create that worked", "create", gone, []string{"created"}, false},
		{"run -d that worked", "run", gone, []string{"running"}, false},
		{"a slow pull", "run", os.Getpid(), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := lease.New(time.Minute, time.Now, discardLog())
			var first string
			check := gateCheckOn(book, config.Defaults("/x").PolicyConfig(), labelEngine{states: func(_ context.Context, id string) ([]string, error) {
				if id != first {
					t.Errorf("asked for lease %q, want %q", id, first)
				}
				return tc.states, nil
			}}, "/s.sock")
			first = check(dockerCall("w", tc.op, tc.pid), roomForOne()).LeaseID
			if d := check(dockerCall("w2", "create", os.Getpid()), roomForOne()); d.Allow != tc.allow {
				t.Fatalf("the next call: %+v, want allow %v", d, tc.allow)
			}
		})
	}
}

// Each tick ends a refused call's lease too, before the snapshot lists it,
// and before its timeout would warn of it.
func TestATickEndsARefusedCallsLease(t *testing.T) {
	now := time.Unix(1000, 0)
	var log bytes.Buffer
	book := lease.New(time.Minute, func() time.Time { return now }, slog.New(slog.NewTextHandler(&log, nil)))
	cfg := config.Defaults("/x")
	eng := labelEngine{states: none}
	gateCheckOn(book, cfg.PolicyConfig(), eng, "/s.sock")(dockerCall("w", "create", dead(t)), roomForOne())
	now = now.Add(2 * time.Minute)
	s := roomForOne()
	derive(book, cfg.Budget.Params(), eng)(s)
	if len(s.Leases) != 0 || log.Len() > 0 {
		t.Fatalf("leases = %+v, log %s", s.Leases, log.String())
	}
}

// With no answer from the engine, the lease stays and the check still
// answers within the shim's daemon_timeout, a start's own lookup included;
// it ends once the engine answers.
func TestASilentEngineKeepsTheLease(t *testing.T) {
	cfg := config.Defaults("/x")
	for name, silent := range map[string]func(context.Context, string) ([]string, error){
		"hangs": hang,
		"fails": func(context.Context, string) ([]string, error) { return nil, errors.New("connection refused") },
	} {
		t.Run(name, func(t *testing.T) {
			book := lease.New(time.Minute, time.Now, discardLog())
			down := func(context.Context, string) ([]string, error) { return nil, errors.New("down") }
			eng := &labelEngine{states: down, start: func(ctx context.Context) (string, map[string]string, error) {
				<-ctx.Done()
				return "", nil, ctx.Err()
			}}
			check := gateCheckOn(book, cfg.PolicyConfig(), eng, "/s.sock")
			gone := dead(t)
			for range 3 * lookUps { // more than are asked at once
				r := dockerCall("w", "run", gone)
				r.CostBytes = 40 << 30 / (3 * lookUps)
				if d := check(r, roomForOne()); !d.Allow {
					t.Fatalf("setup: %+v", d)
				}
			}
			eng.states = silent
			start := &protocol.CheckRequest{Worktree: "w2", Kind: "container", Op: "start", Command: "docker start db", Target: "db",
				CostBytes: 40 << 30, Engine: "unix:///s.sock"}
			began := time.Now()
			d := check(start, roomForOne())
			if took := time.Since(began); took >= cfg.Policy.DaemonTimeout.Duration {
				t.Errorf("answered after %s", took)
			}
			if d.Allow || len(book.List()) != 3*lookUps {
				t.Fatalf("a lease ended without an answer: %+v, %d leases", d, len(book.List()))
			}
			derive(book, cfg.Budget.Params(), eng)(roomForOne())
			if len(book.List()) != 3*lookUps {
				t.Fatal("a tick ended a lease without an answer")
			}
			eng.states = none
			if d := check(start, roomForOne()); !d.Allow {
				t.Fatalf("the engine answers again: %+v", d)
			}
		})
	}
}

// A container that starts while its lease is looked up binds it: the
// answer, older, does not end it.
func TestALeaseThatBindsDuringTheLookupStays(t *testing.T) {
	book := lease.New(time.Minute, time.Now, discardLog())
	check := gateCheckOn(book, config.Defaults("/x").PolicyConfig(), labelEngine{states: func(_ context.Context, id string) ([]string, error) {
		book.ContainerEvent("start", "C", "c", map[string]string{protocol.LeaseLabel: id})
		return nil, nil
	}}, "/s.sock")
	check(dockerCall("w", "run", dead(t)), roomForOne())
	if d := check(dockerCall("w2", "create", os.Getpid()), roomForOne()); d.Allow || len(book.List()) != 1 {
		t.Fatalf("the bound lease ended: %+v", d)
	}
}

// A run that ended holds no room at the next check, or after the next tick,
// though Docker's die event has not come; one that runs does. With no
// answer from the engine it holds it, and is asked about again (#406).
func TestARunThatEndedHoldsNoRoomBeforeItsDie(t *testing.T) {
	cfg := config.Defaults("/x")
	for _, tc := range []struct {
		name   string
		states []string
		err    error
		allow  bool
	}{
		{"--rm", nil, nil, true},
		{"exited", []string{"exited"}, nil, true},
		{"run -d", []string{"running"}, nil, false},
		{"no answer", nil, errors.New("connection refused"), false},
	} {
		for _, tick := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, tick %v", tc.name, tick), func(t *testing.T) {
				book := lease.New(time.Minute, time.Now, discardLog())
				eng := &labelEngine{states: func(context.Context, string) ([]string, error) { return tc.states, tc.err }}
				check := gateCheckOn(book, cfg.PolicyConfig(), eng, "/s.sock")
				id := check(dockerCall("w", "run", dead(t)), roomForOne()).LeaseID
				book.ContainerEvent("start", "C", "c", map[string]string{protocol.LeaseLabel: id})
				if tick {
					s := roomForOne()
					derive(book, cfg.Budget.Params(), eng)(s)
					if ended := len(s.Leases) == 0; ended != tc.allow {
						t.Fatalf("after a tick: leases %+v, want ended %v", s.Leases, tc.allow)
					}
				}
				next := dockerCall("w2", "create", os.Getpid())
				if d := check(next, roomForOne()); d.Allow != tc.allow {
					t.Fatalf("the next call: %+v, want allow %v", d, tc.allow)
				}
				if tc.err != nil {
					eng.states = none
					if d := check(next, roomForOne()); !d.Allow {
						t.Fatalf("the engine answers again: %+v", d)
					}
				}
			})
		}
	}
}

// A waiting call gets a refused call's room at its next ask.
func TestAWaitingCallGetsARefusedCallsRoom(t *testing.T) {
	book := lease.New(time.Minute, time.Now, discardLog())
	check := gateCheckOn(book, config.Defaults("/x").PolicyConfig(), labelEngine{states: none}, "/s.sock")
	c := exec.Command("sleep", "60") // the docker CLI
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() { _ = c.Process.Kill(); _ = c.Wait() })
	defer stop()
	check(dockerCall("w", "create", c.Process.Pid), roomForOne())
	waiting := dockerCall("w2", "create", os.Getpid())
	waiting.Wait = true
	d := check(waiting, roomForOne())
	if d.Allow || d.Ticket == "" {
		t.Fatalf("while the call runs: %+v", d)
	}
	stop() // refused
	waiting.Ticket = d.Ticket
	if d := check(waiting, roomForOne()); !d.Allow {
		t.Fatalf("after it exited: %+v", d)
	}
}

// Two checks that look one lease up at once both see it end, and only one
// takes its room.
func TestTwoChecksAtOnceSettleOneLease(t *testing.T) {
	book := lease.New(time.Minute, time.Now, discardLog())
	var both sync.WaitGroup
	both.Add(2)
	check := gateCheckOn(book, config.Defaults("/x").PolicyConfig(), labelEngine{states: func(context.Context, string) ([]string, error) {
		both.Done()
		both.Wait()
		return nil, nil
	}}, "/s.sock")
	check(dockerCall("w", "create", dead(t)), roomForOne())
	allowed := make([]bool, 2)
	var wg sync.WaitGroup
	for i, wt := range []string{"w2", "w3"} {
		wg.Go(func() { allowed[i] = check(dockerCall(wt, "create", os.Getpid()), roomForOne()).Allow })
	}
	wg.Wait()
	if allowed[0] == allowed[1] || len(book.List()) != 1 {
		t.Fatalf("allowed %v, leases %+v: want exactly one", allowed, book.List())
	}
}

// docker start of the container of a run whose port was taken: its lease
// has ended, and the start takes it over, at its cost.
func TestAStartTakesARefusedRunsLeaseOver(t *testing.T) {
	book := lease.New(time.Minute, time.Now, discardLog())
	var first string
	check := gateCheckOn(book, config.Defaults("/x").PolicyConfig(), labelEngine{
		states: func(context.Context, string) ([]string, error) { return []string{"created"}, nil },
		start: func(context.Context) (string, map[string]string, error) {
			return "C", map[string]string{protocol.LeaseLabel: first}, nil
		}}, "/s.sock")
	first = check(dockerCall("w", "run", dead(t)), roomForOne()).LeaseID
	d := check(&protocol.CheckRequest{Worktree: "w", Kind: "container", Op: "start", Command: "docker start x", Target: "x",
		Engine: "unix:///s.sock"}, roomForOne())
	if !d.Allow || d.CostBytes != 40<<30 {
		t.Fatalf("start = %+v, want the run's 40 GiB", d)
	}
	if ls := book.List(); !slices.ContainsFunc(ls, func(l protocol.Lease) bool { return l.ID == d.LeaseID }) || len(ls) != 1 {
		t.Fatalf("leases = %+v, want the start's", ls)
	}
}

// The shim becomes the docker CLI, so a run's or create's check carries its
// PID: once it exits, the daemon asks whether it started anything (#397).
func TestShimSendsItsPIDForRunAndCreate(t *testing.T) {
	for _, tc := range []struct {
		args []string
		pid  int
	}{
		{[]string{"docker", "run", "-d", "alpine"}, os.Getpid()},
		{[]string{"docker", "container", "create", "alpine"}, os.Getpid()},
		{[]string{"podman", "run", "alpine"}, os.Getpid()},
		{[]string{"docker", "start", "db"}, 0},
	} {
		r := newShimRig(t)
		r.ask = allow
		if code, stderr := r.run(tc.args...); code != 0 {
			t.Fatalf("%q: exit %d: %s", tc.args, code, stderr)
		}
		if len(r.asked) != 1 || r.asked[0].PID != tc.pid {
			t.Errorf("%q: asked %+v, want PID %d", tc.args, r.asked, tc.pid)
		}
	}
}
