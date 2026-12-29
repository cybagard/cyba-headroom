package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/cybagard/cyba-headroom/internal/client"
	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/policy"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/shim"
)

const (
	// shimCheckedVar marks a checked call with the shim's PID, which the
	// real binary keeps. A binary that replaces itself with another shimmed
	// one (podman-docker's `exec podman`) has the same PID and is not
	// checked, and leased, twice; a child it starts has another PID and is.
	shimCheckedVar = "HEADROOM_SHIM_CHECKED"
)

// errCannotCheck means the daemon answered but gave no decision; a
// daemonError carries what it said.
var errCannotCheck = errors.New("the daemon cannot check calls")

// daemonError is a daemon's answer without a decision.
type daemonError struct{ said string }

func (e daemonError) Error() string { return errCannotCheck.Error() + " (" + e.said + ")" }
func (e daemonError) Unwrap() error { return errCannotCheck }

// olderDaemon is the answer of a daemon built before the check (#24).
const olderDaemon = `unknown op "check"`

// gated is how gate decided.
type gated struct {
	proceed bool
	code    int       // the exit code when not proceeding
	signal  os.Signal // the signal that ended a wait, to die of
	checked bool      // a daemon allowed the call: mark it for later shims
	lease   string    // the allow's lease, to release if the exec fails
	cfg     config.Config
}

// withDefaults is e with each unset test hook set to the real thing.
func (e Env) withDefaults() Env {
	if e.exec == nil {
		e.exec = syscall.Exec
	}
	if e.ask == nil {
		e.ask = askDaemon
	}
	if e.release == nil {
		e.release = releaseLease
	}
	if e.ancestors == nil {
		e.ancestors = shim.Ancestors
	}
	if e.parentSelf == nil {
		e.parentSelf = shim.ParentSelf
	}
	if e.getwd == nil {
		e.getwd = os.Getwd
	}
	if e.stat == nil {
		e.stat = os.Stat
	}
	if e.executable == nil {
		e.executable = os.Executable
	}
	if e.composeAsk == nil {
		env, _ := e.envOf()
		e.composeAsk = func(bin string, args []string) ([]byte, error) { return askCompose(bin, args, env, "") }
	}
	if e.composeDry == nil {
		env, _ := e.envOf()
		e.composeDry = func(bin string, args []string) ([]byte, error) { return askComposeDry(bin, args, env) }
	}
	if e.machineAsk == nil {
		env, _ := e.envOf()
		e.machineAsk = func(bin string, args []string) ([]byte, error) { return askMachine(bin, args, env) }
	}
	if e.fallbacks == nil {
		e.fallbacks = shim.Fallbacks
	}
	if e.status == nil {
		e.status = daemonStatus
	}
	if e.loginShell == nil {
		e.loginShell = askLoginShell
	}
	if e.ping == nil {
		e.ping = pingDaemon
	}
	if e.agentPID == nil {
		e.agentPID = func(label string) (int, error) { return launchdAgent(label).PID(context.Background()) }
	}
	if e.unshimmed == nil {
		e.unshimmed = unshimmed
	}
	if e.now == nil {
		e.now = time.Now
	}
	if e.raise == nil {
		e.raise = reraise
	}
	return e // wait stays nil until a wait starts: see gate
}

// dockerCLI reports whether the shim called name is Docker's CLI, which
// picks its engine as docker does: docker, or docker-compose (#266).
func dockerCLI(name string) bool { return name == "docker" || name == "docker-compose" }

// gate asks the daemon whether call c may start (R5, #28). Calls that start
// nothing, calls already checked and calls to a remote engine are not asked
// about; nor, failing open (R7), is anything when the config or the daemon
// cannot answer. A call is already checked when the marker names this
// process (an exec kept it) or its parent: podman runs its compose provider
// as its child (#354).
func gate(e Env, name, bin string, c shim.Call, getenv func(string) string) gated {
	if checked := getenv(shimCheckedVar); c.Kind == "" || checked == shim.Self() || checked != "" && checked == e.withDefaults().parentSelf() {
		return gated{proceed: true}
	}
	// The engine, once and first: a remote one proceeds before the config
	// or the call's labels matter. Docker's is its CLI's (#90), Podman's
	// podman's (#71); an unknown one ("") is this Mac's, never DOCKER_HOST
	// or CONTAINER_HOST, which the CLI ignores when the call names a
	// context or connection.
	engine, remote := "", false
	env, _ := e.envOf()
	cliEnv := withAccountHome(lookupIn(env))
	switch {
	case c.Kind == "tart", c.Kind == "machine":
		// A Tart VM or Podman machine runs on this Mac, whatever engine
		// the call names.
	case dockerCLI(name):
		engine = dockerEndpointIn(getenvOf(cliEnv), c)
		remote = engine != "" && shim.RemoteVia(e.sshG, "docker", engine, getenv)
	default:
		engine = podmanEndpointIn(cliEnv, c)
		remote = engine != "" && shim.RemoteVia(e.sshG, "podman", engine, getenv)
	}
	if remote {
		return gated{proceed: true}
	}
	h := e.withDefaults()
	cfg, err := config.Load(h.shimConfigEnv(getenv))
	if err != nil {
		notGated(e, "config: "+oneLine(err), c.Command)
		return gated{proceed: true}
	}
	if c.Guessed {
		// What it starts is a guess: which machine, pods or container, not
		// the default's to size or key (R7, #230 plan amendment 4, #241).
		notGated(e, c.Command+": an option the shim does not know", c.Command)
		return gated{proceed: true}
	}
	if c.Kind == "container" && c.Op == "clone" && c.Name == "" {
		// Podman names the clone itself: nothing would key its lease, which
		// would never bind (#241 plan amendment 1).
		notGated(e, "podman container clone: no name for the new container", c.Command)
		return gated{proceed: true}
	}
	if c.Kind == "pod" && c.Op == "clone" && c.Target == "" {
		// The same for a pod clone (#243).
		notGated(e, "podman pod clone: no name for the new pod", c.Command)
		return gated{proceed: true}
	}
	if c.Kind == "machine" && c.Op == "init" {
		// The machine it makes, sized by its own --memory (the parser's),
		// else containers.conf's: there is none yet to inspect (#241, #243).
		if c.Target == "" {
			c.Target = "podman-machine-default"
		}
		if c.MemoryBytes == 0 {
			env, _ := e.envOf()
			c.MemoryBytes = podmanMachineMemory(lookupIn(env), h.getwd)
		}
	}
	if c.Kind == "machine" && c.Op == "start" {
		// The machine's own memory, and its name: the default machine's
		// when the call names none (#230).
		name, mem, err := machineOf(bin, c.Target, h.machineAsk)
		if err != nil {
			notGated(e, "podman machine inspect: "+oneLine(err), c.Command)
			return gated{proceed: true}
		}
		c.Target, c.MemoryBytes = name, mem
	}
	if c.Kind == "container" && (c.Op == "run" || c.Op == "create") && shim.SetsLabel(e.Args[1:], protocol.LeaseLabel) {
		// The shim's label must be the one Docker keeps: past an option it
		// does not know, it goes first, and a later one would win and name
		// another worktree's lease.
		fmt.Fprintf(e.Stderr, "headroom: refused `%s`: the label %s is headroom's own\n", c.Command, protocol.LeaseLabel)
		return gated{code: exitDenied}
	}
	req := callerRequest(getenv, h.ancestors, h.getwd)
	req.Kind, req.Command, req.CostBytes = c.Kind, c.Command, c.MemoryBytes
	req.Target, req.Name, req.Op = c.Target, c.Name, c.Op
	if dockerCLI(name) {
		req.Engine = engine
	}
	req.MultiTarget, req.Targets = c.MultiTarget, c.Targets
	var idle func() bool
	if c.Kind == "compose" && (dockerCLI(name) || name == "podman") {
		// Compose names the project (-p needs no asking), and says whether
		// a detached up starts anything. podman compose is asked through
		// podman, which hands the call to its provider (#349).
		// Bounded by composeTimeout, also when the daemon turns out to be
		// down (R7). One ping first: with the daemon down, the call runs
		// with no probe, within policy.daemon_timeout (#278).
		if _, err := h.ping(cfg); err != nil {
			notGated(e, "daemon "+daemonCause(err, cfg.Policy.DaemonTimeout.Duration, cfg.Socket), c.Command)
			return gated{proceed: true}
		}
		env, _ := e.envOf()
		lookupEnv := lookupIn(env)
		asked := h.now()
		unnamed := false
		if slices.Contains(c.ComposeFiles, "-") {
			// Its file is on stdin, which the call needs: not asked.
			req.Target, unnamed = composeStdinKey(c, lookupEnv, h.getwd)
		} else {
			req.Target, req.Guessed = composeKey(name, bin, e.Args[1:], c, lookupEnv, h.getwd, h.composeAsk, h.now, h.stat)
			// Only a detached up: an attached up's dry run stops before
			// Compose would start anything ("interactive run is not
			// supported"), and a restart's lists each container as
			// restarting, running or not.
			if c.Op == "up" && c.ComposeDetached && composePlain(name, bin, e.Args[1:], h.composeAsk) {
				idle = func() bool { return composeIdle(name, bin, e.Args[1:], h.composeDry) }
			}
		}
		// The dir Compose labels it with, within what is left of the
		// budget (#158).
		req.ComposeDir = composeDir(name, e.Args[1:], c, lookupEnv, h.getwd, asked.Add(composeTimeout).Sub(h.now()), h.stat)
		if unnamed && req.ComposeDir != "" {
			// Its name is one the shim cannot know: the dir keys its
			// lease (#122). Target stays the dir's name, an older
			// daemon's key, which a newer one ignores.
			req.Unnamed = true
		}
		if getenv("HEADROOM_SHIM_DEBUG") != "" {
			fmt.Fprintf(e.Stderr, "headroom: compose project %q in %q\n", req.Target, req.ComposeDir)
		}
	}
	// A run or create carries its lease as a label: runShim adds it the
	// same way, so the two agree.
	_, req.Labelled = shim.Labelled(name, e.Args[1:], protocol.LeaseLabel, "")
	if c.Kind == "container" && (c.Op == "run" || c.Op == "create") {
		// This process becomes the CLI: once it exits, the daemon asks the
		// engine whether the call started anything (#397).
		req.PID = os.Getpid()
	}
	if c.Kind == "pod" && c.Op == "play" {
		// The pods its kube files define key its lease; none when the
		// shim cannot be sure of them (#230).
		if pods, ok := kubePods(c.KubeFiles, h.getwd); ok && len(pods) > 0 {
			req.Target, req.Targets, req.MultiTarget = pods[0], nil, len(pods) > 1
			if req.MultiTarget {
				req.Targets = pods
			}
		}
	}
	if c.Kind == "tart" {
		// The VM's own memory, and whether it takes a macOS slot (R6).
		if macOS, mem, ok := shim.TartVM(c.Target, accountHome(), getenv); ok {
			req.MacOS, req.CostBytes = macOS, mem
		} else {
			// Unknown: count it as macOS rather than let a third one by.
			req.MacOS, req.VMUnknown = true, true
			if getenv("HEADROOM_SHIM_DEBUG") != "" {
				fmt.Fprintf(e.Stderr, "headroom: no config for the VM in `%s` under TART_HOME: counted as a macOS VM\n", c.Command)
			}
		}
		// This process becomes tart run: when it exits before its VM
		// appears, the daemon ends the lease (#29).
		req.PID = os.Getpid()
	}
	wait := shim.IsTrue(getenv("BUDGET_WAIT"))
	// A waiting call asks to be queued, and asks again with the ticket each
	// deny gives it, which keeps its place (#72). An older daemon gives
	// none: it asks again as it always did.
	req.Wait = wait
	var deadline time.Time
	for {
		if idle != nil {
			// Asked afresh each time: a wait may outlast what it said.
			req.Idle = idle()
		}
		d, err := h.ask(cfg, req)
		if h.wait != nil {
			// A Ctrl-C during the ask cancels the call, even one now allowed.
			if sig := h.wait(0); sig != nil {
				if err == nil && d.Allow && d.LeaseID != "" {
					_ = h.release(cfg, d.LeaseID)
				}
				return interrupted(sig)
			}
		}
		switch {
		case err != nil:
			// Also while waiting: a daemon that went away must not hold
			// the call (R7).
			notGated(e, "daemon "+daemonCause(err, cfg.Policy.DaemonTimeout.Duration, cfg.Socket), c.Command)
			return gated{proceed: true}
		case d.Allow:
			if getenv("HEADROOM_SHIM_DEBUG") != "" {
				if d.Worktree == "" {
					fmt.Fprintln(e.Stderr, "headroom: allowed as a manual call")
				} else {
					fmt.Fprintf(e.Stderr, "headroom: allowed for %s (by %s)\n", d.Worktree, d.IdentifiedBy)
				}
			}
			return gated{proceed: true, checked: true, lease: d.LeaseID, cfg: cfg}
		case !wait || !d.Retry:
			fmt.Fprintln(e.Stderr, d.Message)
			fmt.Fprintln(e.Stderr, denyHint(d))
			return gated{code: exitDenied}
		case deadline.IsZero():
			deadline = h.now().Add(cfg.Policy.WaitTimeout.Duration)
			if h.wait == nil {
				// One registration for the whole wait, asks included.
				w := newSignalWait()
				defer w.stop()
				h.wait = w.sleep
			}
			fmt.Fprintf(e.Stderr, "headroom: waiting for room for `%s`%s, up to %s (BUDGET_WAIT)\n",
				c.Command, why(d), cfg.Policy.WaitTimeout.Duration)
		case !h.now().Before(deadline):
			fmt.Fprintln(e.Stderr, d.Message)
			fmt.Fprintf(e.Stderr, "headroom: gave up after waiting %s (policy.wait_timeout)\n", cfg.Policy.WaitTimeout.Duration)
			return gated{code: exitDenied}
		}
		req.Ticket = d.Ticket
		if sig := h.wait(protocol.WaitPoll); sig != nil {
			return interrupted(sig)
		}
	}
}

// accountHome is accountHomeDir; tests replace it, to read no real files.
var accountHome = accountHomeDir

// accountHomeDir is the user's home in the account database, whatever HOME
// says; "" if it is not there.
func accountHomeDir() string {
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return ""
	}
	return u.HomeDir
}

// withAccountHome is lookupEnv with an empty or unset HOME given as the
// account's, where docker and podman then look for their own files (#395).
func withAccountHome(lookupEnv func(string) (string, bool)) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := lookupEnv(k)
		if k == "HOME" && v == "" {
			if home := accountHome(); home != "" {
				return home, true
			}
		}
		return v, ok
	}
}

// shimConfigEnv is getenv for loading a shim call's config: with no
// HEADROOM_CONFIG_DIR, a shim in an install's default shim dir,
// <X>/headroom/shims, names <X>/headroom, so a call whose XDG_CONFIG_HOME or
// HOME is changed or unset still reaches that install's daemon (#395). A
// custom shim_dir may end the same: only a dir that holds d.sock or
// config.toml counts.
func (e Env) shimConfigEnv(getenv func(string) string) func(string) string {
	self, err := e.executable()
	if err != nil || getenv("HEADROOM_CONFIG_DIR") != "" {
		return getenv
	}
	shims := filepath.Dir(filepath.Clean(self))
	dir := filepath.Dir(shims)
	def := config.Defaults(dir)
	if shims != def.ShimDir || filepath.Base(dir) != "headroom" {
		return getenv
	}
	for _, f := range []string{def.Socket, filepath.Join(dir, config.FileName)} {
		if _, err := e.stat(f); err == nil {
			return func(k string) string {
				if k == "HEADROOM_CONFIG_DIR" {
					return dir
				}
				return getenv(k)
			}
		}
	}
	return getenv
}

// podmanMachineMemory is the memory podman machine init gives a machine
// without --memory, in bytes, read from the containers.conf files podman
// 6.1.3 reads, as measured (#243 plan): CONTAINERS_CONF, else the user's
// containers.conf and its containers.conf.d/*.conf in lexical order; then
// CONTAINERS_CONF_OVERRIDE. Podman ignores either when empty, and takes an
// empty XDG_CONFIG_HOME as the working directory (getwd). The last [machine] memory > 0 wins. Any error,
// on which podman fails too, or no value gives podman's 2048 MiB. The
// system files are not read.
func podmanMachineMemory(lookupEnv func(string) (string, bool), getwd func() (string, error)) uint64 {
	const fallback = 2048 << 20
	var files []string
	required := map[string]bool{}
	if path, _ := lookupEnv("CONTAINERS_CONF"); path != "" {
		files, required[path] = append(files, path), true
	} else {
		dir, set := lookupEnv("XDG_CONFIG_HOME")
		switch {
		case set && dir == "":
			// Podman reads an empty one as the working directory.
			wd, err := getwd()
			if err != nil {
				return fallback
			}
			dir = wd
		case dir == "":
			if home, _ := lookupEnv("HOME"); home != "" {
				dir = filepath.Join(home, ".config")
			}
		}
		if dir != "" {
			dir = filepath.Join(dir, "containers")
			dropIns, _ := filepath.Glob(filepath.Join(dir, "containers.conf.d", "*.conf"))
			slices.Sort(dropIns)
			files = append(append(files, filepath.Join(dir, "containers.conf")), dropIns...)
		}
	}
	if path, _ := lookupEnv("CONTAINERS_CONF_OVERRIDE"); path != "" {
		files, required[path] = append(files, path), true
	}
	var mib uint64
	for _, f := range files {
		var conf struct{ Machine struct{ Memory uint64 } }
		_, err := toml.DecodeFile(f, &conf)
		if errors.Is(err, fs.ErrNotExist) && !required[f] {
			continue
		}
		if err != nil {
			return fallback
		}
		if n := conf.Machine.Memory; n > 0 {
			mib = n
		}
	}
	if mib == 0 || mib > 1<<30 {
		return fallback
	}
	return mib << 20
}

// machineOf is what podman machine inspect (ask, at the real binary bin)
// says of machine name, or of the default machine when name is "": its
// name and its memory (Resources.Memory, MiB), which its VM takes when it
// starts.
func machineOf(bin, name string, ask func(bin string, args []string) ([]byte, error)) (string, uint64, error) {
	args := []string{"machine", "inspect"}
	if name != "" {
		args = append(args, name)
	}
	out, err := ask(bin, args)
	if err != nil {
		return "", 0, err
	}
	var machines []struct {
		Name      string
		Resources struct{ Memory uint64 }
	}
	if err := json.Unmarshal(out, &machines); err != nil {
		return "", 0, err
	}
	if len(machines) != 1 || machines[0].Name == "" || machines[0].Resources.Memory == 0 || machines[0].Resources.Memory > 1<<30 {
		return "", 0, errors.New("no machine's name and memory in its output")
	}
	return machines[0].Name, machines[0].Resources.Memory << 20, nil
}

// kubeFileMax is the most of a kube file the shim reads: one that never
// ends must not cost the shim memory in its own gate.
const kubeFileMax = 1 << 20

// kubePods are the pods a kube play of files makes: each Pod's
// metadata.name, read within composeTimeout. ok is false when the shim
// cannot be sure of them: a file on stdin or at a URL, one it cannot read
// or that is longer than kubeFileMax, and any document of another workload
// kind (a Deployment's pod Podman names itself) or that it cannot read for
// sure (kubeDocPod). Relative paths are in the working directory (getwd).
func kubePods(files []string, getwd func() (string, error)) (pods []string, ok bool) {
	if len(files) == 0 {
		return nil, false
	}
	type found struct {
		pods []string
		ok   bool
	}
	f, done := within(composeTimeout, func() found {
		var out []string
		for _, name := range files {
			if name == "-" || strings.Contains(name, "://") {
				return found{}
			}
			if !filepath.IsAbs(name) {
				cwd, err := getwd()
				if err != nil {
					return found{}
				}
				name = filepath.Join(cwd, name)
			}
			b, err := readUpTo(name, kubeFileMax)
			if err != nil {
				return found{}
			}
			for doc := range strings.SplitSeq(string(b), "\n---") {
				pod, isPod, sure := kubeDocPod(doc)
				if !sure {
					return found{}
				}
				if isPod {
					out = append(out, pod)
				}
			}
		}
		return found{out, true}
	})
	return f.pods, done && f.ok
}

// readUpTo reads the regular file path, failing when it is longer than max.
func readUpTo(path string, limit int64) ([]byte, error) {
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("too long")
	}
	return b, err
}

// kubeDocPod reads one YAML document of a kube file in block style: its
// top-level kind and, for a Pod, the name under its top-level metadata.
// sure is false for a workload of another kind (Podman names its pod),
// and for anything not written that plainly: no kind, a Pod without a
// plain name, a flow mapping, JSON. A document of no workload (a claim, a
// config map, a secret, comments only) makes no pod, for sure.
func kubeDocPod(doc string) (pod string, isPod, sure bool) {
	kind, name := "", ""
	inMeta, metaIndent, empty := false, -1, true
	for line := range strings.Lines(doc) {
		line = strings.TrimRight(line, " \t\r\n")
		trimmed := strings.TrimLeft(line, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || line == "---" || strings.HasPrefix(line, "--- ") || line == "-" {
			continue
		}
		empty = false
		indent := len(line) - len(trimmed)
		key, value, isKey := strings.Cut(trimmed, ":")
		value = yamlScalar(value)
		if indent == 0 {
			inMeta = false
			if !isKey {
				return "", false, false
			}
			switch key {
			case "kind":
				kind = value
			case "metadata":
				if value != "" {
					return "", false, false // metadata: {name: x}
				}
				inMeta, metaIndent = true, -1
			}
			continue
		}
		if inMeta {
			if metaIndent < 0 {
				metaIndent = indent
			}
			if indent == metaIndent && isKey && key == "name" {
				name = value
			}
		}
	}
	switch kind {
	case "Pod":
		return name, true, name != ""
	case "PersistentVolumeClaim", "ConfigMap", "Secret":
		return "", false, true
	case "":
		return "", false, empty
	}
	return "", false, false
}

// yamlScalar is a plain or quoted YAML scalar, without a trailing comment;
// "" for anything else (a flow mapping or sequence, an anchor, a block
// scalar), which kubeDocPod then cannot be sure of.
func yamlScalar(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
		if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
			if rest := strings.TrimSpace(v[end+2:]); rest == "" || strings.HasPrefix(rest, "#") {
				return v[1 : end+1]
			}
		}
		return ""
	}
	v, _, _ = strings.Cut(v, " #")
	v = strings.TrimSpace(v)
	if strings.ContainsAny(v, "{}[]&*|>!%@`\"'") {
		return ""
	}
	return v
}

// interrupted is a wait ended by sig: exit as the shell reports it.
func interrupted(sig os.Signal) gated {
	code := 128
	if n, ok := sig.(syscall.Signal); ok {
		code += int(n)
	}
	return gated{code: code, signal: sig}
}

// callerRequest is a check request carrying who is calling: the worktree
// from the environment (HEADROOM_WORKTREE, else ORCA_WORKTREE_ID), else
// the working directory and the parent PIDs for the daemon to match.
func callerRequest(getenv func(string) string, ancestors func() []int, getwd func() (string, error)) protocol.CheckRequest {
	var r protocol.CheckRequest
	if r.Worktree = getenv("HEADROOM_WORKTREE"); r.Worktree == "" {
		r.Worktree = getenv("ORCA_WORKTREE_ID")
	}
	if r.Worktree != "" {
		return r
	}
	r.Cwd, _ = getwd()
	if resolved, err := filepath.EvalSymlinks(r.Cwd); err == nil && resolved != r.Cwd {
		r.RealCwd = resolved
	}
	r.Ancestors = ancestors()
	return r
}

// composeProject is a compose call's project, as Compose itself names it
// (#33): -p (target), else the name docker compose config gives, run with
// the call's own global options (args, of name: docker, docker-compose or
// podman: -f, --project-directory, --env-file, --config, ...) in its own
// environment and working directory.
// Compose labels each container with the project, so the name is the
// lease's key. Asking Compose, rather than reading .env, override files and
// name: the way it does, keeps the two from parting. When Compose cannot
// say (its config fails or times out), the name it gives by default
// (composeDefaultProject, #84).
func composeProject(name, bin string, args []string, c shim.Call, lookupEnv func(string) (string, bool), getwd func() (string, error), ask func(bin string, args []string) ([]byte, error)) string {
	project, _ := composeKey(name, bin, args, c, lookupEnv, getwd, ask, time.Now, os.Stat)
	return project
}

// composeKey is composeProject's name, and whether it is a guess: the name
// Compose gives by default, its config having failed, which misses a name
// Compose finds elsewhere (#85). The lease book trusts a guess less (#84).
// now and stat are the clock and os.Stat.
func composeKey(name, bin string, args []string, c shim.Call, lookupEnv func(string) (string, bool), getwd func() (string, error),
	ask func(bin string, args []string) ([]byte, error), now func() time.Time, stat func(string) (fs.FileInfo, error)) (project string, guessed bool) {
	if c.Target != "" {
		return c.Target, false
	}
	cargs, ok := shim.ComposeConfig(name, args, false)
	if !ok {
		return "", false
	}
	asked := now()
	out, err := ask(bin, cargs)
	var cfg struct {
		Name string `json:"name"`
	}
	if err != nil || json.Unmarshal(out, &cfg) != nil {
		project = composeDefaultProject(c, lookupEnv, getwd, asked.Add(composeTimeout), now, stat)
		return project, project != ""
	}
	return cfg.Name, false
}

// composeDefaultProject is the project Compose names when it is not asked
// (#84): COMPOSE_PROJECT_NAME from the call's environment, else from the
// env files (composeEnvFileProject, #85), else the name of the project
// directory: --project-directory, else the directory of the first file (-f,
// else COMPOSE_FILE split by COMPOSE_PATH_SEPARATOR; not stdin's -), else of
// the compose file found in the working directory or the nearest of its
// parents, else the working directory. Normalised as Compose does. As
// compose-go's cli/options.go has it (GetWorkingDir, WithConfigFileEnv,
// WithDefaultConfigPath, withNamePrecedenceLoad) and
// loader.NormalizeProjectName; Compose's docs, "Specify a project name".
// Compose reads .env in the directory it has before COMPOSE_FILE and the
// search (--project-directory, -f's, else the working directory), then in
// the project directory it ends with, the first winning (docker/compose's
// cmd/compose/compose.go, toProjectOptions). The files are read and the
// parents searched until deadline, by the clock now: config has already
// waited.
//
// It cannot see a name: in the compose file, nor a COMPOSE_FILE in .env, nor
// an interpolated COMPOSE_PROJECT_NAME: there the name differs from
// Compose's, and the lease, a guess, binds nothing (entry.guessed).
func composeDefaultProject(c shim.Call, lookupEnv func(string) (string, bool), getwd func() (string, error), deadline time.Time, now func() time.Time,
	stat func(string) (fs.FileInfo, error)) string {
	getenv := getenvOf(lookupEnv)
	if name := getenv("COMPOSE_PROJECT_NAME"); name != "" {
		return normalProject(name)
	}
	cwd, err := getwd()
	if err != nil {
		return ""
	}
	dir := composeWorkingDir(c, cwd)
	if name, ok, _ := composeEnvFileProject(c, lookupEnv, cwd, []string{dir}, deadline.Sub(now())); ok {
		return normalProject(name)
	}
	if dir == cwd && c.ComposeProjectDir == "" {
		dir, _ = composeProjectDir(c, getenv, cwd, deadline.Sub(now()), stat)
		if dir != cwd {
			// The working directory's .env again, first: one that sets it
			// to a name the shim cannot know wins too.
			if name, ok, _ := composeEnvFileProject(c, lookupEnv, cwd, []string{cwd, dir}, deadline.Sub(now())); ok {
				return normalProject(name)
			}
		}
	}
	return normalProject(filepath.Base(dir))
}

// composeProjectDir is the project directory Compose ends with, in the
// working directory cwd: composeWorkingDir when the call has
// --project-directory or an -f, else the directory of COMPOSE_FILE's first
// entry (split by COMPOSE_PATH_SEPARATOR; getenv is the call's
// environment), else of the compose file found in cwd or the nearest of
// its parents, searched within left (composeFileDirWithin). found is false
// when the search found none or gave up: dir is then cwd.
func composeProjectDir(c shim.Call, getenv func(string) string, cwd string, left time.Duration,
	stat func(string) (fs.FileInfo, error)) (dir string, found bool) {
	if c.ComposeProjectDir != "" || len(c.ComposeFiles) > 0 {
		return composeWorkingDir(c, cwd), true
	}
	if i := firstComposeFile(composeFileEnv(getenv)); i >= 0 {
		return filepath.Dir(absIn(cwd, composeFileEnv(getenv)[i])), true
	}
	if d, ok := composeFileDirWithin(cwd, left, stat); ok {
		return d, true
	}
	return cwd, false
}

// composeFileEnv is COMPOSE_FILE in the call's environment (getenv), split
// by COMPOSE_PATH_SEPARATOR, else the OS's list separator; nil when unset.
func composeFileEnv(getenv func(string) string) []string {
	f := getenv("COMPOSE_FILE")
	if f == "" {
		return nil
	}
	sep := getenv("COMPOSE_PATH_SEPARATOR")
	if sep == "" {
		sep = string(filepath.ListSeparator)
	}
	return strings.Split(f, sep)
}

// composeDir is the working dir Compose labels a docker compose call's
// project with (com.docker.compose.project.working_dir), absolute and
// cleaned, symlinks kept as given, as Compose v5 does (the #158 probe):
// composeProjectDir, with the working directory from getwd, which keeps a
// shell's $PWD. Within left, what is left of the call's compose budget.
// It is "" whenever the shim cannot be sure, never a guess: args (after
// name) give --workdir, Compose's hidden alias of --project-directory;
// the working directory is unknown and the dir would be relative to it;
// the search finds no compose file or gives up; the file is remote (a git
// or OCI reference); a COMPOSE_FILE entry is stdin (-); or, with neither
// --project-directory nor an -f, an env file sets, or could set
// (composeEnvFileValue), COMPOSE_FILE when the call's environment has
// none, or COMPOSE_PATH_SEPARATOR when it has COMPOSE_FILE but not that.
func composeDir(name string, args []string, c shim.Call, lookupEnv func(string) (string, bool), getwd func() (string, error), left time.Duration,
	stat func(string) (fs.FileInfo, error)) string {
	global, ok := shim.ComposeConfig(name, args, false)
	if !ok || slices.ContainsFunc(global[:len(global)-3], func(a string) bool { return a == "--workdir" || strings.HasPrefix(a, "--workdir=") }) {
		return ""
	}
	getenv := getenvOf(lookupEnv)
	files := c.ComposeFiles
	if c.ComposeProjectDir == "" && len(files) == 0 {
		if files = composeFileEnv(getenv); slices.Contains(files, "-") {
			return ""
		}
	}
	if c.ComposeProjectDir == "" {
		if i := firstComposeFile(files); i >= 0 && remoteComposeFile(files[i]) {
			return ""
		}
	}
	cwd, err := getwd()
	if err != nil {
		if dir := composeWorkingDir(c, ""); filepath.IsAbs(dir) {
			return dir
		}
		return ""
	}
	key := "" // the setting an env file could move the dir with
	switch {
	case c.ComposeProjectDir != "" || len(c.ComposeFiles) > 0:
	case len(files) == 0:
		key = "COMPOSE_FILE"
	case getenv("COMPOSE_PATH_SEPARATOR") == "":
		key = "COMPOSE_PATH_SEPARATOR" // it splits the environment's COMPOSE_FILE
	}
	if key != "" {
		if _, set, _, done := composeEnvFileValue(c, lookupEnv, key, cwd, []string{cwd}, left); set || !done {
			return ""
		}
	}
	if dir, found := composeProjectDir(c, getenv, cwd, left, stat); found {
		return dir
	}
	return ""
}

// remoteComposeFile reports whether compose file f is one Compose fetches:
// a URL (oci://, https://...) or a git reference in scp form (git@host:).
func remoteComposeFile(f string) bool {
	if strings.Contains(f, "://") {
		return true
	}
	at, colon := strings.Index(f, "@"), strings.Index(f, ":")
	return at > 0 && colon > at && !strings.Contains(f[:at], "/")
}

// composeWorkingDir is the project directory Compose has before it looks
// for a compose file, relative to the working directory cwd:
// --project-directory, else the directory of the first -f file that is not
// stdin's -, else cwd (compose-go 32d8d5d, cli/options.go GetWorkingDir).
func composeWorkingDir(c shim.Call, cwd string) string {
	if c.ComposeProjectDir != "" {
		return absIn(cwd, c.ComposeProjectDir)
	}
	if i := firstComposeFile(c.ComposeFiles); i >= 0 {
		return filepath.Dir(absIn(cwd, c.ComposeFiles[i]))
	}
	return cwd
}

// firstComposeFile is the index of the first of files that is not stdin's
// -, or -1.
func firstComposeFile(files []string) int {
	return slices.IndexFunc(files, func(f string) bool { return f != "-" })
}

// composeFileDir is the nearest of dir and its parents that holds a compose
// file under one of the names Compose looks for (compose-go's
// DefaultFileNames).
func composeFileDir(dir string, stat func(string) (fs.FileInfo, error)) (string, bool) {
	for {
		for _, n := range []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"} {
			if _, err := stat(filepath.Join(dir, n)); err == nil {
				return dir, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// composeFileDirWithin is composeFileDir given up after left, what is left
// of config's budget: a parent may be a mount that hangs (autofs's /net),
// and the call has already waited for config (#84). Given up, none is
// found. The search left behind ends with the process, which the real
// binary replaces.
func composeFileDirWithin(dir string, left time.Duration, stat func(string) (fs.FileInfo, error)) (string, bool) {
	if left <= 0 {
		return "", false
	}
	type found struct {
		dir string
		ok  bool
	}
	done := make(chan found, 1)
	go func() {
		d, ok := composeFileDir(dir, stat)
		done <- found{d, ok}
	}()
	t := time.NewTimer(left)
	defer t.Stop()
	select {
	case f := <-done:
		return f.dir, f.ok
	case <-t.C:
		return "", false
	}
}

// absIn is path p made absolute in directory dir.
func absIn(dir, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(dir, p)
}

// expandUser is env file path p with a leading ~ replaced by home, as
// docker/compose's normalizeProjectOptions expands each --env-file
// (cmd/compose/compose.go, e11dce5) with compose-go's paths.ExpandUser
// (paths/home.go, 32d8d5d) for the project load, after setEnvWithDotEnv
// has read it unexpanded: any p starting with ~, ~user too, is home
// joined with the rest; without a HOME, p is kept.
func expandUser(p, home string) string {
	if !strings.HasPrefix(p, "~") || home == "" {
		return p
	}
	return filepath.Join(home, p[1:])
}

// composePlain reports whether a compose call's dry run tells what it
// starts. Not when Compose's dry run cannot see it: a model provider (a
// service's provider or models, in any profile) runs for real even in a
// dry run; a pull or build (--pull always, --build, a pull_policy other
// than missing or never) is not done, so a newer image's recreate is not
// shown. Config, with the call's own options, runs none of them.
func composePlain(name, bin string, args []string, ask func(bin string, args []string) ([]byte, error)) bool {
	for i, a := range args {
		if a == "--build" || a == "--pull=always" || a == "--pull" && i+1 < len(args) && args[i+1] == "always" {
			return false
		}
		// --build=true, =1, =T: a build. Only a false one builds nothing.
		if v, ok := strings.CutPrefix(a, "--build="); ok {
			if build, err := strconv.ParseBool(v); err != nil || build {
				return false
			}
		}
	}
	cargs, ok := shim.ComposeConfig(name, args, true)
	if !ok {
		return false
	}
	out, err := ask(bin, cargs)
	var cfg struct {
		Models   json.RawMessage `json:"models"`
		Services map[string]struct {
			Provider   json.RawMessage `json:"provider"`
			Models     json.RawMessage `json:"models"`
			PullPolicy string          `json:"pull_policy"`
		} `json:"services"`
	}
	if err != nil || json.Unmarshal(out, &cfg) != nil {
		return false
	}
	plain := noJSON(cfg.Models)
	for _, sv := range cfg.Services {
		switch sv.PullPolicy {
		case "", "missing", "if_not_present", "never":
		default:
			plain = false
		}
		plain = plain && noJSON(sv.Provider) && noJSON(sv.Models)
	}
	return plain
}

// noJSON reports whether a JSON value is absent, null or empty.
func noJSON(v json.RawMessage) bool {
	switch strings.TrimSpace(string(v)) {
	case "", "null", "{}", "[]":
		return true
	}
	return false
}

// ansi matches a terminal's colour codes.
var ansi = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// composeIdle reports whether Compose's own dry run of the call (args,
// with --dry-run added) says it creates, recreates and starts nothing:
// compose up -d of a stack that runs as configured. Asking Compose, rather
// than reading its config against what runs, leaves what it does (profiles,
// replicas, --scale, pull policies, a changed file or image) to Compose.
// false when it cannot say: the call holds its estimate.
func composeIdle(name, bin string, args []string, dry func(bin string, args []string) ([]byte, error)) bool {
	dryArgs, ok := shim.DryRun(name, args)
	if !ok {
		return false
	}
	out, err := dry(bin, dryArgs)
	if err != nil {
		return false
	}
	running := false
	for line := range strings.Lines(ansi.ReplaceAllString(string(out), "")) {
		// " Container app-db-1 Running", also after an older Compose's
		// "DRY-RUN MODE -" or a tty's tick.
		f := strings.Fields(line)
		i := slices.Index(f, "Container")
		if i < 0 || len(f) < i+3 {
			continue
		}
		switch status := f[len(f)-1]; {
		case status == "Running":
			running = true
		case strings.HasPrefix(status, "Creat"), strings.HasPrefix(status, "Recreat"),
			strings.HasPrefix(status, "Start"), strings.HasPrefix(status, "Restart"):
			return false
		}
		// Waiting, Healthy: a healthcheck it waits for starts nothing.
	}
	return running
}

// composeStdinKey names the project of compose -f - as Compose does
// when its file is on stdin: -p, else COMPOSE_PROJECT_NAME from the
// environment, else from the env files (composeEnvFileProject), else the
// project directory's name (composeWorkingDir; with no working directory,
// only an absolute one). unknown is set when an env file sets
// COMPOSE_PROJECT_NAME to a value the shim cannot know (envFileValue): the
// project is then the directory's, which the caller sends only when it
// has no dir to key the lease by instead (#122). A name: in the piped file
// is not seen: that lease then does not bind, and holds its cost (failing
// closed).
func composeStdinKey(c shim.Call, lookupEnv func(string) (string, bool), getwd func() (string, error)) (project string, unknown bool) {
	getenv := getenvOf(lookupEnv)
	switch {
	case c.Target != "":
		return c.Target, false
	case getenv("COMPOSE_PROJECT_NAME") != "":
		return normalProject(getenv("COMPOSE_PROJECT_NAME")), false
	}
	cwd, err := getwd()
	if err != nil {
		if dir := composeWorkingDir(c, ""); filepath.IsAbs(dir) {
			project = normalProject(filepath.Base(dir))
		}
		return project, false
	}
	dir := composeWorkingDir(c, cwd)
	name, ok, unknown := composeEnvFileProject(c, lookupEnv, cwd, []string{dir}, composeTimeout)
	if ok {
		return normalProject(name), false
	}
	return normalProject(filepath.Base(dir)), unknown
}

// composeEnvFileProject is COMPOSE_PROJECT_NAME as the env files Compose
// loads set it (#85), read within left; ok is false when none sets it to a
// value the shim can know, or the time ran out, and unknown is set when
// one sets it to a value the shim cannot know (envFileValue: not a file
// Compose fails on, which starts nothing). The files: the call's
// --env-files, else COMPOSE_ENV_FILES (comma-separated), relative to the
// working directory cwd, a later one winning, read twice when one starts
// with ~: first as they are (setEnvWithDotEnv, so a ~ is a directory in
// cwd), then with a leading ~ the home directory (normalizeProjectOptions,
// expandUser), the first read's name winning, as setEnvWithDotEnv puts it
// in the process environment; else .env in each of dirs,
// the first that sets it winning, unless COMPOSE_DISABLE_ENV_FILE is true.
// A file Compose fails on (envFileValue's error) leaves the name unknown,
// whatever the others set: an --env-file that does not exist or is a
// directory, and any file that cannot be read or parsed. A .env that does
// not exist or is a directory is skipped, as Compose skips it; a .env
// after the first that sets it is not read, though Compose fails on one it
// cannot parse. As docker/compose's cmd/compose/compose.go (e11dce5) has it
// (the --env-file flag's default,
// toProjectOptions: WithEnvFiles and WithDotEnv once before the compose file
// is found and once after, so the working directory's .env and then the
// found project directory's) and compose-go's cli/options.go (WithEnvFiles,
// WithDotEnv), dotenv/env.go (GetEnvFromFile: one map, a later file
// overwriting) and types/mapping.go (Mapping.Merge keeps what is set: the
// process environment, then the first .env, beat what follows). A
// COMPOSE_PROJECT_NAME set in the process environment, even empty, is kept
// (WithOsEnv copies it so), and none is read: an empty one leaves the
// directory's name (withNamePrecedenceLoad).
func composeEnvFileProject(c shim.Call, lookupEnv func(string) (string, bool), cwd string, dirs []string, left time.Duration) (name string, ok, unknown bool) {
	if _, set := lookupEnv("COMPOSE_PROJECT_NAME"); set {
		return "", false, false
	}
	name, set, known, done := composeEnvFileValue(c, lookupEnv, "COMPOSE_PROJECT_NAME", cwd, dirs, left)
	return name, done && name != "", done && set && !known
}

// composeEnvFileValue is key's value as the env files Compose loads set it,
// the files and their order as composeEnvFileProject has them, read within
// left (done false when the time ran out). set is whether one sets it, or
// may: a file Compose fails on leaves it set to a value the shim cannot
// know (""), as does one that sets it to such a value; known is false for
// the latter (envFileValue).
func composeEnvFileValue(c shim.Call, lookupEnv func(string) (string, bool), key, cwd string, dirs []string, left time.Duration) (value string, set, known, done bool) {
	getenv := getenvOf(lookupEnv)
	files := c.ComposeEnvFiles
	if len(files) == 0 {
		files = strings.FieldsFunc(getenv("COMPOSE_ENV_FILES"), func(r rune) bool { return r == ',' })
	}
	var pre []string // the files setEnvWithDotEnv reads, when not files
	if len(files) > 0 {
		dirs = nil
		pre, files = slices.Clone(files), slices.Clone(files)
		for i, f := range files {
			pre[i], files[i] = absIn(cwd, f), absIn(cwd, expandUser(f, getenv("HOME")))
		}
		if slices.Equal(pre, files) {
			pre = nil
		}
	} else if off, _ := strconv.ParseBool(getenv("COMPOSE_DISABLE_ENV_FILE")); off {
		return "", false, true, true
	}
	type setting struct {
		value      string
		set, known bool
	}
	found, done := within(left, func() (got setting) {
		// The --env-files: the last that sets it, pre's beating files'.
		preSet := false
		for i, f := range slices.Concat(pre, files) {
			v, set, known, err := envFileValue(f, key)
			if err != nil {
				return setting{"", true, true}
			}
			if set && (i < len(pre) || !preSet) {
				got, preSet = setting{v, true, known}, i < len(pre)
			}
		}
		// The .env files: the first that sets it.
		for _, d := range dirs {
			v, set, known, err := envFileValue(filepath.Join(d, ".env"), key)
			switch {
			case errors.Is(err, errEnvNoFile):
			case err != nil:
				return setting{"", true, true}
			case set:
				return setting{v, true, known}
			}
		}
		return got
	})
	return found.value, found.set, found.known, done
}

// envFileMax is the most of an env file the shim reads (#85): a .env is a
// few lines, and one that never ends (a link to /dev/zero) must not cost
// the shim memory in its own gate.
const envFileMax = 64 << 10

// envFileValue is key's value in env file path, whether the file sets
// it, and whether the shim can know the value it sets: "" when not
// (envValue). A path that does not
// stat, or is a directory, is errEnvNoFile; a file that cannot be read, or
// that envValue rejects, errEnvRejected: Compose fails on either
// (compose-go 32d8d5d, dotenv/env.go GetEnvFromFile: "couldn't find env
// file", "is a directory", the read's error, "failed to read"), except on a
// .env that does not stat or is a directory, which it does not load
// (cli/options.go WithEnvFiles). One that is not a regular file (a device,
// a FIFO: stat, unlike open, does not wait on one) sets nothing. One longer
// than envFileMax sets a value the shim cannot know.
func envFileValue(path, key string) (value string, set, known bool, err error) {
	switch fi, err := os.Stat(path); {
	case err != nil, fi.IsDir():
		return "", false, true, errEnvNoFile
	case !fi.Mode().IsRegular():
		return "", false, true, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, true, errEnvRejected
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, envFileMax+1))
	switch {
	case err != nil:
		return "", false, true, errEnvRejected
	case len(b) > envFileMax:
		return "", true, false, nil
	}
	return envValue(string(b), key)
}

// envValue is key's value in env file src, and whether src sets it, read a
// statement at a time as compose-go's dotenv parser does (dotenv/parser.go,
// parse; godotenv.go drops a UTF-8 BOM): blank lines and # comments
// skipped; an optional export; KEY=VALUE or KEY: VALUE, spaces around
// both; a value in single or double quotes, which may span lines and
// escape its quote with \; an unquoted one up to the line's end or " #".
// A bare KEY looks itself up, which leaves key as it was. A value Compose
// would interpolate ($, unquoted or in double quotes) or unescape (\ in
// double quotes) is unknown: "", known false. A file the parser rejects is
// errEnvRejected, as Compose then fails on it: a key with a space or a
// character outside letters, digits and _.-[], a quote never closed, and an
// export followed by nothing but spaces ("zero length string"; one followed
// by a newline is a bare key, and a bare export a value of key "").
func envValue(src, key string) (value string, set, known bool, err error) {
	src = strings.TrimPrefix(src, "\uFEFF")
	known = true
	for {
		src = strings.TrimLeftFunc(src, unicode.IsSpace)
		if src == "" {
			return value, set, known, nil
		}
		if src[0] == '#' {
			_, src, _ = strings.Cut(src, "\n")
			continue
		}
		if exportPrefix.MatchString(src) {
			src = strings.TrimLeftFunc(strings.TrimPrefix(src, "export"), envSpace)
			if src == "" {
				return "", false, true, errEnvRejected // "zero length string"
			}
		}
		// The key, up to =, : or a newline (a bare key); with none, the
		// key is "" and the statement its value.
		k, bare := "", false
		for i, r := range src {
			if envSpace(r) || r == '_' || r == '.' || r == '-' || r == '[' || r == ']' || unicode.IsLetter(r) || unicode.IsNumber(r) {
				continue
			}
			if r != '=' && r != ':' && r != '\n' {
				return "", false, true, errEnvRejected
			}
			k, bare, src = src[:i], r == '\n', src[i+1:]
			break
		}
		if k = strings.TrimRightFunc(k, unicode.IsSpace); strings.Contains(k, " ") {
			return "", false, true, errEnvRejected
		}
		src = strings.TrimLeftFunc(src, envSpace)
		if bare {
			continue
		}
		var v string
		var vKnown bool
		if src != "" && (src[0] == '"' || src[0] == '\'') {
			quote, closed, escaped := src[0], false, false
			var b []byte
			i := 1
			for ; i < len(src) && !closed; i++ {
				switch ch := src[i]; {
				case ch != quote && !escaped && ch == '\\':
					escaped = true
				case ch != quote && escaped:
					escaped = false
					b = append(b, '\\', ch)
				case ch != quote, escaped: // an escaped quote is kept
					escaped = false
					b = append(b, ch)
				default:
					closed = true
				}
			}
			if !closed {
				return "", false, true, errEnvRejected
			}
			v, src = string(b), src[i:]
			vKnown = quote == '\'' || !strings.ContainsAny(v, `$\`)
		} else {
			v, src, _ = strings.Cut(src, "\n")
			v, _, _ = strings.Cut(v, " #")
			v = strings.TrimRightFunc(v, unicode.IsSpace)
			vKnown = !strings.Contains(v, "$")
		}
		if k == key {
			value, set, known = v, true, vKnown
			if !known {
				value = ""
			}
		}
	}
}

var (
	// errEnvNoFile is a path that is no env file: Compose fails on it as an
	// --env-file and skips it as a .env.
	errEnvNoFile = errors.New("no env file")
	// errEnvRejected is an env file Compose fails on.
	errEnvRejected = errors.New("an env file Compose fails on")
)

// exportPrefix is the export an env file's statement may start with
// (compose-go's dotenv exportRegex).
var exportPrefix = regexp.MustCompile(`^export\s+`)

// envSpace is a space within an env file's line (compose-go's dotenv
// isSpace): not a newline.
func envSpace(r rune) bool {
	switch r {
	case '\t', '\v', '\f', '\r', ' ', 0x85, 0xA0:
		return true
	}
	return false
}

// getenvOf is lookupEnv as getenv: "" when unset.
func getenvOf(lookupEnv func(string) (string, bool)) func(string) string {
	return func(k string) string {
		v, _ := lookupEnv(k)
		return v
	}
}

// within is f's result, unless it takes longer than left: then false. What
// f is left doing ends with the process, which the real binary replaces.
func within[T any](left time.Duration, f func() T) (T, bool) {
	var zero T
	if left <= 0 {
		return zero, false
	}
	done := make(chan T, 1)
	go func() { done <- f() }()
	t := time.NewTimer(left)
	defer t.Stop()
	select {
	case v := <-done:
		return v, true
	case <-t.C:
		return zero, false
	}
}

// normalProject is a project name as Compose normalises it (compose-go's
// loader.NormalizeProjectName): lower case, then only a-z, 0-9, - and _,
// and no leading - or _.
func normalProject(s string) string {
	return strings.TrimLeft(strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			return c
		}
		return -1
	}, strings.ToLower(s)), "_-")
}

// composeTimeout bounds docker compose config (30-40 ms on a plain stack):
// it reads the compose files, as the call itself is about to, and delays a
// call that fails open by at most this much.
const composeTimeout = protocol.ComposeTimeout

// askCompose runs docker compose config (args) at bin in env and dir ("":
// this process's) and returns its JSON.
func askCompose(bin string, args, env []string, dir string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env, cmd.Dir, cmd.WaitDelay = env, dir, protocol.ComposeWaitDelay
	return cmd.Output()
}

// askMachine runs podman machine inspect (args) at bin in env, within
// composeTimeout: it reads the machine's config file.
func askMachine(bin string, args, env []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env, cmd.WaitDelay = env, protocol.ComposeWaitDelay
	return cmd.Output()
}

// askComposeDry runs a compose call's dry run (args) at bin in env: its
// plan is on stderr, with stdout.
func askComposeDry(bin string, args, env []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	// Its plan as plain lines, whatever the call's environment asks for.
	cmd.Env, cmd.WaitDelay = append(slices.Clone(env), "COMPOSE_PROGRESS=plain", "COMPOSE_ANSI=never"), protocol.ComposeWaitDelay
	return cmd.CombinedOutput()
}

// dockerEndpointIn is the endpoint the docker CLI talks to for call c: its
// own -H (trimmed; "" is the default socket, and one with no scheme is TCP,
// on port 2375 if it names none), or its --context's; else DOCKER_HOST,
// else the context's (DOCKER_CONTEXT, else currentContext in the config at
// c.ConfigDir, from --config, else DOCKER_CONFIG, else ~/.docker), else
// Docker's default socket. That is the CLI's order: resolveContextName in
// docker/cli's cli/command/cli.go, and ParseHost, parseDockerDaemonHost and
// ParseTCPAddr in its opts/hosts.go for -H. "" (unknown) when the context
// cannot be read, or the config directory is relative.
func dockerEndpointIn(getenv func(string) string, c shim.Call) string {
	if c.HasHost {
		h := strings.TrimSpace(c.Host)
		switch {
		case h == "":
			return "unix:///var/run/docker.sock"
		case strings.Contains(h, "://"):
			return h
		case !strings.Contains(h, ":"):
			h += ":2375"
		}
		return "tcp://" + h
	}
	if h := getenv("DOCKER_HOST"); h != "" && c.Context == "" {
		return h
	}
	dir := c.ConfigDir
	if dir == "" {
		dir = getenv("DOCKER_CONFIG")
	}
	if dir == "" {
		dir = filepath.Join(getenv("HOME"), ".docker")
	}
	if !filepath.IsAbs(dir) {
		return ""
	}
	name := c.Context
	if name == "" {
		name = getenv("DOCKER_CONTEXT")
	}
	if name == "" {
		var cfg struct {
			CurrentContext string `json:"currentContext"`
		}
		// A config that cannot be read or parsed is the default context:
		// the docker CLI warns and goes on with defaults too.
		if b, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
			_ = json.Unmarshal(b, &cfg)
		}
		name = cfg.CurrentContext
	}
	if name == "default" && getenv("DOCKER_HOST") != "" {
		return getenv("DOCKER_HOST") // --context default: DOCKER_HOST's
	}
	if name == "" || name == "default" {
		return "unix:///var/run/docker.sock"
	}
	sum := sha256.Sum256([]byte(name))
	b, err := os.ReadFile(filepath.Join(dir, "contexts", "meta", hex.EncodeToString(sum[:]), "meta.json"))
	if err != nil {
		return ""
	}
	var meta struct {
		Endpoints map[string]struct{ Host string }
	}
	if json.Unmarshal(b, &meta) != nil {
		return ""
	}
	return meta.Endpoints["docker"].Host
}

// podmanEndpointIn is the endpoint podman talks to for call c: its own
// -c/--connection's, whatever its order with --url; else --url's (c.Host),
// CONTAINER_HOST if it is empty; else --context's, unless it is default;
// else CONTAINER_CONNECTION's; else CONTAINER_HOST; else the default
// connection's. That is podman 6.1.3's order, measured. A connection is its
// URI in the connections file (man podman-system-connection), which is, as
// podman 6.1.3 picks it (measured, #255): PODMAN_CONNECTIONS_CONF if set,
// even empty; else containers/podman-connections.json under XDG_CONFIG_HOME
// if set, even empty; else under ~/.config. A relative path is read from
// the working directory, which podman shares. Podman decodes the file's
// first JSON value, whole: any error drops every connection. "" (unknown)
// when the name is not there, the path is empty, or the file cannot be
// read or decoded. Connections in containers.conf are not read: they are
// unknown too.
func podmanEndpointIn(lookupEnv func(string) (string, bool), c shim.Call) string {
	getenv := func(k string) string { v, _ := lookupEnv(k); return v }
	name := c.Context
	if name == "" && c.HasHost {
		if c.Host == "" {
			return getenv("CONTAINER_HOST") // podman fills an empty --url from it
		}
		return c.Host
	}
	if name == "" && c.PodmanContext != "default" {
		name = c.PodmanContext
	}
	if name == "" {
		name = getenv("CONTAINER_CONNECTION")
	}
	if h := getenv("CONTAINER_HOST"); h != "" && name == "" {
		return h
	}
	path, ok := lookupEnv("PODMAN_CONNECTIONS_CONF")
	if !ok {
		dir, ok := lookupEnv("XDG_CONFIG_HOME")
		if !ok {
			home := getenv("HOME")
			if home == "" {
				return "" // gate gives the account's (withAccountHome): not known
			}
			dir = filepath.Join(home, ".config")
		}
		path = filepath.Join(dir, "containers", "podman-connections.json")
	}
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	var file struct {
		Connection struct {
			Default     string
			Connections map[string]struct {
				URI, Identity, TLSCert, TLSKey, TLSCA string
				IsMachine                             bool
			}
		}
		Farm struct {
			Default string
			List    map[string][]string
		}
	}
	if json.NewDecoder(f).Decode(&file) != nil {
		return ""
	}
	if name == "" {
		name = file.Connection.Default
	}
	if name == "" {
		return "" // no default connection: podman looks up none named ""
	}
	return file.Connection.Connections[name].URI
}

// sameSocket reports whether a Docker endpoint (unix://path) is socket.
func sameSocket(endpoint, socket string) bool {
	p, ok := strings.CutPrefix(endpoint, "unix://")
	if !ok || socket == "" {
		return false
	}
	if filepath.Clean(p) == filepath.Clean(socket) {
		return true
	}
	a, err1 := filepath.EvalSymlinks(p)
	b, err2 := filepath.EvalSymlinks(socket)
	return err1 == nil && err2 == nil && a == b
}

// notGated warns, in one line, that a call runs without a check (R7).
func notGated(e Env, cause, command string) {
	fmt.Fprintf(e.Stderr, "headroom: not gated (%s); running `%s` anyway. See: headroom status\n", cause, command)
}

// daemonCause says briefly why the daemon at socket gave no decision.
func daemonCause(err error, timeout time.Duration, socket string) string {
	var ne net.Error
	var de daemonError
	switch {
	case errors.Is(err, client.ErrVersion), errors.As(err, &de) && de.said == olderDaemon:
		return "is another version: restart it with this build: headroom install"
	case errors.As(err, &de) && de.said == "":
		return "gave no decision; restart it with this build: headroom install"
	case errors.As(err, &de):
		return "gave no decision (" + strings.Join(strings.Fields(de.said), " ") + "); restart it with this build: headroom install"
	case errors.Is(err, client.ErrBadReply):
		return "gave a bad reply"
	case errors.As(err, &ne) && ne.Timeout(): // deadlines of conn and context alike
		return fmt.Sprintf("gave no answer in %s", timeout)
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return "socket not accessible"
	}
	if fi, statErr := os.Lstat(socket); statErr == nil && fi.Mode()&os.ModeSocket == 0 {
		return "socket path " + socket + " is not a socket"
	}
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOTSOCK) {
		return "not running"
	}
	return "unreachable: " + oneLine(err)
}

// oneLine is err's text on one line.
func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

// askDaemon sends one check to the daemon. errCannotCheck means it
// answered without a decision.
func askDaemon(cfg config.Config, req protocol.CheckRequest) (*protocol.Decision, error) {
	rep, err := client.Do(context.Background(), cfg.Socket, cfg.Policy.DaemonTimeout.Duration,
		protocol.Request{Op: protocol.OpCheck, Check: &req})
	switch {
	case err != nil && rep.Error != "":
		return nil, daemonError{said: rep.Error}
	case err != nil:
		return nil, err
	case rep.Decision == nil:
		return nil, daemonError{}
	}
	return rep.Decision, nil
}

// releaseLease hands back the lease of a call that did not start.
func releaseLease(cfg config.Config, id string) error {
	_, err := client.Do(context.Background(), cfg.Socket, cfg.Policy.DaemonTimeout.Duration,
		protocol.Request{Op: protocol.OpRelease, Release: id})
	return err
}

// signalWait sleeps between asks unless SIGINT or SIGTERM comes. A signal
// the shim was started ignoring (a background job's SIGINT) stays ignored.
type signalWait struct{ ch chan os.Signal }

func newSignalWait() *signalWait {
	w := &signalWait{ch: make(chan os.Signal, 1)}
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM} {
		if !signal.Ignored(s) {
			signal.Notify(w.ch, s)
		}
	}
	return w
}

func (w *signalWait) stop() { signal.Stop(w.ch) }

// sleep waits d; it returns the signal that cut it short, or nil. With d
// 0 it only reports a signal already pending.
func (w *signalWait) sleep(d time.Duration) os.Signal {
	if d == 0 {
		select {
		case s := <-w.ch:
			return s
		default:
			return nil
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case s := <-w.ch:
		return s
	}
}

// reraise dies of sig with its default action, so the parent sees the
// signal and not just an exit code.
func reraise(sig os.Signal) {
	if n, ok := sig.(syscall.Signal); ok {
		signal.Reset(n)
		_ = syscall.Kill(os.Getpid(), n)
		time.Sleep(100 * time.Millisecond) // delivery is asynchronous
	}
}

// denyHint tells an agent what to do about a deny.
func denyHint(d *protocol.Decision) string {
	if d.Retry {
		if len(d.Reasons) > 0 && d.Reasons[0].Code == policy.VMSlots {
			return "headroom: retry later, or run it with BUDGET_WAIT=1 to wait for a slot"
		}
		return "headroom: retry later, or run it with BUDGET_WAIT=1 to wait for room"
	}
	// Speak to the first reason waiting cannot fix.
	for _, r := range d.Reasons {
		if !r.Retry {
			if r.Code == policy.VMSlots {
				return "headroom: waiting will not help: set budget.max_macos_vms in headroom's config to allow macOS VMs"
			}
			break
		}
	}
	return "headroom: waiting will not help: reuse or stop what this worktree holds, or ask for less memory"
}

// why is the first reason for a deny, as " (reason)"; "" if none is given.
func why(d *protocol.Decision) string {
	if len(d.Reasons) == 0 {
		return ""
	}
	return " (" + d.Reasons[0].Text + ")"
}
