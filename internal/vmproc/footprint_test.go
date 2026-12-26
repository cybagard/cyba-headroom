package vmproc_test

import (
	"context"
	"syscall"
	"testing"

	"github.com/cybagard/cyba-headroom/internal/vmproc"
)

func TestListReadsTheFootprintFromTheKernel(t *testing.T) {
	sys := newFake()
	// footprint(1) would say 1709280520 for both.
	sys.kernel = map[int]uint64{1234: 22627221928, 5678: 4000000000}
	got, err := vmproc.New(sys).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].FootprintBytes != 22627221928 || got[1].FootprintBytes != 4000000000 {
		t.Fatalf("got %+v, want the kernel's footprints", got)
	}
}

func TestListFallsBackToFootprintWhenTheKernelCallFails(t *testing.T) {
	sys := newFake()
	sys.kernel = map[int]uint64{5678: 4000000000}
	sys.kernelErr = map[int]error{1234: syscall.EINVAL}
	got, err := vmproc.New(sys).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].FootprintBytes != 1709280520 || got[1].FootprintBytes != 4000000000 {
		t.Fatalf("got %+v, want footprint(1)'s 1709280520 for 1234 and the kernel's for 5678", got)
	}
}

func TestReadFootprints(t *testing.T) {
	const kernel = 1709280520 // each process's, from the fake
	for _, c := range []struct {
		name      string
		kernelErr map[int]error
		noTool    bool // footprint(1) fails
		want      uint64
		tool      bool // footprint(1) ran
		fails     bool
	}{
		{name: "sums the kernel's", want: 2 * kernel},
		{name: "skips an exited PID", kernelErr: map[int]error{5678: syscall.ESRCH}, want: kernel},
		{name: "none could be read", kernelErr: map[int]error{1234: syscall.ESRCH, 5678: syscall.ESRCH}, fails: true},
		{name: "falls back to one footprint run", kernelErr: map[int]error{1234: syscall.EPERM}, want: 1709280520, tool: true},
		{name: "fallback fails", kernelErr: map[int]error{1234: syscall.EPERM}, noTool: true, tool: true, fails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			sys := newFake()
			sys.toolBroken, sys.kernelErr = true, c.kernelErr
			if c.noTool {
				delete(sys.files, "footprint 5678") // the fake answers for the last PID
			}
			got, err := vmproc.ReadFootprints(context.Background(), sys, 1234, 5678)
			if got != c.want || (err != nil) != c.fails {
				t.Errorf("= %d, %v; want %d, failure %v", got, err, c.want, c.fails)
			}
			if ran := sys.called("footprint 5678") > 0; ran != c.tool {
				t.Errorf("footprint ran: %v, want %v", ran, c.tool)
			}
		})
	}
}
