// Package cli is the entry point for the multi-call headroom binary (ADR 0001).
// Invoked as docker, podman or tart it acts as the gate shim; otherwise it is
// the headroom CLI.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/cybagard/cyba-headroom/internal/agents"
	"github.com/cybagard/cyba-headroom/internal/attribution"
	"github.com/cybagard/cyba-headroom/internal/audit"
	"github.com/cybagard/cyba-headroom/internal/binpath"
	"github.com/cybagard/cyba-headroom/internal/budget"
	"github.com/cybagard/cyba-headroom/internal/client"
	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/daemon"
	"github.com/cybagard/cyba-headroom/internal/lease"
	"github.com/cybagard/cyba-headroom/internal/logfile"
	"github.com/cybagard/cyba-headroom/internal/policy"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/samples"
	"github.com/cybagard/cyba-headroom/internal/shim"
	"github.com/cybagard/cyba-headroom/internal/source/docker"
	"github.com/cybagard/cyba-headroom/internal/source/host"
	"github.com/cybagard/cyba-headroom/internal/source/lmstudio"
	"github.com/cybagard/cyba-headroom/internal/source/ollama"
	"github.com/cybagard/cyba-headroom/internal/source/orca"
	"github.com/cybagard/cyba-headroom/internal/source/podman"
	"github.com/cybagard/cyba-headroom/internal/source/tart"
	vmsource "github.com/cybagard/cyba-headroom/internal/source/vms"
	"github.com/cybagard/cyba-headroom/internal/units"
	"github.com/cybagard/cyba-headroom/internal/vmproc"
)

// Version is set at build time with -ldflags "-X .../internal/cli.Version=...".
var Version = "dev"

// ShimNames are the argv[0] basenames that select shim mode.
var ShimNames = map[string]bool{"docker": true, "docker-compose": true, "podman": true, "tart": true}

// Env carries the process environment so Run is testable without globals.
type Env struct {
	Args   []string
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) string
	// Context ends long-running commands (the daemon) besides SIGINT/SIGTERM.
	// Nil means context.Background().
	Context context.Context
	// Terminal reports whether Stdout is a terminal, and its width. Nil
	// means: ask the OS about Stdout.
	Terminal func() (tty bool, width int)

	// Environ is the process environment, passed on to the real binary by
	// the shim. Nil means os.Environ.
	Environ func() []string

	// Test hooks; zero values mean the real behaviour.
	exec       func(path string, argv, env []string) error                            // syscall.Exec
	ask        func(config.Config, protocol.CheckRequest) (*protocol.Decision, error) // askDaemon
	release    func(config.Config, string) error                                      // releaseLease
	ancestors  func() []int                                                           // shim.Ancestors
	parentSelf func() string                                                          // shim.ParentSelf
	sshG       func(ctx context.Context, path string, args ...string) ([]byte, error) // shim.RemoteVia's own
	getwd      func() (string, error)                                                 // os.Getwd
	executable func() (string, error)                                                 // os.Executable
	stat       func(string) (fs.FileInfo, error)                                      // os.Stat
	lstat      func(string) (fs.FileInfo, error)                                      // os.Lstat
	status     func(config.Config) (*protocol.Snapshot, error)                        // daemonStatus
	loginShell func(shell string) (string, error)                                     // askLoginShell
	ping       func(config.Config) (int, error)                                       // pingDaemon
	agentPID   func(label string) (int, error)                                        // launchdAgent(label).PID
	unshimmed  func(context.Context, []int, string) []agents.Agent                    // unshimmed
	composeAsk func(bin string, args []string) ([]byte, error)                        // askCompose
	composeDry func(bin string, args []string) ([]byte, error)                        // askComposeDry
	machineAsk func(bin string, args []string) ([]byte, error)                        // askMachine
	now        func() time.Time                                                       // time.Now
	wait       func(time.Duration) os.Signal                                          // signalWait.sleep; 0: pending?
	raise      func(os.Signal)                                                        // reraise
	fallbacks  map[string][]string                                                    // shim.Fallbacks
	watchEvery time.Duration                                                          // poll interval (1s)
	suspend    chan os.Signal                                                         // delivers Ctrl-Z (SIGTSTP)
	stopSelf   func()                                                                 // stops the process (SIGSTOP)
	tailed     func()                                                                 // logs -f: the tail is shown, the follow not begun
	sleep      func(context.Context, time.Duration)                                   // the daemon's sleepCtx
}

// signalContext is e.Context (or Background) that also ends on sigs.
func signalContext(e Env, sigs ...os.Signal) (context.Context, context.CancelFunc) {
	base := e.Context
	if base == nil {
		base = context.Background()
	}
	return signal.NotifyContext(base, sigs...)
}

// unreachable tells the user the daemon is down and how to start it.
func unreachable(e Env, socket string, err error) {
	fmt.Fprintf(e.Stderr, "headroom: daemon not reachable at %s: %v (start it with `headroom install`, or `headroom daemon` in a terminal)\n", socket, err)
}

// Run executes one invocation and returns the process exit code.
func Run(e Env) int {
	if len(e.Args) == 0 {
		fmt.Fprintln(e.Stderr, "headroom: no argv[0]")
		return 2
	}
	if name := filepath.Base(e.Args[0]); ShimNames[name] {
		return runShim(e, name)
	}
	cmd := ""
	if len(e.Args) > 1 {
		cmd = e.Args[1]
	}
	switch cmd {
	case "version", "--version", "-v":
		fmt.Fprintf(e.Stdout, "headroom %s\n", Version)
		return 0
	case "help", "--help", "-h":
		usage(e.Stdout)
		return 0
	case "config":
		return runConfig(e)
	case "", "--watch", "--all":
		return runView(e)
	case "daemon":
		return runDaemon(e)
	case "status":
		return runStatus(e)
	case "install", "uninstall":
		return runInstall(e, cmd == "uninstall")
	case "logs":
		return runLogs(e)
	case "suggest":
		return runSuggest(e)
	case "audit":
		return runAudit(e)
	case "check":
		return runCheck(e)
	case "run":
		return runRun(e)
	case "doctor":
		return runDoctor(e)
	case "shell-setup":
		return runShellSetup(e)
	default:
		fmt.Fprintf(e.Stderr, "headroom: unknown command %q\n\n", cmd)
		usage(e.Stderr)
		return 2
	}
}

func runConfig(e Env) int {
	cfg, err := config.Load(e.Getenv)
	if err != nil {
		fmt.Fprintln(e.Stderr, "headroom:", err)
		return 1
	}
	fmt.Fprintf(e.Stdout, "# %s\n", filepath.Join(cfg.Dir, config.FileName))
	if err := toml.NewEncoder(e.Stdout).Encode(cfg); err != nil {
		fmt.Fprintln(e.Stderr, "headroom:", err)
		return 1
	}
	return 0
}

// waitEvery is how often a daemon started with --wait tries the lock.
const waitEvery = 250 * time.Millisecond

// recheckAfter is how long after its first link a daemon that waited
// links its shims once more: uninstall removes its own links milliseconds
// after the other daemon stops, and the waiter starts at most waitEvery
// after that (#193).
const recheckAfter = 5 * time.Second

// runDaemon runs the collector daemon until SIGINT or SIGTERM.
func runDaemon(e Env) int {
	logPath, link, wait := "", false, false
	for a := e.Args[2:]; len(a) > 0; a = a[1:] {
		switch {
		case a[0] == "--link-shims":
			link = true
		case a[0] == "--wait":
			wait = true
		case a[0] == "--log" && len(a) > 1:
			logPath, a = a[1], a[1:]
		default:
			fmt.Fprintf(e.Stderr, "headroom: daemon: usage: headroom daemon [--log FILE] [--link-shims] [--wait]\n")
			return 2
		}
	}
	// brew services cannot name the home dir in its plist (#185).
	if rest, ok := strings.CutPrefix(logPath, "~/"); ok {
		home := e.Getenv("HOME")
		if home == "" {
			fmt.Fprintf(e.Stderr, "headroom: --log %s: HOME is not set\n", logPath)
			return 1
		}
		logPath = filepath.Join(home, rest)
	}
	// Open the log first, so a startup failure under launchd is in the log
	// that `headroom logs` shows, not only in the crash log.
	logOut := e.Stderr
	if logPath != "" {
		// Size-capped, so weeks under launchd cannot fill the disk.
		f, err := logfile.Open(logPath, 5<<20)
		if err != nil {
			fmt.Fprintln(e.Stderr, "headroom:", err)
			return 1
		}
		defer func() { _ = f.Close() }()
		logOut = f
		// launchd's crash log has no cap; a crash loop must not grow it forever.
		if crash, ok := e.Stderr.(*os.File); ok {
			trimCrashLog(crash, 1<<20)
		}
	}
	log := slog.New(slog.NewTextHandler(logOut, nil))
	fail := func(err error) int {
		if logPath != "" {
			log.Error("daemon failed to start", "err", err)
		}
		fmt.Fprintln(e.Stderr, "headroom:", err)
		return 1
	}
	cfg, err := config.Load(e.Getenv)
	if err != nil {
		return fail(err)
	}
	// Collectors register here as they land (#49). Docker, Tart, Podman
	// and the VMs no owner claims share one VM process listing per tick.
	vms := vmproc.NewShared(vmproc.New(vmproc.Host{}).WithTartHome(vmproc.TartHome(e.Getenv)), time.Second, time.Now)
	var tartCLI tart.CLI
	if p := tart.Locate(cfg.Tart.Path, e.Getenv); p != "" {
		tartCLI = tart.Exec{Path: p}
	}
	var orcaCLI orca.CLI
	if p := orca.Locate(cfg.Orca.Path, e.Getenv); p != "" {
		orcaCLI = orca.Exec{Path: p}
	}
	var lmsCLI lmstudio.CLI
	if p := lmstudio.Locate(cfg.LMStudio.Path, e.Getenv); p != "" {
		lmsCLI = lmstudio.Exec{Path: p}
	}
	// An endpoint that is not on this Mac is never contacted.
	var ollamaAPI ollama.API
	if base, err := ollama.Endpoint(cfg.Ollama.Host, e.Getenv("OLLAMA_HOST")); err != nil {
		ollamaAPI = ollama.Unusable{Err: err}
	} else {
		ollamaAPI = ollama.NewHTTP(base)
	}
	// Podman's engine socket is read from its CLI, found as the shim finds
	// it: never the shim itself (#228).
	var podmanCLI docker.PodmanCLI
	if self, err := os.Executable(); err == nil {
		if p, err := shim.Resolve("podman", []string{self}, e.Getenv, e.withDefaults().fallbacks["podman"]); err == nil {
			podmanCLI = binpath.Exec{Path: p}
		}
	}
	podmanSocket := docker.NewPodman(podmanCLI, time.Now, log)
	// Every engine is found afresh each tick (#227); a start is looked up
	// on the configured one.
	contexts := docker.NewDiscovery(log)
	dockerSrc := docker.Discover(func(ctx context.Context) []docker.Candidate {
		return contexts.Candidates(cfg.Docker.Socket, e.Getenv, podmanSocket.Candidates(ctx)...)
	}, vms)
	sources := []daemon.Source{
		host.New(host.System{}, cfg.Daemon.TrendWindow.Duration, time.Now),
		dockerSrc,
		tart.New(tartCLI, vmproc.Host{}, vms, e.Getenv("HOME")),
		podman.New(vms, log),
		vmsource.New(vms),
		orca.New(orcaCLI),
		lmstudio.New(lmsCLI, vmproc.Host{}, e.Getenv("HOME")),
		ollama.New(ollamaAPI, vmproc.Host{}, func() bool { return ollama.Installed(cfg.Ollama.Path, e.Getenv, ollama.Locations) }),
	}
	d, err := daemon.New(sources, cfg.Daemon.SourceTimeout.Duration, log)
	if err != nil {
		return fail(err)
	}
	book := wireGate(d, cfg, log, docker.New(cfg.Docker.Socket, nil))
	sleep := e.sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	ctx, stop := signalContext(e, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := daemon.Listen(cfg.Socket)
	// --wait: under brew services beside a plain install, wait for the
	// other daemon to stop rather than fail and be restarted (#192).
	waited := false
	for ; wait && errors.Is(err, daemon.ErrLocked); ln, err = daemon.Listen(cfg.Socket) {
		if !waited {
			log.Info("another daemon is running; waiting for it to stop", "socket", cfg.Socket)
			waited = true
		}
		sleep(ctx, waitEvery)
		if ctx.Err() != nil {
			return 0
		}
	}
	// Under launchd, a daemon refused by the lock is restarted again and
	// again: say so once per holder (#194).
	if errors.Is(err, daemon.ErrLocked) && logPath != "" {
		if reportLocked(cfg.Socket, log) {
			fmt.Fprintln(e.Stderr, "headroom:", err)
		}
		return 1
	}
	if err != nil {
		return fail(err)
	}
	// After the lock: a daemon that cannot start must not relink the
	// running daemon's shims.
	if link {
		linkOwnShims(e.Args[0], cfg.ShimDir, log)
	}
	log.Info("daemon started", "socket", cfg.Socket, "interval", cfg.Daemon.Interval.Duration, "samples", cfg.Samples.Enabled)

	var wg sync.WaitGroup
	// Uninstall of the other daemon may remove the shims just linked; check
	// them once more, and never again (#193).
	if link && waited {
		wg.Go(func() {
			sleep(ctx, recheckAfter)
			if ctx.Err() != nil {
				return
			}
			log.Info("checking the shims again", "dir", cfg.ShimDir)
			linkOwnShims(e.Args[0], cfg.ShimDir, log)
		})
	}
	followers := &engineFollowers{ctx: ctx, wg: &wg, fn: book.ContainerEventAt, followed: map[string]bool{},
		follow: func(ctx context.Context, src Eventer, fn func(time.Time, string, string, string, map[string]string)) {
			followEvents(ctx, src, fn, time.Now, log, sleepCtx)
		}}
	publish := []func(*protocol.Snapshot){followers.Offer}
	if cfg.Samples.Enabled {
		w := samples.NewWriter(cfg.SamplesDir(), cfg.Samples.Retention.Duration, log)
		publish = append(publish, w.Offer)
		wg.Go(func() { w.Run(ctx) })
	}
	d.OnPublish(func(s *protocol.Snapshot) {
		for _, f := range publish {
			f(s)
		}
	})
	// The audit log stops after Serve, which waits for the last replies, so
	// their records are written too.
	auditCtx, stopAudit := context.WithCancel(context.Background())
	defer stopAudit()
	if cfg.Audit.Enabled {
		w := audit.NewWriter(cfg.AuditDir(), cfg.Audit.Retention.Duration, log)
		d.OnDecision(w.Offer)
		wg.Go(func() { w.Run(auditCtx) })
	}
	wg.Go(func() { d.Run(ctx, cfg.Daemon.Interval.Duration) })
	err = d.Serve(ctx, ln)
	stop()
	stopAudit()
	wg.Wait()
	if err != nil {
		log.Error("daemon stopped", "err", err)
		return 1
	}
	log.Info("daemon stopped")
	return 0
}

// reportLocked warns that another daemon holds the lock beside socket,
// unless it already did for that holder: the marker beside the lock names
// the last one reported. A holder it cannot name is always new. It reports
// whether it warned.
func reportLocked(socket string, log *slog.Logger) bool {
	marker := socket + ".lock.reported"
	pid, err := daemon.LockHolder(socket)
	if err != nil {
		log.Warn("another daemon is running; see `headroom doctor`", "socket", socket)
		return true
	}
	if b, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(b)) == strconv.Itoa(pid) {
		return false
	}
	log.Warn(fmt.Sprintf("another daemon is running (pid %d); see `headroom doctor`", pid), "socket", socket)
	if f, err := daemon.OpenOwnFile(marker, os.O_CREATE|os.O_WRONLY); err == nil {
		if f.Truncate(0) == nil {
			_, _ = f.WriteString(strconv.Itoa(pid) + "\n")
		}
		_ = f.Close()
	}
	return true
}

// runStatus prints the daemon's raw snapshot as JSON; runView is the human
// view.
func runStatus(e Env) int {
	for _, a := range e.Args[2:] {
		if a != "--json" {
			fmt.Fprintf(e.Stderr, "headroom: status: unknown argument %q\n", a)
			return 2
		}
	}
	cfg, err := config.Load(e.Getenv)
	if err != nil {
		fmt.Fprintln(e.Stderr, "headroom:", err)
		return 1
	}
	snap, err := client.Status(context.Background(), cfg.Socket, cfg.Policy.DaemonTimeout.Duration)
	if err != nil {
		unreachable(e, cfg.Socket, err)
		return 1
	}
	enc := json.NewEncoder(e.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		fmt.Fprintln(e.Stderr, "headroom:", err)
		return 1
	}
	return 0
}

// shimSelvesVar lists the headroom binaries a shim call has passed through,
// so a later shim on the way (another headroom build's shim dir also on PATH)
// skips them all rather than exec back into one.
const shimSelvesVar = "HEADROOM_SHIM_SELVES"

// runShim replaces this process with the real docker, podman or tart (R5,
// #26). It passes every call through for now: #27 and #28 add the gate.
func runShim(e Env, name string) int {
	// One source for the shim's view of the environment and the child's.
	env, getenv := e.envOf()
	self, err := e.withDefaults().executable()
	if err == nil {
		_, err = os.Stat(self)
	}
	if err != nil {
		fmt.Fprintf(e.Stderr, "headroom: %s: headroom's own binary is gone (%v); was it upgraded? Run `headroom install` again\n", name, err)
		return 126
	}
	selves := []string{self}
	for _, s := range filepath.SplitList(getenv(shimSelvesVar)) {
		if s != "" && s != self {
			selves = append(selves, s)
		}
	}
	target, err := shim.Resolve(name, selves, getenv, e.withDefaults().fallbacks[name])
	if err != nil {
		fmt.Fprintf(e.Stderr, "headroom: %s %v\n", name, err)
		return 127 // as the shell says for a missing command
	}
	// A docker that is podman is podman's call, from its parse to its
	// label (#270); the agent is shown what it typed.
	engine := shim.Engine(name, target)
	c := shim.Parse(engine, e.Args[1:])
	if rest, ok := strings.CutPrefix(c.Command, engine); ok && engine != name {
		c.Command = name + rest
	}
	if getenv("HEADROOM_SHIM_DEBUG") != "" {
		gate := "pass"
		if c.Kind != "" {
			gate = "gate: " + c.Command
			if c.MemoryBytes > 0 {
				gate += ", " + units.Size(c.MemoryBytes)
			}
		}
		fmt.Fprintf(e.Stderr, "headroom: %s → %s (%s; %s)\n", name, target, engine, gate)
	}
	h := e.withDefaults()
	g := gate(e, engine, target, c, getenv)
	if g.signal != nil {
		// Die of it, as the real binary would have, so a shell loop
		// around the call stops too.
		h.raise(g.signal)
	}
	if !g.proceed {
		return g.code
	}
	if g.checked {
		env = setEnv(env, shimCheckedVar, shim.Self())
	}
	env = setEnv(env, shimSelvesVar, strings.Join(selves, string(filepath.ListSeparator)))
	// argv[0] is the bare name, as the shell passes a command found on PATH:
	// the shim's own path would point the real binary back at the shim dir.
	args := e.Args[1:]
	if g.lease != "" {
		// The container carries its lease, so the daemon tells it from one
		// started past the shim (#33).
		if la, ok := shim.Labelled(engine, args, protocol.LeaseLabel, g.lease); ok {
			args = la
		}
	}
	argv := append([]string{name}, args...)
	// On success this never returns: the real binary takes over the
	// process, with its PID, terminal, signals and exit code.
	if err := h.exec(target, argv, env); err != nil {
		fmt.Fprintf(e.Stderr, "headroom: running %s: %v\n", target, err)
		if g.lease != "" {
			// Nothing started: hand the lease back rather than hold the
			// budget until it times out.
			_ = h.release(g.cfg, g.lease)
		}
		if errors.Is(err, syscall.ENOENT) {
			return 127 // gone since it was found (an upgrade): not found
		}
		return 126 // found but not runnable
	}
	return 0
}

// envOf is the process environment (Environ, else os.Environ) and a lookup
// in it. The first of duplicates wins, as libc's getenv in the child reads
// it; setEnv leaves none of the keys it sets.
func (e Env) envOf() ([]string, func(string) string) {
	environ := e.Environ
	if environ == nil {
		environ = os.Environ
	}
	env := environ()
	lookup := lookupIn(env)
	return env, func(k string) string {
		v, _ := lookup(k)
		return v
	}
}

// lookupIn is a lookup in env that tells an empty value from none, as
// os.LookupEnv does; the first of duplicates wins.
func lookupIn(env []string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, k+"="); ok {
				return v, true
			}
		}
		return "", false
	}
}

// setEnv sets k=v in env, replacing rather than adding: Go's and libc's
// getenv read the first of duplicates.
func setEnv(env []string, k, v string) []string {
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, k+"=") })
	return append(env, k+"="+v)
}

func usage(w io.Writer) {
	fmt.Fprint(w, `Usage: headroom [command]

  headroom [--all]    observe view (one shot); --all also shows worktrees
                      with no agent and nothing running
  headroom --watch [--all]
                      observe view, redrawn in place; Ctrl-C to quit
  headroom config     print the effective config and its path
  headroom daemon [--log FILE] [--link-shims] [--wait]
                      run the collector daemon; --log writes its log to FILE,
                      rotated at 5 MB; --link-shims links the shims to the
                      path the daemon was started from (for brew services);
                      --wait waits for another daemon to stop, then starts
  headroom check [--worktree ID] [--cost 2G] [--kind container|compose|tart] -- cmd...
                      ask the policy whether cmd may start; exit 0 allow, 75 deny
  headroom status [--json]
                      print the daemon's raw snapshot as JSON
  headroom run -- <agent> [args]
                      launch an agent with the shim dir first on PATH
  headroom doctor     check PATH order and identity in this shell
  headroom shell-setup [--apply | --remove] [--shell zsh|bash]
                      show (or add, or remove) the lines that put the shims
                      first on PATH in login and interactive shells
  headroom install [--bin PATH]
                      run the daemon as a LaunchAgent; copies this binary to
                      PATH (default ~/.local/bin/headroom)
  headroom uninstall [--bin PATH]
                      remove the agent and binary; keeps config, samples,
                      audit log, logs
  headroom logs [-f]  show (or follow) the daemon's log
  headroom suggest [--since 14d] [--write]
                      suggest [budget] and [policy] values from the recorded
                      samples; --write merges them into config.toml
  headroom audit [--since 14d|TIME]
                      count the audit log's calls by outcome, and what followed
                      each deny; TIME is e.g. 2026-12-28 or 2026-12-28T13:49
  headroom version    print the version
`)
}

// explainBudget bounds the walk of a worktree's processes that names an
// ungated warning's cause: it runs under the lease book's lock.
const explainBudget = 200 * time.Millisecond

// wireGate connects the budget (#19), attribution (#20), policy (#24) and
// leases (#25) to d. Every tick derives the budget and attribution, settles
// or expires leases against that snapshot, and lists the open ones in it.
// Checks decide against the latest snapshot and the open leases.
func wireGate(d *daemon.Daemon, cfg config.Config, log *slog.Logger, docker Inspector) *lease.Book {
	book := lease.New(cfg.Policy.LeaseTimeout.Duration, time.Now, log)
	d.SetDerive(derive(book, cfg.BudgetParams(), docker))
	d.SetCheck(gateCheckOn(book, cfg.PolicyConfig(), docker, cfg.Docker.Socket))
	d.SetRelease(book.Release)
	d.SetDropTicket(book.DropTicket)
	book.SetDaemonTimeout(cfg.Policy.DaemonTimeout.Duration)
	book.SetDefaultTartBytes(cfg.BudgetParams().DefaultTartBytes)
	book.SetExplain(func(ctx context.Context, w protocol.Worktree) []agents.Agent {
		ctx, cancel := context.WithTimeout(ctx, explainBudget)
		defer cancel()
		return unshimmed(ctx, w.SessionPIDs, cfg.ShimDir)
	})
	return book
}

// lookUpStarts resolves the containers a start names on the daemon's
// Docker engine. Each one's ID is the lease's key, and a lease label on it
// names the run or create this start takes over. Asked afresh every
// check: whether it runs changes by the second (docker stop && docker
// start). One not looked up (another engine) or not resolved by ctx's end
// may still start: it counts as Unresolved, and costs.
func lookUpStarts(ctx context.Context, req *policy.Request, r *protocol.CheckRequest, inspector Inspector, socket string) {
	targets := r.Targets
	if len(targets) == 0 {
		targets = []string{r.Target}
	}
	req.MultiTarget = r.MultiTarget && len(r.Targets) == 0 // an older shim's: the others unknown
	// Trimmed here, as the docker CLI does (docker start " x" says "No such
	// container: x"): Inspect takes a ref as given. And
	// docker start db db is one container. The first stays first.
	targets = slices.Clone(targets)
	for i := range targets {
		targets[i] = strings.TrimSpace(targets[i])
	}
	req.Target = targets[0]
	seen := map[string]bool{}
	targets = slices.DeleteFunc(targets, func(t string) bool {
		dup := seen[t]
		seen[t] = true
		return dup
	})
	if inspector == nil || !sameSocket(r.Engine, socket) {
		req.Unresolved = len(targets) - 1
		return
	}
	type found struct {
		ok, missing bool
		policy.Start
	}
	got := make([]found, len(targets))
	var wg sync.WaitGroup
	slots := make(chan struct{}, lookUps) // docker start $(docker ps -aq): a few at a time
	for i, t := range targets {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			cid, labels, running, err := inspector.Inspect(ctx, t)
			got[i] = found{err == nil, errors.Is(err, docker.ErrNoSuchContainer), policy.Start{ID: cid, TakesOver: protocol.LeaseOf(labels), Running: running}}
		})
	}
	wg.Wait()
	switch {
	case got[0].ok:
		req.ContainerID, req.TakesOver, req.Running = got[0].ID, got[0].TakesOver, got[0].Running
	case got[0].missing:
		req.Target = "" // no such container: Docker starts it not, and no name of it comes
		req.FirstMissing = true
	}
	for _, f := range got[1:] {
		switch {
		case f.ok:
			req.Others = append(req.Others, f.Start)
		case f.missing: // starts nothing
		default:
			req.Unresolved++
		}
	}
}

// settleDue asks the engine, until ctx ends, for the container of each
// lease that is due (lease.Book.Due), and settles those it answers for: a
// call it refused, or a run that ended, holds no room (#397, #406).
func settleDue(ctx context.Context, book *lease.Book, inspector Inspector) {
	if inspector == nil {
		return
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, lookUps)
	for _, id := range book.Due() {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			asked := time.Now()
			if states, err := inspector.LeaseStates(ctx, id); err == nil {
				book.Settle(id, states, asked)
			}
		})
	}
	wg.Wait()
}

// sleepCtx waits d, or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// derive fills in what each tick computes from the sources: the budget,
// attribution, and, once leases are settled (those due first: Observe warns
// of one past its timeout), the open leases, the containers and VMs that
// appeared without a check (#33), and the calls waiting for room (#72).
func derive(book *lease.Book, params budget.Params, docker Inspector) func(*protocol.Snapshot) {
	return func(s *protocol.Snapshot) {
		b := budget.Compute(s, params)
		s.Budget = &b
		at := attribution.Attribute(s)
		s.Attribution = &at
		ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
		defer cancel()
		settleDue(ctx, book, docker)
		book.Observe(s)
		s.Leases = book.List()
		s.Ungated = book.Ungated()
		s.Waiting = book.Waiting()
	}
}

// Inspector resolves a container name or ID to its full ID and labels, and
// a lease to its containers' states: the Docker source.
type Inspector interface {
	Inspect(ctx context.Context, ref string) (id string, labels map[string]string, running bool, err error)
	LeaseStates(ctx context.Context, lease string) (states []string, err error)
}

// inspectTimeout bounds the Docker lookups a check makes, a start's and
// those of leases that are due, all together: well within the shim's
// daemon timeout.
const inspectTimeout = 200 * time.Millisecond

// lookUps bounds the lookups a start of many containers makes at once, and
// those of leases that are due.
const lookUps = 8

// gateCheckOn answers a check: it finds the calling worktree (#28), then
// decides with the lease book. The daemon reads the Docker engine at
// socket: only a start on that engine is looked up there, and only leases
// of calls on it are settled first (settleDue).
func gateCheckOn(book *lease.Book, pol policy.Config, docker Inspector, socket string) daemon.CheckFunc {
	return func(r *protocol.CheckRequest, s *protocol.Snapshot) protocol.Decision {
		id, by := attribution.Identify(s, attribution.Caller{Worktree: r.Worktree, Cwd: r.Cwd, RealCwd: r.RealCwd, Ancestors: r.Ancestors})
		req := policy.Request{Worktree: id, Kind: r.Kind, Command: r.Command, CostBytes: r.CostBytes, MacOS: r.MacOS, VMUnknown: r.VMUnknown, PID: r.PID,
			Target: r.Target, Name: r.Name, Labelled: r.Labelled, Op: r.Op, Idle: r.Idle, Guessed: r.Guessed, ComposeDir: r.ComposeDir,
			Unnamed: r.Unnamed, OnEngine: sameSocket(r.Engine, socket), Wait: r.Wait, Ticket: r.Ticket}
		ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
		defer cancel()
		var wg sync.WaitGroup
		wg.Go(func() { settleDue(ctx, book, docker) })
		if r.Kind == "container" && (r.Op == "start" || r.Op == "restart") && r.Target != "" {
			lookUpStarts(ctx, &req, r, docker, socket)
		}
		wg.Wait()
		if r.Kind == "pod" {
			// Its pods key its lease: the Podman engine names each
			// container's (#230).
			req.Pods = r.Targets
			if len(req.Pods) == 0 && r.Target != "" {
				req.Pods = []string{r.Target}
			}
		}
		d := book.Check(req, s, pol)
		d.Worktree, d.IdentifiedBy = id, by
		return d
	}
}
