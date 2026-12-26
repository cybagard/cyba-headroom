//go:build darwin

package host_test

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/source/host"
)

// sysctlCmd reads one value with the sysctl(8) command, an independent path
// to the same kernel data.
func sysctlCmd(t *testing.T, name string) string {
	t.Helper()
	out, err := exec.Command("/usr/sbin/sysctl", "-n", name).Output()
	if err != nil {
		t.Fatalf("sysctl %s: %v", name, err)
	}
	return strings.TrimSpace(string(out))
}

func TestSystemReadsTheRealKernel(t *testing.T) {
	r, err := host.New(host.System{}, 5*time.Minute, time.Now).Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var snap protocol.Snapshot
	r.Apply(&snap)
	h := snap.Host

	if want := sysctlCmd(t, "hw.memsize"); strconv.FormatUint(h.TotalBytes, 10) != want {
		t.Errorf("total = %d, sysctl says %s", h.TotalBytes, want)
	}
	if want := sysctlCmd(t, "hw.logicalcpu"); strconv.Itoa(h.CPUs) != want {
		t.Errorf("cpus = %d, sysctl says %s", h.CPUs, want)
	}
	if h.Pressure != "normal" && h.Pressure != "warn" && h.Pressure != "critical" {
		t.Errorf("pressure = %q", h.Pressure)
	}
	if h.FreePercent < 0 || h.FreePercent > 100 {
		t.Errorf("free = %d%%", h.FreePercent)
	}
	if h.SwapUsedBytes > h.SwapTotalBytes {
		t.Errorf("swap used %d > total %d", h.SwapUsedBytes, h.SwapTotalBytes)
	}
	// macOS 15 has no vm.page_wired_count (only host_statistics64, which
	// needs cgo), so memory used is unknown there; newer releases have it.
	_, wiredErr := exec.Command("/usr/sbin/sysctl", "-n", "vm.page_wired_count").Output()
	switch {
	case wiredErr != nil && h.UsedBytes != nil:
		t.Errorf("memory used = %d without vm.page_wired_count", *h.UsedBytes)
	case wiredErr == nil && h.UsedBytes == nil:
		t.Error("memory used unknown, though vm.page_wired_count exists")
	case h.UsedBytes != nil && (*h.UsedBytes == 0 || *h.UsedBytes > h.TotalBytes):
		t.Errorf("memory used = %d, total %d", *h.UsedBytes, h.TotalBytes)
	}
	if h.CompressorBytes == nil {
		t.Error("compressor bytes unknown")
	}
	// macOS 15 lacks the in-core compressed page count, too.
	_, incoreErr := exec.Command("/usr/sbin/sysctl", "-n", "vm.compressor.pages_compressed_incore").Output()
	if (incoreErr == nil) != (h.CompressedBytes != nil) {
		t.Errorf("compressed = %v, but sysctl error = %v", h.CompressedBytes, incoreErr)
	}
	// sysctl prints e.g. "total = 2048.00M  used = 1024.00M ...".
	if !strings.Contains(sysctlCmd(t, "vm.swapusage"), "total = ") {
		t.Error("unexpected vm.swapusage format")
	}
}

func TestSystemReadsTheRealLoadAverage(t *testing.T) {
	// sysctl prints "{ 14.02 11.50 7.71 }", with a comma in some locales.
	printed := func() (load1, load5 float64) {
		t.Helper()
		out := strings.ReplaceAll(sysctlCmd(t, "vm.loadavg"), ",", ".")
		if _, err := fmt.Sscanf(out, "{ %f %f", &load1, &load5); err != nil {
			t.Fatalf("vm.loadavg = %q: %v", out, err)
		}
		return load1, load5
	}
	src := host.New(host.System{}, 5*time.Minute, time.Now)
	// The kernel updates the load every 5 s, so equal readings on both sides
	// mean it held still in between; try again when it did not.
	for range 10 {
		before1, before5 := printed()
		h := collect(t, src)
		after1, after5 := printed()
		if before1 != after1 || before5 != after5 {
			continue
		}
		if h.Load1 == nil || h.Load5 == nil {
			t.Fatalf("load unknown, sysctl says %v %v", before1, before5)
		}
		// sysctl rounds to two decimals.
		if math.Abs(*h.Load1-before1) > 0.01 || math.Abs(*h.Load5-before5) > 0.01 {
			t.Errorf("load = %v %v, sysctl says %v %v", *h.Load1, *h.Load5, before1, before5)
		}
		return
	}
	t.Fatal("the load changed during each of 10 readings")
}
