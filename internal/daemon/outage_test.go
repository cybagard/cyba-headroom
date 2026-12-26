package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// outageRig ticks a daemon over one source every 5 s in a synctest bubble,
// whose clock is fake, and keeps its log.
type outageRig struct {
	d       *Daemon
	collect func(context.Context) (Reading, error)
	log     bytes.Buffer
}

func good(context.Context) (Reading, error) { return sectionReading{total: 64}, nil }

func failing(msg string) func(context.Context) (Reading, error) {
	return func(context.Context) (Reading, error) { return nil, errors.New(msg) }
}

func newOutageRig(t *testing.T) *outageRig {
	r := &outageRig{collect: good}
	src := fakeSource{name: "docker", collect: func(ctx context.Context) (Reading, error) { return r.collect(ctx) }}
	d, err := New([]Source{src}, 3*time.Second, slog.New(slog.NewTextHandler(&r.log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.d = d
	return r
}

// run ticks every 5 s for a time, starting now.
func (r *outageRig) run(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		next := time.Now().Add(5 * time.Second)
		r.d.Tick(context.Background())
		time.Sleep(time.Until(next))
	}
}

// lines returns the log lines holding sub, and forgets the log.
func (r *outageRig) lines(sub string) []string {
	var out []string
	for l := range strings.Lines(r.log.String()) {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	r.log.Reset()
	return out
}

func (r *outageRig) status() protocol.SourceStatus { return r.d.Snapshot().Sources["docker"] }

func wantLine(t *testing.T, lines []string, subs ...string) {
	t.Helper()
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1: %q", len(lines), lines)
	}
	for _, sub := range subs {
		if !strings.Contains(lines[0], sub) {
			t.Errorf("no %q in %q", sub, lines[0])
		}
	}
}

func TestStaleSinceIsTheFirstFailedTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newOutageRig(t)
		r.run(5 * time.Second)
		if got := r.status().StaleSince; !got.IsZero() {
			t.Fatalf("a good source is stale since %v", got)
		}
		first := time.Now()
		r.collect = failing("socket gone")
		r.run(5 * time.Second)
		r.collect = failing("another error")
		r.run(5 * time.Second)
		if got := r.status().StaleSince; !got.Equal(first) {
			t.Fatalf("stale since %v, want the first failed tick, %v", got, first)
		}
		r.collect = good
		r.run(5 * time.Second)
		if got := r.status(); got.Stale || !got.StaleSince.IsZero() {
			t.Fatalf("after a good reading: %+v", got)
		}
	})
}

func TestALongOutageLogsItsRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newOutageRig(t)
		r.run(5 * time.Second)
		r.collect = failing("socket gone")
		r.run(2 * time.Minute)
		r.collect = good
		r.run(time.Minute)
		wantLine(t, r.lines("source recovered"), "source=docker", "stale_for=2m0s")
	})
}

func TestAShortFailureLogsNoRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newOutageRig(t)
		r.collect = failing("socket gone")
		r.run(55 * time.Second)
		r.collect = good
		r.run(time.Minute)
		if got := r.lines("source recovered"); len(got) != 0 {
			t.Fatalf("logged %q for 55 s", got)
		}
		// One minute is long enough.
		r.collect = failing("socket gone")
		r.run(time.Minute)
		r.collect = good
		r.run(5 * time.Second)
		wantLine(t, r.lines("source recovered"), "stale_for=1m0s")
	})
}

func TestAnOutageIsLoggedAgainEveryTenMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newOutageRig(t)
		r.run(5 * time.Second) // good at 0 s, failing from 5 s
		r.collect = failing("socket gone")
		r.run(10 * time.Minute)
		if got := r.lines("source still stale"); len(got) != 0 {
			t.Fatalf("before 10 minutes: %q", got)
		}
		r.collect = failing("another error")
		r.run(5 * time.Second)
		wantLine(t, r.lines("docker"), "source still stale", "source=docker", "since_last_good=10m5s", `err="another error"`)
		r.run(9*time.Minute + 55*time.Second)
		if got := r.lines("docker"); len(got) != 0 {
			t.Fatalf("before 20 minutes: %q", got)
		}
		r.run(5 * time.Second)
		wantLine(t, r.lines("docker"), "source still stale", "since_last_good=20m5s")
	})
}

// A call that never returns: its ticks are skipped, but not silent.
func TestASourceThatNeverReturnsIsLoggedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newOutageRig(t)
		end := make(chan struct{})
		defer close(end)
		r.collect = func(context.Context) (Reading, error) { <-end; return nil, errors.New("test over") }
		r.run(11 * time.Minute)
		wantLine(t, r.lines("source still stale"), "source=docker", "since_last_good=never", "stale_for=10m", "still running")
		if st := r.status(); !st.At.IsZero() || st.StaleSince.IsZero() {
			t.Fatalf("status = %+v, want no reading, and since when", st)
		}
	})
}
