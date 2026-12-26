package vmproc_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cybagard/cyba-headroom/internal/vmproc"
)

// answer is what a footprint --swapped run in the tests does: wait, then
// answer testdata/footprint-swapped.txt (a share of 1116258304), or fail.
type answer struct {
	after time.Duration
	err   error
}

const share = 1116258304

var never = answer{after: 1000 * time.Hour}

// swappedRig is a Finder over VM 1234, whose footprint --swapped runs do
// what next says. It runs in a synctest bubble, whose clock is fake.
type swappedRig struct {
	sys           *fakeSystem
	f             *vmproc.Finder
	next          answer
	running, peak atomic.Int32
	// ignoresCancel makes a run outlive its context, as a process that
	// can't be killed does.
	ignoresCancel bool
	end           chan struct{}
}

func newSwappedRig(t *testing.T) *swappedRig {
	out, err := os.ReadFile("testdata/footprint-swapped.txt")
	if err != nil {
		t.Fatal(err)
	}
	r := &swappedRig{sys: newFake(), end: make(chan struct{})}
	t.Cleanup(func() { close(r.end) })
	r.sys.pids = []int{1234}
	r.sys.kernel = map[int]uint64{1234: 22627221928}
	r.sys.swapped = func(ctx context.Context, _ string) ([]byte, error) {
		a := r.next
		r.peak.Store(max(r.peak.Load(), r.running.Add(1)))
		defer r.running.Add(-1)
		done := ctx.Done()
		if r.ignoresCancel {
			done = nil
		}
		select {
		case <-time.After(a.after):
			return out, a.err
		case <-done:
			return nil, ctx.Err()
		case <-r.end:
			return nil, errors.New("test over")
		}
	}
	r.f = vmproc.New(r.sys)
	return r
}

// list lists once as the daemon does, with a source timeout, and returns
// the VMs and how long it took.
func (r *swappedRig) list(t *testing.T) ([]vmproc.VM, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	vms, err := r.f.List(ctx)
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait() // a run still in flight has read r.next
	for _, vm := range vms {
		if vm.FootprintBytes == 0 {
			t.Fatalf("no footprint: %+v", vm)
		}
	}
	return vms, took
}

// share lists once and returns VM 1234's swapped share, "unknown" if nil.
func (r *swappedRig) share(t *testing.T) string {
	t.Helper()
	vms, _ := r.list(t)
	return bytesOf(vms[0].SwappedBytes)
}

func bytesOf(n *uint64) string {
	if n == nil {
		return "unknown"
	}
	return strconv.FormatUint(*n, 10)
}

func known(n uint64) string { return bytesOf(&n) }

func TestAHungSwappedRunHoldsAListingOneSecondInAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSwappedRig(t)
		r.next = never
		r.sys.pids = []int{1234, 5678}
		vms, took := r.list(t)
		if len(vms) != 2 || vms[0].SwappedBytes != nil || vms[1].SwappedBytes != nil {
			t.Fatalf("got %+v, want two VMs without a swapped share", vms)
		}
		if took > time.Second {
			t.Fatalf("the listing took %v, want at most 1 s for both VMs", took)
		}
	})
}

// A source timeout of 1 s is legal: the wait must leave the listing time.
func TestTheSwappedWaitLeavesAShortSourceTimeoutUnspent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSwappedRig(t)
		r.next = never
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		vms, err := r.f.List(ctx)
		if err != nil || len(vms) != 1 || ctx.Err() != nil {
			t.Fatalf("List = %+v, %v with the context %v; want the VM before the timeout", vms, err, ctx.Err())
		}
	})
}

func TestAFailedSwappedRunUsesTheLastShareForAMinute(t *testing.T) {
	for _, c := range []struct {
		name string
		then answer
	}{
		{"fails", answer{err: errors.New("exit status 1")}},
		{"hangs", never},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newSwappedRig(t)
				start := time.Now()
				if got := r.share(t); got != known(share) {
					t.Fatalf("first share = %s, want %s", got, known(share))
				}
				r.next = c.then
				time.Sleep(time.Minute - time.Second - time.Since(start))
				if got := r.share(t); got != known(share) {
					t.Errorf("within 60 s: %s, want the last share", got)
				}
				time.Sleep(time.Minute + time.Millisecond - time.Since(start))
				if got := r.share(t); got != "unknown" {
					t.Errorf("after 60 s: %s, want unknown", got)
				}
			})
		})
	}
}

func TestALateSwappedShareIsUsedByTheNextListing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSwappedRig(t)
		r.next = answer{after: 4 * time.Second}
		if got := r.share(t); got != "unknown" {
			t.Fatalf("before the answer: %s, want unknown", got)
		}
		time.Sleep(4 * time.Second)
		r.next = never
		if got := r.share(t); got != known(share) {
			t.Fatalf("after the answer: %s, want %s", got, known(share))
		}
	})
}

func TestTheSwappedShareIsCappedAtTheFootprint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSwappedRig(t)
		r.share(t)
		r.next = never
		r.sys.kernel[1234] = 1000000000 // the VM gave memory back since
		if got := r.share(t); got != known(1000000000) {
			t.Fatalf("share = %s, want the footprint's %s", got, known(1000000000))
		}
	})
}

func TestOneSwappedRunPerVMIsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSwappedRig(t)
		r.next, r.ignoresCancel = never, true
		for range 50 { // past any timeout of the run itself
			r.list(t)
			time.Sleep(4 * time.Second)
		}
		if peak, runs := r.peak.Load(), r.sys.called("footprint 1234"); peak != 1 || runs != 1 {
			t.Fatalf("%d runs, %d at once; want the one that never returned", runs, peak)
		}
	})
}

// A run that hangs but can be killed is, so the share comes back.
func TestAHungSwappedRunIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSwappedRig(t)
		r.next = never
		r.list(t)
		r.next = answer{}
		time.Sleep(time.Minute)
		if got := r.share(t); got != known(share) {
			t.Fatalf("share = %s, want %s from a new run", got, known(share))
		}
	})
}

func TestAReusedPIDDoesNotInheritTheSwappedShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSwappedRig(t)
		r.share(t)
		r.next = answer{after: 10 * time.Second} // the old VM's, still running
		r.list(t)
		r.sys.pids = nil
		r.list(t)
		r.sys.pids = []int{1234}
		r.next = never
		time.Sleep(10 * time.Second)
		if got := r.share(t); got != "unknown" {
			t.Fatalf("share = %s, want unknown for the new VM", got)
		}
	})
}

// The VM exits while its footprint is read: its last share does not list it.
func TestAVMThatExitsWhileReadIsSkippedWithAHungSwappedRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSwappedRig(t)
		r.share(t)
		r.next = never
		r.sys.kernelErr = map[int]error{1234: syscall.ESRCH}
		if vms, _ := r.list(t); len(vms) != 0 {
			t.Fatalf("got %+v, want no VM", vms)
		}
	})
}
