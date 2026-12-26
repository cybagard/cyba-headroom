//go:build darwin

package vmproc_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/vmproc"
)

// psVMs lists VM processes by executable path with ps(1), an independent
// path to the same data. (pgrep -f would also match command lines that merely
// mention the name.)
func psVMs(t *testing.T) []int {
	t.Helper()
	out, err := exec.Command("/bin/ps", "-axo", "pid=,comm=").Output()
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		pid, comm, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || !strings.HasSuffix(comm, "/com.apple.Virtualization.VirtualMachine") {
			continue
		}
		n, err := strconv.Atoi(pid)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, n)
	}
	slices.Sort(pids)
	return pids
}

func TestHostListsTheRealVMs(t *testing.T) {
	want := psVMs(t)
	got, err := vmproc.Host{}.VMPIDs()
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("VMPIDs = %v, ps says %v", got, want)
	}
	if len(want) == 0 {
		t.Skip("no VM running; start Docker or a Tart VM to check classification")
	}
	finder := vmproc.New(vmproc.Host{})
	vms, err := finder.List(context.Background())
	// A listing does not wait for a slow swapped run (#389); a later one has it.
	for deadline := time.Now().Add(20 * time.Second); err == nil && time.Now().Before(deadline) &&
		slices.ContainsFunc(vms, func(vm vmproc.VM) bool { return vm.SwappedBytes == nil }); {
		vms, err = finder.List(context.Background())
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, vm := range vms {
		if vm.Kind == vmproc.Unknown || vm.FootprintBytes == 0 || vm.SwappedBytes == nil {
			t.Errorf("VM %+v not classified, or no footprint or swapped share", vm)
		}
	}
}

// footprint --swapped prints this release's (Swapped) column for this
// process and every VM process (#311).
func TestHostFootprintSwappedParses(t *testing.T) {
	for _, pid := range append([]int{os.Getpid()}, psVMs(t)...) {
		out, err := vmproc.Host{}.Run(context.Background(), "/usr/bin/footprint", "--swapped", "-f", "bytes", "-p", strconv.Itoa(pid))
		if err != nil {
			t.Fatalf("footprint %d: %v", pid, err)
		}
		per, sum, err := vmproc.ParseFootprint(out)
		if err != nil {
			t.Fatalf("footprint %d: %v\n%s", pid, err, out)
		}
		f := per[pid]
		if f.Bytes == 0 || f.DirtyBytes == 0 || f.SwappedBytes == nil || sum.SwappedBytes == nil || *f.SwappedBytes > f.DirtyBytes {
			t.Fatalf("footprint %d parsed as %+v (sum %+v)\n%s", pid, f, sum, out)
		}
		t.Logf("pid %d: footprint %d, dirty %d, swapped %d", pid, f.Bytes, f.DirtyBytes, *f.SwappedBytes)
	}
}

func TestHostProcessesNamedAndCwd(t *testing.T) {
	self := os.Getpid()
	comm := filepath.Base(os.Args[0])
	if len(comm) > 16 {
		comm = comm[:16] // the kernel keeps MAXCOMLEN bytes
	}
	procs, err := vmproc.Host{}.ProcessesNamed(comm)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(procs, func(p vmproc.Process) bool { return p.PID == self })
	if i < 0 {
		t.Fatalf("own process %d (%q) not in %+v", self, comm, procs)
	}
	p := procs[i]
	if p.PPID != os.Getppid() || !slices.Equal(p.Args, os.Args) {
		t.Fatalf("got ppid=%d args=%q, want %d %q", p.PPID, p.Args, os.Getppid(), os.Args)
	}

	wd, _ := os.Getwd()
	wd, _ = filepath.EvalSymlinks(wd)
	cwd, err := vmproc.Host{}.Cwd(context.Background(), self)
	if err != nil || cwd != wd {
		t.Fatalf("Cwd = %q, %v; want %q", cwd, err, wd)
	}
}

func TestHostTreeAndFootprints(t *testing.T) {
	child := exec.Command("/bin/sleep", "5")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()

	self := os.Getpid()
	tree, err := vmproc.Host{}.Tree(self)
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	root, _ := filepath.EvalSymlinks(tree[0].Exec) // the kernel keeps the path as invoked
	if tree[0].PID != self || root != exe {
		t.Fatalf("root = %+v, want pid %d exec %q", tree[0], self, exe)
	}
	i := slices.IndexFunc(tree, func(p vmproc.Process) bool { return p.PID == child.Process.Pid })
	if i < 0 || tree[i].Exec != "/bin/sleep" || tree[i].PPID != self {
		t.Fatalf("child %d not in tree %+v", child.Process.Pid, tree)
	}

	// One footprint call for both equals the two read one by one.
	both, err := vmproc.Host{}.Footprints(context.Background(), self, child.Process.Pid)
	if err != nil || both == 0 {
		t.Fatalf("Footprints = %d, %v", both, err)
	}
	one, _ := vmproc.Host{}.Footprint(context.Background(), child.Process.Pid)
	if one == 0 || one >= both {
		t.Fatalf("child footprint %d not part of total %d", one, both)
	}
}

func TestHostListsOtherUsersProcessesWithoutArguments(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's arguments")
	}
	procs, err := vmproc.Host{}.ProcessesNamed("launchd")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(procs, func(p vmproc.Process) bool { return p.PID == 1 })
	if i < 0 {
		t.Fatalf("launchd (pid 1, root's) not in %+v", procs)
	}
	if p := procs[i]; p.ArgsErr == nil || p.Args != nil || p.Exec != "" {
		t.Fatalf("got %+v, want no arguments and why", p)
	}
}

// A child that inherits stdout keeps the pipe open after the command exits;
// Run must not wait for it past the context and WaitDelay (#277).
func TestHostRunDoesNotWaitForAChildHoldingStdout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, _ = vmproc.Host{}.Run(ctx, "/bin/sh", "-c", "sleep 30 & echo up")
	if d, limit := time.Since(start), time.Second+protocol.ComposeWaitDelay+time.Second; d > limit {
		t.Fatalf("Run returned after %v, want within %v", d, limit)
	}
}

func TestHostPathOf(t *testing.T) {
	got, err := vmproc.Host{}.PathOf(os.Getpid())
	if want := os.Getenv("PATH"); err != nil || got != want {
		t.Fatalf("PathOf(self) = %q, %v; want %q", got, err, want)
	}
}

// An Orca terminal's root is login, root's (#297): Descendants walks past
// it, where Tree fails.
func TestHostDescendantsOfAnUnreadableRoot(t *testing.T) {
	if _, err := (vmproc.Host{}).Tree(1); err == nil {
		t.Fatal("Tree(launchd) read root's arguments")
	}
	// An orphan of this user's, launchd's child.
	out, err := exec.Command("/bin/sh", "-c", "/bin/sleep 7 >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatal(err)
	}
	orphan, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	defer func() { _ = syscall.Kill(orphan, syscall.SIGKILL) }()
	// Its sh has exited, but on a loaded machine the orphan may not have
	// exec'd sleep yet, or been reparented: wait until ps shows both.
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		ps, _ := exec.Command("/bin/ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(orphan)).Output()
		if strings.Join(strings.Fields(string(ps)), " ") == "1 /bin/sleep" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the orphan %d is not launchd's sleep after 2 s: ps says %q", orphan, ps)
		}
	}
	procs, err := vmproc.Host{}.Descendants(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(procs) == 0 || procs[0].PID != 1 || procs[0].ArgsErr == nil || procs[0].Exec != "" {
		t.Fatalf("root = %+v, want pid 1 with ArgsErr", procs[0])
	}
	i := slices.IndexFunc(procs, func(p vmproc.Process) bool { return p.PID == orphan })
	if i < 0 || procs[i].Exec != "/bin/sleep" || procs[i].PPID != 1 {
		t.Fatalf("the orphan %d is not among launchd's descendants", orphan)
	}
}
