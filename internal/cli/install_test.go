package cli

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/daemon"
	"github.com/cybagard/cyba-headroom/internal/launchd"
	"github.com/cybagard/cyba-headroom/internal/shellblock"
)

// fakeAgent stands in for launchd.Agent.
type fakeAgent struct {
	loaded   bool
	pid      int // the launchd daemon's PID; 0 = not running
	calls    []string
	loadErr  error
	onLoad   func() // e.g. bring the fake daemon up
	onUnload func() // e.g. another daemon takes over
	unloaded bool
}

func (f *fakeAgent) PID(context.Context) (int, error) { return f.pid, nil }

func (f *fakeAgent) Load(_ context.Context, plist string) error {
	f.calls = append(f.calls, "load "+plist)
	if f.loadErr != nil {
		return f.loadErr
	}
	f.loaded = true
	if f.onLoad != nil {
		f.onLoad()
	}
	return nil
}

func (f *fakeAgent) Unload(context.Context) error {
	f.calls = append(f.calls, "unload")
	f.loaded, f.unloaded, f.pid = false, true, 0
	if f.onUnload != nil {
		f.onUnload()
	}
	return nil
}

func (f *fakeAgent) Loaded(context.Context) (bool, error) { return f.loaded, nil }

type installFixture struct {
	in      *installer
	agent   *fakeAgent
	home    string
	cfg     string // the config dir, with a config file in it
	upPID   int    // PID of whatever answers on the socket; 0 = nothing
	out     bytes.Buffer
	errb    bytes.Buffer
	exeData []byte
}

func newInstallFixture(t *testing.T) *installFixture {
	t.Helper()
	home := t.TempDir()
	f := &installFixture{home: home, exeData: []byte("#!binary v1")}
	// Short: a test may hold the daemon's lock, beside its socket, here.
	cfg, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(cfg) })
	if err := os.WriteFile(filepath.Join(cfg, "config.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.cfg = cfg
	exe := filepath.Join(t.TempDir(), "headroom")
	if err := os.WriteFile(exe, f.exeData, 0o755); err != nil {
		t.Fatal(err)
	}
	f.agent = &fakeAgent{}
	f.agent.onLoad = func() { f.agent.pid = 4242; f.upPID = 4242 }
	f.in = &installer{
		home: home, exe: exe, bin: filepath.Join(home, ".local", "bin", "headroom"),
		agent: f.agent, socket: filepath.Join(cfg, "d.sock"),
		ping: func(context.Context) (int, error) {
			switch {
			case f.upPID == -1:
				return 0, nil // an older daemon: answers without a PID
			case f.upPID != 0:
				return f.upPID, nil
			}
			return 0, errors.New("connection refused")
		},
		getenv: func(k string) string {
			return map[string]string{"HEADROOM_CONFIG_DIR": cfg, "HOME": home}[k]
		},
		out: &f.out, errw: &f.errb, wait: 200 * time.Millisecond, poll: 5 * time.Millisecond,
		shimDir:  filepath.Join(home, "shims"),
		lookPath: func(name string) bool { return name == "claude" || name == "kilo" },
		// The fixture's builds are scripts: one starting "#!binary" stands
		// for a headroom build.
		headroomBuild: func(p string) bool {
			b, err := os.ReadFile(p)
			return err == nil && bytes.HasPrefix(b, []byte("#!binary"))
		},
	}
	return f
}

// Install links the shims to the installed binary and says how to launch
// Orca's agents through them; uninstall removes the links (#31).
func TestInstallLinksTheShims(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if target, err := os.Readlink(filepath.Join(f.in.shimDir, "docker")); err != nil || target != f.in.bin {
		t.Fatalf("docker -> %q, %v", target, err)
	}
	out := f.out.String()
	for _, want := range []string{f.in.bin + " run -- claude", f.in.bin + " run -- kilo", "Orca"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "codex:") {
		t.Errorf("an agent not on PATH is listed:\n%s", out)
	}
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: %d %s", code, f.errb.String())
	}
	// The links go; the dir stays, as it is not the default one.
	if _, err := os.Lstat(filepath.Join(f.in.shimDir, "docker")); !os.IsNotExist(err) {
		t.Fatalf("shims stayed: %v", err)
	}
}

func (f *installFixture) plistPath() string {
	return filepath.Join(f.home, "Library", "LaunchAgents", agentLabel+".plist")
}

func TestInstallCopiesBinaryWritesPlistAndLoads(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	b, err := os.ReadFile(f.in.bin)
	if err != nil || !bytes.Equal(b, f.exeData) {
		t.Fatalf("binary not copied: %v", err)
	}
	if fi, _ := os.Stat(f.in.bin); fi.Mode().Perm() != 0o755 {
		t.Errorf("binary mode %v", fi.Mode().Perm())
	}
	p, err := os.ReadFile(f.plistPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<string>" + f.in.bin + "</string>", "<string>daemon</string>", "<string>--log</string>",
		filepath.Join(f.home, "Library", "Logs", "headroom", "daemon.log"),
		"<key>HEADROOM_CONFIG_DIR</key>", "daemon.stderr.log",
	} {
		if !strings.Contains(string(p), want) {
			t.Errorf("plist lacks %q", want)
		}
	}
	if fi, _ := os.Stat(f.plistPath()); fi.Mode().Perm() != 0o644 {
		t.Errorf("plist mode %v", fi.Mode().Perm())
	}
	if fi, err := os.Stat(filepath.Join(f.home, "Library", "Logs", "headroom")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("log dir: %v %v", fi, err)
	}
	// launchd would create the crash log 0644; install creates it first.
	if fi, err := os.Stat(filepath.Join(f.home, "Library", "Logs", "headroom", "daemon.stderr.log")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("crash log: %v %v", fi, err)
	}
	if len(f.agent.calls) != 1 || f.agent.calls[0] != "load "+f.plistPath() {
		t.Errorf("calls %v", f.agent.calls)
	}
	for _, want := range []string{f.in.bin, f.plistPath(), "daemon.log", "running"} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, f.out.String())
		}
	}
}

func TestReinstallReplacesTheBinary(t *testing.T) {
	f := newInstallFixture(t)
	f.in.install(context.Background())
	if err := os.WriteFile(f.in.exe, []byte("#!binary v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if b, _ := os.ReadFile(f.in.bin); string(b) != "#!binary v2" {
		t.Fatalf("binary = %q", b)
	}
}

func TestInstallFromTheInstalledBinary(t *testing.T) {
	f := newInstallFixture(t)
	f.in.install(context.Background())
	f.in.exe = f.in.bin // running ~/.local/bin/headroom install
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if b, _ := os.ReadFile(f.in.bin); !bytes.Equal(b, f.exeData) {
		t.Fatalf("binary clobbered: %q", b)
	}
}

func TestInstallRefusesAManualDaemon(t *testing.T) {
	for name, setup := range map[string]func(*installFixture){
		"no agent":            func(f *installFixture) { f.upPID = 999 },
		"agent crash-looping": func(f *installFixture) { f.upPID, f.agent.loaded, f.agent.pid = 999, true, 0 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			setup(f)
			if code := f.in.install(context.Background()); code != 1 || !strings.Contains(f.errb.String(), "pid 999") {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			if len(f.agent.calls) != 0 {
				t.Errorf("touched launchd: %v", f.agent.calls)
			}
		})
	}
}

func TestInstallWaitsForTheLaunchdDaemonItself(t *testing.T) {
	f := newInstallFixture(t)
	// The agent loads, but what answers is another process.
	f.agent.onLoad = func() { f.agent.pid = 4242; f.upPID = 999 }
	if code := f.in.install(context.Background()); code != 1 {
		t.Fatalf("exit %d: want a failure, the launchd daemon never answered", code)
	}
}

func TestInstallMakesPathsAbsolute(t *testing.T) {
	f := newInstallFixture(t)
	dir := t.TempDir()
	t.Chdir(dir)
	f.in.bin = "rel/headroom"
	f.in.getenv = func(k string) string {
		return map[string]string{"HEADROOM_CONFIG_DIR": "cfg", "HOME": f.home}[k]
	}
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	p, _ := os.ReadFile(f.plistPath())
	for _, want := range []string{"<string>" + filepath.Join(dir, "rel", "headroom") + "</string>", "<string>" + filepath.Join(dir, "cfg") + "</string>"} {
		if !strings.Contains(string(p), want) {
			t.Errorf("plist lacks %q", want)
		}
	}
}

func TestInstallStartsAFreshCrashLog(t *testing.T) {
	f := newInstallFixture(t)
	crash := filepath.Join(f.home, "Library", "Logs", "headroom", "daemon.stderr.log")
	_ = os.MkdirAll(filepath.Dir(crash), 0o700)
	_ = os.WriteFile(crash, []byte("old panic from last week\n"), 0o644)
	f.in.install(context.Background())
	if b, _ := os.ReadFile(crash); len(b) != 0 {
		t.Fatalf("crash log kept %q", b)
	}
}

func TestUninstallRemovesTheInstalledBinary(t *testing.T) {
	f := newInstallFixture(t)
	f.in.bin = filepath.Join(f.home, "tools", "headroom")
	f.in.install(context.Background())
	other := filepath.Join(f.home, ".local", "bin", "headroom") // not ours
	_ = os.MkdirAll(filepath.Dir(other), 0o755)
	_ = os.WriteFile(other, []byte("hand-built"), 0o755)
	f.in.bin, f.in.binGiven = other, false // `headroom uninstall` with no --bin
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if _, err := os.Stat(filepath.Join(f.home, "tools", "headroom")); !os.IsNotExist(err) {
		t.Errorf("installed binary left: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("deleted a binary it did not install: %v", err)
	}
}

func TestUninstallWithoutInstallRemovesNothing(t *testing.T) {
	f := newInstallFixture(t)
	_ = os.MkdirAll(filepath.Dir(f.in.bin), 0o755)
	_ = os.WriteFile(f.in.bin, []byte("hand-built"), 0o755)
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if _, err := os.Stat(f.in.bin); err != nil {
		t.Fatalf("deleted %s with no agent installed: %v", f.in.bin, err)
	}
}

func TestInstallShowsLogsWhenTheDaemonDoesNotComeUp(t *testing.T) {
	f := newInstallFixture(t)
	// The new daemon crashes at once: it never answers, and leaves a trace.
	f.agent.onLoad = func() {
		crash := filepath.Join(f.home, "Library", "Logs", "headroom", "daemon.stderr.log")
		_ = os.WriteFile(crash, []byte("panic: boom\n"), 0o600)
	}
	if code := f.in.install(context.Background()); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(f.errb.String(), "panic: boom") || !strings.Contains(f.errb.String(), "did not answer") {
		t.Fatalf("stderr = %s", f.errb.String())
	}
}

func TestUninstallKeepsDataAndIsIdempotent(t *testing.T) {
	f := newInstallFixture(t)
	f.in.install(context.Background())
	for i := 0; i < 2; i++ {
		f.out.Reset()
		if code := f.in.uninstall(context.Background()); code != 0 {
			t.Fatalf("run %d: exit %d: %s", i, code, f.errb.String())
		}
		if _, err := os.Stat(f.plistPath()); !os.IsNotExist(err) {
			t.Fatalf("plist left: %v", err)
		}
		if _, err := os.Stat(f.in.bin); !os.IsNotExist(err) {
			t.Fatalf("binary left: %v", err)
		}
	}
	if !f.agent.unloaded {
		t.Error("agent not unloaded")
	}
	for _, want := range []string{"kept", f.cfg, "Logs/headroom"} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, f.out.String())
		}
	}
}

func TestUpgradeFromADaemonThatReportsNoPID(t *testing.T) {
	// Daemons from before #22 answer ping without a PID.
	f := newInstallFixture(t)
	f.upPID = -1 // answers, PID unknown (0 on the wire)
	f.agent.loaded, f.agent.pid = true, 4000
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
}

func TestOldDaemonWithoutAnAgentIsStillRefused(t *testing.T) {
	f := newInstallFixture(t)
	f.upPID = -1
	if code := f.in.install(context.Background()); code != 1 {
		t.Fatalf("exit %d: want a refusal", code)
	}
}

// A shim that cannot be removed does not stop the uninstall halfway.
func TestUninstallGoesOnWhenAShimStays(t *testing.T) {
	f := newInstallFixture(t)
	f.in.install(context.Background())
	if err := os.Chmod(f.in.shimDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.in.shimDir, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root removes whatever the mode")
	}
	code := f.in.uninstall(context.Background())
	if _, err := os.Stat(f.plistPath()); code != 0 || !os.IsNotExist(err) || !strings.Contains(f.errb.String(), "shims") {
		t.Fatalf("exit %d, plist %v, stderr %q", code, err, f.errb.String())
	}
}

// A config dir set for install is carried into the printed Orca commands,
// so the agents' shims find the same config and socket.
func TestInstallPrintsTheConfigDir(t *testing.T) {
	f := newInstallFixture(t)
	f.in.install(context.Background())
	if !strings.Contains(f.out.String(), "claude: env HEADROOM_CONFIG_DIR="+f.cfg+" "+f.in.bin+" run -- claude") {
		t.Fatalf("output:\n%s", f.out.String())
	}
}

// --bin with a relative path and another name: uninstall still removes the
// links install made.
func TestUninstallRemovesLinksToARelativeBin(t *testing.T) {
	f := newInstallFixture(t)
	t.Chdir(f.home)
	f.in.bin, f.in.binGiven = filepath.Join("tools", "hr"), true
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: %s", f.errb.String())
	}
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: %s", f.errb.String())
	}
	// The links go; the dir stays, as it is not the default one.
	if _, err := os.Lstat(filepath.Join(f.in.shimDir, "docker")); !os.IsNotExist(err) {
		t.Fatalf("shims stayed: %v", err)
	}
}

// brewLayout makes a fake Homebrew prefix in a short temp dir: the formula's
// binary in the Cellar, and prefix/bin/headroom linking to it (#181). It
// returns the link and the binary it resolves to.
func brewLayout(t *testing.T, data []byte) (link, target string) {
	t.Helper()
	prefix, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(prefix) })
	target = filepath.Join(prefix, "Cellar", "headroom", "0.1.0", "bin", "headroom")
	link = filepath.Join(prefix, "bin", "headroom")
	for _, d := range []string{filepath.Dir(target), filepath.Dir(link)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(target, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "Cellar", "headroom", "0.1.0", "bin", "headroom"), link); err != nil {
		t.Fatal(err)
	}
	return link, target
}

// newBrewFixture is `$(brew --prefix)/bin/headroom install --bin <link>`:
// the running binary is the Cellar one the link resolves to.
func newBrewFixture(t *testing.T) (f *installFixture, link, target string) {
	t.Helper()
	f = newInstallFixture(t)
	link, target = brewLayout(t, f.exeData)
	f.in.exe, f.in.bin, f.in.binGiven = target, link, true
	return f, link, target
}

// A Homebrew install makes no copy: the agent runs the stable link, which
// survives `brew upgrade` (#181).
func TestInstallWithABrewLinkMakesNoCopy(t *testing.T) {
	f, link, target := newBrewFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is no longer a link: %v %v", link, fi, err)
	}
	if b, err := os.ReadFile(target); err != nil || !bytes.Equal(b, f.exeData) {
		t.Fatalf("Cellar binary: %q %v", b, err)
	}
	if p, _ := os.ReadFile(f.plistPath()); !strings.Contains(string(p), "<string>"+link+"</string>") {
		t.Fatalf("the agent does not run %s:\n%s", link, p)
	}
	if got, err := os.Readlink(filepath.Join(f.in.shimDir, "docker")); err != nil || got != link {
		t.Fatalf("docker -> %q, %v", got, err)
	}
}

// Uninstall removes only a binary install copied: Homebrew's link and the
// formula's binary stay; the agent and the shims go (#181).
func TestUninstallKeepsABrewLink(t *testing.T) {
	for name, binGiven := range map[string]bool{"with --bin": true, "without --bin": false} {
		t.Run(name, func(t *testing.T) {
			f, link, target := newBrewFixture(t)
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("install: exit %d: %s", code, f.errb.String())
			}
			if !binGiven {
				f.in.bin, f.in.binGiven = filepath.Join(f.home, ".local", "bin", "headroom"), false
			}
			f.out.Reset()
			if code := f.in.uninstall(context.Background()); code != 0 {
				t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
			}
			if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Errorf("link removed: %v %v", fi, err)
			}
			if _, err := os.Stat(target); err != nil {
				t.Errorf("Cellar binary removed: %v", err)
			}
			if _, err := os.Stat(f.plistPath()); !os.IsNotExist(err) {
				t.Errorf("plist left: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(f.in.shimDir, "docker")); !os.IsNotExist(err) {
				t.Errorf("shims stayed: %v", err)
			}
			if !strings.Contains(f.out.String(), link) {
				t.Errorf("output does not say %s was kept:\n%s", link, f.out.String())
			}
		})
	}
}

// Uninstall lists what it removed (the LaunchAgent, the binary, the shims),
// then what it kept; a second run removed nothing, so it lists nothing (#192).
func TestUninstallSaysWhatItRemoved(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	removed := []string{f.plistPath(), f.in.bin, f.in.shimDir}
	for run, want := range [][]string{removed, nil} {
		f.out.Reset()
		if code := f.in.uninstall(context.Background()); code != 0 {
			t.Fatalf("run %d: exit %d: %s", run, code, f.errb.String())
		}
		before, after, ok := strings.Cut(f.out.String(), "kept:")
		if !ok || !strings.Contains(after, f.cfg) {
			t.Fatalf("run %d: no kept list:\n%s", run, f.out.String())
		}
		for _, p := range removed {
			if listed := strings.Contains(before, p); listed != (want != nil) {
				t.Errorf("run %d: %s listed as removed: %v, want %v:\n%s", run, p, listed, want != nil, f.out.String())
			}
		}
	}
}

// A link install did not copy is listed as kept, not removed (#192).
func TestUninstallListsABrewLinkAsKept(t *testing.T) {
	f, link, _ := newBrewFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	f.out.Reset()
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
	}
	before, after, _ := strings.Cut(f.out.String(), "kept:")
	if strings.Contains(before, link) || !strings.Contains(after, link) {
		t.Errorf("%s not listed as kept only:\n%s", link, f.out.String())
	}
	if !strings.Contains(before, f.plistPath()) || !strings.Contains(before, f.in.shimDir) {
		t.Errorf("LaunchAgent or shims not listed as removed:\n%s", f.out.String())
	}
}

// A plain install copies the binary to ~/.local/bin; uninstall run from
// that copy, as it is once installed, still removes it (#181).
func TestUninstallFromTheCopyRemovesIt(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	f.in.exe = f.in.bin // `~/.local/bin/headroom uninstall`
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
	}
	if _, err := os.Lstat(filepath.Join(f.home, ".local", "bin", "headroom")); !os.IsNotExist(err) {
		t.Fatalf("copy left: %v", err)
	}
}

// brewPlistNames are the names Homebrew gives headroom's LaunchAgent: its
// current one and its legacy one, which it still honours (#185).
var brewPlistNames = []string{"sh.brew.headroom.plist", "homebrew.mxcl.headroom.plist"}

// With Homebrew's LaunchAgent in place, install would start a second
// daemon: it refuses and changes nothing (#185).
func TestInstallRefusesWhenHomebrewRunsTheDaemon(t *testing.T) {
	for _, name := range brewPlistNames {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			brew := filepath.Join(f.home, "Library", "LaunchAgents", name)
			if err := os.MkdirAll(filepath.Dir(brew), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(brew, []byte("<plist/>"), 0o644); err != nil {
				t.Fatal(err)
			}
			if code := f.in.install(context.Background()); code != 1 || !strings.Contains(f.errb.String(), "brew services") {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			for _, p := range []string{f.in.bin, f.plistPath(), f.in.shimDir} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Errorf("%s written: %v", p, err)
				}
			}
			if len(f.agent.calls) != 0 {
				t.Errorf("touched launchd: %v", f.agent.calls)
			}
		})
	}
}

// install --bin with Homebrew's link, run from an older copy, would replace
// the link with that copy: it refuses, changes nothing, and names the
// binary to run (#183).
func TestInstallRefusesALinkToAnotherBinary(t *testing.T) {
	f, link, target := newBrewFixture(t)
	f.in.exe = filepath.Join(f.home, ".local", "bin", "headroom") // an older copy
	if err := os.MkdirAll(filepath.Dir(f.in.exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.in.exe, []byte("#!binary v0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := f.in.install(context.Background()); code != 1 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	// It says what the command does: install the binary the link leads to (#194).
	if want := `to install the binary it links to, run it: "` + link + `" install --bin "` + link + `"`; !strings.Contains(f.errb.String(), want) {
		t.Errorf("message lacks %s:\n%s", want, f.errb.String())
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is no longer a link: %v %v", link, fi, err)
	}
	if b, err := os.ReadFile(target); err != nil || !bytes.Equal(b, f.exeData) {
		t.Errorf("Cellar binary: %q %v", b, err)
	}
	for _, p := range []string{f.plistPath(), f.in.shimDir} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s written: %v", p, err)
		}
	}
	if len(f.agent.calls) != 0 {
		t.Errorf("touched launchd: %v", f.agent.calls)
	}
}

// writeBrewPlist puts Homebrew's LaunchAgent for headroom in the fixture's
// home under name, as `brew services start headroom` does.
func (f *installFixture) writeBrewPlist(t *testing.T, name string) {
	t.Helper()
	brew := filepath.Join(f.home, "Library", "LaunchAgents", name)
	if err := os.MkdirAll(filepath.Dir(brew), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brew, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// When only Homebrew runs the daemon, uninstall would remove the formula's
// shims and leave its agent running: it refuses and changes nothing (#186).
func TestUninstallRefusesWhenOnlyHomebrewRunsTheDaemon(t *testing.T) {
	for _, name := range brewPlistNames {
		t.Run(name, func(t *testing.T) {
			f, link, target := newBrewFixture(t)
			if _, err := linkShims(f.in.shimDir, link); err != nil {
				t.Fatal(err)
			}
			f.writeBrewPlist(t, name)
			if code := f.in.uninstall(context.Background()); code != 1 || !strings.Contains(f.errb.String(), "brew services stop headroom") {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			// homebrew/cask has a headroom too: the bare name makes brew
			// warn "Treating headroom as a formula" (#192).
			if msg := f.errb.String(); !strings.Contains(msg, "`brew uninstall cybagard/tap/headroom`") || strings.Contains(msg, "`brew uninstall headroom`") {
				t.Errorf("refusal does not name the tap:\n%s", msg)
			}
			for _, n := range shimList() {
				if got, err := os.Readlink(filepath.Join(f.in.shimDir, n)); err != nil || got != link {
					t.Errorf("%s -> %q, %v", n, got, err)
				}
			}
			if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Errorf("link removed: %v %v", fi, err)
			}
			if _, err := os.Stat(target); err != nil {
				t.Errorf("Cellar binary removed: %v", err)
			}
			if len(f.agent.calls) != 0 {
				t.Errorf("touched launchd: %v", f.agent.calls)
			}
		})
	}
}

// With both agents, uninstall removes headroom's, as doctor advises (#186).
func TestUninstallWithBothAgentsRemovesHeadrooms(t *testing.T) {
	for _, name := range brewPlistNames {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("install: exit %d: %s", code, f.errb.String())
			}
			f.writeBrewPlist(t, name)
			if code := f.in.uninstall(context.Background()); code != 0 {
				t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
			}
			if _, err := os.Stat(f.plistPath()); !os.IsNotExist(err) {
				t.Errorf("plist left: %v", err)
			}
			if !f.agent.unloaded {
				t.Error("agent not unloaded")
			}
		})
	}
}

// With both agents, Homebrew's daemon links the shims to its opt path once
// it holds the lock: before uninstall (it won the lock at login) or while
// ours stops (--wait). Uninstall keeps those links and says so; removing
// them would leave that daemon running ungated (#192).
func TestUninstallWithBothAgentsKeepsHomebrewsShims(t *testing.T) {
	for _, bin := range []string{"copy", "brew link"} {
		for _, when := range []string{"before", "while ours stops"} {
			t.Run(bin+"/"+when, func(t *testing.T) {
				var f *installFixture
				var link string
				if bin == "brew link" { // install --bin <brew link>
					f, link, _ = newBrewFixture(t)
				} else {
					f = newInstallFixture(t)
					link, _ = brewLayout(t, f.exeData)
				}
				if code := f.in.install(context.Background()); code != 0 {
					t.Fatalf("install: exit %d: %s", code, f.errb.String())
				}
				f.in.bin, f.in.binGiven = filepath.Join(f.home, ".local", "bin", "headroom"), false
				f.writeBrewPlist(t, "homebrew.mxcl.headroom.plist")
				opt := filepath.Join(filepath.Dir(filepath.Dir(link)), "opt", "headroom", "bin", "headroom")
				if err := os.MkdirAll(filepath.Dir(opt), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join("..", "..", "..", "Cellar", "headroom", "0.1.0", "bin", "headroom"), opt); err != nil {
					t.Fatal(err)
				}
				brewLinks := func() {
					if _, err := linkShims(f.in.shimDir, opt); err != nil {
						t.Fatal(err)
					}
				}
				if when == "before" {
					brewLinks()
				} else {
					f.agent.onUnload = brewLinks
				}
				if code := f.in.uninstall(context.Background()); code != 0 {
					t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
				}
				for _, n := range shimList() {
					if got, err := os.Readlink(filepath.Join(f.in.shimDir, n)); err != nil || got != opt {
						t.Errorf("Homebrew's %s shim: -> %q, %v", n, got, err)
					}
				}
				_, out, _ := strings.Cut(f.out.String(), "removed from launchd.")
				removed, kept, _ := strings.Cut(out, "kept:")
				if strings.Contains(removed, "shims") || !strings.Contains(kept, "shims    "+f.in.shimDir+" ("+strings.Join(shimList(), ", ")+"), Homebrew's\n") {
					t.Errorf("output does not list Homebrew's shims as kept:\n%s", out)
				}
				if strings.Contains(kept, "such as Homebrew's") {
					t.Errorf("the kept shims line hedges with Homebrew's plist present (#194):\n%s", out)
				}
			})
		}
	}
}

// A dangling link at --bin is refused as broken, with its target named and
// no command that would run it (#183).
func TestInstallRefusesABrokenLink(t *testing.T) {
	f := newInstallFixture(t)
	missing := filepath.Join(f.home, "Cellar", "headroom", "0.0.9", "bin", "headroom")
	f.in.bin, f.in.binGiven = filepath.Join(f.home, "opt", "bin", "headroom"), true
	if err := os.MkdirAll(filepath.Dir(f.in.bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(missing, f.in.bin); err != nil {
		t.Fatal(err)
	}
	if code := f.in.install(context.Background()); code != 1 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	msg := f.errb.String()
	// The target once, not again in the stat error (#194).
	if want := "headroom: " + f.in.bin + " is a broken link to " + missing + "; remove it or choose another --bin\n"; msg != want {
		t.Errorf("message:\n%s\nwant:\n%s", msg, want)
	}
	if strings.Contains(msg, "install --bin") {
		t.Errorf("message suggests running the broken link:\n%s", msg)
	}
	if got, err := os.Readlink(f.in.bin); err != nil || got != missing {
		t.Fatalf("%s -> %q, %v", f.in.bin, got, err)
	}
	for _, p := range []string{f.plistPath(), f.in.shimDir} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s written: %v", p, err)
		}
	}
	if len(f.agent.calls) != 0 {
		t.Errorf("touched launchd: %v", f.agent.calls)
	}
}

// A plain install still replaces a link at the default path with a copy:
// the refusal is for --bin only (#183).
func TestPlainInstallReplacesALinkWithACopy(t *testing.T) {
	f := newInstallFixture(t)
	other := filepath.Join(t.TempDir(), "headroom") // a dev build
	if err := os.WriteFile(other, []byte("#!binary dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(f.in.bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, f.in.bin); err != nil {
		t.Fatal(err)
	}
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if fi, err := os.Lstat(f.in.bin); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("%s is not a copy: %v %v", f.in.bin, fi, err)
	}
	if b, err := os.ReadFile(f.in.bin); err != nil || !bytes.Equal(b, f.exeData) {
		t.Errorf("installed binary: %q %v", b, err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "#!binary dev" {
		t.Errorf("the dev build changed: %q %v", b, err)
	}
}

// switchToBin is a copy install, then `install --bin <link>` run from the
// binary the link leads to, as switching to Homebrew's link is (#194). It
// returns the default copy path and the link.
func switchToBin(t *testing.T, f *installFixture) (copyPath, link string) {
	t.Helper()
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("copy install: exit %d: %s", code, f.errb.String())
	}
	copyPath = f.in.bin
	link, target := brewLayout(t, f.exeData)
	f.in.exe, f.in.bin, f.in.binGiven = target, link, true
	f.out.Reset()
	f.errb.Reset()
	return copyPath, link
}

// The copy a plain install left would stay first on PATH and shadow the
// new --bin binary: install --bin removes it and says so (#194).
func TestInstallBinRemovesTheOldCopy(t *testing.T) {
	f := newInstallFixture(t)
	copyPath, link := switchToBin(t, f)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if _, err := os.Lstat(copyPath); !os.IsNotExist(err) {
		t.Errorf("old copy stayed: %v", err)
	}
	if want := "removed: old copy " + copyPath + " (it would shadow " + link + " on PATH); "; !strings.Contains(f.out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, f.out.String())
	}
	if _, err := os.Stat(link); err != nil {
		t.Errorf("the --bin binary is gone: %v", err)
	}
}

// An Orca agent command that ran the removed copy fails: the removal line
// says which command to run instead, the Orca lines printed above or, with
// none, the line itself (#219).
func TestInstallBinRemovalNamesTheOrcaCommand(t *testing.T) {
	for _, c := range []struct {
		name         string
		agents, conf bool
		want         func(f *installFixture, link string) string
	}{
		{"an agent found", true, true, func(*installFixture, string) string {
			return "must use the lines above"
		}},
		{"none found", false, false, func(_ *installFixture, link string) string {
			return "must now run " + shellWord(link) + " run -- <agent>"
		}},
		{"none found, a config dir set", false, true, func(f *installFixture, link string) string {
			return "must now run env HEADROOM_CONFIG_DIR=" + shellWord(f.cfg) + " " + shellWord(link) + " run -- <agent>"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newInstallFixture(t)
			copyPath, link := switchToBin(t, f)
			if !c.agents {
				f.in.lookPath = func(string) bool { return false }
			}
			if !c.conf {
				f.in.getenv = func(k string) string { return map[string]string{"HOME": f.home}[k] }
			}
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			want := "removed: old copy " + copyPath + " (it would shadow " + link + " on PATH); Orca agent commands that run " +
				copyPath + " " + c.want(f, link) + "\n"
			if !strings.Contains(f.out.String(), want) {
				t.Errorf("output lacks %q:\n%s", want, f.out.String())
			}
		})
	}
}

// What a copy install did not leave at the default copy path, a link or a
// directory, stays, with a note that it may shadow the new binary (#194).
func TestInstallBinLeavesAnythingElseAtTheDefaultPath(t *testing.T) {
	for _, what := range []string{"link", "directory"} {
		t.Run(what, func(t *testing.T) {
			f := newInstallFixture(t)
			copyPath, link := switchToBin(t, f)
			if err := os.Remove(copyPath); err != nil {
				t.Fatal(err)
			}
			if what == "link" {
				other := filepath.Join(t.TempDir(), "headroom") // a dev build
				if err := os.WriteFile(other, []byte("#!binary dev"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, copyPath); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(copyPath, 0o755); err != nil {
				t.Fatal(err)
			}
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			if _, err := os.Lstat(copyPath); err != nil {
				t.Errorf("%s at the default path was removed: %v", what, err)
			}
			if want := copyPath + " is not a copy headroom install made: left as it is; it may shadow " + link + " on PATH"; !strings.Contains(f.errb.String(), want) {
				t.Errorf("no note %q:\n%s", want, f.errb.String())
			}
			if strings.Contains(f.out.String(), "old copy") {
				t.Errorf("says it removed the old copy:\n%s", f.out.String())
			}
		})
	}
}

// The --bin target is never removed as an old copy: not when --bin names
// the default copy path, nor when it links to the copy there (#194).
func TestInstallBinNeverRemovesItsTarget(t *testing.T) {
	for _, bin := range []string{"the default path", "a link to the copy"} {
		t.Run(bin, func(t *testing.T) {
			f := newInstallFixture(t)
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("copy install: exit %d: %s", code, f.errb.String())
			}
			copyPath := f.in.bin
			f.in.exe, f.in.binGiven = copyPath, true // `~/.local/bin/headroom install --bin …`
			if bin == "a link to the copy" {
				f.in.bin = filepath.Join(f.home, "opt", "bin", "headroom")
				if err := os.MkdirAll(filepath.Dir(f.in.bin), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(copyPath, f.in.bin); err != nil {
					t.Fatal(err)
				}
			}
			f.out.Reset()
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			if b, err := os.ReadFile(copyPath); err != nil || !bytes.Equal(b, f.exeData) {
				t.Errorf("the --bin target was removed: %q %v", b, err)
			}
			if strings.Contains(f.out.String(), "old copy") {
				t.Errorf("says it removed the old copy:\n%s", f.out.String())
			}
		})
	}
}

// With the binary's dir off install's PATH, install says so and prints the
// README's zsh line; with it on PATH, nothing (#194).
func TestInstallNotesABinDirOffPATH(t *testing.T) {
	const zsh = `echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zprofile`
	for name, onPATH := range map[string]bool{"off PATH": false, "on PATH": true} {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			path := "/usr/bin:/bin"
			if onPATH {
				path = filepath.Join(f.home, ".local", "bin") + ":" + path
			}
			getenv := f.in.getenv
			f.in.getenv = func(k string) string {
				if k == "PATH" {
					return path
				}
				return getenv(k)
			}
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			out := f.out.String() + f.errb.String()
			note := filepath.Join(f.home, ".local", "bin") + " is not on your PATH"
			if got := strings.Contains(out, note) && strings.Contains(out, zsh); got == onPATH {
				t.Errorf("note and zsh line printed: %v, want %v:\n%s", got, !onPATH, out)
			}
			if onPATH && strings.Contains(out, "not on your PATH") {
				t.Errorf("a note with the dir on PATH:\n%s", out)
			}
		})
	}
}

// keptConfig reports whether uninstall's output lists dir as kept config.
func keptConfig(out, dir string) bool {
	_, kept, _ := strings.Cut(out, "kept:")
	return strings.Contains(kept, "config   "+dir+"\n")
}

// The lock file no daemon holds goes; a config dir left empty goes too,
// and is not listed as kept (#194).
func TestUninstallRemovesAnUnheldLockAndAnEmptyConfigDir(t *testing.T) {
	f := newInstallFixture(t)
	if err := os.Remove(filepath.Join(f.cfg, "config.toml")); err != nil {
		t.Fatal(err)
	}
	lock := f.in.socket + ".lock"
	if err := os.WriteFile(lock, []byte("4242\n"), 0o600); err != nil { // a stopped daemon's
		t.Fatal(err)
	}
	// What our daemon wrote when one refused it (#194, plan amendment 2).
	if err := os.WriteFile(lock+".reported", []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	f.out.Reset()
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
	}
	if _, err := os.Stat(f.cfg); !os.IsNotExist(err) {
		t.Errorf("config dir stayed: %v", err)
	}
	if keptConfig(f.out.String(), f.cfg) || strings.Contains(f.out.String(), "samples") {
		t.Errorf("config listed as kept:\n%s", f.out.String())
	}
}

// A config dir with a config file in it stays and is listed; the unheld
// lock beside it still goes (#194).
func TestUninstallKeepsAConfigDirWithAConfig(t *testing.T) {
	f := newInstallFixture(t)
	lock := f.in.socket + ".lock"
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(f.cfg, "audit", "2026-10-07.jsonl.gz") // (#35)
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	f.out.Reset()
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Errorf("unheld lock stayed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.cfg, "config.toml")); err != nil {
		t.Errorf("config removed: %v", err)
	}
	if !keptConfig(f.out.String(), f.cfg) {
		t.Errorf("config not listed as kept:\n%s", f.out.String())
	}
	if _, err := os.Stat(record); err != nil || !strings.Contains(f.out.String(), "  audit    "+filepath.Dir(record)+"\n") {
		t.Errorf("audit log removed (%v) or not listed as kept:\n%s", err, f.out.String())
	}
}

// A daemon outside launchd (`headroom daemon` in a terminal) holds the
// lock: it stays, and so does the config dir that holds it (#194).
func TestUninstallKeepsALockAnotherDaemonHolds(t *testing.T) {
	f := newInstallFixture(t)
	if err := os.Remove(filepath.Join(f.cfg, "config.toml")); err != nil {
		t.Fatal(err)
	}
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	ln, err := daemon.Listen(f.in.socket) // the terminal daemon
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
	}
	if _, err := os.Stat(f.in.socket + ".lock"); err != nil {
		t.Errorf("held lock removed: %v", err)
	}
}

// In the both state, Homebrew's --wait daemon may have opened the lock
// file to take it: an unheld lock stays, and so does the folder, or two
// daemons could each hold a lock (#194, review round 1).
func TestUninstallInTheBothStateKeepsAnUnheldLock(t *testing.T) {
	f := newInstallFixture(t)
	if err := os.Remove(filepath.Join(f.cfg, "config.toml")); err != nil {
		t.Fatal(err)
	}
	lock := f.in.socket + ".lock"
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	f.writeBrewPlist(t, "sh.brew.headroom.plist")
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
	}
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("unheld lock removed in the both state: %v", err)
	}
}

// notHeadroom writes a binary that is not headroom's, say a docker typed as
// --bin, at dir/name.
func notHeadroom(t *testing.T, name string) (path string, data []byte) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path, data = filepath.Join(dir, name), []byte("#!another tool")
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
	return path, data
}

// A --bin that is not headroom's stays; the rest of the uninstall goes on,
// and the output names the file kept (#274).
func TestUninstallKeepsABinThatIsNotHeadroom(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	docker, data := notHeadroom(t, "docker")
	f.in.bin, f.in.binGiven = docker, true
	f.out.Reset()
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if b, err := os.ReadFile(docker); err != nil || !bytes.Equal(b, data) {
		t.Errorf("%s removed or changed: %q %v", docker, b, err)
	}
	if !f.agent.unloaded {
		t.Error("the agent was not unloaded")
	}
	if _, err := os.Stat(f.plistPath()); !os.IsNotExist(err) {
		t.Errorf("plist stayed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.in.shimDir, "docker")); !os.IsNotExist(err) {
		t.Errorf("shims stayed: %v", err)
	}
	if want := docker + " (not a headroom binary)"; !strings.Contains(f.out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, f.out.String())
	}
}

// Install over a --bin that is not headroom's refuses before anything
// changes: the file stays as it was and no agent loads (#274).
func TestInstallRefusesABinThatIsNotHeadroom(t *testing.T) {
	f := newInstallFixture(t)
	docker, data := notHeadroom(t, "docker")
	f.in.bin, f.in.binGiven = docker, true
	if code := f.in.install(context.Background()); code != 1 {
		t.Fatalf("exit %d, want 1: %s", code, f.errb.String())
	}
	if b, err := os.ReadFile(docker); err != nil || !bytes.Equal(b, data) {
		t.Errorf("%s changed: %q %v", docker, b, err)
	}
	if len(f.agent.calls) != 0 {
		t.Errorf("touched launchd: %v", f.agent.calls)
	}
	if _, err := os.Stat(f.plistPath()); !os.IsNotExist(err) {
		t.Errorf("wrote the plist: %v", err)
	}
	if want := "headroom: " + docker + " is not a headroom binary; choose another --bin"; !strings.Contains(f.errb.String(), want) {
		t.Errorf("stderr lacks %q:\n%s", want, f.errb.String())
	}
}

// A --bin under another name is still headroom's: a reinstall from a newer
// build replaces it, and uninstall --bin removes it (#274).
func TestACustomBinNameStaysHeadroomsAcrossAReinstall(t *testing.T) {
	f := newInstallFixture(t)
	dir, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f.in.bin, f.in.binGiven = filepath.Join(dir, "hr"), true
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	newer := filepath.Join(t.TempDir(), "headroom") // a newer build, another file
	if err := os.WriteFile(newer, []byte("#!binary v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.in.exe = newer
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("reinstall: exit %d: %s", code, f.errb.String())
	}
	if b, _ := os.ReadFile(f.in.bin); string(b) != "#!binary v2" {
		t.Fatalf("binary = %q", b)
	}
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
	}
	if _, err := os.Lstat(f.in.bin); !os.IsNotExist(err) {
		t.Errorf("%s stayed: %v", f.in.bin, err)
	}
}

// A config.toml that will not load does not block uninstall: it warns and
// goes on from the default config, as doctor does (#274).
func TestUninstallGoesOnWithABadConfig(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	if err := os.WriteFile(filepath.Join(f.cfg, "config.toml"), []byte("not = [toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	e := Env{Args: []string{"headroom", "uninstall"}, Stdout: &out, Stderr: &errb, Getenv: f.in.getenv}
	in, err := newInstaller(e, "", true)
	if err != nil {
		t.Fatalf("newInstaller: %v", err)
	}
	in.agent = f.agent // never launchd
	if code := in.uninstall(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if _, err := os.Stat(f.plistPath()); !os.IsNotExist(err) {
		t.Errorf("plist stayed: %v", err)
	}
	if !f.agent.unloaded {
		t.Error("the agent was not unloaded")
	}
	if want := filepath.Join(f.cfg, "config.toml"); !strings.Contains(errb.String(), want) || !strings.Contains(errb.String(), "defaults") {
		t.Errorf("no warning about %s using the defaults:\n%s", want, errb.String())
	}
	// The config's own shim_dir and socket, if it set them, are unknown:
	// the warning says their shims and socket may remain.
	for _, want := range []string{"shim_dir", "socket", "may remain"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("warning lacks %q:\n%s", want, errb.String())
		}
	}
}

// A stale or edited plist naming a file that is not headroom's does not
// make it headroom's: a plain uninstall keeps it, and install --bin over it
// refuses (#274).
func TestAPlistDoesNotMakeAFileHeadrooms(t *testing.T) {
	for _, cmd := range []string{"uninstall", "install --bin"} {
		t.Run(cmd, func(t *testing.T) {
			f := newInstallFixture(t)
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("install: exit %d: %s", code, f.errb.String())
			}
			docker, data := notHeadroom(t, "docker")
			plist := launchd.Plist(launchd.Spec{Label: agentLabel, Args: []string{docker, "daemon"}})
			if err := os.WriteFile(f.plistPath(), plist, 0o644); err != nil {
				t.Fatal(err)
			}
			f.out.Reset()
			f.errb.Reset()
			if cmd == "uninstall" {
				if code := f.in.uninstall(context.Background()); code != 0 {
					t.Fatalf("exit %d: %s", code, f.errb.String())
				}
				if want := docker + " (not a headroom binary)"; !strings.Contains(f.out.String(), want) {
					t.Errorf("output lacks %q:\n%s", want, f.out.String())
				}
			} else {
				f.in.bin, f.in.binGiven = docker, true
				if code := f.in.install(context.Background()); code != 1 {
					t.Fatalf("exit %d, want 1: %s", code, f.errb.String())
				}
			}
			if b, err := os.ReadFile(docker); err != nil || !bytes.Equal(b, data) {
				t.Errorf("%s removed or changed: %q %v", docker, b, err)
			}
		})
	}
}

// A directory at --bin is no binary, whatever its name: uninstall keeps it
// and finishes (#274).
func TestUninstallKeepsADirectoryNamedHeadroom(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	dir, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bin := filepath.Join(dir, "headroom")
	if err := os.MkdirAll(filepath.Join(bin, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.in.bin, f.in.binGiven = bin, true
	f.out.Reset()
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if fi, err := os.Stat(bin); err != nil || !fi.IsDir() {
		t.Errorf("%s removed: %v", bin, err)
	}
	if _, err := os.Stat(f.plistPath()); !os.IsNotExist(err) {
		t.Errorf("plist stayed: %v", err)
	}
	if want := bin + " (not a headroom binary)"; !strings.Contains(f.out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, f.out.String())
	}
}

// headroomCopy copies the test binary, which is built from headroom's
// module, to a temp dir under name: a headroom build under any name.
func headroomCopy(t *testing.T, name string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// A headroom build under another name, which no plist names, is known by
// its build info: install --bin replaces it and uninstall --bin removes it
// (#274).
func TestACustomNameCopyIsKnownByItsBuildInfo(t *testing.T) {
	for _, cmd := range []string{"install --bin", "uninstall --bin"} {
		t.Run(cmd, func(t *testing.T) {
			f := newInstallFixture(t)
			f.in.headroomBuild = isHeadroomBuild
			if cmd == "uninstall --bin" {
				if code := f.in.install(context.Background()); code != 0 {
					t.Fatalf("install: exit %d: %s", code, f.errb.String())
				}
			}
			f.in.bin, f.in.binGiven = headroomCopy(t, "hr"), true
			if cmd == "install --bin" {
				if code := f.in.install(context.Background()); code != 0 {
					t.Fatalf("exit %d: %s", code, f.errb.String())
				}
				if b, _ := os.ReadFile(f.in.bin); !bytes.Equal(b, f.exeData) {
					t.Errorf("the copy was not replaced")
				}
				return
			}
			if code := f.in.uninstall(context.Background()); code != 0 {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			if _, err := os.Lstat(f.in.bin); !os.IsNotExist(err) {
				t.Errorf("%s stayed: %v\n%s", f.in.bin, err, f.out.String())
			}
		})
	}
}

// isHeadroomBuild knows headroom's module by the file's build info alone;
// a directory or another program is not one (#274).
func TestIsHeadroomBuild(t *testing.T) {
	if p := headroomCopy(t, "hr"); !isHeadroomBuild(p) {
		t.Errorf("a copy of a headroom build is not one")
	}
	if isHeadroomBuild(filepath.Dir(headroomCopy(t, "x"))) {
		t.Errorf("a directory is a headroom build")
	}
	if script, _ := notHeadroom(t, "headroom"); isHeadroomBuild(script) {
		t.Errorf("a script named headroom is a headroom build")
	}
	if isHeadroomBuild("/bin/ls") {
		t.Errorf("/bin/ls is a headroom build")
	}
}

// A plain install replaces a link at the default path, as before the
// guard: it never judges or touches the link's target, broken or not
// headroom's (#183, #274).
func TestPlainInstallReplacesAnyLinkAtTheDefaultPath(t *testing.T) {
	for _, what := range []string{"broken", "to another file"} {
		t.Run(what, func(t *testing.T) {
			f := newInstallFixture(t)
			target, data := notHeadroom(t, "tool")
			if what == "broken" {
				if err := os.Remove(target); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(f.in.bin), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, f.in.bin); err != nil {
				t.Fatal(err)
			}
			if code := f.in.install(context.Background()); code != 0 {
				t.Fatalf("exit %d: %s", code, f.errb.String())
			}
			if fi, err := os.Lstat(f.in.bin); err != nil || !fi.Mode().IsRegular() {
				t.Errorf("the link was not replaced by a copy: %v %v", fi, err)
			}
			b, err := os.ReadFile(target)
			if what == "broken" && !os.IsNotExist(err) {
				t.Errorf("the broken link's target was created: %q %v", b, err)
			}
			if what != "broken" && (err != nil || !bytes.Equal(b, data)) {
				t.Errorf("the link's target changed: %q %v", b, err)
			}
		})
	}
}

// install --bin elsewhere leaves a file at the default path that is not
// headroom's, whatever its name, with the note (#274).
func TestInstallBinKeepsAFileAtTheDefaultPathThatIsNotHeadroom(t *testing.T) {
	f := newInstallFixture(t)
	old := f.in.bin
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte("#!/bin/sh\nexec my-headroom-wrapper \"$@\"\n")
	if err := os.WriteFile(old, data, 0o755); err != nil {
		t.Fatal(err)
	}
	f.in.bin, f.in.binGiven = filepath.Join(f.home, "opt", "bin", "headroom"), true
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	if b, err := os.ReadFile(old); err != nil || !bytes.Equal(b, data) {
		t.Errorf("%s removed or changed: %q %v", old, b, err)
	}
	if want := old + " is not a copy headroom install made"; !strings.Contains(f.errb.String(), want) {
		t.Errorf("no note %q:\n%s", want, f.errb.String())
	}
}

// A symlink at the lock is not opened: it stays, and so does the file it
// points at (#276).
func TestUninstallLeavesASymlinkedLock(t *testing.T) {
	f := newInstallFixture(t)
	victim := filepath.Join(f.cfg, "victim")
	if err := os.WriteFile(victim, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock := f.in.socket + ".lock"
	if err := os.Symlink(victim, lock); err != nil {
		t.Fatal(err)
	}
	removeLock(lock, f.cfg)
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep me\n" {
		t.Errorf("victim now %q, %v", b, err)
	}
	if _, err := os.Lstat(lock); err != nil {
		t.Errorf("symlinked lock removed: %v", err)
	}
}

// Install names the command that puts the shims first in login shells, and
// the files it would write, but writes none of them (#370).
func TestInstallSuggestsShellSetup(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errb.String())
	}
	out := f.out.String()
	for _, want := range []string{"Login shells", "shell-setup --apply", filepath.Join(f.home, ".zlogin"), filepath.Join(f.home, ".zshrc")} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, name := range []string{".zlogin", ".zshrc"} {
		if _, err := os.Lstat(filepath.Join(f.home, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("install wrote %s: %v", name, err)
		}
	}
}

// Uninstall removes the block from every shell's files, whatever $SHELL
// is, and keeps one it may not change, saying why (#370).
func TestUninstallRemovesTheShellBlocks(t *testing.T) {
	f := newInstallFixture(t)
	if code := f.in.install(context.Background()); code != 0 {
		t.Fatalf("install: exit %d: %s", code, f.errb.String())
	}
	block := shellblock.Block("zsh", f.in.shimDir)
	files := map[string]string{".zshrc": "a=1\n", ".profile": "b=2"}
	for name, content := range files {
		applied, _ := shellblock.Apply(content, block)
		if err := os.WriteFile(filepath.Join(f.home, name), []byte(applied), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(f.home, "real-zlogin")
	if err := os.WriteFile(target, []byte(block), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(f.home, ".zlogin")); err != nil {
		t.Fatal(err)
	}
	f.out.Reset()
	if code := f.in.uninstall(context.Background()); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, f.errb.String())
	}
	for name, content := range files {
		if b, err := os.ReadFile(filepath.Join(f.home, name)); err != nil || string(b) != content {
			t.Errorf("%s: %q, %v; want %q", name, b, err, content)
		}
	}
	if b, _ := os.ReadFile(target); string(b) != block {
		t.Errorf("the link's target changed: %q", b)
	}
	removed, kept, _ := strings.Cut(f.out.String(), "kept:")
	for _, name := range []string{".zshrc", ".profile"} {
		if !strings.Contains(removed, filepath.Join(f.home, name)) {
			t.Errorf("%s not listed as removed:\n%s", name, f.out.String())
		}
	}
	if !strings.Contains(kept, filepath.Join(f.home, ".zlogin")+" (a symlink") {
		t.Errorf(".zlogin not listed as kept:\n%s", f.out.String())
	}
}
