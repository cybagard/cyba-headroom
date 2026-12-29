package audit_test

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cybagard/cyba-headroom/internal/audit"
	"github.com/cybagard/cyba-headroom/internal/protocol"
	"github.com/cybagard/cyba-headroom/internal/samples"
)

// The summary's tests write times as an offset from start; the period ends
// an hour after it unless a test says otherwise.
const ticketTTL = 30 * time.Second

var start = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)

// rec is a delivered decision on a docker run in worktree, changed by edit.
func rec(at time.Duration, decision string, edit ...func(*audit.Record)) audit.Record {
	r := audit.Record{V: audit.Version, T: start.Add(at), Decision: decision, Worktree: worktree, Kind: "container", Op: "run", Command: "docker run alpine"}
	for _, f := range edit {
		f(&r)
	}
	return r
}

func ticket(id string) func(*audit.Record) {
	return func(r *audit.Record) { r.Wait, r.Ticket = true, id }
}

func lost(r *audit.Record) { r.Reply = audit.ReplyLost }

func manual(r *audit.Record) { r.Worktree = "" }

func reasons(codes ...string) func(*audit.Record) {
	return func(r *audit.Record) {
		for _, c := range codes {
			r.Reasons = append(r.Reasons, protocol.Reason{Code: c})
		}
	}
}

// summarize is the summary of rs in the hour after start.
func summarize(rs ...audit.Record) *audit.Summary {
	s := audit.NewSummary(start.Add(time.Hour), ticketTTL)
	for _, r := range rs {
		s.Add(r)
	}
	return s
}

// Rule 1: a call counts once, by its last record, however often it polled.
func TestACallCountsOnceByItsLastRecord(t *testing.T) {
	for _, tt := range []struct {
		name string
		rs   []audit.Record
		want audit.Calls
	}{
		{"calls without a ticket are one each", []audit.Record{rec(0, audit.Allow), rec(0, audit.Allow), rec(1, audit.Deny)}, audit.Calls{Allowed: 2, Denied: 1}},
		{"polls, then an allow", []audit.Record{rec(0, audit.Wait, ticket("t1")), rec(2*time.Second, audit.Wait, ticket("t1")), rec(4*time.Second, audit.Allow, ticket("t1"))}, audit.Calls{Waited: 1}},
		{"polls, then a deny", []audit.Record{rec(0, audit.Wait, ticket("t1")), rec(2*time.Second, audit.Deny, ticket("t1"))}, audit.Calls{Denied: 1}},
		{"polls, then nothing", []audit.Record{rec(0, audit.Wait, ticket("t1")), rec(2*time.Second, audit.Wait, ticket("t1"))}, audit.Calls{GaveUp: 1}},
		{"two tickets at once", []audit.Record{rec(0, audit.Wait, ticket("t1")), rec(1, audit.Wait, ticket("t2")), rec(2, audit.Allow, ticket("t2")), rec(3, audit.Wait, ticket("t1"))}, audit.Calls{Waited: 1, GaveUp: 1}},
		{"a lost allow", []audit.Record{rec(0, audit.Allow, lost)}, audit.Calls{Ungated: 1}},
		{"a lost deny", []audit.Record{rec(0, audit.Deny, lost)}, audit.Calls{Ungated: 1}},
		{"a lost reply on a ticket's last record", []audit.Record{rec(0, audit.Wait, ticket("t1")), rec(2, audit.Allow, ticket("t1"), lost)}, audit.Calls{Ungated: 1}},
		{"a lost poll on a ticket's last record", []audit.Record{rec(0, audit.Wait, ticket("t1")), rec(2, audit.Wait, ticket("t1"), lost)}, audit.Calls{Ungated: 1}},
		// Rule 9: the waits were before the period; the ticket still says it queued.
		{"queued before the period", []audit.Record{rec(0, audit.Allow, ticket("t1"))}, audit.Calls{Waited: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := summarize(tt.rs...).Result().Calls; got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Rule 2: a wait younger than the ticket's lifetime at the period's end may
// still be answered.
func TestAYoungWaitIsStillWaiting(t *testing.T) {
	for _, tt := range []struct {
		age  time.Duration
		want audit.Calls
	}{
		{ticketTTL - 1, audit.Calls{StillWaiting: 1}},
		{ticketTTL, audit.Calls{GaveUp: 1}},
	} {
		if got := summarize(rec(time.Hour-tt.age, audit.Wait, ticket("t1"))).Result().Calls; got != tt.want {
			t.Errorf("last asked %s before the end: %+v, want %+v", tt.age, got, tt.want)
		}
	}
}

// Rule 8: a call counts under each of its reason codes, known or not; an
// allowed call's reasons count nowhere, nor do those of a give-up's earlier
// polls.
func TestReasonsCountUnderEachCode(t *testing.T) {
	got := summarize(
		rec(0, audit.Deny, reasons("headroom", "worktree_cap")),
		rec(1, audit.Deny, reasons("headroom", "headroom")),
		rec(2, audit.Deny, reasons("from_a_later_version")),
		rec(3, audit.Deny),
		rec(4, audit.Wait, ticket("t1"), reasons("pressure")),
		rec(5, audit.Wait, ticket("t1"), reasons("headroom")),
		rec(6, audit.Allow, reasons("unknown")),
	).Result().Reasons
	want := []audit.ReasonCount{{"headroom", 2, 1}, {"", 1, 0}, {"from_a_later_version", 1, 0}, {"worktree_cap", 1, 0}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func other(r *audit.Record) {
	r.Worktree = "00000000-0000-4000-8000-000000000002::/Users/dev/project-b"
}

func command(c string) func(*audit.Record) {
	return func(r *audit.Record) { r.Command = c }
}

func tart(r *audit.Record) { r.Kind, r.Command = "tart", "tart run ci-vm" }

// sample is a sample with the named ungated containers in worktree.
func sample(at time.Duration, names ...string) samples.Sample {
	s := samples.Sample{V: samples.Version, T: start.Add(at)}
	for _, n := range names {
		s.Ungated = append(s.Ungated, samples.Ungated{Name: n, Kind: "container", Worktree: worktree})
	}
	return s
}

// fullySampled is ss and empty samples, no more than a minute apart, up to a
// minute after the 10 minutes of a deny at 0: with one of ss just before such
// a deny, it is fully sampled.
func fullySampled(ss ...samples.Sample) []samples.Sample {
	for at := 30 * sec; at < 11*minute; at += minute {
		ss = append(ss, sample(at))
	}
	return ss
}

// queued is a call that asks at at, waits 2 s and is then answered with last.
func queued(at time.Duration, id, last string) []audit.Record {
	return []audit.Record{rec(at, audit.Wait, ticket(id)), rec(at+2*time.Second, last, ticket(id))}
}

const (
	sec    = time.Second
	minute = time.Minute
)

// Rules 3 and 4: what counts as a deny event, and its one class.
func TestEachDenyEventGetsOneClass(t *testing.T) {
	deny := rec(0, audit.Deny)
	quietSamples := fullySampled(sample(-5*sec), sample(5*sec))
	for _, tt := range []struct {
		name string
		rs   []audit.Record
		ss   []samples.Sample
		want audit.Aftermath
	}{
		{"nothing after it", []audit.Record{deny}, quietSamples, audit.Aftermath{Quiet: 1}},
		{"no deny", []audit.Record{rec(0, audit.Allow)}, nil, audit.Aftermath{}},
		{"a manual deny and a manual give-up", []audit.Record{rec(0, audit.Deny, manual), rec(1, audit.Wait, manual, ticket("t1"))}, nil, audit.Aftermath{Manual: 2}},
		{"a lost deny is no event", []audit.Record{rec(0, audit.Deny, lost)}, nil, audit.Aftermath{}},

		// 4.1
		{"the next call queued and was allowed", append(queued(10*sec, "t1", audit.Allow), deny), quietSamples, audit.Aftermath{Waited: 1}},
		{"two denies, then a queued call", append([]audit.Record{deny, rec(5*sec, audit.Deny)}, queued(10*sec, "t1", audit.Allow)...),
			fullySampled(sample(-5*sec), sample(3*sec), sample(20*sec)), audit.Aftermath{Waited: 1, Retried: 1}},
		{"a give-up, then a queued call", append(queued(0, "t1", audit.Wait), queued(10*sec, "t2", audit.Allow)...), quietSamples, audit.Aftermath{Waited: 1}},
		{"a call of another command comes between", append([]audit.Record{deny, rec(5*sec, audit.Allow, command("docker run postgres:17"))}, queued(10*sec, "t1", audit.Allow)...), quietSamples, audit.Aftermath{Waited: 1}},
		{"waited, though an ungated container appeared", append([]audit.Record{deny}, queued(10*sec, "t1", audit.Allow)...),
			fullySampled(sample(-5*sec), sample(5*sec, "db")), audit.Aftermath{Waited: 1}},
		{"queued, and allowed after the 10 minutes", append([]audit.Record{deny}, queued(10*minute-sec, "t1", audit.Allow)...), quietSamples, audit.Aftermath{Quiet: 1}},
		{"queued, and its allow was lost", []audit.Record{deny, rec(5*sec, audit.Wait, ticket("t1")), rec(7*sec, audit.Allow, ticket("t1"), lost)}, quietSamples, audit.Aftermath{Quiet: 1}},

		// 4.2
		{"an ungated container, then an allow", []audit.Record{deny, rec(20*sec, audit.Allow)},
			fullySampled(sample(-5*sec), sample(5*sec, "db")), audit.Aftermath{Failed: 1}},

		// 4.3
		{"a later allow of the same kind", []audit.Record{deny, rec(10*minute, audit.Allow, command("docker run postgres:17"))}, quietSamples, audit.Aftermath{Retried: 1}},
		{"an allow after the 10 minutes", []audit.Record{deny, rec(10*minute+1, audit.Allow)}, quietSamples, audit.Aftermath{Quiet: 1}},
		{"an allow of another kind", []audit.Record{deny, rec(5*sec, audit.Allow, tart)}, quietSamples, audit.Aftermath{Quiet: 1}},
		{"an allow in another worktree", []audit.Record{deny, rec(5*sec, audit.Allow, other)}, quietSamples, audit.Aftermath{Quiet: 1}},
		{"an allow before it", []audit.Record{rec(-5*sec, audit.Allow), deny}, quietSamples, audit.Aftermath{Quiet: 1}},
		{"a lost allow", []audit.Record{deny, rec(5*sec, audit.Allow, lost)}, quietSamples, audit.Aftermath{Quiet: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := aftermath(tt.rs, tt.ss); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func aftermath(rs []audit.Record, ss []samples.Sample) audit.Aftermath {
	s := summarize(rs...)
	s.SampleSpans()
	for _, sm := range ss {
		s.AddSample(sm)
	}
	return s.Result().Aftermath
}

// Rule 4.4: three further denies of the command with no allow fail the first
// deny; the later ones have fewer behind them.
func TestThreeFurtherDeniesFail(t *testing.T) {
	ss := fullySampled(sample(-5*sec), sample(5*sec), sample(15*sec), sample(25*sec), sample(35*sec))
	denies := []audit.Record{rec(0, audit.Deny), rec(10*sec, audit.Deny), rec(20*sec, audit.Deny)}
	if got, want := aftermath(denies, ss), (audit.Aftermath{Quiet: 3}); got != want {
		t.Errorf("two further: got %+v, want %+v", got, want)
	}
	if got, want := aftermath(append(denies, rec(30*sec, audit.Deny, command("docker run postgres:17"))), ss), (audit.Aftermath{Quiet: 4}); got != want {
		t.Errorf("a third of another command: got %+v, want %+v", got, want)
	}
	four := slices.Concat(denies, []audit.Record{rec(30*sec, audit.Deny)})
	if got, want := aftermath(four, ss), (audit.Aftermath{Failed: 1, Quiet: 3}); got != want {
		t.Errorf("three further: got %+v, want %+v", got, want)
	}
	if got, want := aftermath(append(four, rec(40*sec, audit.Allow)), ss), (audit.Aftermath{Retried: 4}); got != want {
		t.Errorf("three further, then an allow: got %+v, want %+v", got, want)
	}
}

// Retried needs a call that first asked after the event: one that was already
// queued then is no answer to it (#402, rule 1).
func TestACallQueuedBeforeTheDenyIsNoRetry(t *testing.T) {
	quietSamples := fullySampled(sample(-5*sec), sample(5*sec))
	otherCommand := command("docker run postgres:17")
	for _, tt := range []struct {
		name string
		rs   []audit.Record
		want audit.Aftermath
	}{
		{"the same command", []audit.Record{rec(-10*sec, audit.Wait, ticket("t1")), rec(0, audit.Deny), rec(5*sec, audit.Allow, ticket("t1"))}, audit.Aftermath{Quiet: 1}},
		{"another command", []audit.Record{rec(-10*sec, audit.Wait, ticket("t1"), otherCommand), rec(0, audit.Deny), rec(5*sec, audit.Allow, ticket("t1"), otherCommand)}, audit.Aftermath{Quiet: 1}},
		{"another command, queued after it", []audit.Record{rec(0, audit.Deny), rec(1, audit.Wait, ticket("t1"), otherCommand), rec(5*sec, audit.Allow, ticket("t1"), otherCommand)}, audit.Aftermath{Retried: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := aftermath(tt.rs, quietSamples); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Rule 5: appeared means in a sample of the 10 minutes and not in the last
// one before the event; without a sample just before it nobody can tell.
func TestWhatAppearedAfterADeny(t *testing.T) {
	deny := []audit.Record{rec(0, audit.Deny)}
	ungated := func(at time.Duration, u samples.Ungated) samples.Sample {
		s := sample(at)
		s.Ungated = []samples.Ungated{u}
		return s
	}
	for _, tt := range []struct {
		name string
		ss   []samples.Sample
		want audit.Aftermath
	}{
		{"it appeared", fullySampled(sample(-5*sec), sample(5*sec), sample(10*minute, "db")), audit.Aftermath{Failed: 1}},
		{"it was there before", fullySampled(sample(-10*sec), sample(-5*sec, "db"), sample(5*sec, "db")), audit.Aftermath{Quiet: 1}},
		{"it was gone before", fullySampled(sample(-10*sec, "db"), sample(-5*sec), sample(5*sec, "db")), audit.Aftermath{Failed: 1}},
		{"another was there before", fullySampled(sample(-5*sec, "db"), sample(5*sec, "db", "web")), audit.Aftermath{Failed: 1}},
		{"the same name, another kind", fullySampled(sample(-5*sec, "db"), ungated(5*sec, samples.Ungated{Name: "db", Kind: "tart", Worktree: worktree})), audit.Aftermath{Failed: 1}},
		{"in another worktree", fullySampled(sample(-5*sec), ungated(5*sec, samples.Ungated{Name: "db", Kind: "container", Worktree: "w2"})), audit.Aftermath{Quiet: 1}},
		{"in no worktree", fullySampled(sample(-5*sec), ungated(5*sec, samples.Ungated{Name: "db", Kind: "container"})), audit.Aftermath{Quiet: 1}},
		{"after the 10 minutes", fullySampled(sample(-5*sec), sample(5*sec), sample(10*minute+1, "db")), audit.Aftermath{Quiet: 1}},
		{"no samples", nil, audit.Aftermath{Quiet: 1, Unjudged: 1}},
		{"none in the minute before", fullySampled(sample(-minute-1), sample(5*sec, "db")), audit.Aftermath{Quiet: 1, Unjudged: 1}},
		{"one a minute before", fullySampled(sample(-minute), sample(5*sec, "db")), audit.Aftermath{Failed: 1}},
		{"none after", []samples.Sample{sample(-5 * sec), sample(10*minute+1, "db")}, audit.Aftermath{Quiet: 1, Unjudged: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := aftermath(deny, tt.ss); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// An event is fully sampled with a sample in the minute before it and no gap
// of more than a minute from there to the end of its 10 minutes; in one that
// is not, a start the samples show still counts (#402, rule 2).
func TestAGapInTheSamplesCanHideAStart(t *testing.T) {
	// every is a sample each minute, from from to to.
	every := func(from, to time.Duration) (ss []samples.Sample) {
		for at := from; at <= to; at += minute {
			ss = append(ss, sample(at))
		}
		return ss
	}
	const end = 10 * minute
	quiet, missed := audit.Aftermath{Quiet: 1}, audit.Aftermath{Quiet: 1, Unjudged: 1}
	allow := rec(20*sec, audit.Allow)
	for _, tt := range []struct {
		name string
		rs   []audit.Record
		ss   []samples.Sample
		want audit.Aftermath
	}{
		{"one a minute", nil, every(-minute, end), quiet},
		{"the last a minute before the end", nil, every(-minute, end-minute), quiet},
		{"the last more than a minute before the end", nil, every(-1, end-minute-1), missed},
		{"only one, just after it", nil, []samples.Sample{sample(-5 * sec), sample(sec)}, missed},
		{"none after it", nil, []samples.Sample{sample(-5 * sec)}, missed},
		{"a gap from the last before it", nil, append(every(30*sec+1, end), sample(-30*sec)), missed},
		{"a gap in the middle", nil, append(every(-30*sec, 4*minute), every(4*minute+30*sec+1, end)...), missed},
		{"the later ones first", nil, append(every(30*sec, end), sample(-30*sec)), quiet},
		{"a gap, and a retry", []audit.Record{allow}, []samples.Sample{sample(-5 * sec), sample(5 * sec)}, audit.Aftermath{Retried: 1, Unjudged: 1}},
		{"a gap, and a start seen", []audit.Record{allow}, []samples.Sample{sample(-5 * sec), sample(5*sec, "db")}, audit.Aftermath{Failed: 1}},
		{"a start seen after a gap", nil, []samples.Sample{sample(-5 * sec), sample(9*minute, "db")}, audit.Aftermath{Failed: 1}},
		{"a gap and a start seen, but it waited", queued(10*sec, "t1", audit.Allow), []samples.Sample{sample(-5 * sec), sample(5*sec, "db")}, audit.Aftermath{Waited: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := aftermath(append([]audit.Record{rec(0, audit.Deny)}, tt.rs...), tt.ss); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// staleIn is sm with the latest reads of sources failed: it lists what their
// last good ones did.
func staleIn(sm samples.Sample, sources ...string) samples.Sample {
	sm.Stale = map[string]bool{}
	for _, n := range sources {
		sm.Stale[n] = true
	}
	return sm
}

// A sample with docker, podman or tart stale is ignored: nobody looked at the
// containers and VMs then (#402, amended rule 2).
func TestAStaleSampleIsIgnored(t *testing.T) {
	// every5s is a sample every 5 s, from from to to, with sources stale.
	every5s := func(from, to time.Duration, sources ...string) (ss []samples.Sample) {
		for at := from; at <= to; at += 5 * sec {
			ss = append(ss, staleIn(sample(at), sources...))
		}
		return ss
	}
	const end = 695 * sec
	type tcase struct {
		name string
		ss   []samples.Sample
		want audit.Aftermath
	}
	tests := []tcase{
		{"db started while docker was stale for more than a minute before the deny",
			slices.Concat(every5s(-2*minute, -95*sec), every5s(-90*sec, 0, "docker"), []samples.Sample{sample(5*sec, "db")}, every5s(10*sec, end)),
			audit.Aftermath{Retried: 1, Unjudged: 1}},
		{"the last fresh one is before a stale one",
			fullySampled(sample(-30*sec, "db"), staleIn(sample(-5*sec), "docker"), sample(5*sec, "db")), audit.Aftermath{Retried: 1}},
		{"the same, the stale one first",
			fullySampled(staleIn(sample(-5*sec), "docker"), sample(-30*sec, "db"), sample(5*sec, "db")), audit.Aftermath{Retried: 1}},
		{"what a stale one after it lists",
			fullySampled(sample(-5*sec), staleIn(sample(5*sec, "db"), "docker")), audit.Aftermath{Retried: 1}},
		{"stale for less than a minute after it",
			slices.Concat(every5s(-30*sec, 0), every5s(5*sec, 55*sec, "docker"), every5s(minute, end)), audit.Aftermath{Retried: 1}},
		// The known limit of docs/04-metrics.md.
		{"db started in a short stale stretch before the deny",
			slices.Concat(every5s(-minute, -30*sec), every5s(-25*sec, 0, "docker"), []samples.Sample{sample(5*sec, "db")}, every5s(10*sec, end)),
			audit.Aftermath{Failed: 1}},
	}
	for _, src := range []string{"docker", "podman", "tart"} {
		tests = append(tests,
			tcase{src + " stale from just after the deny", append(every5s(-30*sec, 0), every5s(5*sec, end, src)...), audit.Aftermath{Retried: 1, Unjudged: 1}},
			tcase{src + " stale up to the deny", append(every5s(-30*sec, 0, src), every5s(5*sec, end)...), audit.Aftermath{Retried: 1, Unjudged: 1}})
	}
	for _, src := range []string{"orca", "lmstudio"} {
		tests = append(tests,
			tcase{src + " stale alone", every5s(-30*sec, end, src), audit.Aftermath{Retried: 1}},
			tcase{src + " stale alone, and db appeared", append(every5s(-30*sec, end, src), staleIn(sample(sec, "db"), src)), audit.Aftermath{Failed: 1}})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := aftermath([]audit.Record{rec(0, audit.Deny), rec(20*sec, audit.Allow)}, tt.ss); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// One listed without a worktree in the last sample before the event was
// already there, and only its worktree was found late (#402, rule 3).
func TestAContainerAttributedLateDidNotAppear(t *testing.T) {
	unattributed := func(at time.Duration, name, kind string) samples.Sample {
		return samples.Sample{V: samples.Version, T: start.Add(at), Ungated: []samples.Ungated{{Name: name, Kind: kind}}}
	}
	for _, tt := range []struct {
		name string
		ss   []samples.Sample
		want audit.Aftermath
	}{
		{"its worktree is found after it", fullySampled(unattributed(-5*sec, "db", "container"), unattributed(5*sec, "db", "container"), sample(10*sec, "db")), audit.Aftermath{Retried: 1}},
		{"its worktree is lost for a moment", fullySampled(sample(-10*sec, "db"), unattributed(-5*sec, "db", "container"), sample(5*sec, "db")), audit.Aftermath{Retried: 1}},
		{"another name", fullySampled(unattributed(-5*sec, "web", "container"), sample(5*sec, "db")), audit.Aftermath{Failed: 1}},
		{"another kind", fullySampled(unattributed(-5*sec, "db", "tart"), sample(5*sec, "db")), audit.Aftermath{Failed: 1}},
		{"gone in the last sample before it", fullySampled(unattributed(-10*sec, "db", "container"), sample(-5*sec), sample(5*sec, "db")), audit.Aftermath{Failed: 1}},
		{"first listed after it", fullySampled(sample(-5*sec), unattributed(5*sec, "db", "container"), sample(10*sec, "db")), audit.Aftermath{Failed: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := aftermath([]audit.Record{rec(0, audit.Deny), rec(20*sec, audit.Allow)}, tt.ss); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Rule 6: an event is classed only once its 10 minutes have passed.
func TestARecentEventHasNoClass(t *testing.T) {
	recent := []audit.Record{rec(50*minute+1, audit.Deny), rec(51*minute, audit.Allow)}
	if got, want := aftermath(recent, nil), (audit.Aftermath{TooRecent: 1}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got, want := aftermath([]audit.Record{rec(50*minute, audit.Deny)}, nil), (audit.Aftermath{Quiet: 1, Unjudged: 1}); got != want {
		t.Errorf("just passed: got %+v, want %+v", got, want)
	}
}

// Rule 7: waited and retried count together, of the classed events; quiet
// is classed but never among them.
func TestWaitedOrRetriedLeavesQuietOut(t *testing.T) {
	r := audit.Aftermath{Waited: 1, Retried: 2, Failed: 4, Quiet: 8, TooRecent: 16, Unjudged: 5, Manual: 32}
	if r.WaitedOrRetried() != 3 || r.Classed() != 15 {
		t.Errorf("waited or retried %d of %d, want 3 of 15", r.WaitedOrRetried(), r.Classed())
	}
}

// The samples are asked for only around classed events, and near events
// share a span, so no day's file is read twice.
func TestSampleSpans(t *testing.T) {
	day := 24 * time.Hour
	s := audit.NewSummary(start.Add(20*day), ticketTTL)
	for _, r := range []audit.Record{
		rec(-day, audit.Allow), rec(6*day, audit.Deny), rec(0, audit.Deny), rec(2*day, audit.Deny),
		rec(10*day, audit.Deny, manual), rec(20*day-minute, audit.Deny),
	} {
		s.Add(r)
	}
	at := start.Add
	want := []audit.Span{{From: at(-minute), To: at(2*day + 10*minute + 1)}, {From: at(6*day - minute), To: at(6*day + 10*minute + 1)}}
	if got := s.SampleSpans(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := summarize(rec(0, audit.Allow)).SampleSpans(); len(got) != 0 {
		t.Errorf("no deny: %v, want none", got)
	}
}
