//go:build darwin

package vmproc_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"

	"github.com/cybagard/cyba-headroom/internal/vmproc"
)

// The kernel's number is footprint(1)'s: this release still has the field
// where KernelFootprint reads it (#389).
func TestHostKernelFootprintIsFootprints(t *testing.T) {
	self := os.Getpid()
	kernel, err := vmproc.Host{}.KernelFootprint(self)
	if err != nil {
		t.Fatal(err)
	}
	out, err := vmproc.Host{}.Run(context.Background(), "/usr/bin/footprint", "-f", "bytes", "--noCategories", "-p", strconv.Itoa(self))
	if err != nil {
		t.Fatal(err)
	}
	_, sum, err := vmproc.ParseFootprint(out)
	if err != nil {
		t.Fatal(err)
	}
	// This process grows between the two readings.
	const tolerance = 4 << 20
	if diff := int64(sum.Bytes) - int64(kernel); kernel == 0 || diff > tolerance || diff < -tolerance {
		t.Fatalf("kernel %d, footprint %d", kernel, sum.Bytes)
	}
	t.Logf("kernel %d, footprint %d", kernel, sum.Bytes)
}

func TestHostKernelFootprintErrors(t *testing.T) {
	gone := exec.Command("/usr/bin/true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	if n, err := (vmproc.Host{}).KernelFootprint(gone.Process.Pid); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("a missing PID = %d, %v; want ESRCH", n, err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's footprint")
	}
	if n, err := (vmproc.Host{}).KernelFootprint(1); !errors.Is(err, syscall.EPERM) {
		t.Errorf("launchd (pid 1, root's) = %d, %v; want EPERM", n, err)
	}
}
