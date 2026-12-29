package audit

import (
	"slices"
	"time"

	"github.com/cybagard/cyba-headroom/internal/samples"
)

// followed is how long after a deny event its worktree is followed, and
// before how recent the last sample before it must be, to tell what appeared
// since. docs/04-metrics.md, "Metrics from the audit log", has the rules.
const (
	followed = 10 * time.Minute
	before   = time.Minute
)

// Aftermath counts deny events by what followed them. A deny event is a
// delivered deny, or a ticket that gave up, at its last record. Each classed
// one is in one of Waited, Retried, Failed and Quiet.
type Aftermath struct {
	Waited, Retried, Failed, Quiet int
	// TooRecent events have no class: their 10 minutes had not passed by the
	// period's end.
	TooRecent int
	// Unjudged events are classed without the samples, which lack one just
	// before the event or one after it.
	Unjudged int
	// Manual denies and give-ups are no events: without a worktree there is
	// nothing to follow.
	Manual int
}

// Classed is how many events have a class.
func (r Aftermath) Classed() int { return r.Waited + r.Retried + r.Failed + r.Quiet }

// WaitedOrRetried is how many events came back to the gate and got an allow.
// It leaves Quiet out: nobody can tell what those did.
func (r Aftermath) WaitedOrRetried() int { return r.Waited + r.Retried }

// Span is a stretch of time, From in it and To not.
type Span struct{ From, To time.Time }

// event is a deny event old enough to be classed, and what the samples show
// around it.
type event struct {
	*call
	// base is the time of the last sample before the event, and had the
	// worktree's ungated ones in it.
	base time.Time
	had  []samples.Ungated
	// sampled is set by a sample after the event; seen are the worktree's
	// ungated ones in those.
	sampled bool
	seen    map[samples.Ungated]bool
}

func (e *event) at() time.Time { return e.last.T }

// follows reports whether t is in the event's 10 minutes.
func (e *event) follows(t time.Time) bool {
	return t.After(e.at()) && !t.After(e.at().Add(followed))
}

// SampleSpans finds the deny events, and returns the times whose samples
// AddSample needs to class them: none without events. Call it after the last
// Add. Spans are far enough apart that no day's file holds samples of two.
func (s *Summary) SampleSpans() []Span {
	s.events, s.aftermath = nil, Aftermath{}
	for _, c := range s.calls {
		if o := s.outcome(c); o != denied && o != gaveUp {
			continue
		}
		switch {
		case c.last.Worktree == "":
			s.aftermath.Manual++
		case c.last.T.Add(followed).After(s.end):
			s.aftermath.TooRecent++
		default:
			s.events = append(s.events, &event{call: c, seen: map[samples.Ungated]bool{}})
		}
	}
	slices.SortFunc(s.events, func(a, b *event) int { return a.at().Compare(b.at()) })
	var spans []Span
	for _, e := range s.events {
		from, to := e.at().Add(-before), e.at().Add(followed+1)
		// samples.Read opens the files of a day or two around its range.
		if n := len(spans); n > 0 && from.Sub(spans[n-1].To) < 3*24*time.Hour {
			spans[n-1].To = to
			continue
		}
		spans = append(spans, Span{from, to})
	}
	return spans
}

// AddSample adds a sample of one of SampleSpans, in any order.
func (s *Summary) AddSample(sm samples.Sample) {
	for _, e := range s.events {
		after := e.follows(sm.T)
		if !after && (sm.T.After(e.at()) || sm.T.Before(e.at().Add(-before)) || sm.T.Before(e.base)) {
			continue
		}
		if after {
			e.sampled = true
		} else {
			e.base, e.had = sm.T, nil
		}
		for _, u := range sm.Ungated {
			switch {
			case u.Worktree != e.last.Worktree:
			case after:
				e.seen[u] = true
			default:
				e.had = append(e.had, u)
			}
		}
	}
}

// judged reports whether the samples can tell what appeared after e.
func (e *event) judged() bool { return !e.base.IsZero() && e.sampled }

// appeared reports whether an ungated container or VM did.
func (e *event) appeared() bool {
	if !e.judged() {
		return false
	}
	for u := range e.seen {
		if !slices.Contains(e.had, u) {
			return true
		}
	}
	return false
}

// class counts e in r, by the first class that applies.
func (s *Summary) class(e *event, r *Aftermath) {
	var next *call // of the same command
	retried, denies := false, 0
	for _, c := range s.calls {
		if c.last.Worktree != e.last.Worktree {
			continue
		}
		o, same := s.outcome(c), c.last.Command == e.last.Command
		if same && c.first.After(e.at()) && (next == nil || c.first.Before(next.first)) {
			next = c
		}
		if !e.follows(c.last.T) {
			continue
		}
		if (o == allowed || o == waited) && c.last.Kind == e.last.Kind {
			retried = true
		}
		if o == denied && same {
			denies++
		}
	}
	if !e.judged() {
		r.Unjudged++
	}
	switch {
	case next != nil && s.outcome(next) == waited && e.follows(next.last.T):
		r.Waited++
	case e.appeared():
		r.Failed++
	case retried:
		r.Retried++
	case denies >= 3:
		r.Failed++
	default:
		r.Quiet++
	}
}
