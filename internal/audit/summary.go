package audit

import (
	"cmp"
	"slices"
	"time"
)

// Calls counts calls by outcome. A call is one record without a ticket, or
// all records with one ticket, however many polls it made; its outcome is
// its last record's.
type Calls struct {
	Allowed int
	// Waited calls queued and were then allowed.
	Waited int
	Denied int
	// GaveUp calls queued and asked no more.
	GaveUp int
	// Ungated calls ran without the decision: its reply was lost.
	Ungated int
	// StillWaiting calls last asked so shortly before the period's end that
	// their ticket was still good.
	StillWaiting int
}

// ReasonCount is how many calls were denied, and gave up, with a reason
// code; "" stands for no reason at all.
type ReasonCount struct {
	Code           string
	Denied, GaveUp int
}

// Result is what a Summary found.
type Result struct {
	Calls Calls
	// Reasons are the denied and given up calls' codes, the most frequent
	// first. A call counts once under each of its codes.
	Reasons   []ReasonCount
	Aftermath Aftermath
}

// Summary folds a period's records into calls (#386). It does no I/O and
// reads no clock.
type Summary struct {
	end       time.Time
	ticketTTL time.Duration
	calls     []*call
	tickets   map[string]*call

	// Set by SampleSpans.
	events    []*event
	aftermath Aftermath // without the classes
}

// call is one call: when it first asked, and its last record.
type call struct {
	first time.Time
	last  Record
}

// NewSummary returns a summary of a period that ends at end; ticketTTL is
// how long a ticket lasts without an ask (lease.TicketTTL).
func NewSummary(end time.Time, ticketTTL time.Duration) *Summary {
	return &Summary{end: end, ticketTTL: ticketTTL, tickets: map[string]*call{}}
}

// Add adds one of the period's records, in Read's order.
func (s *Summary) Add(r Record) {
	if c := s.tickets[r.Ticket]; r.Ticket != "" && c != nil {
		c.last = r
		return
	}
	c := &call{first: r.T, last: r}
	s.calls = append(s.calls, c)
	if r.Ticket != "" {
		s.tickets[r.Ticket] = c
	}
}

type outcome int

const (
	allowed outcome = iota
	waited
	denied
	gaveUp
	ungated
	stillWaiting
)

func (s *Summary) outcome(c *call) outcome {
	switch {
	case c.last.Reply == ReplyLost:
		return ungated
	case c.last.Decision == Allow && c.last.Ticket != "":
		return waited // only a queued call has a ticket
	case c.last.Decision == Allow:
		return allowed
	case c.last.Decision == Deny:
		return denied
	case s.end.Sub(c.last.T) < s.ticketTTL:
		return stillWaiting
	}
	return gaveUp
}

// Result is the summary of what was added. Call it after SampleSpans, and
// AddSample with the samples it asked for.
func (s *Summary) Result() Result {
	res := Result{Aftermath: s.aftermath}
	for _, e := range s.events {
		s.class(e, &res.Aftermath)
	}
	reasons := map[string]*ReasonCount{}
	for _, c := range s.calls {
		switch s.outcome(c) {
		case allowed:
			res.Calls.Allowed++
		case waited:
			res.Calls.Waited++
		case ungated:
			res.Calls.Ungated++
		case stillWaiting:
			res.Calls.StillWaiting++
		case denied:
			res.Calls.Denied++
			for _, rc := range counts(reasons, c) {
				rc.Denied++
			}
		case gaveUp:
			res.Calls.GaveUp++
			for _, rc := range counts(reasons, c) {
				rc.GaveUp++
			}
		}
	}
	for _, rc := range reasons {
		res.Reasons = append(res.Reasons, *rc)
	}
	slices.SortFunc(res.Reasons, func(a, b ReasonCount) int {
		return cmp.Or(cmp.Compare(b.Denied+b.GaveUp, a.Denied+a.GaveUp), cmp.Compare(a.Code, b.Code))
	})
	return res
}

// counts is the count in reasons of each code c's last record has.
func counts(reasons map[string]*ReasonCount, c *call) []*ReasonCount {
	codes := []string{""}
	if len(c.last.Reasons) > 0 {
		codes = codes[:0]
		for _, r := range c.last.Reasons {
			if !slices.Contains(codes, r.Code) {
				codes = append(codes, r.Code)
			}
		}
	}
	var out []*ReasonCount
	for _, code := range codes {
		if reasons[code] == nil {
			reasons[code] = &ReasonCount{Code: code}
		}
		out = append(out, reasons[code])
	}
	return out
}
