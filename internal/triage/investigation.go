package triage

import "time"

const (
	// DefaultSettleWindow is how long after an Incident opens its first
	// investigation starts, unless configured (ADR 0002 D4).
	DefaultSettleWindow = 30 * time.Second
	// MaxReinvestigations is how many times one Incident is re-investigated.
	MaxReinvestigations = 3
)

// Investigation is where an Incident's investigations stand. At most one runs
// and at most one waits: for the settle window, or behind the running one.
type Investigation struct {
	Pending          bool
	Running          bool
	Reinvestigations int // asked for so far, at most MaxReinvestigations
}

// Effect is what a decision does to its Incident's investigations; empty
// when it does nothing.
type Effect string

const (
	First   Effect = "first"   // the first investigation waits for the settle window
	Again   Effect = "again"   // a re-investigation starts, or waits behind the running one
	Feeds   Effect = "feeds"   // an investigation that has not started yet takes the Signal in
	Limited Effect = "limited" // MaxReinvestigations is used up: the ticket gets only a note
)

// reinvestigate asks for a re-investigation of inc after a new Signal or a
// reopen.
func reinvestigate(inc *Incident) Effect {
	v := &inc.Investigation
	switch {
	case v.Pending:
		return Feeds
	case v.Reinvestigations >= MaxReinvestigations:
		return Limited
	}
	v.Pending = true
	v.Reinvestigations++
	return Again
}

// WithoutInvestigation is d, decided over incs, when nothing investigates:
// nothing waits or counts.
func WithoutInvestigation(incs []Incident, d Decision) Decision {
	if d.Effect == "" {
		return d
	}
	d.Effect, d.Incident.Investigation = "", Investigation{}
	for _, inc := range incs {
		if inc.ID == d.Incident.ID {
			d.Incident.Investigation = inc.Investigation
		}
	}
	return d
}

// InvestigationDue reports whether inc's pending investigation starts now: the
// first one the settle window after inc opened, a re-investigation at once,
// and neither while another runs.
func (inc Incident) InvestigationDue(settle time.Duration, now time.Time) bool {
	v := inc.Investigation
	if !v.Pending || v.Running {
		return false
	}
	return v.Reinvestigations > 0 || now.Sub(inc.OpenedAt) >= settle
}

// StartInvestigation is inc once its pending investigation starts.
func StartInvestigation(inc Incident) Incident {
	inc.Investigation.Pending, inc.Investigation.Running = false, true
	return inc
}

// FinishInvestigation is inc once its running investigation ends, however it
// ends.
func FinishInvestigation(inc Incident) Incident {
	inc.Investigation.Running = false
	return inc
}

// InterruptInvestigation is inc once a restart cut its running investigation
// short: it runs again and does not count as a re-investigation. It takes in
// every Signal so far, so a follow-up waiting behind it is no longer needed
// and gives its count back.
func InterruptInvestigation(inc Incident) Incident {
	v := &inc.Investigation
	if v.Pending {
		v.Reinvestigations--
	}
	v.Pending, v.Running = true, false
	return inc
}
