package cli

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/cybagard/cyba-headroom/internal/audit"
	"github.com/cybagard/cyba-headroom/internal/config"
	"github.com/cybagard/cyba-headroom/internal/lease"
	"github.com/cybagard/cyba-headroom/internal/samples"
	"github.com/cybagard/cyba-headroom/internal/view"
)

// runAudit prints the audit log's calls by outcome and what followed each
// deny (#386). It only reads files, so it needs no daemon.
func runAudit(e Env) int {
	now := time.Now
	if e.now != nil {
		now = e.now
	}
	to := now().Truncate(time.Second) // the output's times are exact
	from := to.Add(-14 * 24 * time.Hour)
	for a := e.Args[2:]; len(a) > 0; a = a[2:] {
		if a[0] != "--since" || len(a) < 2 {
			fmt.Fprintln(e.Stderr, "headroom: usage: headroom audit [--since 14d|TIME]")
			return 2
		}
		var err error
		if from, err = sinceTime(a[1], to); err != nil {
			fmt.Fprintf(e.Stderr, "headroom: audit: --since %q: %v\n", a[1], err)
			return 2
		}
	}
	cfg, err := config.Load(e.Getenv)
	if err != nil {
		fmt.Fprintln(e.Stderr, "headroom:", err)
		return 1
	}
	sum := audit.NewSummary(to, lease.TicketTTL(cfg.Policy.DaemonTimeout.Duration))
	st, err := audit.Read(cfg.AuditDir(), from, to, func(r audit.Record) error {
		sum.Add(r)
		return nil
	})
	if err != nil {
		fmt.Fprintln(e.Stderr, "headroom:", err)
		return 1
	}
	period := from.Format(time.RFC3339Nano) + " to " + to.Format(time.RFC3339Nano)
	if st.Records == 0 {
		fmt.Fprintf(e.Stdout, "headroom audit: no records in %s from %s. Is the daemon recording? (`[audit] enabled`, `headroom logs`)\n",
			cfg.AuditDir(), period)
		printAuditStats(e.Stdout, st)
		return 0
	}
	var ss *samples.Stats // nil: not read
	for _, span := range sum.SampleSpans() {
		got, err := samples.Read(cfg.SamplesDir(), span.From, span.To, func(s samples.Sample) error {
			sum.AddSample(s)
			return nil
		})
		if err != nil {
			fmt.Fprintln(e.Stderr, "headroom:", err)
			return 1
		}
		if ss == nil {
			ss = &samples.Stats{}
		}
		ss.Samples += got.Samples
		ss.Skipped += got.Skipped
		ss.Outdated += got.Outdated
		ss.Duplicates += got.Duplicates
		ss.BadFiles += got.BadFiles
	}
	fmt.Fprintf(e.Stdout, "headroom audit: %s\n\n", period)
	printAudit(e.Stdout, sum.Result())
	fmt.Fprintln(e.Stdout)
	printAuditStats(e.Stdout, st)
	if ss != nil {
		fmt.Fprintf(e.Stdout, "Samples: %d read, %d broken lines skipped, %d v1 samples skipped, %d duplicates dropped, %d unreadable files\n",
			ss.Samples, ss.Skipped, ss.Outdated, ss.Duplicates, ss.BadFiles)
	}
	return 0
}

// sinceLayouts are the points in time --since takes besides RFC 3339, all
// local.
var sinceLayouts = []string{"2006-01-02", "2006-01-02T15:04", "2006-01-02T15:04:05"}

// sinceTime is the start of a period that ends at to: a point in time
// before it, or a duration as suggest takes it.
func sinceTime(s string, to time.Time) (time.Time, error) {
	from, err := time.Parse(time.RFC3339, s)
	for _, layout := range sinceLayouts {
		if err == nil {
			break
		}
		from, err = time.ParseInLocation(layout, s, time.Local)
	}
	if err != nil {
		d, err := parseSince(s)
		if errors.Is(err, errNoDuration) {
			err = errors.New("want e.g. 14d, 72h, 2026-12-28 or 2026-12-28T13:49")
		}
		return to.Add(-d), err
	}
	if !from.Before(to) {
		return from, errors.New("is not in the past")
	}
	return from.Local(), nil
}

func printAuditStats(w io.Writer, st audit.Stats) {
	fmt.Fprintf(w, "Audit log: %d records read, %d broken lines skipped, %d duplicates dropped, %d unreadable files\n",
		st.Records, st.Skipped, st.Duplicates, st.BadFiles)
}

func printAudit(w io.Writer, r audit.Result) {
	c := r.Calls
	fmt.Fprintf(w, "Calls: %d\n", c.Allowed+c.Waited+c.Denied+c.GaveUp+c.Ungated+c.StillWaiting)
	row := func(name string, n int, note string) { fmt.Fprintf(w, "  %-28s  %7d%s\n", name, n, note) }
	row("allowed", c.Allowed, "")
	row("waited, then allowed", c.Waited, "")
	row("denied", c.Denied, "")
	row("gave up waiting", c.GaveUp, "")
	row("ungated (the reply was lost)", c.Ungated, "")
	row("still waiting", c.StillWaiting, "")

	if len(r.Reasons) > 0 {
		fmt.Fprintf(w, "\n%-30s  %7s  %7s\n", "Reasons", "DENIED", "GAVE UP")
		for _, rc := range r.Reasons {
			code := view.Clean(rc.Code)
			if code == "" {
				code = "(none)"
			}
			fmt.Fprintf(w, "  %-28s  %7d  %7d\n", code, rc.Denied, rc.GaveUp)
		}
		fmt.Fprintln(w, "A call with several reasons counts under each.")
	}

	v := r.Aftermath
	if v.Classed()+v.TooRecent+v.Manual == 0 {
		fmt.Fprintln(w, "\nNo deny to follow: no call was denied or gave up.")
		return
	}
	fmt.Fprintln(w, "\nAfter a deny or a give-up: what its worktree did in the next 10 minutes")
	row("waited", v.Waited, "")
	row("retried", v.Retried, "")
	row("failed", v.Failed, "")
	row("waited or retried", v.WaitedOrRetried(), fmt.Sprintf(" of %d classed", v.Classed()))
	row("quiet", v.Quiet, "  (none of these: not counted as either)")
	row("too recent to class", v.TooRecent, "")
	row("manual calls, not followed", v.Manual, "")
	if v.Unjudged > 0 {
		fmt.Fprintf(w, "In %d of the %d classed an ungated start could have been missed: their samples have gaps or are missing.\n", v.Unjudged, v.Classed())
	}
}
