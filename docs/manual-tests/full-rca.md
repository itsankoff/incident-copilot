# Manual test: the full RCA, Gate 1 repair, and budget exhaustion

This test checks #50 on the two long-lived demo clusters. The RCA has every field of ADR 0002 D7: `summary`, `started_at`, `introduced_by`, `impact`, `confidence`, `evidence_ledger`, and `gaps`. Each field is made of Claims, and each has a fixed place in the ticket. An RCA that fails Gate 1 goes back to the model once with the findings. If it still fails, its failing Claims are labelled "not based on source evidence" and confidence is capped at `low`. When a budget is about to run out, the model gets one last turn with only `submit_rca`; either way an RCA is written, with the exhaustion in `gaps`. Every attempt is audited.

Run it whenever `internal/controlplane` (`rca.go`, `investigate.go`, `prompts/rca-*.txt`) or `deploy/control-plane` change.

Three scenarios are covered by seam tests only and are never run live, because a real model cannot be made to show them on demand:

- an RCA whose first attempt fails Gate 1 and whose second passes;
- an RCA that fails twice;
- an `introduced_by` naming a change on another Target, such as `inventory`. The Evidence tools read only the Incident's Target, so no demo fault leads the model there.

See `internal/controlplane/investigate_test.go` and `rca_test.go`. Step 3 shows how to check a repair when a real model happens to need one. When the PR for #50 was opened, none of these steps had run live: the shared demo clusters were out of use that night. The no-mistakes pipeline's own validation does not run this path either: it does not use these credentials and stays off the shared clusters.

## Before you start

- The clusters `ic-target` and `ic-control-plane` exist and run the demo and the Sensor (`make status`). This test does not create or delete them. Never run `make down` on clusters other people use.
- `.env.demo` sets `IC_GITHUB_REPO`, `IC_GITHUB_TOKEN`, and `OPENROUTER_API_KEY`, so tickets are real GitHub issues and the RCA uses a real model.
- `jq` and `gh` are installed. Run every command from the repository root, in bash, in one shell.

Steps 2 and 4 each need a Target with no Incident: `orders`, then `inventory`. An Incident keeps its Target until it closes, so on clusters that have been used before, reset the Control plane's state in step 1. That deletes its Incidents and audit log.

## 1. Deploy, and reset the Control plane's state if needed

```sh
V="$(git rev-parse --short HEAD)-$(date +%s)"   # a fresh tag, so a rebuilt image always rolls out
icp() { kubectl --context kind-ic-control-plane -n incident-copilot "$@"; }

# Only if Incidents already hold orders or inventory: start the Control plane with no state.
icp scale deploy/control-plane --replicas=0
icp wait --for=delete pod -l app.kubernetes.io/name=control-plane --timeout=60s
icp delete pvc control-plane-state

make deploy control-plane sensor VERSION=$V
make status
```

Define the helpers:

```sh
am() { kubectl --context kind-ic-target -n monitoring exec alertmanager-kps-alertmanager-0 -c alertmanager -- "$@"; }
audit() {
  icp debug "$(icp get pod -l app.kubernetes.io/name=control-plane -o name)" -q -i \
    --image=busybox:1.37 --target=control-plane --profile=general \
    -- cat /proc/1/root/var/lib/incident-copilot/audit.jsonl 2>/dev/null
}
fire() { # ALERTNAME LABEL=VALUE... (each Alert sets namespace=demo)
  am amtool alert add "$1" severity=warning namespace=demo "${@:2}" --alertmanager.url=http://localhost:9093
}
R=$(grep '^IC_GITHUB_REPO=' .env.demo | cut -d= -f2- | tr -d '"')
rca() { # INCIDENT: the RCA comment on that Incident's ticket
  ref=$(audit | jq -r --argjson i "$1" 'select(.type == "ticket.created" and .incident == $i) | .data.ref')
  gh issue view "$ref" -R "$R" --json comments --jq '.comments[] | select(.body | startswith("## Root-cause analysis")) | .body'
}
```

## 2. A real fault gets an RCA with every section in its fixed place

```sh
make fault F=crash-loop
# PodCrashLooping fires within about 3 minutes and opens Incident 1 on orders. The RCA follows
# within a few minutes.
sleep 240
audit | jq -r 'select(.type == "investigation.started") | .data.promptVersion' | head -1
# expect rca-v3: the model is offered the full schema
audit | jq -c 'select(.incident == 1) | [.seq, .type, (.data.attempt // .data.from // .data.kind // "")]'
# expect, in order: triage.decision; ticket.created; investigation.started; llm.* and evidence.query;
# gate1.rca 1 (and gate1.rca 2 after a repair); rca.final model; investigation.finished; ticket.commented rca
rca 1 | grep -E '^(\*\*Confidence|### |\*\*(Affected|Checked and healthy|Changed for another reason|Not checked)\*\*)'
```

Expect these lines, in this order, whatever the model wrote:

```
**Confidence:** ...
### Summary
### Started at
### Introduced by
### Impact
### Confidence
### Evidence ledger
**Affected**
**Checked and healthy**
**Changed for another reason**
**Not checked**
### Gaps
### Evidence queries
```

An empty section says `_No claims._`, an unknown start says `_Not known._`, and `introduced_by: none_found` says `**None found** (`none_found`): no change was found that introduced this.` For the crash loop the model usually names the `rollout_revision` of the broken rollout. The last line of the comment counts the RCA attempts.

```sh
audit | jq -c 'select(.incident == 1 and .type == "rca.final") | .data | {from, attempts, passed, confidence, exhausted}'
# expect from "model", attempts 1 or 2, and the confidence the ticket shows
```

## 3. A repair, when the model needs one

A free model often cites a call id that failed, or leaves a Claim uncited. When it does, the first attempt goes back to it:

```sh
audit | jq -c 'select(.type == "gate1.rca") | [.incident, .data.attempt, .data.passed, .data.repair, (.data.failures | length)]'
```

For an Incident with a line `[n, 1, false, true, k]`, the model was sent the `k` Gate 1 findings of its first RCA, and a line `[n, 2, ...]` follows. If it passed, the ticket shows the second RCA with no `not based on source evidence` label. If it failed, the ticket labels each failing Claim `⚠ not based on source evidence: <reason>`, and the confidence line says `low (capped from "<level>": the RCA fails Gate 1 after 2 attempts)`.

```sh
N=1   # an Incident with a repair
audit | jq -c --argjson i "$N" 'select(.incident == $i and .type == "gate1.rca") | [.data.attempt, .data.failures]'
# the audit log keeps tool messages as digests, so the findings sent back are read here
rca "$N" | grep -E 'not based on source evidence|^\*\*Confidence'
```

If no Incident had a repair, this step is not run: say so in the PR or report.

## 4. A budget that runs out still writes an RCA

Lower the token budget so the next investigation runs out after a step or two, then fire an Alert on another Target:

```sh
icp set env deploy/control-plane IC_RCA_MAX_TOKENS=3000
icp rollout status deploy/control-plane --timeout=120s
fire ManualBudgetCheck deployment=inventory
sleep 180
N=$(audit | jq -r 'select(.type == "investigation.started") | .incident' | tail -1)
audit | jq -c --argjson i "$N" 'select(.incident == $i and (.type == "rca.final" or .type == "investigation.finished")) | .data | {from, exhausted, stopped, confidence}'
# expect rca.final with exhausted "tokens", and investigation.finished with stopped
# "token budget of 3000 ran out"
audit | jq -c --argjson i "$N" 'select(.incident == $i and .type == "llm.request" and .data.promptVersion == "rca-v3") | .data.tools' | tail -1
# expect ["submit_rca"] if the model reached its last turn
rca "$N" | sed -n '/^### Gaps/,/^### Evidence queries/p'
# expect a claim: **stopped** (recorded): The investigation stopped ...: token budget of 3000 ran out.
rca "$N" | head -6
# expect **Incomplete:** ...
```

If the model submitted on its last turn, `from` is "model" and the ticket shows its RCA, with the confidence Gate 1 allows. If it did not, or the budget was spent before that turn could run, `from` is "control plane" and the confidence line says `low (no RCA from the model)`. If `exhausted` is empty, the model finished in time: raise the pressure (`IC_RCA_MAX_TOKENS=1500`) and fire another Alert on a Target with no Incident.

Put the budget back:

```sh
icp set env deploy/control-plane IC_RCA_MAX_TOKENS-
icp rollout status deploy/control-plane --timeout=120s
```

## Clean up

```sh
end="--end=$(date -u +%Y-%m-%dT%H:%M:%SZ)"   # an Alert ends only when its labels match
fire ManualBudgetCheck deployment=inventory "$end"
make clear
```

The issues the test opened close 24 hours after their Alerts resolve. To close one sooner, close it in the tickets repository: the Control plane closes its Incident at the next Sweep.
