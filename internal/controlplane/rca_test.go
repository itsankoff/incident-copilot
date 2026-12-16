package controlplane

import (
	"strings"
	"testing"

	"github.com/itsankoff/incident-copilot/internal/evidence"
)

// validRCA passes Gate 1 against gateLedger: every section holds one Claim.
func validRCA() *RCA {
	obs := func(id string) []Claim {
		return []Claim{{ID: id, Statement: id + " was read.", Kind: Observed, Cites: []string{"ok-ref"}}}
	}
	return &RCA{
		Summary:      []Claim{{ID: "s1", Statement: "orders crash-loops.", Kind: Observed, Cites: []string{"ok-ref"}}, {ID: "s2", Statement: "Because of the rollout.", Kind: Inferred, Cites: []string{"s1", "i1"}}},
		StartedAt:    StartedAt{At: "2026-10-21T02:55:00Z", Claims: obs("t1")},
		IntroducedBy: IntroducedBy{Type: RolloutRevision, Ref: "4", Claims: obs("i1")},
		Impact:       obs("m1"),
		Confidence:   Confidence{Level: "medium", Claims: []Claim{{ID: "k1", Statement: "Seen directly.", Kind: Inferred, Cites: []string{"s1"}}}},
		EvidenceLedger: EvidenceLedger{
			Affected:           obs("l1"),
			CheckedHealthy:     obs("l2"),
			ChangedOtherReason: obs("l3"),
			NotChecked:         obs("l4"),
		},
		Gaps: []Claim{{ID: "g1", Statement: "Logs were not read.", Kind: Observed, Cites: []string{"failed-ref"}}},
	}
}

var gateLedger = []ledgerEntry{
	{Ref: evidence.Ref{CallID: "ok-ref"}, Tool: "workload_state", OK: true},
	{Ref: evidence.Ref{CallID: "failed-ref"}, Tool: "events", OK: false},
}

func TestGate1ChecksEveryFieldAndClaimOfTheRCA(t *testing.T) {
	uncited := Claim{ID: "u1", Statement: "Uncited.", Kind: Observed}
	// cites returns a Claim u1 of kind citing ids.
	cites := func(kind ClaimKind, ids ...string) Claim {
		return Claim{ID: "u1", Statement: "A claim.", Kind: kind, Cites: ids}
	}
	cases := []struct {
		name   string
		mutate func(r *RCA)
		want   string // a failure reason; "" for none
	}{
		{"valid", func(*RCA) {}, ""},

		// Fields.
		{"summary with no claims", func(r *RCA) { r.Summary = nil; r.Confidence.Claims = nil }, "summary has no claims"},
		{"started_at not known", func(r *RCA) { r.StartedAt = StartedAt{} }, ""},
		{"started_at not RFC 3339", func(r *RCA) { r.StartedAt.At = "yesterday" }, `started_at "yesterday" is not an RFC 3339 time`},
		{"started_at with no claims", func(r *RCA) { r.StartedAt.Claims = nil }, "started_at gives a time but no claims"},
		{"introduced_by with no type", func(r *RCA) { r.IntroducedBy.Type = "" }, `introduced_by type "" is not one of`},
		{"introduced_by of an unknown type", func(r *RCA) { r.IntroducedBy.Type = "hunch" }, `introduced_by type "hunch" is not one of`},
		{"introduced_by none_found", func(r *RCA) {
			r.IntroducedBy = IntroducedBy{Type: NoneFound, Claims: r.IntroducedBy.Claims}
		}, ""},
		{"none_found with a ref", func(r *RCA) { r.IntroducedBy.Type = NoneFound }, "introduced_by is none_found but names a change"},
		{"none_found with a target", func(r *RCA) {
			r.IntroducedBy = IntroducedBy{Type: NoneFound, Target: &ChangeTarget{Kind: "Deployment", Name: "inventory"}}
			r.Summary = r.Summary[:1]
		}, "introduced_by is none_found but names a change"},
		{"a commit with no ref", func(r *RCA) { r.IntroducedBy.Type, r.IntroducedBy.Ref = Commit, "" }, "introduced_by names a commit with no ref"},
		{"a config diff with no claims", func(r *RCA) {
			r.IntroducedBy = IntroducedBy{Type: ConfigDiff, Ref: "cm/orders"}
			r.Summary = r.Summary[:1]
		}, "introduced_by names a config_diff with no claims"},
		{"an image on another Target", func(r *RCA) {
			r.IntroducedBy.Type, r.IntroducedBy.Ref = Image, "inventory:1.4"
			r.IntroducedBy.Target = &ChangeTarget{Namespace: "demo", Kind: "Deployment", Name: "inventory"}
		}, ""},
		{"a target with no name", func(r *RCA) { r.IntroducedBy.Target = &ChangeTarget{Kind: "Deployment"} }, "introduced_by target needs a kind and a name"},
		{"none_found with no claims", func(r *RCA) {
			r.IntroducedBy = IntroducedBy{Type: NoneFound}
			r.Summary = r.Summary[:1]
		}, "introduced_by is none_found with no claims"},
		{"impact with no claims", func(r *RCA) { r.Impact = nil }, "impact has no claims"},
		{"confidence with no claims", func(r *RCA) { r.Confidence.Claims = nil }, "confidence has no claims"},
		{"an empty evidence ledger", func(r *RCA) { r.EvidenceLedger = EvidenceLedger{} }, "evidence_ledger has no claims"},
		{"a ledger with only not_checked", func(r *RCA) { r.EvidenceLedger = EvidenceLedger{NotChecked: []Claim{uncited}} }, ""},
		{"confidence level unknown", func(r *RCA) { r.Confidence.Level = "certain" }, `confidence level "certain" is not low, medium, or high`},
		{"confidence level missing", func(r *RCA) { r.Confidence.Level = "" }, `confidence level "" is not low, medium, or high`},

		// An uncited Claim, in each section that needs citations.
		{"uncited in summary", func(r *RCA) { r.Summary = append(r.Summary, uncited) }, "cites nothing"},
		{"uncited in started_at", func(r *RCA) { r.StartedAt.Claims = []Claim{uncited} }, "cites nothing"},
		{"uncited in introduced_by", func(r *RCA) { r.IntroducedBy.Claims = append(r.IntroducedBy.Claims, uncited) }, "cites nothing"},
		{"uncited in impact", func(r *RCA) { r.Impact = []Claim{uncited} }, "cites nothing"},
		{"uncited in confidence", func(r *RCA) { r.Confidence.Claims = []Claim{uncited} }, "cites nothing"},
		{"uncited in affected", func(r *RCA) { r.EvidenceLedger.Affected = []Claim{uncited} }, "cites nothing"},
		{"uncited in checked_healthy", func(r *RCA) { r.EvidenceLedger.CheckedHealthy = []Claim{uncited} }, "cites nothing"},
		{"uncited in changed_other_reason", func(r *RCA) { r.EvidenceLedger.ChangedOtherReason = []Claim{uncited} }, "cites nothing"},

		// What is not known may cite nothing, or the query that failed.
		{"uncited in not_checked", func(r *RCA) { r.EvidenceLedger.NotChecked = []Claim{uncited} }, ""},
		{"uncited in gaps", func(r *RCA) { r.Gaps = []Claim{uncited} }, ""},
		{"a failed query in not_checked", func(r *RCA) { r.EvidenceLedger.NotChecked = []Claim{cites(Observed, "failed-ref")} }, ""},
		{"an unknown ref in gaps", func(r *RCA) { r.Gaps = []Claim{cites(Observed, "elsewhere")} }, "cites elsewhere, which is not an Evidence query of this Incident"},

		// Claim rules.
		{"a failed query in summary", func(r *RCA) { r.Summary = append(r.Summary, cites(Observed, "failed-ref")) }, "cites failed-ref, whose Evidence query failed"},
		{"a ref from another Incident", func(r *RCA) { r.Impact = []Claim{cites(Observed, "elsewhere")} }, "cites elsewhere, which is not an Evidence query of this Incident"},
		{"inferred from a missing claim", func(r *RCA) { r.Impact = []Claim{cites(Inferred, "c9")} }, "cites c9, which is not another claim"},
		{"inferred from itself", func(r *RCA) { r.Impact = []Claim{cites(Inferred, "u1")} }, "cites u1, which is not another claim"},
		{"inferred from an uncited gap", func(r *RCA) {
			r.Gaps = []Claim{uncited}
			r.Impact = []Claim{{ID: "c1", Statement: "Down.", Kind: Inferred, Cites: []string{"u1"}}}
		}, "follows from no passing claim read from Evidence"},
		{"inferred in a circle", func(r *RCA) {
			r.Impact = []Claim{{ID: "c1", Statement: "A.", Kind: Inferred, Cites: []string{"c2"}}, {ID: "c2", Statement: "B.", Kind: Inferred, Cites: []string{"c1"}}}
		}, "follows from no passing claim read from Evidence"},
		{"an uncited claim under a reused id", func(r *RCA) { r.Impact = []Claim{{ID: "s1", Statement: "Other.", Kind: Observed}} }, "cites nothing"},
		{"inferred only from a failing claim", func(r *RCA) {
			r.Impact = []Claim{{ID: "m1", Statement: "A.", Kind: Observed, Cites: []string{"ok-ref", "failed-ref"}}, {ID: "m2", Statement: "B.", Kind: Inferred, Cites: []string{"m1"}}}
		}, "follows from no passing claim read from Evidence"},
		{"inferred only from a reused id", func(r *RCA) {
			other := r.Summary[0]
			other.Statement = "Something else."
			r.Impact = []Claim{other}
		}, "follows from no passing claim read from Evidence"},
		{"an unknown kind", func(r *RCA) { r.Impact = []Claim{cites("guess", "ok-ref")} }, `kind "guess" is neither observed nor inferred`},
		{"recorded is the Control plane's", func(r *RCA) { r.Gaps = []Claim{cites(Recorded)} }, `kind "recorded" is neither observed nor inferred`},
		{"no id", func(r *RCA) { r.Impact = []Claim{{Statement: "Anonymous.", Kind: Observed, Cites: []string{"ok-ref"}}} }, "has no id"},
		{"a claim repeated as is", func(r *RCA) { r.Confidence.Claims = append(r.Confidence.Claims, r.Summary[0]) }, ""},
		{"one id for two claims", func(r *RCA) {
			other := r.Summary[0]
			other.Statement = "Something else."
			r.Impact = []Claim{other}
		}, `claim id "s1" names two different claims`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := validRCA()
			c.mutate(r)
			failures := gate1(r, gateLedger)
			if c.want == "" {
				if len(failures) != 0 {
					t.Fatalf("failures %+v, want none", failures)
				}
				return
			}
			for _, f := range failures {
				if strings.Contains(f.Reason, c.want) {
					return
				}
			}
			t.Fatalf("failures %+v, want one with %q", failures, c.want)
		})
	}
	if f := gate1(nil, gateLedger); f != nil {
		t.Errorf("a nil RCA fails with %+v", f)
	}
}
