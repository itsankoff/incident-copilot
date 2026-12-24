# Manual test: The settle window and re-investigations

This test checks when an Incident is investigated (ADR 0002 D4) on the long-lived two-cluster demo, with real GitHub tickets and a real LLM. It covers the settle window, one follow-up queued behind a running investigation, a reopen, the limit of 3 re-investigations, a repeat notice, an investigation interrupted by a Control plane restart, and a settle window of 0. Run it whenever Triage, the Control plane's investigation scheduling, or its shutdown changes.

It runs on the clusters you already have. It never runs `make down` or recreates a cluster. It takes about 25 minutes.

## Before you start

- **The two-cluster demo is up**, as in [the two-cluster demo manual test](two-cluster-demo.md), with the Sensor deployed (`make sensor`).
- **`.env.demo` at the repository root**, with `IC_GITHUB_REPO` pointing at a scratch repository for test tickets, `IC_GITHUB_TOKEN` with **Issues: Read and write**, and `OPENROUTER_API_KEY`. Without the key nothing is investigated.
- **`jq` and the `gh` CLI**, logged in with access to the tickets repository.
- **Nobody else is using the clusters.** Alerts and deploys from someone else land in the same Control plane.

Run every command from the repository root, in one shell (bash or zsh), because later steps reuse the helpers defined in step 1.

## 1. Deploy, start from empty state, and define the helpers

This deletes the Control plane's Incidents and audit log:

```sh
kubectl --context kind-ic-control-plane -n incident-copilot scale deploy/control-plane --replicas=0
kubectl --context kind-ic-control-plane -n incident-copilot wait --for=delete pod -l app.kubernetes.io/name=control-plane --timeout=90s
kubectl --context kind-ic-control-plane -n incident-copilot delete pvc control-plane-state
make control-plane VERSION="$(git rev-parse --short HEAD)-$(date +%s)"   # a unique tag, so a dirty tree still rolls
```

`fire` adds an alert that lasts an hour, and `endalert` resolves it. `inv` lists what happened to an Incident's investigations as `[time, type, decision or comment kind, effect on investigations, re-investigation number]`. `waitfor` waits until an Incident has had a number of audit entries of one type:

```sh
am() { kubectl --context kind-ic-target -n monitoring exec alertmanager-kps-alertmanager-0 -c alertmanager -- "$@"; }
icp() { kubectl --context kind-ic-control-plane -n incident-copilot "$@"; }
audit() {
  icp debug "$(icp get pod -l app.kubernetes.io/name=control-plane --field-selector=status.phase=Running -o name)" -q -i \
    --image=busybox:1.37 --target=control-plane --profile=general \
    -- cat /proc/1/root/var/lib/incident-copilot/audit.jsonl 2>/dev/null
}
alert() { # NAME DEPLOYMENT END
  am amtool alert add "$1" severity=warning namespace=demo deployment="$2" --end="$3" \
    --annotation=description=MANUAL-TEST-ANNOTATION --alertmanager.url=http://localhost:9093
}
inhour() { date -u -d '+1 hour' +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v+1H +%Y-%m-%dT%H:%M:%SZ; }
fire()     { alert "$1" "$2" "$(inhour)"; }
endalert() { alert "$1" "$2" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"; }
inv() { audit | jq -c --argjson i "$1" 'select(.incident == $i and (.type | test("^(triage|investigation|ticket.commented)"))) | [.time[11:19], .type, (.data.kind // ""), (.data.investigation // ""), (.data.reinvestigation // "")]'; }
waitfor() { # INCIDENT TYPE COUNT
  for _ in $(seq 80); do
    [ "$(audit | jq -c --argjson i "$1" --arg t "$2" 'select(.incident == $i and .type == $t)' | wc -l)" -ge "$3" ] && return; sleep 3
  done; echo "timed out waiting for $3 $2 on Incident $1"
}
R=$(grep '^IC_GITHUB_REPO=' .env.demo | cut -d= -f2- | tr -d '"')
rcas() { gh issue view "$(audit | jq -r --argjson i "$1" 'select(.incident == $i and .type == "ticket.created") | .data.ref')" -R "$R" --json comments -q '[.comments[].body | select(contains("Root-cause analysis"))] | length'; }

audit | jq -c '[.seq, .type]'   # expect only location.online: the state is empty
```

## 2. Two Signals inside the settle window, one investigation

```sh
fire SwA inventory; sleep 8; fire SwB inventory
waitfor 1 investigation.finished 1; inv 1
```

Expect, on Incident 1:

- `triage.decision` `open` with effect `first`, then `join` with effect `feeds`.
- One `investigation.started`, re-investigation `0`, 30 to 31 seconds after the `open`.
- `audit | jq -c 'select(.type == "llm.request" and .incident == 1) | tostring | [contains("SwA"), contains("SwB")]' | head -1` prints `[true,true]`: the investigation was given both.

## 3. Three Signals during a running investigation, one follow-up

A new Signal re-investigates, and three more arrive while that runs:

```sh
waitfor 1 ticket.commented 3   # the join, the RCA, and the Advice: the first investigation is over
fire SwC inventory; waitfor 1 investigation.started 2
fire SwD inventory; fire SwE inventory; fire SwF inventory
waitfor 1 investigation.finished 3; inv 1
```

Expect `join` with effect `again` for `SwC`, and `investigation.started` with re-investigation `1` in the same second. Of `SwD`, `SwE`, and `SwF`, the first to arrive has effect `again` and the other two `feeds`. Re-investigation `2` starts only once the running investigation and its Advice are done, and there is no `3`.

> If the model answers before Alertmanager delivers the three (its `group_wait` is 10 seconds), the first starts re-investigation `2` at once and the others queue `3`. Reset the state (step 1) and repeat from step 2.

## 4. A reopen re-investigates, then the limit

```sh
sleep 30   # the last Advice
for a in SwA SwB SwC SwD SwE SwF; do endalert "$a" inventory; done; sleep 80
fire SwA inventory; waitfor 1 investigation.finished 4; sleep 30
fire SwG inventory; sleep 40; inv 1 | tail -20
rcas 1
```

Expect:

- `resolve`, then `reopen` with effect `again`, and `investigation.started` with re-investigation `3`.
- `SwG` is a `join` with effect `limited`, with a `ticket.commented` `join` and no `investigation.started` after it. Its comment on the issue reads `Signal joined: SwG …` and `Not investigated again: this Incident is at its limit of 3 re-investigations.`
- `rcas 1` prints `4`: the first RCA and three re-investigations, all on one issue.

## 5. A repeat notice changes nothing

Alertmanager re-sends a firing alert every 5 minutes:

```sh
N=$(inv 1 | wc -l); sleep 330; inv 1 | tail -n +$((N + 1))
# expect only triage.decision repeat, with no effect: no comment, no investigation
```

## 6. A restart interrupts an investigation, which runs again

Once with a graceful restart, and once with a killed pod:

```sh
fire SwRestart loadgen; waitfor 2 investigation.started 1
icp rollout restart deploy/control-plane; icp rollout status deploy/control-plane
waitfor 2 investigation.finished 1; inv 2

fire SwKill loadgen; waitfor 2 investigation.started 3
icp delete pod -l app.kubernetes.io/name=control-plane --force --grace-period=0; icp rollout status deploy/control-plane
waitfor 2 investigation.finished 2; inv 2 | tail -8
```

Expect:

- After the graceful restart: `investigation.cancelled`, whose reason says the Control plane is stopping, `investigation.interrupted`, and a second `investigation.started`, still with re-investigation `0`.
- After the kill: `investigation.interrupted`, with no `investigation.cancelled` before it, and an `investigation.started` with the same re-investigation number, `1`, as the one it interrupted.

If an investigation finishes before the restart reaches it, nothing is interrupted. Repeat with a new alert name.

> A restart while the Advice is being drafted runs the whole investigation again, so the ticket can get the RCA twice.

## 7. A settle window of 0

```sh
icp set env deploy/control-plane IC_SETTLE_WINDOW=0; icp rollout status deploy/control-plane
fire SwZero orders; waitfor 3 investigation.started 1; inv 3
# expect investigation.started within a second or two of the open
icp set env deploy/control-plane IC_SETTLE_WINDOW-; icp rollout status deploy/control-plane
```

## Clean up

```sh
for a in SwA SwG; do endalert "$a" inventory; done
for a in SwRestart SwKill; do endalert "$a" loadgen; done
endalert SwZero orders
make clear
```

Close the issues the run created, or keep them as a record.

## Last run

Not run on the clusters yet: Docker was down when the change was made (2026-12-24, build `147c7de`). Steps 2 to 7 are covered only by unit tests with fakes, plus one local run of the real binary, with no clusters or GitHub, that checked the settle window and that a stopped and a killed Control plane run the interrupted investigation again. No RCA was completed in that run.
