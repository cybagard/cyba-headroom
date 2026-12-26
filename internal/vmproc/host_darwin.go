//go:build darwin

package vmproc

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// vmComm is the VM process name as the kernel stores it: p_comm keeps only
// the first MAXCOMLEN (16) bytes of com.apple.Virtualization.VirtualMachine,
// which other processes share (e.g. com.apple.Virtualization.AppleVirtual-
// PlatformIdentity inside a macOS guest). vmExec confirms the full path.
const (
	vmComm = "com.apple.Virtua"
	vmExec = "/com.apple.Virtualization.VirtualMachine"
)

// Host is the running macOS system.
type Host struct{}

// VMPIDs implements System using the kern.proc.all sysctl (no fork, no cgo).
func (Host) VMPIDs() ([]int, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, p := range procs {
		comm, _, _ := bytes.Cut(p.Proc.P_comm[:], []byte{0})
		if string(comm) != vmComm {
			continue
		}
		pid := int(p.Proc.P_pid)
		if path, _, err := procArgs(pid); err == nil && strings.HasSuffix(path, vmExec) {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// ProcessesNamed lists processes whose kernel name is comm, with their
// arguments. A process whose arguments cannot be read (another user's) is
// listed without them, with ArgsErr saying why.
func (Host) ProcessesNamed(comm string) ([]Process, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	var out []Process
	for _, p := range procs {
		c, _, _ := bytes.Cut(p.Proc.P_comm[:], []byte{0})
		if string(c) != comm {
			continue
		}
		pid := int(p.Proc.P_pid)
		exec, args, err := procArgs(pid)
		out = append(out, Process{PID: pid, PPID: int(p.Eproc.Ppid), Comm: comm, Exec: exec, Args: args, ArgsErr: err})
	}
	return out, nil
}

// Cwd returns a process's working directory via lsof (no sudo for the
// user's own processes).
func (h Host) Cwd(ctx context.Context, pid int) (string, error) {
	out, err := h.Run(ctx, lsofPath, "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if p, ok := strings.CutPrefix(line, "n"); ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("lsof: no cwd for %d", pid)
}

// procArgs reads kern.procargs2: a 4-byte argc, the NUL-terminated exec
// path, NUL padding, then argc NUL-terminated arguments (then the
// environment, ignored). It fails for other users' processes.
func procArgs(pid int) (exec string, args []string, err error) {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", nil, err
	}
	if len(b) < 4 {
		return "", nil, fmt.Errorf("kern.procargs2 %d: %d bytes", pid, len(b))
	}
	argc := int(binary.LittleEndian.Uint32(b))
	rest := b[4:]
	path, rest, _ := bytes.Cut(rest, []byte{0})
	rest = bytes.TrimLeft(rest, "\x00")
	for range argc {
		var a []byte
		var ok bool
		if a, rest, ok = bytes.Cut(rest, []byte{0}); !ok {
			break
		}
		args = append(args, string(a))
	}
	return string(path), args, nil
}

// PathOf returns a process's PATH, from the environment that follows its
// arguments in kern.procargs2, and no other variable. It fails for other
// users' processes, and one without PATH.
func (Host) PathOf(pid int) (string, error) {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", err
	}
	return pathFromProcArgs(b)
}

// Tree returns the process root and all its descendants, root first, with
// executables and arguments, from one process-table scan. Descendants whose
// arguments cannot be read (other users') are left out.
func (Host) Tree(root int) ([]Process, error) { return tree(root, false) }

// Descendants is Tree, but a root whose arguments cannot be read (an Orca
// terminal's login, root's) is listed with ArgsErr set, and its
// descendants are still walked (#297).
func (Host) Descendants(root int) ([]Process, error) { return tree(root, true) }

func tree(root int, unreadableRoot bool) ([]Process, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	children := map[int][]int{}
	found := false
	for _, p := range procs {
		pid := int(p.Proc.P_pid)
		children[int(p.Eproc.Ppid)] = append(children[int(p.Eproc.Ppid)], pid)
		found = found || pid == root
	}
	if !found {
		return nil, fmt.Errorf("vmproc: no process %d", root)
	}
	var out []Process
	queue := []struct{ pid, ppid int }{{root, 0}}
	for len(queue) > 0 {
		q := queue[0]
		queue = queue[1:]
		exec, args, err := procArgs(q.pid)
		switch {
		case err != nil && q.pid == root && unreadableRoot:
			out = append(out, Process{PID: q.pid, ArgsErr: err})
		case err != nil && q.pid == root:
			return nil, err
		case err != nil:
			continue
		default:
			out = append(out, Process{PID: q.pid, PPID: q.ppid, Exec: exec, Args: args})
		}
		for _, c := range children[q.pid] {
			if c != q.pid { // pid 0's parent is itself
				queue = append(queue, struct{ pid, ppid int }{c, q.pid})
			}
		}
	}
	return out, nil
}

// PROC_INFO_CALL_PIDRUSAGE and RUSAGE_INFO_V0, from XNU's proc_info.h and
// resource.h.
const (
	procInfoCallPIDRusage = 9
	rusageInfoV0          = 0
)

// rusageInfo is XNU's struct rusage_info_v0.
type rusageInfo struct {
	UUID          [16]byte
	UserTime      uint64
	SystemTime    uint64
	PkgIdleWkups  uint64
	IntrWkups     uint64
	Pageins       uint64
	WiredSize     uint64
	ResidentSize  uint64
	PhysFootprint uint64
	StartAbstime  uint64
	ExitAbstime   uint64
}

// KernelFootprint implements System with the system call behind libproc's
// proc_pid_rusage (no fork, no cgo). It fails with EPERM for other users'
// processes.
func (Host) KernelFootprint(pid int) (uint64, error) {
	var ri rusageInfo
	//nolint:staticcheck // SA1019: the libSystem wrapper needs cgo
	_, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, procInfoCallPIDRusage, uintptr(pid), rusageInfoV0, 0, uintptr(unsafe.Pointer(&ri)), 0)
	if errno != 0 {
		return 0, fmt.Errorf("proc_pid_rusage %d: %w", pid, errno)
	}
	return ri.PhysFootprint, nil
}

// Footprints returns the summed phys_footprint of pids (ReadFootprints).
func (h Host) Footprints(ctx context.Context, pids ...int) (uint64, error) {
	return ReadFootprints(ctx, h, pids...)
}

// Footprint returns a process's phys_footprint.
func (h Host) Footprint(ctx context.Context, pid int) (uint64, error) {
	return ReadFootprint(ctx, h, pid)
}

// Run implements System. A child that inherits stdout is not waited for
// past WaitDelay (#277).
func (Host) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = protocol.ComposeWaitDelay
	return cmd.Output()
}
