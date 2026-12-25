package audit_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cybagard/cyba-headroom/internal/audit"
	"github.com/cybagard/cyba-headroom/internal/daemon"
	"github.com/cybagard/cyba-headroom/internal/protocol"
)

const (
	worktree = "00000000-0000-4000-8000-000000000001::/Users/dev/project-a"
	gib      = 1 << 30
)

var noon = time.Date(2026, 10, 7, 12, 0, 0, 123456789, time.UTC)

// write records ds in dir and stops the writer, returning its log.
func write(t *testing.T, dir string, ds ...daemon.Decided) string {
	t.Helper()
	var log bytes.Buffer
	w := audit.NewWriter(dir, 90*24*time.Hour, slog.New(slog.NewTextHandler(&log, nil)))
	for _, d := range ds {
		w.Offer(d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.Run(ctx)
	return log.String()
}

// written is the lines of the one plain day file in dir.
func written(t *testing.T, dir string) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(m) != 1 {
		t.Fatalf("day files = %v, want one", m)
	}
	b, err := os.ReadFile(m[0])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func ptr[T any](v T) *T { return &v }

// Each decision is one line with the plan's fields (#35), and none of what
// the request says beyond them.
func TestADecisionIsOneRecord(t *testing.T) {
	// What must never be stored is set on every request.
	request := func(r protocol.CheckRequest) *protocol.CheckRequest {
		r.Target, r.Name, r.Cwd, r.RealCwd = "SECRET-target", "SECRET-name", "/SECRET/cwd", "/SECRET/real"
		r.Ancestors, r.ComposeDir, r.Targets = []int{424242}, "/SECRET/compose", []string{"SECRET-targets"}
		r.Engine = "unix:///SECRET.sock"
		return &r
	}
	for _, tt := range []struct {
		name string
		d    daemon.Decided
		want string
	}{
		{"an allow", daemon.Decided{At: noon, Pressure: "normal",
			Request:  request(protocol.CheckRequest{Kind: "container", Op: "run", Command: "docker run postgres:17", CostBytes: gib}),
			Decision: &protocol.Decision{Allow: true, Worktree: worktree, IdentifiedBy: "cwd", CostBytes: gib, HeadroomBytes: ptr[int64](8 * gib), LeasedBytes: 2 * gib, LeaseID: "l1", Message: "SECRET-message"}},
			`{"v":1,"t":"2026-10-07T12:00:00.123456789Z","decision":"allow","worktree":"` + worktree + `","identified_by":"cwd","kind":"container","op":"run","command":"docker run postgres:17","cost_bytes":1073741824,"headroom_bytes":8589934592,"leased_bytes":2147483648,"lease":"l1","pressure":"normal"}`},
		{"a deny", daemon.Decided{At: noon, Pressure: "warn",
			Request: request(protocol.CheckRequest{Kind: "container", Op: "run", Command: "docker run postgres:17"}),
			Decision: &protocol.Decision{Worktree: worktree, IdentifiedBy: "caller", CostBytes: gib, HeadroomBytes: ptr[int64](-gib), Retry: true, Message: "SECRET-message",
				Holding: []protocol.Held{{Name: "SECRET-held"}}, Reasons: []protocol.Reason{{Code: "headroom", Text: "no room", Retry: true}, {Code: "worktree_cap", Text: "over the cap"}}}},
			`{"v":1,"t":"2026-10-07T12:00:00.123456789Z","decision":"deny","worktree":"` + worktree + `","identified_by":"caller","kind":"container","op":"run","command":"docker run postgres:17","cost_bytes":1073741824,"headroom_bytes":-1073741824,"leased_bytes":0,"reasons":[{"code":"headroom","text":"no room","retry":true},{"code":"worktree_cap","text":"over the cap"}],"pressure":"warn"}`},
		{"a wait's first poll", daemon.Decided{At: noon, Pressure: "normal",
			Request:  request(protocol.CheckRequest{Kind: "tart", Op: "run", Command: "tart run ci-vm", Wait: true, MacOS: true}),
			Decision: &protocol.Decision{Worktree: worktree, IdentifiedBy: "process", CostBytes: 4 * gib, Ticket: "t1", Reasons: []protocol.Reason{{Code: "vm_slots", Text: "both taken", Retry: true}}}},
			`{"v":1,"t":"2026-10-07T12:00:00.123456789Z","decision":"wait","worktree":"` + worktree + `","identified_by":"process","kind":"tart","op":"run","command":"tart run ci-vm","cost_bytes":4294967296,"leased_bytes":0,"reasons":[{"code":"vm_slots","text":"both taken","retry":true}],"wait":true,"ticket":"t1","macos":true,"pressure":"normal"}`},
		{"a wait that ends in an allow keeps its ticket", daemon.Decided{At: noon, Pressure: "normal",
			Request:  request(protocol.CheckRequest{Kind: "container", Op: "run", Command: "docker run alpine", Wait: true, Ticket: "t1"}),
			Decision: &protocol.Decision{Allow: true, Worktree: worktree, IdentifiedBy: "caller", CostBytes: gib, LeaseID: "l2"}},
			`{"v":1,"t":"2026-10-07T12:00:00.123456789Z","decision":"allow","worktree":"` + worktree + `","identified_by":"caller","kind":"container","op":"run","command":"docker run alpine","cost_bytes":1073741824,"leased_bytes":0,"wait":true,"ticket":"t1","lease":"l2","pressure":"normal"}`},
		{"a waiting call denied for good", daemon.Decided{At: noon,
			Request:  request(protocol.CheckRequest{Kind: "container", Command: "docker run alpine", Wait: true, Ticket: "t1"}),
			Decision: &protocol.Decision{Worktree: worktree, IdentifiedBy: "caller", CostBytes: gib}},
			`{"v":1,"t":"2026-10-07T12:00:00.123456789Z","decision":"deny","worktree":"` + worktree + `","identified_by":"caller","kind":"container","command":"docker run alpine","cost_bytes":1073741824,"leased_bytes":0,"wait":true,"ticket":"t1"}`},
		{"a manual call has no worktree", daemon.Decided{At: noon, Pressure: "normal",
			Request:  request(protocol.CheckRequest{Kind: "container", Op: "run", Command: "docker run alpine"}),
			Decision: &protocol.Decision{Allow: true, CostBytes: gib, LeaseID: "l3"}},
			`{"v":1,"t":"2026-10-07T12:00:00.123456789Z","decision":"allow","kind":"container","op":"run","command":"docker run alpine","cost_bytes":1073741824,"leased_bytes":0,"lease":"l3","pressure":"normal"}`},
		{"a lost reply whose lease was released", daemon.Decided{At: noon, Pressure: "normal", Lost: true, Released: true,
			Request:  request(protocol.CheckRequest{Kind: "container", Op: "run", Command: "docker run alpine"}),
			Decision: &protocol.Decision{Allow: true, CostBytes: gib, LeaseID: "l4"}},
			`{"v":1,"t":"2026-10-07T12:00:00.123456789Z","decision":"allow","kind":"container","op":"run","command":"docker run alpine","cost_bytes":1073741824,"leased_bytes":0,"lease":"l4","pressure":"normal","reply":"lost","released":true}`},
		{"a lost reply whose lease stayed", daemon.Decided{At: noon, Pressure: "normal", Lost: true,
			Request:  request(protocol.CheckRequest{Kind: "compose", Op: "up", Command: "docker compose up"}),
			Decision: &protocol.Decision{Allow: true, CostBytes: gib, LeaseID: "l5"}},
			`{"v":1,"t":"2026-10-07T12:00:00.123456789Z","decision":"allow","kind":"compose","op":"up","command":"docker compose up","cost_bytes":1073741824,"leased_bytes":0,"lease":"l5","pressure":"normal","reply":"lost","released":false}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "audit")
			write(t, dir, tt.d)
			got := written(t, dir)
			if len(got) != 1 || got[0] != tt.want {
				t.Errorf("got  %s\nwant %s", strings.Join(got, "\n"), tt.want)
			}
		})
	}
}

// headroom check sends its command as typed, and the shim a summary: either
// way only the leading words are stored, so no argument is.
func TestTheCommandNeverHoldsAnArgument(t *testing.T) {
	for cmd, want := range map[string]string{
		"docker run postgres:17":                               "docker run postgres:17",
		"docker compose up web worker":                         "docker compose up",
		"docker run -e TOKEN=hunter2 alpine":                   "docker run",
		"docker run alpine --password hunter2":                 "docker run alpine",
		"docker run user:pass@registry.example/app":            "docker run",
		"TOKEN=hunter2 docker run alpine":                      "",
		"podman run --env=TOKEN=hunter2 alpine sh -c 'echo x'": "podman run",
		"docker run alpine echo hunter2":                       "docker run alpine",
	} {
		dir := filepath.Join(t.TempDir(), "audit")
		write(t, dir, daemon.Decided{At: noon, Request: &protocol.CheckRequest{Kind: "container", Command: cmd}, Decision: &protocol.Decision{Allow: true}})
		got := written(t, dir)[0]
		if !strings.Contains(got, `"command":"`+want+`"`) || strings.Contains(got, "hunter2") || strings.Contains(got, "pass@") {
			t.Errorf("%q recorded as %s, want command %q", cmd, got, want)
		}
	}
}

// allowAt is an allowed docker run of image at t.
func allowAt(t time.Time, image string) daemon.Decided {
	return daemon.Decided{At: t, Request: &protocol.CheckRequest{Kind: "container", Op: "run", Command: "docker run " + image}, Decision: &protocol.Decision{Allow: true}}
}

// With the disk stalled the queue fills: Offer still returns at once, and
// what did not fit is dropped and counted, in one warning (#35).
func TestAFullQueueDropsAndWarnsOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	var ds []daemon.Decided
	for i := range 300 {
		ds = append(ds, allowAt(noon, fmt.Sprintf("image-%d", i)))
	}
	log := write(t, dir, ds...) // offers them all before the writer runs
	got := written(t, dir)
	if len(got) != 256 || !strings.Contains(got[0], "image-0") || !strings.Contains(got[255], "image-255") {
		t.Errorf("wrote %d records, want the 256 queued first", len(got))
	}
	if strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, `msg="audit: dropped while the writer was busy" total=44`) {
		t.Errorf("log:\n%s", log)
	}
}

func TestAnUnwritableDirWarnsOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	if err := os.WriteFile(dir, nil, 0o600); err != nil { // a file in its place
		t.Fatal(err)
	}
	log := write(t, dir, allowAt(noon, "a"), allowAt(noon, "b"), allowAt(noon, "c"))
	if strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, "audit: write failed") {
		t.Errorf("log:\n%s", log)
	}
}

// names is what dir holds, each with its mode.
func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %o", e.Name(), fi.Mode().Perm()))
	}
	return strings.Join(out, ", ")
}

// A day's file is gzipped once the day is over and deleted once retention
// has passed, though no further check comes: unlike samples, checks can stop
// for days (#35).
func TestAQuietDaemonStillEndsItsDays(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		w := audit.NewWriter(dir, 3*24*time.Hour, slog.New(slog.NewTextHandler(&log, nil)))
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() { w.Run(ctx); close(stopped) }()
		// Before any check there is no dir, and nothing to say about it.
		time.Sleep(25 * time.Hour)
		synctest.Wait()
		if _, err := os.Stat(dir); !os.IsNotExist(err) || log.Len() != 0 {
			t.Errorf("no check yet: stat %v, log %q", err, log.String())
		}
		w.Offer(allowAt(time.Now(), "a"))
		synctest.Wait()
		day := time.Now().Format("2006-01-02")
		if got := names(t, dir); got != day+".jsonl 600" {
			t.Errorf("during the day: %s", got)
		}
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("dir %v, %v; want 0700", fi.Mode(), err)
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if got := names(t, dir); got != day+".jsonl.gz 600" {
			t.Errorf("after the day: %s", got)
		}
		time.Sleep(5 * 24 * time.Hour)
		synctest.Wait()
		if got := names(t, dir); got != "" {
			t.Errorf("after retention: %s", got)
		}
		w.Offer(allowAt(time.Now(), "b"))
		synctest.Wait()
		if got := names(t, dir); got != time.Now().Format("2006-01-02")+".jsonl 600" {
			t.Errorf("a check after quiet days: %s", got)
		}
		cancel()
		<-stopped
		if log.Len() != 0 {
			t.Errorf("logged:\n%s", log.String())
		}
	})
}

// Read finds a day's records in its archive and in its plain file, once
// each, and skips what a crash or a later version left (#35).
func TestReadAcrossArchivesAndPlainFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	now := time.Now()
	yesterday := now.AddDate(0, 0, -1)
	plain := func(at time.Time) string { return filepath.Join(dir, at.Format("2006-01-02")+".jsonl") }
	// Two checks at the same instant are two records.
	write(t, dir, allowAt(yesterday, "a"), allowAt(yesterday, "b"), allowAt(now, "c"))
	if _, err := os.Stat(plain(yesterday) + ".gz"); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	b, err := os.ReadFile(plain(now))
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, "not json\n{\"v\":2,\"t\":\""+now.Format(time.RFC3339)+"\"}\n{\"v\":1,\"t\":\"20"...)
	if err := os.WriteFile(plain(now), b, 0o600); err != nil {
		t.Fatal(err)
	}
	write(t, dir, allowAt(now, "d")) // after the crash: on its own line
	// A crash mid-gzip leaves archived lines in the plain file too.
	dup := lineOf(t, allowAt(yesterday, "b"))
	if err := os.WriteFile(plain(yesterday), dup, 0o600); err != nil {
		t.Fatal(err)
	}

	read := func(from, to time.Time) (string, audit.Stats) {
		var got []string
		st, err := audit.Read(dir, from, to, func(r audit.Record) error {
			got = append(got, strings.TrimPrefix(r.Command, "docker run "))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, " "), st
	}
	if got, st := read(time.Time{}, now.Add(time.Hour)); got != "a b c d" || st != (audit.Stats{Records: 4, Skipped: 3, Duplicates: 1}) {
		t.Errorf("read %q, %+v; want a b c d, 3 skipped, 1 duplicate", got, st)
	}
	// from is in the range, to is not.
	if got, _ := read(yesterday, now); got != "a b" {
		t.Errorf("yesterday read %q, want a b", got)
	}

	stop := errors.New("enough")
	if _, err := audit.Read(dir, time.Time{}, now.Add(time.Hour), func(audit.Record) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("err = %v, want the callback's", err)
	}
	if st, err := audit.Read(filepath.Join(dir, "none"), time.Time{}, now, nil); err != nil || st != (audit.Stats{}) {
		t.Errorf("a missing dir: %+v, %v", st, err)
	}
}

// lineOf is the bytes d's record takes in a day file.
func lineOf(t *testing.T, d daemon.Decided) []byte {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "audit")
	write(t, dir, d)
	return []byte(written(t, dir)[0] + "\n")
}
