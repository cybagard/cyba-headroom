package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/audit"
)

// auditedDaemon runs a daemon on daemonDir's config plus extra, and returns
// its environment, its log and stop, which ends it.
func auditedDaemon(t *testing.T, extra string) (env map[string]string, log func() string, stop func()) {
	t.Helper()
	dir := daemonDir(t)
	f, err := os.OpenFile(filepath.Join(dir, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(extra); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	env = map[string]string{"HEADROOM_CONFIG_DIR": dir}
	logPath := filepath.Join(dir, "daemon.log")
	log = func() string { b, _ := os.ReadFile(logPath); return string(b) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- Run(Env{Args: []string{"headroom", "daemon", "--log", logPath}, Stdout: &syncBuffer{}, Stderr: &syncBuffer{},
			Getenv: func(k string) string { return env[k] }, Context: ctx})
	}()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if code := <-done; code != 0 {
			t.Errorf("daemon exit %d:\n%s", code, log())
		}
	}
	t.Cleanup(stop)
	waitFor(t, func() bool { return strings.Contains(log(), "daemon started") })
	return env, log, stop
}

// check asks for 1 MB, so that the real host reading allows it on a Mac of
// any size (#392).
func check(t *testing.T, env map[string]string, args ...string) {
	t.Helper()
	if code, _, stderr := run(t, env, append([]string{"headroom", "check", "--cost", "1MB"}, args...)...); code != 0 {
		t.Fatalf("check %q: exit %d: %s", args, code, stderr)
	}
}

// A check through the daemon's socket leaves one line in the audit log; the
// ones just before the daemon stops are written too (#35).
func TestTheDaemonRecordsItsDecisions(t *testing.T) {
	env, log, stop := auditedDaemon(t, "")
	check(t, env, "--worktree", "w1", "--", "docker", "run", "-e", "TOKEN=hunter2", "alpine")
	if code, _, stderr := run(t, env, "headroom", "status", "--json"); code != 0 {
		t.Fatalf("status: %s", stderr)
	}
	check(t, env, "--worktree", "w2", "--kind", "tart", "--", "tart", "run", "vm-a")
	stop()

	var got []audit.Record
	st, err := audit.Read(filepath.Join(env["HEADROOM_CONFIG_DIR"], "audit"), time.Time{}, time.Now().Add(time.Hour), func(r audit.Record) error {
		got = append(got, r)
		return nil
	})
	if err != nil || len(got) != 2 || st != (audit.Stats{Records: 2}) {
		t.Fatalf("read %+v, %+v, %v; want the 2 checks\n%s", got, st, err, log())
	}
	if r := got[0]; r.Decision != audit.Allow || r.Worktree != "w1" || r.IdentifiedBy != "caller" || r.Kind != "container" ||
		r.Command != "docker run" || r.CostBytes == 0 || r.Lease == "" || r.Reply != "" {
		t.Errorf("first record %+v", r)
	}
	if r := got[1]; r.Worktree != "w2" || r.Kind != "tart" || r.Command != "tart run vm-a" {
		t.Errorf("second record %+v", r)
	}
}

func TestAuditDisabledWritesNothing(t *testing.T) {
	env, _, stop := auditedDaemon(t, "[audit]\nenabled = false\n")
	check(t, env, "--worktree", "w1", "--", "docker", "run", "alpine")
	stop()
	if _, err := os.Stat(filepath.Join(env["HEADROOM_CONFIG_DIR"], "audit")); !os.IsNotExist(err) {
		t.Errorf("audit dir made: %v", err)
	}
}

// Checks are answered as before while the audit log cannot be written, and
// the daemon's log says so once (#35).
func TestAnUnwritableAuditDirChangesNoAnswer(t *testing.T) {
	env, log, stop := auditedDaemon(t, "")
	if err := os.WriteFile(filepath.Join(env["HEADROOM_CONFIG_DIR"], "audit"), nil, 0o600); err != nil { // a file in its place
		t.Fatal(err)
	}
	for range 3 {
		check(t, env, "--worktree", "w1", "--", "docker", "run", "alpine")
	}
	stop()
	if n := strings.Count(log(), `msg="audit: `); n != 1 || !strings.Contains(log(), `msg="audit: write failed"`) {
		t.Errorf("%d audit lines, want one warning:\n%s", n, log())
	}
}
