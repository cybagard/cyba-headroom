// Package audit records every check the daemon answers to disk as JSONL
// (#35), and reads the records back: what was asked, what was decided and on
// which numbers. SECURITY.md says what a record holds; it never holds the
// call's arguments, environment or target.
package audit

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/cybagard/cyba-headroom/internal/daemon"
	"github.com/cybagard/cyba-headroom/internal/lease"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/samples"
)

// Version is the record schema version. Bump it when a field changes
// meaning; Read skips versions it does not know.
const Version = 1

// The values of Record.Decision.
const (
	Allow = "allow"
	Deny  = "deny"
	// Wait is a deny that queued the call: it carries a ticket (#72).
	Wait = "wait"
)

// ReplyLost is Record.Reply for a decision that never reached the shim: the
// call ran ungated, so it counts as neither an allow nor a deny.
const ReplyLost = "lost"

// Record is one answered check. Each poll of a waiting call is one; they
// share a ticket.
type Record struct {
	V int       `json:"v"`
	T time.Time `json:"t"`

	Decision string `json:"decision"`
	// Worktree is empty for a manual call.
	Worktree     string `json:"worktree,omitempty"`
	IdentifiedBy string `json:"identified_by,omitempty"`

	Kind string `json:"kind"`
	Op   string `json:"op,omitempty"`
	// Command is the call's leading words (lease.Summary), never arguments.
	Command string `json:"command"`

	CostBytes uint64 `json:"cost_bytes"`
	// HeadroomBytes is absent when it was unknown.
	HeadroomBytes *int64            `json:"headroom_bytes,omitempty"`
	LeasedBytes   uint64            `json:"leased_bytes"`
	Reasons       []protocol.Reason `json:"reasons,omitempty"`

	// Wait is set for a call that waits for room (BUDGET_WAIT=1).
	Wait   bool   `json:"wait,omitempty"`
	Ticket string `json:"ticket,omitempty"`
	Lease  string `json:"lease,omitempty"`
	MacOS  bool   `json:"macos,omitempty"`
	// Pressure is the host's, as the daemon last read it.
	Pressure string `json:"pressure,omitempty"`

	// Reply is ReplyLost, or empty for a delivered reply. Released is set
	// only with it: whether the decision's lease was released.
	Reply    string `json:"reply,omitempty"`
	Released *bool  `json:"released,omitempty"`
}

// queue is how many records may wait for the disk.
const queue = 256

// Writer appends records to one JSONL file per local day.
type Writer = samples.DayWriter[daemon.Decided]

// NewWriter returns a writer into dir that keeps retention's worth of days.
func NewWriter(dir string, retention time.Duration, log *slog.Logger) *Writer {
	return samples.NewDayWriter("audit", dir, retention, queue, func(d daemon.Decided) (any, time.Time) {
		return record(d), d.At
	}, log)
}

// record is what is kept of d.
func record(d daemon.Decided) Record {
	r := Record{
		V: Version, T: d.At, Decision: Deny,
		Worktree: d.Decision.Worktree, IdentifiedBy: d.Decision.IdentifiedBy,
		Kind: d.Request.Kind, Op: d.Request.Op, Command: lease.Summary(d.Request.Command),
		CostBytes: d.Decision.CostBytes, HeadroomBytes: d.Decision.HeadroomBytes, LeasedBytes: d.Decision.LeasedBytes,
		Reasons: d.Decision.Reasons,
		Wait:    d.Request.Wait, Ticket: d.Decision.Ticket, Lease: d.Decision.LeaseID, MacOS: d.Request.MacOS,
		Pressure: d.Pressure,
	}
	switch {
	case d.Decision.Allow:
		r.Decision = Allow
	case d.Decision.Ticket != "":
		r.Decision = Wait
	}
	if r.Ticket == "" {
		r.Ticket = d.Request.Ticket
	}
	if d.Lost {
		r.Reply, r.Released = ReplyLost, &d.Released
	}
	return r
}

// Stats counts what a Read saw.
type Stats struct {
	// Records passed to the callback.
	Records int
	// Skipped lines: truncated by a crash, malformed or of an unknown
	// schema version.
	Skipped int
	// Duplicates were lines seen before in the same day: left by a crash
	// mid-gzip, or seen in both files while the daemon gzips a day.
	Duplicates int
	// BadFiles could not be read to the end, such as a corrupt archive.
	BadFiles int
}

// Read calls fn, in file order, for every record in dir whose time is in
// [from, to). A missing dir holds none. Damage is counted in Stats, never
// fatal. An error from fn stops the read and is returned.
func Read(dir string, from, to time.Time, fn func(Record) error) (Stats, error) {
	var st Stats
	var current string
	seen := map[string]bool{}
	ds, err := samples.ReadDays(dir, from, to, func(day string, line []byte) error {
		if day != current {
			current = day
			clear(seen)
		}
		var r Record
		if err := json.Unmarshal(line, &r); err != nil || r.V != Version {
			st.Skipped++
			return nil
		}
		if r.T.Before(from) || !r.T.Before(to) {
			return nil
		}
		// By the whole line: checks answered at once can share a time.
		key := string(bytes.TrimSpace(line))
		if seen[key] {
			st.Duplicates++
			return nil
		}
		seen[key] = true
		st.Records++
		return fn(r)
	})
	st.Skipped += ds.TooLong
	st.BadFiles = ds.BadFiles
	return st, err
}
