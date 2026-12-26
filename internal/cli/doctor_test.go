package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/agents"
	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// doctorRig is a config dir with shim links to a headroom binary, a dir of
// real tools, a daemon snapshot and a login shell's answers.
type doctorRig struct {
	cfg, shims, tools, bin string
	env                    map[string]string
	snap                   *protocol.Snapshot
	statusErr              error
	login                  string // what `$SHELL -lc` prints
	loginErr               error
	ancestors              []int
	cwd                    string
	// The answering daemon's PID, from ping, and each LaunchAgent's, from
	// launchd, by label.
	pid       int
	pingErr   error
	agentPIDs map[string]int
	agentErrs map[string]error
	asked     []string // what doctor asked: "ping", and each label
	// found are the unshimmed agents under each session PID; sessions and
	// shimDir, what doctor asked about.
	found    map[int][]agents.Agent
	sessions []int
	shimDir  string
	exe      string // the running binary; "" is the test binary
}

func newDoctorRig(t *testing.T) *doctorRig {
	t.Helper()
	cfg, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(cfg) })
	r := &doctorRig{cfg: cfg, shims: filepath.Join(cfg, "shims"), tools: filepath.Join(cfg, "tools"),
		bin: filepath.Join(cfg, "bin", "headroom")}
	paths := []string{r.bin}
	for _, n := range shimList() {
		paths = append(paths, filepath.Join(r.tools, n))
	}
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := linkShims(r.shims, r.bin); err != nil {
		t.Fatal(err)
	}
	r.env = map[string]string{
		"HEADROOM_CONFIG_DIR": cfg,
		"PATH":                r.shims + ":" + r.tools + ":/usr/bin",
		"HEADROOM_WORKTREE":   "wt-a",
		"SHELL":               "/bin/zsh",
	}
	r.snap = &protocol.Snapshot{Orca: &protocol.Orca{Installed: true, Running: true, Worktrees: []protocol.Worktree{
		{ID: "wt-a", Name: "Fix login", Path: "/Users/dev/src/a", SessionPIDs: []int{500}},
		{ID: "wt-b", Name: "Release prep", Path: "/Users/dev/src/b"},
	}}}
	r.login = "docker=" + filepath.Join(r.shims, "docker") + "\npodman=" + filepath.Join(r.shims, "podman") + "\ntart=" + filepath.Join(r.shims, "tart") + "\n"
	r.cwd = "/Users/dev/src/a"
	r.pid = 4242
	return r
}

func (r *doctorRig) run() (int, string) {
	var out strings.Builder
	code := Run(Env{Args: []string{"headroom", "doctor"}, Stdout: &out, Stderr: &out,
		Getenv:    func(k string) string { return r.env[k] },
		ancestors: func() []int { return r.ancestors },
		getwd:     func() (string, error) { return r.cwd, nil },
		fallbacks: map[string][]string{}, // only the rig's tools, not the host's
		executable: func() (string, error) {
			if r.exe == "" {
				return os.Executable()
			}
			return r.exe, nil
		},
		status: func(config.Config) (*protocol.Snapshot, error) {
			return r.snap, r.statusErr
		},
		ping: func(config.Config) (int, error) {
			r.asked = append(r.asked, "ping")
			return r.pid, r.pingErr
		},
		agentPID: func(label string) (int, error) {
			r.asked = append(r.asked, label)
			return r.agentPIDs[label], r.agentErrs[label]
		},
		unshimmed: func(_ context.Context, sessions []int, shimDir string) []agents.Agent {
			r.sessions, r.shimDir = append(r.sessions, sessions...), shimDir
			var out []agents.Agent
			for _, s := range sessions {
				out = append(out, r.found[s]...)
			}
			return out
		},
		loginShell: func(shell string) (string, error) {
			want := r.env["SHELL"]
			if want == "" || strings.HasSuffix(want, "/fish") {
				want = "/bin/zsh"
			}
			if shell != want {
				return "", errors.New("unexpected shell " + shell)
			}
			return r.login, r.loginErr
		},
	})
	return code, out.String()
}

// line returns the output line for check name, failing if absent.
func doctorLine(t *testing.T, out, name string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[1] == name {
			return l
		}
	}
	t.Fatalf("no %q line in:\n%s", name, out)
	return ""
}

func wantMark(t *testing.T, out, name, mark string, subs ...string) {
	t.Helper()
	l := doctorLine(t, out, name)
	if !strings.HasPrefix(strings.TrimSpace(l), mark) {
		t.Errorf("%s line %q, want mark %s\n%s", name, l, mark, out)
	}
	for _, s := range subs {
		if !strings.Contains(l, s) {
			t.Errorf("%s line %q lacks %q", name, l, s)
		}
	}
}

func TestDoctorAllGood(t *testing.T) {
	r := newDoctorRig(t)
	code, out := r.run()
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	wantMark(t, out, "config", "✓", r.cfg)
	wantMark(t, out, "shims", "✓", "docker, docker-compose, podman, tart", r.bin)
	wantMark(t, out, "PATH", "✓", "docker, docker-compose, podman, tart")
	wantMark(t, out, "daemon", "✓")
	wantMark(t, out, "identity", "✓", `"Fix login"`, "HEADROOM_WORKTREE")
	wantMark(t, out, "login", "✓")
	// The real binary behind each shim.
	if !strings.Contains(out, filepath.Join(r.tools, "docker")) {
		t.Errorf("real docker not shown:\n%s", out)
	}
}

func TestDoctorPATHWithoutTheShims(t *testing.T) {
	r := newDoctorRig(t)
	r.env["PATH"] = r.tools + ":/usr/bin"
	code, out := r.run()
	if code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	wantMark(t, out, "PATH", "✗", "docker resolves to "+filepath.Join(r.tools, "docker"), "headroom run")
}

func TestDoctorPATHWithTheShimsLast(t *testing.T) {
	r := newDoctorRig(t)
	r.env["PATH"] = r.tools + ":" + r.shims
	if code, out := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	} else {
		wantMark(t, out, "PATH", "✗", "not the shim")
	}
}

func TestDoctorToolNotInstalledIsNotAFailure(t *testing.T) {
	r := newDoctorRig(t)
	if err := os.Remove(filepath.Join(r.tools, "podman")); err != nil {
		t.Fatal(err)
	}
	code, out := r.run()
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if !strings.Contains(out, "podman") || !strings.Contains(out, "not installed") {
		t.Errorf("podman not reported as not installed:\n%s", out)
	}
}

func TestDoctorToolOffPATHIsNotAFailure(t *testing.T) {
	r := newDoctorRig(t)
	other := filepath.Join(r.cfg, "elsewhere")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(r.tools, "tart"), filepath.Join(other, "tart")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.shims, "tart")); err != nil {
		t.Fatal(err)
	}
	r.env["PATH"] = r.tools + ":/usr/bin" // no shims at all
	_, out := r.run()
	l := doctorLine(t, out, "PATH")
	if strings.Contains(l, "tart resolves") {
		t.Fatalf("tart, not on PATH, reported as resolving wrong: %q", l)
	}
}

func TestDoctorRealToolInTheShimDirIsNotAShim(t *testing.T) {
	r := newDoctorRig(t)
	p := filepath.Join(r.shims, "docker")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out := r.run()
	if code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	wantMark(t, out, "PATH", "✗", "docker resolves to "+p)
	// Not a link: install leaves it alone, so say to remove it.
	wantMark(t, out, "shims", "✗", "docker is not a link", "remove it")
}

func TestDoctorNothingThroughTheShimsFails(t *testing.T) {
	r := newDoctorRig(t)
	for _, n := range shimList() {
		if err := os.Remove(filepath.Join(r.tools, n)); err != nil {
			t.Fatal(err)
		}
	}
	r.env["PATH"] = "/usr/bin" // no shim dir, and no tools on it
	code, out := r.run()
	if code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	wantMark(t, out, "PATH", "✗", "not on this PATH")
}

func TestDoctorRelativePATHEntryBeforeTheShims(t *testing.T) {
	r := newDoctorRig(t)
	r.env["PATH"] = ".:" + r.shims + ":" + r.tools
	_, out := r.run()
	wantMark(t, out, "PATH", "!", `"."`, "not an absolute path")
}

func TestDoctorShimsFromAnotherShimDir(t *testing.T) {
	r := newDoctorRig(t)
	other := filepath.Join(r.cfg, "old-shims")
	if _, err := linkShims(other, r.bin); err != nil {
		t.Fatal(err)
	}
	r.env["PATH"] = other + ":/usr/bin:bin:" + r.shims + ":" + r.tools
	_, out := r.run()
	l := doctorLine(t, out, "PATH")
	wantMark(t, out, "PATH", "!", other, "not the configured")
	if strings.Contains(l, `"bin"`) {
		t.Errorf("relative entry after the shims flagged: %q", l)
	}
}

func TestDoctorShimDirByAnotherSpelling(t *testing.T) {
	r := newDoctorRig(t)
	link := filepath.Join(r.cfg, "shims-link")
	if err := os.Symlink(r.shims, link); err != nil {
		t.Fatal(err)
	}
	r.env["PATH"] = link + ":" + r.tools + ":."
	code, out := r.run()
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	wantMark(t, out, "PATH", "✓")
}

func TestDoctorBrokenShimsOnPATHFail(t *testing.T) {
	r := newDoctorRig(t)
	if err := os.Remove(r.bin); err != nil {
		t.Fatal(err)
	}
	for _, n := range shimList() {
		if err := os.Remove(filepath.Join(r.tools, n)); err != nil {
			t.Fatal(err)
		}
	}
	_, out := r.run()
	wantMark(t, out, "PATH", "✗", "no shim")
}

func TestDoctorMissingShims(t *testing.T) {
	r := newDoctorRig(t)
	if err := os.Remove(filepath.Join(r.shims, "tart")); err != nil {
		t.Fatal(err)
	}
	code, out := r.run()
	if code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	wantMark(t, out, "shims", "✗", "tart", "headroom install")
}

func TestDoctorDanglingShims(t *testing.T) {
	r := newDoctorRig(t)
	if err := os.Remove(r.bin); err != nil {
		t.Fatal(err)
	}
	if code, out := r.run(); code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	} else {
		wantMark(t, out, "shims", "✗", "headroom install")
	}
}

func TestDoctorNoConfigFile(t *testing.T) {
	r := newDoctorRig(t)
	_, out := r.run()
	wantMark(t, out, "config", "✓", "no file", "defaults")
}

func TestDoctorUnreadableShim(t *testing.T) {
	r := newDoctorRig(t)
	// The shim dir's parent component is a file: ENOTDIR, not "not a link".
	r.env["HEADROOM_CONFIG_DIR"] = r.cfg
	if err := os.WriteFile(filepath.Join(r.cfg, config.FileName), []byte("shim_dir = \""+filepath.Join(r.bin, "shims")+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, out := r.run()
	l := doctorLine(t, out, "shims")
	if strings.Contains(l, "remove it") || !strings.Contains(l, "missing") && !strings.Contains(l, "cannot read") {
		t.Fatalf("shims line %q", l)
	}
}

func TestDoctorBadConfig(t *testing.T) {
	r := newDoctorRig(t)
	if err := os.WriteFile(filepath.Join(r.cfg, config.FileName), []byte("[policy]\nnope = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := r.run()
	if code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	wantMark(t, out, "config", "✗", "unknown keys")
	// The shims fail open on a bad config, from the default shim dir:
	// the other checks still run.
	doctorLine(t, out, "PATH")
}

func TestDoctorDaemonDownWarns(t *testing.T) {
	r := newDoctorRig(t)
	r.snap, r.statusErr = nil, errors.New("connection refused")
	code, out := r.run()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (fail-open is by design):\n%s", code, out)
	}
	wantMark(t, out, "daemon", "!", "connection refused", "ungated")
	// The env's word still identifies the caller.
	wantMark(t, out, "identity", "✓", "wt-a")
}

func TestDoctorIdentity(t *testing.T) {
	cases := map[string]struct {
		edit func(*doctorRig)
		mark string
		subs []string
	}{
		"from ORCA_WORKTREE_ID": {func(r *doctorRig) {
			delete(r.env, "HEADROOM_WORKTREE")
			r.env["ORCA_WORKTREE_ID"] = "wt-a"
		}, "✓", []string{`"Fix login"`, "ORCA_WORKTREE_ID"}},
		"from the working directory": {func(r *doctorRig) {
			delete(r.env, "HEADROOM_WORKTREE")
			r.cwd = "/Users/dev/src/b/sub"
		}, "✓", []string{`"Release prep"`, "working directory"}},
		"from the terminal": {func(r *doctorRig) {
			delete(r.env, "HEADROOM_WORKTREE")
			r.cwd, r.ancestors = "/tmp", []int{900, 500, 1}
		}, "✓", []string{`"Fix login"`, "terminal"}},
		"manual": {func(r *doctorRig) {
			delete(r.env, "HEADROOM_WORKTREE")
			r.cwd = "/tmp"
		}, "!", []string{"manual", "no worktree"}},
		"unknown ID": {func(r *doctorRig) {
			r.env["HEADROOM_WORKTREE"] = "wt-gone"
		}, "!", []string{"wt-gone", "not one of Orca's worktrees"}},
		"env and directory disagree": {func(r *doctorRig) {
			r.cwd = "/Users/dev/src/b"
		}, "!", []string{`"Fix login"`}},
		"env and terminal disagree": {func(r *doctorRig) {
			r.env["HEADROOM_WORKTREE"] = "wt-b"
			r.cwd, r.ancestors = "/tmp", []int{900, 500}
		}, "!", []string{`"Release prep"`}},
		"daemon down, nothing in the env": {func(r *doctorRig) {
			delete(r.env, "HEADROOM_WORKTREE")
			r.snap, r.statusErr = nil, errors.New("refused")
		}, "!", []string{"unknown", "daemon"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newDoctorRig(t)
			tc.edit(r)
			code, out := r.run()
			if code != 0 {
				t.Fatalf("exit %d, want 0 (identity only warns):\n%s", code, out)
			}
			wantMark(t, out, "identity", tc.mark, tc.subs...)
		})
	}
}

func TestDoctorIdentityWithoutOrcasList(t *testing.T) {
	cases := map[string]struct {
		edit func(*doctorRig)
		subs []string
	}{
		"worktree without a display name": {func(r *doctorRig) {
			r.snap.Orca.Worktrees[0].Name = ""
		}, []string{`"a"`, "wt-a"}},
		"Orca not running": {func(r *doctorRig) {
			r.snap.Orca = &protocol.Orca{Installed: true}
		}, []string{"wt-a", "Orca is not running"}},
		"no Orca reading, nothing in the env": {func(r *doctorRig) {
			delete(r.env, "HEADROOM_WORKTREE")
			r.snap.Orca = nil
		}, []string{"unknown", "no Orca reading"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newDoctorRig(t)
			tc.edit(r)
			_, out := r.run()
			l := doctorLine(t, out, "identity")
			for _, sub := range tc.subs {
				if !strings.Contains(l, sub) {
					t.Errorf("identity line %q lacks %q", l, sub)
				}
			}
			if strings.Contains(l, "not one of Orca's worktrees") || strings.Contains(l, "manual") {
				t.Errorf("identity line %q blames the worktree", l)
			}
		})
	}
}

func TestDoctorUnknownIDWithAStaleOrcaList(t *testing.T) {
	r := newDoctorRig(t)
	r.env["HEADROOM_WORKTREE"] = "wt-new"
	r.snap.Attribution = &protocol.Attribution{OrcaStale: true}
	_, out := r.run()
	wantMark(t, out, "identity", "!", "wt-new", "out of date")
}

func TestDoctorIdentityMismatchNamesBoth(t *testing.T) {
	r := newDoctorRig(t)
	r.cwd = "/Users/dev/src/b"
	_, out := r.run()
	if !strings.Contains(out, "wt-b") || !strings.Contains(out, "charged to wt-a") {
		t.Fatalf("mismatch not explained:\n%s", out)
	}
}

func TestDoctorLoginShell(t *testing.T) {
	cases := map[string]struct {
		edit func(*doctorRig)
		mark string
		subs []string
	}{
		"path_helper puts docker first": {func(r *doctorRig) {
			r.login = "docker=/usr/local/bin/docker\npodman=\ntart=" + filepath.Join(r.shims, "tart") + "\n"
		}, "!", []string{"docker → /usr/local/bin/docker", "run ungated", "headroom shows them as ungated", "run `headroom shell-setup --apply`", "https://github.com/cybagard/cyba-headroom#login-shells"}},
		"shell fails": {func(r *doctorRig) {
			r.login, r.loginErr = "", errors.New("signal: killed")
		}, "!", []string{"could not run", "killed"}},
		"no SHELL: zsh": {func(r *doctorRig) {
			delete(r.env, "SHELL")
		}, "✓", []string{"/bin/zsh -l"}},
		"finds none of the tools": {func(r *doctorRig) {
			r.login = "docker=\npodman=\ntart=\n"
		}, "✓", []string{"finds none"}},
		"a function": {func(r *doctorRig) {
			r.login = "docker=docker\npodman=" + filepath.Join(r.shims, "podman") + "\ntart=\n"
		}, "!", []string{"docker", "alias or function"}},
		"an alias": {func(r *doctorRig) {
			r.login = "docker=alias docker=/usr/local/bin/docker\npodman=\ntart=\n"
		}, "!", []string{"docker", "alias or function"}},
		"fish: probe with zsh": {func(r *doctorRig) {
			r.env["SHELL"] = "/opt/homebrew/bin/fish"
		}, "✓", []string{"/bin/zsh -l"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newDoctorRig(t)
			tc.edit(r)
			code, out := r.run()
			if code != 0 {
				t.Fatalf("exit %d, want 0 (login only warns):\n%s", code, out)
			}
			wantMark(t, out, "login", tc.mark, tc.subs...)
		})
	}
}

func TestDoctorLoginShellRunsBesideTheStatusCall(t *testing.T) {
	r := newDoctorRig(t)
	asked := make(chan struct{})
	var out strings.Builder
	Run(Env{Args: []string{"headroom", "doctor"}, Stdout: &out, Stderr: &out,
		Getenv:    func(k string) string { return r.env[k] },
		ancestors: func() []int { return nil },
		getwd:     func() (string, error) { return r.cwd, nil },
		fallbacks: map[string][]string{},
		status: func(config.Config) (*protocol.Snapshot, error) {
			select {
			case <-asked:
				return r.snap, nil
			case <-time.After(5 * time.Second):
				return nil, errors.New("login shell not started while the daemon was asked")
			}
		},
		ping:     func(config.Config) (int, error) { return r.pid, nil },
		agentPID: func(string) (int, error) { return 0, nil },
		loginShell: func(string) (string, error) {
			close(asked)
			return r.login, nil
		},
	})
	wantMark(t, out.String(), "daemon", "✓")
}

// A login shell that finds the running headroom under another name finds
// the shims.
func TestLoginFindingKnowsTheRunningBinary(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	f := loginFinding(func(string) string { return "/bin/zsh" }, func(string) (string, error) {
		return "docker=" + self + "\n", nil
	}, self)
	if f.mark != pass {
		t.Fatalf("login = %+v, want pass", f)
	}
}

func TestDoctorSanitisesWhatItPrints(t *testing.T) {
	r := newDoctorRig(t)
	r.snap.Orca.Worktrees[0].Name = "evil\x1b]52;c;cGF5bG9hZA==\x07name"
	_, out := r.run()
	if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(out, 0x07) {
		t.Fatalf("control characters printed: %q", out)
	}
}

func TestDoctorRejectsArguments(t *testing.T) {
	r := newDoctorRig(t)
	var errb strings.Builder
	code := Run(Env{Args: []string{"headroom", "doctor", "--fix"}, Stdout: io.Discard, Stderr: &errb,
		Getenv: func(k string) string { return r.env[k] }})
	if code != 2 || !strings.Contains(errb.String(), "--fix") {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
}

// A profile that leaves a background process holding stdout must not hang
// doctor past its timeout.
func TestAskLoginShellDoesNotHang(t *testing.T) {
	sh := filepath.Join(t.TempDir(), "sh")
	if err := os.WriteFile(sh, []byte("#!/bin/sh\n(sleep 30) &\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := askLoginShell(sh); err == nil {
		t.Fatal("want a timeout error")
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("took %v", d)
	}
}

// A real login shell answers in the form doctor parses.
func TestAskLoginShellReal(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	out, err := askLoginShell("/bin/sh")
	if err != nil {
		t.Skipf("login sh: %v", err)
	}
	for _, n := range []string{"docker=", "podman=", "tart="} {
		if !strings.Contains(out, n) {
			t.Fatalf("output %q lacks %q", out, n)
		}
	}
}

// Doctor names the LaunchAgent that runs the daemon, headroom's or
// Homebrew's (#185), only if launchd runs the daemon that answered: its
// PID is that agent's (#316), as install checks.
func TestDoctorNamesTheDaemonsManager(t *testing.T) {
	agents := map[string]string{
		"headroom": agentLabel,
		"homebrew": "sh.brew.headroom",
		"legacy":   "homebrew.mxcl.headroom",
	}
	const daemon, other = 4242, 977
	for name, tc := range map[string]struct {
		plists    []string
		down      bool
		pid       int            // the answering daemon's; 0 before #22
		running   map[string]int // launchd's PID for each agent
		launchErr error          // launchctl print fails
		pingErr   error
		mark      string
		subs      []string
		forbidden string
	}{
		"headroom's": {plists: []string{"headroom"}, pid: daemon, running: map[string]int{"headroom": daemon}, mark: "✓", subs: []string{"under headroom's LaunchAgent (headroom install)"}},
		"homebrew's": {plists: []string{"homebrew"}, pid: daemon, running: map[string]int{"homebrew": daemon}, mark: "✓", subs: []string{"under Homebrew's LaunchAgent (brew services)"}},
		"legacy":     {plists: []string{"legacy"}, pid: daemon, running: map[string]int{"legacy": daemon}, mark: "✓", subs: []string{"under Homebrew's LaunchAgent (brew services)"}},
		"none":       {pid: daemon, mark: "✓", subs: []string{"started by hand (pid 4242)"}, forbidden: "LaunchAgent is installed"},
		// A daemon in a terminal, beside the installed agent's (#316).
		"by hand, headroom's installed": {plists: []string{"headroom"}, pid: daemon, running: map[string]int{"headroom": other}, mark: "✓",
			subs: []string{"started by hand (pid 4242)", "headroom's LaunchAgent is installed but does not run this daemon"}, forbidden: "under headroom's"},
		// launchd runs no process for the agent: it crash-loops on the
		// socket this daemon holds.
		"by hand, headroom's not running": {plists: []string{"headroom"}, pid: daemon, mark: "!",
			subs: []string{"started by hand (pid 4242)", "headroom's LaunchAgent is installed but not running"}, forbidden: "under headroom's"},
		"by hand, homebrew's installed": {plists: []string{"homebrew"}, pid: daemon, running: map[string]int{"homebrew": other}, mark: "✓",
			subs: []string{"started by hand (pid 4242)", "Homebrew's LaunchAgent is installed but does not run this daemon"}, forbidden: "under Homebrew's"},
		"by hand, legacy installed": {plists: []string{"legacy"}, pid: daemon, running: map[string]int{"legacy": other}, mark: "✓",
			subs: []string{"started by hand (pid 4242)", "Homebrew's LaunchAgent is installed but does not run this daemon"}, forbidden: "under Homebrew's"},
		// A daemon from before #22 reports no PID: it is the agent's if
		// launchd runs the agent, as install says.
		"no pid, headroom's running": {plists: []string{"headroom"}, running: map[string]int{"headroom": other}, mark: "✓", subs: []string{"under headroom's LaunchAgent (headroom install)"}},
		"no pid, homebrew's running": {plists: []string{"homebrew"}, running: map[string]int{"homebrew": other}, mark: "✓", subs: []string{"under Homebrew's LaunchAgent (brew services)"}},
		"no pid, headroom's stopped": {plists: []string{"headroom"}, mark: "!",
			subs: []string{"started by hand", "headroom's LaunchAgent is installed but not running"}, forbidden: "pid 0"},
		"no pid, none": {mark: "✓", subs: []string{"started by hand"}, forbidden: "pid 0"},
		// Unknown is never a match.
		"launchctl fails": {plists: []string{"headroom"}, pid: daemon, launchErr: errors.New("exit 1: boom"), mark: "!",
			subs: []string{"unknown", "exit 1: boom"}, forbidden: "under headroom's"},
		"ping fails": {plists: []string{"homebrew"}, pingErr: errors.New("connection reset"), running: map[string]int{"homebrew": daemon}, mark: "!",
			subs: []string{"unknown", "connection reset"}, forbidden: "under Homebrew's"},
		// Homebrew's daemon runs --wait: it takes over by itself (#194).
		"both":           {plists: []string{"headroom", "homebrew"}, pid: daemon, mark: "!", subs: []string{"both", "(`headroom uninstall`)"}, forbidden: "brew services restart"},
		"both, legacy":   {plists: []string{"headroom", "legacy"}, pid: daemon, mark: "!", subs: []string{"both", "(`headroom uninstall`)"}, forbidden: "brew services restart"},
		"homebrew's off": {plists: []string{"homebrew"}, down: true, mark: "!", subs: []string{"not reachable", "brew services start headroom", "under Homebrew's LaunchAgent"}, forbidden: "headroom install"},
		"headroom's off": {plists: []string{"headroom"}, down: true, mark: "!", subs: []string{"not reachable", "`headroom install`", "under headroom's LaunchAgent"}},
		"none off":       {down: true, mark: "!", subs: []string{"not reachable", "`headroom install`", "no LaunchAgent"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDoctorRig(t)
			r.env["HOME"] = filepath.Join(r.cfg, "home")
			for _, p := range tc.plists {
				path := filepath.Join(r.env["HOME"], "Library", "LaunchAgents", agents[p]+".plist")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			r.pid, r.pingErr = tc.pid, tc.pingErr
			r.agentPIDs, r.agentErrs = map[string]int{}, map[string]error{}
			for a, pid := range tc.running {
				r.agentPIDs[agents[a]] = pid
			}
			for _, a := range agents {
				r.agentErrs[a] = tc.launchErr
			}
			if tc.down {
				r.snap, r.statusErr = nil, errors.New("connection refused")
			}
			_, out := r.run()
			wantMark(t, out, "daemon", tc.mark, tc.subs...)
			if l := doctorLine(t, out, "daemon"); tc.forbidden != "" && strings.Contains(l, tc.forbidden) {
				t.Errorf("daemon line %q says %q", l, tc.forbidden)
			}
			if tc.down && len(r.asked) > 0 {
				t.Errorf("daemon down, yet doctor asked %v", r.asked)
			}
		})
	}
}

// With Homebrew's LaunchAgent in place, install refuses, so the PATH hint
// names brew services instead (#185).
func TestDoctorPATHHintNamesWhatStartsTheDaemon(t *testing.T) {
	for name, tc := range map[string]struct {
		plists    []string
		want, not string
	}{
		"no agent": {want: "(after `headroom install`)"},
		"homebrew": {plists: []string{"sh.brew.headroom.plist"}, want: "(after `brew services start headroom`)", not: "headroom install"},
		"legacy":   {plists: []string{"homebrew.mxcl.headroom.plist"}, want: "(after `brew services start headroom`)", not: "headroom install"},
		// As the daemon line advises (#192, #194).
		"both": {plists: []string{agentLabel + ".plist", "sh.brew.headroom.plist"},
			want: "(after `headroom uninstall`)", not: "brew services"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDoctorRig(t)
			r.env["HOME"] = filepath.Join(r.cfg, "home")
			r.env["PATH"] = r.tools + ":/usr/bin"
			for _, plist := range tc.plists {
				path := filepath.Join(r.env["HOME"], "Library", "LaunchAgents", plist)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, out := r.run()
			wantMark(t, out, "PATH", "✗", "headroom run -- <agent>", tc.want)
			if l := doctorLine(t, out, "PATH"); tc.not != "" && strings.Contains(l, tc.not) {
				t.Errorf("PATH line %q says %q", l, tc.not)
			}
		})
	}
}

// Under Homebrew, install refuses and the daemon relinks the shims when it
// starts, so the shims remedy names brew services instead (#186).
func TestDoctorShimsRemedyNamesWhatRelinksThem(t *testing.T) {
	for name, tc := range map[string]struct {
		plist     string
		want, not string
	}{
		"no agent": {want: "then run `headroom install`"},
		"homebrew": {plist: "sh.brew.headroom.plist", want: "then run `brew services restart headroom`", not: "headroom install"},
		"legacy":   {plist: "homebrew.mxcl.headroom.plist", want: "then run `brew services restart headroom`", not: "headroom install"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDoctorRig(t)
			r.env["HOME"] = filepath.Join(r.cfg, "home")
			if tc.plist != "" {
				path := filepath.Join(r.env["HOME"], "Library", "LaunchAgents", tc.plist)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(filepath.Join(r.shims, "tart")); err != nil {
				t.Fatal(err)
			}
			_, out := r.run()
			wantMark(t, out, "shims", "✗", "tart", tc.want)
			if l := doctorLine(t, out, "shims"); tc.not != "" && strings.Contains(l, tc.not) {
				t.Errorf("shims line %q says %q", l, tc.not)
			}
		})
	}
}

// `brew services stop` removes Homebrew's plist but leaves its binary: run
// from the formula's binary, with no LaunchAgent, doctor names brew
// services, not headroom install, which the README tells Homebrew users not
// to run (#365).
func TestDoctorNamesBrewServicesForHomebrewsBinary(t *testing.T) {
	for name, tc := range map[string]struct {
		exe   string // under the rig's dir; "->" makes the first a link to the second
		plist string // headroom's or none
		brew  bool
	}{
		"Cellar":               {exe: "prefix/Cellar/headroom/0.3.0/bin/headroom", brew: true},
		"opt link into Cellar": {exe: "prefix/opt/headroom/bin/headroom->prefix/Cellar/headroom/0.3.0/bin/headroom", brew: true},
		// Homebrew's opt link always resolves into its Cellar: a tarball
		// copied to /opt/headroom/bin is not Homebrew's.
		"a copy in opt/headroom/bin": {exe: "prefix/opt/headroom/bin/headroom"},
		"opt linking elsewhere":      {exe: "prefix/opt/headroom/bin/headroom->dev/bin/headroom"},
		"a copy in ~/.local/bin":     {exe: "home/.local/bin/headroom"},
		"another formula's Cellar":   {exe: "prefix/Cellar/headroom-tools/1.0/bin/headroom"},
		// install --bin <brew link> gives Homebrew's binary headroom's own
		// agent (#181): that is not Homebrew's install.
		"Cellar, headroom's agent": {exe: "prefix/Cellar/headroom/0.3.0/bin/headroom", plist: agentLabel + ".plist"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDoctorRig(t)
			r.env["HOME"] = filepath.Join(r.cfg, "home")
			exe, target, linked := strings.Cut(tc.exe, "->")
			r.exe = filepath.Join(r.cfg, exe)
			if !linked {
				target = exe
			}
			for _, p := range []string{filepath.Join(r.cfg, target), r.exe} {
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(r.cfg, target), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if linked {
				if err := os.Symlink(filepath.Join(r.cfg, target), r.exe); err != nil {
					t.Fatal(err)
				}
			}
			if tc.plist != "" {
				path := filepath.Join(r.env["HOME"], "Library", "LaunchAgents", tc.plist)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// Each line's remedy shows: the daemon down, a shim missing, and
			// the shims off PATH.
			r.snap, r.statusErr = nil, errors.New("connection refused")
			if err := os.Remove(filepath.Join(r.shims, "tart")); err != nil {
				t.Fatal(err)
			}
			r.env["PATH"] = r.tools + ":/usr/bin"
			_, out := r.run()
			start, shims, path := "start it with `headroom install`", "then run `headroom install`", "(after `headroom install`)"
			if tc.brew {
				start, shims, path = "start it with `brew services start headroom`", "then run `brew services start headroom`", "(after `brew services start headroom`)"
				if strings.Contains(out, "headroom install") {
					t.Errorf("doctor suggests headroom install:\n%s", out)
				}
			}
			wantMark(t, out, "daemon", "!", start)
			wantMark(t, out, "shims", "✗", shims)
			wantMark(t, out, "PATH", "✗", path)
		})
	}
}

// The identity check names worktrees project/name, as the view does (#102),
// including the one the working directory points at.
func TestDoctorIdentityNamesTheProject(t *testing.T) {
	r := newDoctorRig(t)
	r.snap.Orca.Worktrees[0].Project, r.snap.Orca.Worktrees[0].Name = "project-a", "main"
	r.snap.Orca.Worktrees[1].Project, r.snap.Orca.Worktrees[1].Name = "project-b", "main"
	r.cwd = "/Users/dev/src/b"
	_, out := r.run()
	wantMark(t, out, "identity", "!", `worktree "project-a/main" (wt-a)`)
	if !strings.Contains(out, `in worktree "project-b/main" (wt-b)`) {
		t.Errorf("the working directory's worktree is not named by project:\n%s", out)
	}
}

// A socket in a dir other users can write fails, with Listen's reason
// (#276).
func TestDoctorSocketInASharedDir(t *testing.T) {
	r := newDoctorRig(t)
	shared, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shared) })
	if err := os.Chmod(shared, os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.cfg, "config.toml"), []byte("socket = \""+shared+"/hr.sock\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := r.run()
	if code != 1 {
		t.Errorf("exit %d, want 1:\n%s", code, out)
	}
	wantMark(t, out, "socket", "✗", shared+" is writable by other users (mode 1777)")
}

// An agent running in a worktree's terminal with the real tools first on
// its PATH is listed, with how to fix it (#297).
func TestDoctorAgents(t *testing.T) {
	r := newDoctorRig(t)
	r.found = map[int][]agents.Agent{500: {{PID: 4321, Name: "claude", Tools: []string{"docker", "tart"}}}}
	code, out := r.run()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (agents only warn):\n%s", code, out)
	}
	wantMark(t, out, "agents", "!", "headroom run -- <agent>", "run `headroom shell-setup --apply`", "https://github.com/cybagard/cyba-headroom#login-shells", r.shims)
	if l := doctorLine(t, out, "agents"); strings.Contains(l, "~/.zprofile") {
		t.Errorf("agents line %q names ~/.zprofile, not the README section", l)
	}
	if !strings.Contains(out, "Fix login: claude (pid 4321) runs docker, tart without the shims") {
		t.Errorf("the agent is not listed:\n%s", out)
	}
	if len(r.sessions) != 1 || r.sessions[0] != 500 || r.shimDir != r.shims {
		t.Errorf("asked about sessions %v under %q, want [500] under %q", r.sessions, r.shimDir, r.shims)
	}
}

func TestDoctorAgentsAllShimmed(t *testing.T) {
	r := newDoctorRig(t)
	_, out := r.run()
	wantMark(t, out, "agents", "✓")
}

func TestDoctorAgentsWithoutOrca(t *testing.T) {
	for name, edit := range map[string]func(*doctorRig){
		"daemon down":       func(r *doctorRig) { r.snap, r.statusErr = nil, errors.New("connection refused") },
		"no Orca reading":   func(r *doctorRig) { r.snap.Orca = nil },
		"Orca not running":  func(r *doctorRig) { r.snap.Orca = &protocol.Orca{Installed: true} },
		"no Orca worktrees": func(r *doctorRig) { r.snap.Orca.Worktrees = nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := newDoctorRig(t)
			edit(r)
			_, out := r.run()
			wantMark(t, out, "agents", "!", "can't see agents")
			if r.sessions != nil {
				t.Errorf("asked about sessions %v", r.sessions)
			}
		})
	}
}

// The login and agents hints link this README section (#367).
func TestREADMEHasTheLoginShellsSection(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "\n### Login shells\n") {
		t.Error(`README has no "### Login shells" section, which doctor's hints link`)
	}
}

func TestDoctorNamesSourcesInAnOutage(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, c := range []struct {
		name string
		st   protocol.SourceStatus
		want []string // on the source's line; none: not named
	}{
		{"good", protocol.SourceStatus{At: now}, nil},
		{"stale for 59 s", protocol.SourceStatus{At: ago(64 * time.Second), Stale: true, StaleSince: ago(59 * time.Second), Err: "socket gone"}, nil},
		{"stale for 1 minute", protocol.SourceStatus{At: ago(65 * time.Second), Stale: true, StaleSince: ago(time.Minute), Err: "socket gone"},
			[]string{"docker", "stale for 1m0s", "socket gone"}},
		{"no reading yet, just started", protocol.SourceStatus{Stale: true, StaleSince: ago(3 * time.Second), Err: "socket gone"}, nil},
		{"no reading yet", protocol.SourceStatus{Stale: true, StaleSince: ago(12 * time.Minute), Err: "previous collection still running"},
			[]string{"docker", "no reading yet", "12m0s", "still running"}},
		{"older daemon, short", protocol.SourceStatus{At: ago(59 * time.Second), Stale: true, Err: "socket gone"}, nil},
		{"older daemon", protocol.SourceStatus{At: ago(2 * time.Minute), Stale: true, Err: "socket gone"},
			[]string{"docker", "stale for 2m0s", "socket gone"}},
		{"older daemon, no reading yet", protocol.SourceStatus{Stale: true, Err: "socket gone"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDoctorRig(t)
			r.snap.CollectedAt = now
			r.snap.Sources = map[string]protocol.SourceStatus{"docker": c.st, "host": {At: now}}
			code, out := r.run()
			if code != 0 {
				t.Errorf("exit %d, want 0: a warning", code)
			}
			if c.want == nil {
				wantMark(t, out, "sources", pass)
				if strings.Contains(out, "socket gone") {
					t.Errorf("names the source:\n%s", out)
				}
				return
			}
			wantMark(t, out, "sources", warn, "docker")
			if strings.Contains(doctorLine(t, out, "sources"), "host") {
				t.Errorf("names a good source:\n%s", out)
			}
			for l := range strings.Lines(out) {
				if strings.Contains(l, "docker: ") && strings.Contains(l, c.want[1]) {
					for _, w := range c.want {
						if !strings.Contains(l, w) {
							t.Errorf("no %q in %q", w, l)
						}
					}
					return
				}
			}
			t.Errorf("no line says %q:\n%s", c.want, out)
		})
	}
}

func TestDoctorNamesEverySourceInAnOutage(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	r := newDoctorRig(t)
	st := protocol.SourceStatus{At: now.Add(-time.Hour), Stale: true, StaleSince: now.Add(-time.Hour), Err: "gone"}
	r.snap.CollectedAt = now
	r.snap.Sources = map[string]protocol.SourceStatus{"vms": st, "docker": st, "host": {At: now}}
	_, out := r.run()
	wantMark(t, out, "sources", warn, "docker, vms")
}

func TestDoctorWithoutADaemonHasNoSourcesLine(t *testing.T) {
	r := newDoctorRig(t)
	r.snap, r.statusErr = nil, errors.New("connection refused")
	if _, out := r.run(); strings.Contains(out, " sources ") {
		t.Errorf("a sources line without a snapshot:\n%s", out)
	}
}
