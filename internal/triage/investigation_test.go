package triage

import (
	"testing"
	"time"

	"github.com/itsankoff/incident-copilot/internal/signal"
)

const settle = 30 * time.Second

// player plays Signals through Triage on a fake clock and starts whatever
// investigation is due, as the Control plane does.
type player struct {
	world
	started []int // the re-investigation number of each investigation started
}

// at plays s, if it has a key, at t0+at, and starts what is due then.
func (p *player) at(at time.Duration, s signal.Signal) Decision {
	p.t.Helper()
	now := t0.Add(at)
	var d Decision
	if s.Key != "" {
		d = Triage(p.incs, s, now)
		p.apply(d)
	}
	p.startDue(now)
	return d
}

func (p *player) startDue(now time.Time) {
	for i, inc := range p.incs {
		if inc.InvestigationDue(settle, now) {
			p.incs[i] = StartInvestigation(inc)
			p.started = append(p.started, p.incs[i].Investigation.Reinvestigations)
		}
	}
}

// finish ends the running investigation of Incident 1 at t0+at.
func (p *player) finish(at time.Duration) {
	p.incs[0] = FinishInvestigation(p.incs[0])
	p.startDue(t0.Add(at))
}

func (p *player) wantStarted(want ...int) {
	p.t.Helper()
	if len(p.started) != len(want) {
		p.t.Fatalf("investigations started %v, want %v", p.started, want)
	}
	for i := range want {
		if p.started[i] != want[i] {
			p.t.Fatalf("investigations started %v, want %v", p.started, want)
		}
	}
}

func (p *player) wantDoes(d Decision, want Effect) {
	p.t.Helper()
	if d.Investigation != want {
		p.t.Fatalf("%s: investigation %q, want %q", d.Kind, d.Investigation, want)
	}
}

var none signal.Signal // only time passes

func TestInvestigations(t *testing.T) {
	crash := sig("am/aaa", "KubePodCrashLooping", orders, t0)
	mismatch := sig("am/bbb", "KubeDeploymentReplicasMismatch", orders, t0)
	errors := sig("am/ccc", "OrdersErrorRate", orders, t0)
	latency := sig("am/ddd", "OrdersLatency", orders, t0)
	crashAt := func(d time.Duration) signal.Signal { return sig("am/aaa", "KubePodCrashLooping", orders, t0.Add(d)) }

	tests := []struct {
		name string
		play func(p *player)
	}{
		{"two Signals inside the settle window give one investigation of both", func(p *player) {
			p.wantDoes(p.at(0, crash), First)
			p.wantDoes(p.at(20*time.Second, mismatch), Feeds)
			p.at(settle-time.Millisecond, none)
			p.wantStarted()
			p.at(settle, none)
			p.wantStarted(0)
			if n := len(p.get(1).Members); n != 2 {
				p.t.Errorf("investigated %d Signals, want 2", n)
			}
			p.finish(time.Minute)
			p.at(time.Hour, none)
			p.wantStarted(0)
		}},
		{"a Signal after the window re-investigates once, with no second window", func(p *player) {
			p.at(0, crash)
			p.at(settle, none)
			p.finish(time.Minute)
			p.wantDoes(p.at(2*time.Minute, mismatch), Again)
			p.wantStarted(0, 1)
			p.finish(3 * time.Minute)
			p.wantStarted(0, 1)
		}},
		{"three Signals during a running investigation queue one follow-up", func(p *player) {
			p.at(0, crash)
			p.at(settle, none)
			p.wantDoes(p.at(31*time.Second, mismatch), Again)
			p.wantDoes(p.at(32*time.Second, errors), Feeds)
			p.wantDoes(p.at(33*time.Second, latency), Feeds)
			p.wantStarted(0) // behind the running one, which goes on
			p.finish(time.Minute)
			p.wantStarted(0, 1)
			p.finish(2 * time.Minute)
			p.wantStarted(0, 1)
		}},
		{"a member that resolved and fires again with a new startsAt re-investigates", func(p *player) {
			p.at(0, crash)
			p.at(1*time.Second, mismatch)
			p.at(settle, none)
			p.finish(time.Minute)
			p.wantDoes(p.at(2*time.Minute, resolved(crash)), "")
			if d := p.at(3*time.Minute, crashAt(3*time.Minute)); d.Kind != Join || d.Investigation != Again {
				p.t.Fatalf("decision %q %q, want a join that re-investigates", d.Kind, d.Investigation)
			}
			p.wantStarted(0, 1)
		}},
		{"a reopen re-investigates", func(p *player) {
			p.at(0, crash)
			p.at(settle, none)
			p.finish(time.Minute)
			p.at(2*time.Minute, resolved(crash))
			if d := p.at(time.Hour, crashAt(time.Hour)); d.Kind != Reopen || d.Investigation != Again {
				p.t.Fatalf("decision %q %q, want a reopen that re-investigates", d.Kind, d.Investigation)
			}
			p.wantStarted(0, 1)
		}},
		{"the 4th re-investigation becomes a note", func(p *player) {
			p.at(0, crash)
			p.at(settle, none)
			p.finish(time.Minute)
			for i := 1; i <= 3; i++ {
				at := time.Duration(i) * time.Hour
				p.wantDoes(p.at(at, crashAt(at)), Again)
				p.finish(at + time.Minute)
			}
			if d := p.at(4*time.Hour, crashAt(4*time.Hour)); d.Kind != Join || d.Investigation != Limited {
				p.t.Fatalf("decision %q %q, want a join at the limit", d.Kind, d.Investigation)
			}
			p.wantStarted(0, 1, 2, 3)
		}},
		{"a repeat notice gives nothing", func(p *player) {
			p.at(0, crash)
			p.at(settle, none)
			p.wantDoes(p.at(time.Minute, crash), "")
			p.finish(2 * time.Minute)
			if d := p.at(5*time.Minute, crash); d.Kind != Repeat || d.Investigation != "" {
				p.t.Fatalf("decision %q %q, want a plain repeat", d.Kind, d.Investigation)
			}
			p.wantStarted(0)
		}},
		{"an expired member firing again is no new Signal", func(p *player) {
			p.at(0, crash)
			p.at(settle, mismatch)
			p.finish(time.Minute)
			p.at(6*time.Minute, mismatch)
			for _, d := range Tick(p.incs, t0.Add(11*time.Minute)) {
				p.apply(d)
			}
			if d := p.at(12*time.Minute, crash); d.Kind != Join || d.Investigation != "" {
				p.t.Fatalf("decision %q %q, want a join that investigates nothing", d.Kind, d.Investigation)
			}
			p.wantStarted(0)
		}},
		{"closing the ticket drops the pending investigation", func(p *player) {
			p.at(0, crash)
			p.apply(TicketClosed(p.get(1), t0.Add(time.Second)))
			p.at(time.Hour, none)
			p.wantStarted()
		}},
		{"an interrupted investigation runs again without using up the limit", func(p *player) {
			p.at(0, crash)
			p.at(settle, none)
			p.at(40*time.Second, mismatch) // the follow-up, which the re-run takes in
			p.incs[0] = InterruptInvestigation(p.incs[0])
			p.at(time.Minute, none)
			p.wantStarted(0, 0)
			p.finish(2 * time.Minute)
			p.wantStarted(0, 0)
			for i := 1; i <= 4; i++ {
				at := time.Duration(i) * time.Hour
				p.at(at, crashAt(at))
				p.finish(at + time.Minute)
			}
			p.wantStarted(0, 0, 1, 2, 3)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.play(&player{world: world{t: t}}) })
	}
}

func TestSettleWindowZeroInvestigatesAtOnce(t *testing.T) {
	d := Triage(nil, sig("am/aaa", "KubePodCrashLooping", orders, t0), t0)
	if !d.Incident.InvestigationDue(0, t0) {
		t.Error("not due at once with settle window 0")
	}
}
