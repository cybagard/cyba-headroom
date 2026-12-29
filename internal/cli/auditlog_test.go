package cli

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/audit"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/samples"
)

// auditNow is when the audit tests run the command: local, as day files are.
var auditNow = time.Date(2026, 10, 7, 15, 0, 0, 0, time.Local)

const auditWorktree = "00000000-0000-4000-8000-000000000001::/Users/dev/project-a"

// lines is vs as JSON lines.
func lines[T any](t *testing.T, vs ...T) string {
	t.Helper()
	var b strings.Builder
	for _, v := range vs {
		l, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// put writes dir/sub/name, gzipped if its name says so.
func put(t *testing.T, dir, sub, name, content string) {
	t.Helper()
	b := []byte(content)
	if strings.HasSuffix(name, ".gz") {
		var z bytes.Buffer
		w := gzip.NewWriter(&z)
		_, _ = w.Write(b)
		_ = w.Close()
		b = z.Bytes()
	}
	if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sub, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// decided is a docker run's record, ago before auditNow.
func decided(ago time.Duration, decision, ticket string, codes ...string) audit.Record {
	r := audit.Record{V: audit.Version, T: auditNow.Add(-ago), Decision: decision, Worktree: auditWorktree, Kind: "container", Command: "docker run alpine", Ticket: ticket}
	for _, c := range codes {
		r.Reasons = append(r.Reasons, protocol.Reason{Code: c})
	}
	return r
}

// auditAt runs headroom audit on dir at auditNow.
func auditAt(dir string, args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = Run(Env{Args: append([]string{"headroom", "audit"}, args...), Stdout: &out, Stderr: &errb,
		Getenv: func(k string) string { return map[string]string{"HEADROOM_CONFIG_DIR": dir}[k] },
		now:    func() time.Time { return auditNow }})
	return code, out.String(), errb.String()
}

// The whole output, from a day that is part archive and part plain file with
// a repeated and a truncated line. The queued call's allow is only in the
// plain file, and an ungated container appeared after the second deny.
func TestAuditSummarizesTheLog(t *testing.T) {
	dir, _ := suggestEnv(t)
	wait := decided(3*time.Hour-10*time.Second, audit.Wait, "t1", "headroom")
	put(t, dir, "audit", "2026-10-07.jsonl.gz", lines(t,
		decided(4*time.Hour, audit.Allow, ""),
		decided(3*time.Hour, audit.Deny, "", "headroom", "worktree_cap"),
		wait))
	lost := decided(time.Hour, audit.Allow, "")
	lost.Reply = audit.ReplyLost
	manual := decided(time.Hour, audit.Deny, "", "headroom")
	manual.Worktree = ""
	put(t, dir, "audit", "2026-10-07.jsonl", lines(t,
		wait,
		decided(3*time.Hour-12*time.Second, audit.Allow, "t1"),
		decided(2*time.Hour, audit.Deny, "", "pressure"),
		lost, manual,
		decided(30*time.Minute, audit.Wait, "t2", "headroom"),
		decided(5*time.Minute, audit.Deny, "", "headroom"),
		decided(time.Second, audit.Wait, "t3", "headroom"))+`{"v":1,"t":"20`)
	sample := func(ago time.Duration, ungated ...samples.Ungated) samples.Sample {
		return samples.Sample{V: samples.Version, T: auditNow.Add(-ago), Ungated: ungated}
	}
	put(t, dir, "samples", "2026-10-07.jsonl", lines(t,
		sample(2*time.Hour+5*time.Second),
		sample(2*time.Hour-5*time.Second, samples.Ungated{Name: "db", Kind: "container", Worktree: auditWorktree}))+"broken\n")

	code, out, stderr := auditAt(dir)
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	want := `headroom audit: ` + auditNow.AddDate(0, 0, -14).Format(time.RFC3339) + ` to ` + auditNow.Format(time.RFC3339) + `

Calls: 9
  allowed                             1
  waited, then allowed                1
  denied                              4
  gave up waiting                     1
  ungated (the reply was lost)        1
  still waiting                       1

Reasons                          DENIED  GAVE UP
  headroom                            3        1
  pressure                            1        0
  worktree_cap                        1        0
A call with several reasons counts under each.

After a deny or a give-up: what its worktree did in the next 10 minutes
  waited                              1
  retried                             0
  failed                              1
  waited or retried                   1 of 3 classed
  quiet                               1  (none of these: not counted as either)
  too recent to class                 1
  manual calls, not followed          1
In 2 of the 3 classed an ungated start could have been missed: their samples have gaps or are missing.

Audit log: 10 records read, 1 broken lines skipped, 1 duplicates dropped, 0 unreadable files
Samples: 2 read, 1 broken lines skipped, 0 v1 samples skipped, 0 duplicates dropped, 0 unreadable files
`
	if out != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
}

// A reason code is printed without its control characters, which could clear
// the screen or add a line (#402, rule 5).
func TestAuditCleansReasonCodes(t *testing.T) {
	dir, _ := suggestEnv(t)
	put(t, dir, "audit", "2026-10-07.jsonl", lines(t, decided(time.Hour, audit.Deny, "", "\x1b[2J\x1b]0;t\ax\nCalls: 0")))
	code, out, stderr := auditAt(dir)
	if code != 0 || !strings.Contains(out, "\n  ?[2J?]0;t?x?Calls: 0  ") || strings.ContainsAny(out, "\x1b\a") {
		t.Errorf("exit %d, %s\n%q", code, stderr, out)
	}
}

// Without a deny the samples are not read, so their damage is not reported.
func TestAuditWithoutADenyReadsNoSamples(t *testing.T) {
	dir, _ := suggestEnv(t)
	put(t, dir, "audit", "2026-10-07.jsonl", lines(t, decided(time.Hour, audit.Allow, "")))
	put(t, dir, "samples", "2026-10-07.jsonl", "broken\n")
	code, out, stderr := auditAt(dir)
	if code != 0 || !strings.Contains(out, "No deny to follow") || strings.Contains(out, "Samples:") || strings.Contains(out, "Reasons") || strings.Contains(out, "retried") {
		t.Errorf("exit %d, %s\n%s", code, stderr, out)
	}
}

// No records is said as such, with what was unreadable, not as zeros (#386).
func TestAuditWithNoRecordsSaysSo(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(dir string)
		want  string
	}{
		{"no dir", func(string) {}, "0 unreadable files"},
		{"an empty file", func(dir string) { put(t, dir, "audit", "2026-10-07.jsonl", "") }, "0 unreadable files"},
		{"only older records", func(dir string) {
			put(t, dir, "audit", "2026-09-01.jsonl", lines(t, decided(36*24*time.Hour, audit.Allow, "")))
		}, "0 unreadable files"},
		{"only damage", func(dir string) {
			put(t, dir, "audit", "2026-10-07.jsonl", "broken\n")
			put(t, dir, "audit", "2026-10-06.jsonl.gz", "")
			if err := os.WriteFile(filepath.Join(dir, "audit", "2026-10-06.jsonl.gz"), []byte("not gzip"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "1 broken lines skipped, 0 duplicates dropped, 1 unreadable files"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir, _ := suggestEnv(t)
			tt.setup(dir)
			code, out, _ := auditAt(dir)
			if code != 0 || !strings.Contains(out, "no records in "+filepath.Join(dir, "audit")) || !strings.Contains(out, tt.want) || strings.Contains(out, "Calls") {
				t.Errorf("exit %d:\n%s", code, out)
			}
		})
	}
}

// --since takes suggest's durations and a point in time, local without a
// zone, and the output says the exact period.
func TestAuditSince(t *testing.T) {
	dir, _ := suggestEnv(t)
	// One record every hour of the 4 days up to 14:30.
	var rs []audit.Record
	for i := range 96 {
		rs = append(rs, decided(time.Duration(i)*time.Hour+30*time.Minute, audit.Allow, ""))
	}
	put(t, dir, "audit", "2026-10-07.jsonl", lines(t, rs...))
	utc := func(s string) string { // the local time s as RFC 3339 in UTC
		at, err := time.ParseInLocation("2006-01-02T15:04:05", s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return at.UTC().Format(time.RFC3339)
	}
	for since, want := range map[string]struct {
		from  string
		calls string
	}{
		"2d":                       {"2026-10-05T15:00:00", "48"},
		"72h":                      {"2026-10-04T15:00:00", "72"},
		"2026-10-07":               {"2026-10-07T00:00:00", "15"},
		"2026-10-07T12:30":         {"2026-10-07T12:30:00", "3"},
		"2026-10-07T12:30:01":      {"2026-10-07T12:30:01", "2"},
		utc("2026-10-07T13:30:00"): {"2026-10-07T13:30:00", "2"},
		"2026-10-07T14:59:59.999":  {"", ""},
	} {
		code, out, stderr := auditAt(dir, "--since", since)
		if want.from == "" {
			if code != 0 || !strings.Contains(out, "no records in ") {
				t.Errorf("--since %s: exit %d, %s%s", since, code, stderr, out)
			}
			continue
		}
		from, _ := time.ParseInLocation("2006-01-02T15:04:05", want.from, time.Local)
		if code != 0 || !strings.Contains(out, "audit: "+from.Format(time.RFC3339)+" to "+auditNow.Format(time.RFC3339)+"\n") ||
			!strings.Contains(out, "Calls: "+want.calls+"\n") {
			t.Errorf("--since %s: exit %d, %s want %s calls from %s, got\n%s", since, code, stderr, want.calls, want.from, out)
		}
	}
}

func TestAuditRefusesABadSince(t *testing.T) {
	dir, _ := suggestEnv(t)
	put(t, dir, "audit", "2026-10-07.jsonl", lines(t, decided(time.Hour, audit.Allow, "")))
	for since, want := range map[string]string{
		"":                 "want e.g. 14d, 72h, 2026-12-28 or 2026-12-28T13:49",
		"yesterday":        "want e.g. 14d, 72h, 2026-12-28 or 2026-12-28T13:49",
		"2026-13-01":       "want e.g. 14d, 72h, 2026-12-28 or 2026-12-28T13:49",
		"0d":               "must be positive",
		"-3h":              "must be positive",
		"10001d":           "at most 10000d",
		"2026-10-07T15:00": "is not in the past",
		"2026-10-08":       "is not in the past",
	} {
		code, out, stderr := auditAt(dir, "--since", since)
		if code != 2 || out != "" || !strings.Contains(stderr, want) || !strings.Contains(stderr, "headroom: audit: --since") {
			t.Errorf("--since %q: exit %d, stdout %q, stderr %q; want %q", since, code, out, stderr, want)
		}
	}
	for _, args := range [][]string{{"--since"}, {"--json"}, {"14d"}} {
		if code, _, stderr := auditAt(dir, args...); code != 2 || !strings.Contains(stderr, "usage: headroom audit [--since 14d|TIME]") {
			t.Errorf("%q: exit %d, %q", args, code, stderr)
		}
	}
}

func TestHelpNamesAudit(t *testing.T) {
	if _, out, _ := run(t, nil, "headroom", "help"); !strings.Contains(out, "headroom audit [--since 14d|TIME]") {
		t.Errorf("help:\n%s", out)
	}
}
