package cli

import (
	"bufio"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cybagard/cyba-headroom/internal/agents"
	"github.com/cybagard/cyba-headroom/internal/attribution"
	"github.com/cybagard/cyba-headroom/internal/binpath"
	"github.com/cybagard/cyba-headroom/internal/client"
	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/daemon"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/shim"
	"github.com/cybagard/cyba-headroom/internal/view"
	"github.com/cybagard/cyba-headroom/internal/vmproc"
)

// A finding is one line of `headroom doctor`.
type finding struct {
	mark   string // ✓ passes, ! warns, ✗ fails
	name   string
	detail string
	more   []string // indented lines under it
}

const (
	pass = "✓"
	warn = "!"
	fail = "✗"
)

// runDoctor checks, from the shell it runs in, what decides whether this
// shell's docker, podman and tart calls are gated and charged to the right
// worktree (R9, #32): the config, the shims, PATH order, the daemon and the
// caller's identity. It exits 1 if a check fails; warnings do not.
func runDoctor(e Env) int {
	if len(e.Args) > 2 {
		fmt.Fprintf(e.Stderr, "headroom: doctor: unknown argument %q\n", e.Args[2])
		return 2
	}
	code := 0
	fmt.Fprintln(e.Stdout, "headroom doctor")
	for _, f := range doctor(e) {
		fmt.Fprintf(e.Stdout, "  %s %-11s %s\n", f.mark, f.name, view.Clean(f.detail))
		for _, m := range f.more {
			fmt.Fprintf(e.Stdout, "                %s\n", view.Clean(m))
		}
		if f.mark == fail {
			code = 1
		}
	}
	return code
}

func doctor(e Env) []finding {
	h := e.withDefaults()
	self, _ := h.executable()
	// The login shell runs the user's whole profile: start it now, beside
	// the other checks.
	login := make(chan finding, 1)
	go func() { login <- loginFinding(e.Getenv, h.loginShell, self) }()
	var out []finding

	cfg, err := config.Load(e.Getenv)
	if err != nil {
		out = append(out, finding{mark: fail, name: "config", detail: oneLine(err)})
		// The shims fail open on a bad config (R7), from the default dir.
		dir, derr := config.Dir(e.Getenv)
		if derr != nil {
			return append(out, <-login)
		}
		cfg = config.Defaults(dir)
	} else {
		file := filepath.Join(cfg.Dir, config.FileName)
		if _, err := os.Stat(file); err != nil {
			file += " (no file: defaults in effect)"
		}
		out = append(out, finding{mark: pass, name: "config", detail: file})
	}

	out = append(out, shimsFinding(e.Getenv("HOME"), cfg.ShimDir, self))
	out = append(out, pathFinding(e.Getenv, cfg.ShimDir, h.fallbacks, self))

	// Listen refuses this dir, so the daemon cannot start (#276).
	if err := daemon.CheckDir(filepath.Dir(cfg.Socket)); err != nil && !os.IsNotExist(err) {
		out = append(out, finding{mark: fail, name: "socket", detail: oneLine(err)})
	}

	snap, serr := h.status(cfg)
	out = append(out, daemonFinding(e.Getenv("HOME"), self, cfg.Socket, serr,
		func() (int, error) { return h.ping(cfg) }, h.agentPID))
	if snap != nil {
		out = append(out, sourcesFinding(snap))
	}

	out = append(out, identityFinding(e.Getenv, h, snap))
	out = append(out, agentsFinding(snap, cfg.ShimDir, h.unshimmed))
	return append(out, <-login)
}

// daemonFinding says whether the daemon answers on socket (err is why not),
// and which LaunchAgent runs it: headroom's or Homebrew's (#185), if launchd
// runs that agent as the daemon that answered (#316), the rule install
// applies. ping returns the daemon's PID; agentPID, launchd's for a label.
// self is the running binary.
func daemonFinding(home, self, socket string, err error, ping func() (int, error), agentPID func(label string) (int, error)) finding {
	ours, brewFile := false, ""
	if home != "" {
		_, serr := os.Stat(agentPlist(home))
		ours, brewFile = serr == nil, brewPlist(home)
	}
	brew := brewFile != ""
	// headroom install refuses while Homebrew's agent is there; `brew
	// services stop` removes it, but not the formula's binary (#365).
	start := "`headroom install`"
	if brew || brewStopped(home, self) {
		start = "`brew services start headroom`"
	}
	if err != nil {
		manager := "no LaunchAgent (started by hand)"
		switch {
		case ours && brew:
			manager = "both headroom's and Homebrew's LaunchAgents are installed: remove one (`headroom uninstall`)"
		case brew:
			manager = "under Homebrew's LaunchAgent (brew services)"
		case ours:
			manager = "under headroom's LaunchAgent (headroom install)"
		}
		return finding{mark: warn, name: "daemon",
			detail: fmt.Sprintf("not reachable at %s (%s): calls run ungated until it is back; start it with %s; %s", socket, oneLine(err), start, manager)}
	}
	if ours && brew {
		return finding{mark: warn, name: "daemon", detail: fmt.Sprintf("running at %s, both headroom's and Homebrew's LaunchAgents are installed: remove one (`headroom uninstall`)", socket)}
	}
	manager := "started by hand"
	pid, perr := ping()
	if perr != nil {
		return finding{mark: warn, name: "daemon", detail: fmt.Sprintf("running at %s, LaunchAgent unknown: asking the daemon its PID: %s", socket, oneLine(perr))}
	}
	if pid != 0 {
		manager = fmt.Sprintf("started by hand (pid %d)", pid)
	}
	label, whose, how := agentLabel, "headroom's", "headroom install"
	if brew {
		label, whose, how = strings.TrimSuffix(filepath.Base(brewFile), ".plist"), "Homebrew's", "brew services"
	}
	if ours || brew {
		running, lerr := agentPID(label)
		switch {
		case lerr != nil:
			return finding{mark: warn, name: "daemon", detail: fmt.Sprintf("running at %s, LaunchAgent unknown: whether %s runs it: %s", socket, whose, oneLine(lerr))}
		case runsDaemon(pid, running):
			manager = fmt.Sprintf("under %s LaunchAgent (%s)", whose, how)
		case running == 0:
			// Its daemon exits on this daemon's lock, and launchd restarts it.
			return finding{mark: warn, name: "daemon", detail: fmt.Sprintf("running at %s, %s; %s LaunchAgent is installed but not running", socket, manager, whose)}
		default:
			manager += fmt.Sprintf("; %s LaunchAgent is installed but does not run this daemon", whose)
		}
	}
	return finding{mark: pass, name: "daemon", detail: fmt.Sprintf("running at %s, %s", socket, manager)}
}

// sourcesFinding names each source that has been stale for OutageAfter or more
// (#389): what it reads is out of date, or was never read.
func sourcesFinding(snap *protocol.Snapshot) finding {
	var names, more []string
	for _, n := range slices.Sorted(maps.Keys(snap.Sources)) {
		st := snap.Sources[n]
		since := st.StaleSince
		if since.IsZero() {
			since = st.At // an older daemon's snapshot has no StaleSince
		}
		stale := snap.CollectedAt.Sub(since)
		if !st.Stale || since.IsZero() || stale < daemon.OutageAfter {
			continue
		}
		never := ""
		if st.At.IsZero() {
			never = "no reading yet, "
		}
		names = append(names, n)
		more = append(more, fmt.Sprintf("%s: %sstale for %s: %s", n, never, stale.Round(time.Second), strings.Join(strings.Fields(st.Err), " ")))
	}
	if len(names) == 0 {
		return finding{mark: pass, name: "sources", detail: "none has been stale for a minute or more"}
	}
	return finding{mark: warn, name: "sources", detail: "no good reading for a minute or more: " + strings.Join(names, ", "), more: more}
}

// brewStopped reports whether headroom is Homebrew's with its service
// stopped: no LaunchAgent in home, and self is the formula's binary (#365).
func brewStopped(home, self string) bool {
	if home == "" || brewPlist(home) != "" {
		return false
	}
	if _, err := os.Stat(agentPlist(home)); err == nil {
		return false
	}
	return homebrewBinary(self)
}

// daemonStatus asks the daemon for its snapshot. A whole snapshot takes
// longer than a check, so wait at least 2 s, not the shim's timeout.
func daemonStatus(cfg config.Config) (*protocol.Snapshot, error) {
	return client.Status(context.Background(), cfg.Socket, max(cfg.Policy.DaemonTimeout.Duration, 2*time.Second))
}

// shimsFinding checks that each shim in dir links to a headroom binary
// that exists. Under Homebrew, install refuses and the daemon relinks them
// when it starts (#186).
func shimsFinding(home, dir, self string) finding {
	var bad []string
	target := ""
	for _, n := range shimList() {
		t, problem := shimState(dir, n, self)
		if problem != "" {
			bad = append(bad, n+" "+problem)
			continue
		}
		target = t
	}
	if len(bad) > 0 {
		relink := "`headroom install`"
		if home != "" && brewPlist(home) != "" {
			relink = "`brew services restart headroom`"
		} else if brewStopped(home, self) {
			relink = "`brew services start headroom`"
		}
		return finding{mark: fail, name: "shims", detail: fmt.Sprintf("in %s: %s; then run %s", dir, strings.Join(bad, ", "), relink)}
	}
	return finding{mark: pass, name: "shims", detail: fmt.Sprintf("%s in %s → %s", strings.Join(shimList(), ", "), dir, target)}
}

// pathFinding checks that each tool resolves to its shim on this shell's
// PATH, as `command -v` finds it, and names the real binary behind it.
func pathFinding(getenv func(string) string, shimDir string, fallbacks map[string][]string, self string) finding {
	var wrong, more []string
	gated := 0
	via := "" // the dir of the first shim found on PATH
	for _, n := range shimList() {
		first := binpath.Search(n, getenv, nil, nil)
		bin, rerr := shim.Resolve(n, []string{self}, getenv, fallbacks[n])
		switch {
		case first == "" && rerr != nil:
			more = append(more, n+": not installed")
		case first == "":
			// Not on PATH, so no call by name reaches it, gated or not.
			more = append(more, fmt.Sprintf("%s: not on this PATH (installed at %s)", n, bin))
		case !isHeadroom(first, first, self):
			wrong = append(wrong, fmt.Sprintf("%s resolves to %s, not the shim", n, first))
		case rerr != nil:
			gated++
			more = append(more, n+": shim first; not installed (calls say command not found)")
		default:
			gated++
			more = append(more, fmt.Sprintf("%s: shim first, runs %s", n, bin))
		}
		if isHeadroom(first, first, self) && via == "" {
			via = filepath.Dir(first)
		}
	}
	// headroom install refuses while Homebrew's agent is there (#185); with
	// both, the daemon line's advice (#192).
	start := "`headroom install`"
	if home := getenv("HOME"); home != "" && brewPlist(home) != "" {
		start = "`brew services start headroom`"
		if _, err := os.Stat(agentPlist(home)); err == nil {
			start = "`headroom uninstall`"
		}
	} else if brewStopped(home, self) {
		start = "`brew services start headroom`"
	}
	restart := ". PATH is fixed when an agent starts: restart it with `headroom run -- <agent>` (after " + start + ")"
	switch {
	case len(wrong) > 0:
		return finding{mark: fail, name: "PATH", detail: strings.Join(wrong, "; ") + restart, more: more}
	case gated == 0 && onPath(getenv("PATH"), shimDir):
		return finding{mark: fail, name: "PATH", detail: "no shim in " + shimDir + " works (see shims)", more: more}
	case gated == 0:
		return finding{mark: fail, name: "PATH", detail: "the shims in " + shimDir + " are not on this PATH" + restart, more: more}
	}
	// The shell, unlike headroom, also searches empty and relative entries
	// ("", ".", "bin", and "~/bin", which bash expands): one ahead of the
	// shims can run a tool there, ungated.
	for _, d := range filepath.SplitList(getenv("PATH")) {
		if d != "" && sameDir(d, via) {
			break
		}
		if !filepath.IsAbs(d) {
			return finding{mark: warn, name: "PATH", detail: fmt.Sprintf("the entry %q comes before the shims and is not an absolute path: the shell may run a docker, podman or tart from it, ungated", d), more: more}
		}
	}
	if !sameDir(via, shimDir) {
		return finding{mark: warn, name: "PATH", detail: fmt.Sprintf("calls go through the shims in %s, not the configured %s: another headroom install comes first", via, shimDir), more: more}
	}
	return finding{mark: pass, name: "PATH", detail: strings.Join(shimList(), ", ") + " go through the shims in " + shimDir, more: more}
}

// onPath reports whether dir is an entry of path, however spelled.
func onPath(path, dir string) bool {
	for _, d := range filepath.SplitList(path) {
		if d != "" && sameDir(d, dir) {
			return true
		}
	}
	return false
}

// sameDir reports whether a and b name the same directory: equal paths, or
// equal once symlinks are resolved (/tmp is /private/tmp).
func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// identityFinding resolves this shell's worktree as the shim would (#28).
func identityFinding(getenv func(string) string, h Env, snap *protocol.Snapshot) finding {
	req := callerRequest(getenv, h.ancestors, h.getwd)
	id, by := attribution.Identify(snap, attribution.Caller{Worktree: req.Worktree, Cwd: req.Cwd, RealCwd: req.RealCwd, Ancestors: req.Ancestors})
	source := map[string]string{
		protocol.IdentifiedByCwd:     "the working directory",
		protocol.IdentifiedByProcess: "the Orca terminal it runs in",
	}[by]
	if by == protocol.IdentifiedByCaller {
		source = "HEADROOM_WORKTREE"
		if getenv("HEADROOM_WORKTREE") == "" {
			source = "ORCA_WORKTREE_ID"
		}
	}
	switch {
	case id == "" && snap == nil:
		return finding{mark: warn, name: "identity", detail: "unknown: no worktree in the environment, and the daemon is needed to match the working directory or terminal"}
	case id == "" && snap.Orca == nil:
		return finding{mark: warn, name: "identity", detail: "unknown: no worktree in the environment, and the daemon has no Orca reading to match the working directory or terminal against"}
	case id == "":
		return finding{mark: warn, name: "identity", detail: "manual: no worktree matches this shell, so its calls are charged to no worktree. Agents launched by Orca get ORCA_WORKTREE_ID"}
	case snap == nil || snap.Orca == nil:
		return finding{mark: pass, name: "identity", detail: fmt.Sprintf("worktree %s, from %s (not checked against Orca: no worktree list)", id, source)}
	case !snap.Orca.Running:
		return finding{mark: pass, name: "identity", detail: fmt.Sprintf("worktree %s, from %s (not checked: Orca is not running)", id, source)}
	}
	var wt *protocol.Worktree
	for i := range snap.Orca.Worktrees {
		if snap.Orca.Worktrees[i].ID == id {
			wt = &snap.Orca.Worktrees[i]
		}
	}
	if wt == nil {
		if snap.Attribution != nil && snap.Attribution.OrcaStale {
			return finding{mark: warn, name: "identity", detail: fmt.Sprintf("worktree %s, from %s, is not in Orca's worktree list, which is out of date: it may be new", id, source)}
		}
		return finding{mark: warn, name: "identity", detail: fmt.Sprintf("worktree %s, from %s, is not one of Orca's worktrees: its calls are charged to an unknown worktree", id, source)}
	}
	f := finding{mark: pass, name: "identity", detail: fmt.Sprintf("worktree %q (%s), from %s", worktreeName(snap, id), id, source)}
	if by == protocol.IdentifiedByCaller {
		// The environment wins; say so when where the shell runs says
		// otherwise. callerRequest leaves that out once the env names one.
		cwd, _ := h.getwd()
		resolved, _ := filepath.EvalSymlinks(cwd)
		where := attribution.Caller{Cwd: cwd, RealCwd: resolved, Ancestors: h.ancestors()}
		if hereID, hereBy := attribution.Identify(snap, where); hereID != "" && hereID != id {
			f.mark = warn
			place := "the working directory is"
			if hereBy == protocol.IdentifiedByProcess {
				place = "this shell runs"
			}
			f.more = append(f.more, fmt.Sprintf("%s in worktree %q (%s); calls are charged to %s, from %s", place, worktreeName(snap, hereID), hereID, id, source))
		}
	}
	return f
}

// agentsTimeout bounds doctor's walk of the worktrees' processes.
const agentsTimeout = 2 * time.Second

// unshimmed lists the agents under sessions that run a tool without the
// shims in shimDir (#297).
func unshimmed(ctx context.Context, sessions []int, shimDir string) []agents.Agent {
	return agents.Unshimmed(ctx, vmproc.Host{}, sessions, shimDir, shimList())
}

// agentsFinding lists the agents in Orca's worktrees whose PATH puts a
// real tool ahead of the shims in shimDir: their calls run ungated (#297).
func agentsFinding(snap *protocol.Snapshot, shimDir string, find func(context.Context, []int, string) []agents.Agent) finding {
	if snap == nil || snap.Orca == nil || !snap.Orca.Running || len(snap.Orca.Worktrees) == 0 {
		return finding{mark: warn, name: "agents", detail: "can't see agents: the daemon has no Orca worktrees to look in"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), agentsTimeout)
	defer cancel()
	var more []string
	for _, w := range snap.Orca.Worktrees {
		if len(w.SessionPIDs) == 0 {
			continue
		}
		for _, a := range find(ctx, w.SessionPIDs, shimDir) {
			more = append(more, fmt.Sprintf("%s: %s (pid %d) runs %s without the shims", view.Label(w.Project, w.Name, w.Path), a.Name, a.PID, strings.Join(a.Tools, ", ")))
		}
	}
	if len(more) == 0 {
		return finding{mark: pass, name: "agents", detail: "every agent in Orca's worktrees runs the tools through the shims"}
	}
	return finding{mark: warn, name: "agents", detail: fmt.Sprintf("agents run tools without the shims, ungated: launch each through `headroom run -- <agent>`, or run `headroom shell-setup --apply` to put %s first on PATH for login shells (see %s)", shimDir, loginShellsDoc), more: more}
}

// worktreeName labels worktree id as the view does.
func worktreeName(snap *protocol.Snapshot, id string) string {
	for _, w := range snap.Orca.Worktrees {
		if w.ID == id {
			return view.Label(w.Project, w.Name, w.Path)
		}
	}
	return id
}

// loginScript prints where a login shell finds each tool.
const loginScript = `for c in docker docker-compose podman tart; do printf '%s=%s\n' "$c" "$(command -v "$c")"; done`

// askLoginShell runs loginScript in a login shell, which runs path_helper
// and the user's whole profile (oh-my-zsh, nvm and the like take seconds),
// with a timeout.
func askLoginShell(sh string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sh, "-lc", loginScript)
	// A profile can leave a background process holding stdout open: stop
	// waiting for it shortly after the shell is killed.
	cmd.WaitDelay = 500 * time.Millisecond
	out, err := cmd.Output()
	return string(out), err
}

// posixShells take loginScript; for another $SHELL (fish, nu, csh), the
// login shell a script starts is zsh, macOS's default.
var posixShells = map[string]bool{"zsh": true, "bash": true, "sh": true, "ksh": true, "dash": true}

// loginShellsDoc is the README section with the shell rc snippet that
// puts the shims first in login shells (#367).
const loginShellsDoc = "https://github.com/cybagard/cyba-headroom#login-shells"

// loginFinding warns when a login shell started from here puts a real
// tool first, or an alias or function in front of it: scripts that start
// one (`zsh -l`, `bash -l`) run ungated.
func loginFinding(getenv func(string) string, ask func(string) (string, error), self string) finding {
	sh := getenv("SHELL")
	if !filepath.IsAbs(sh) || !posixShells[filepath.Base(sh)] {
		sh = "/bin/zsh"
	}
	out, err := ask(sh)
	if err != nil {
		return finding{mark: warn, name: "login", detail: fmt.Sprintf("could not run `%s -l`: %s", sh, oneLine(err))}
	}
	var ungated []string
	found := 0
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		n, p, ok := strings.Cut(sc.Text(), "=")
		if !ok || !ShimNames[n] || p == "" {
			continue
		}
		found++
		switch {
		case !filepath.IsAbs(p):
			// command -v prints a function's name, or an alias's definition.
			ungated = append(ungated, n+" is an alias or function")
		case !isHeadroom(p, p, self):
			ungated = append(ungated, n+" → "+p)
		}
	}
	if found == 0 {
		return finding{mark: pass, name: "login", detail: fmt.Sprintf("`%s -l` finds none of %s", sh, strings.Join(shimList(), ", "))}
	}
	if len(ungated) > 0 {
		return finding{mark: warn, name: "login", detail: fmt.Sprintf("`%s -l` puts the real tools first (%s): scripts that start a login shell run ungated, and headroom shows them as ungated; to put the shims first, run `headroom shell-setup --apply` (see %s)", sh, strings.Join(ungated, ", "), loginShellsDoc)}
	}
	return finding{mark: pass, name: "login", detail: fmt.Sprintf("`%s -l` keeps the shims first", sh)}
}
