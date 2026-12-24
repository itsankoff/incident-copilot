# Manual test: The OOMKilled, StuckRollout, ImagePullBackOff, and FailedScheduling Detectors

This test checks that the Sensor in `ic-target` spots an OOM kill, a stuck rollout, an image that cannot be pulled, and a pod that cannot be scheduled, from the Kubernetes API alone, and that each Signal resolves when its failure ends. It also checks that restarting the Sensor never resolves a Signal, that an old OOM kill does not fire after a restart, and that a Detector can be turned off. Run it whenever the Detectors in `internal/kubernetes`, `internal/sensor`, `internal/triage`, or `deploy/sensor` change. The [CrashLoopBackOff Detector](crashloop-detector.md) has its own test.

It runs on the existing, long-lived clusters. It never deletes them. It takes about an hour, most of it waiting.

| Detector | Fires | Resolves | Severity |
|---|---|---|---|
| `OOMKilled` | at once, when a container was restarted after an OOM kill | 15 min after the last OOM kill | critical |
| `StuckRollout` | a Deployment exceeded its progress deadline (2 min for `orders`) | its new ReplicaSet is available, or the Deployment is gone | warning |
| `ImagePullBackOff` | a container has waited in `ImagePullBackOff` or `ErrImagePull` for 2 min | none has for 1 min | warning |
| `FailedScheduling` | a pod has been unschedulable for 3 min | none has been for 1 min | warning |

## Before you start

- **Both clusters are up**, from `make cluster` (see [the two-cluster demo](two-cluster-demo.md#before-you-start) for the prerequisites), with `jq` installed.
- **`.env.demo` at the repository root**, as in [the GitHub Issues manual test](github-issues.md#before-you-start). The steps below then open real issues in the tickets repository, and new Incidents are investigated by the LLM.
- **Triage keeps one Incident per Target until its ticket is closed.** Every fault here is on `orders`, so its Signals join or reopen one Incident. A `triage.decision` below may therefore say `open`, `join`, or `reopen`.

Run every command from the repository root, in bash, in one shell.

## 1. Deploy

```sh
make deploy control-plane sensor
make status   # expect sensor and control-plane Running
```

Define the helpers:

```sh
sen() { kubectl --context kind-ic-target -n incident-copilot "$@"; }
icp() { kubectl --context kind-ic-control-plane -n incident-copilot "$@"; }
demo() { kubectl --context kind-ic-target -n demo "$@"; }
audit() {
  icp debug "$(icp get pod -l app.kubernetes.io/name=control-plane -o name)" -q -i \
    --image=busybox:1.37 --target=control-plane --profile=general \
    -- cat /proc/1/root/var/lib/incident-copilot/audit.jsonl 2>/dev/null
}
# Detector Signals since $1, and what Triage did with them.
detected() {
  audit | jq -c --arg t "$1" 'select(.time > $t and (.type | IN("signal.received", "triage.decision")) and ((.data.key // "") | startswith("detector:")))
    | [.time[11:19], .type, .incident, .data.key, (.data.status // .data.kind // .data.reason // ""), (.data.severity // .data.outcome // "")]'
}
sen logs deploy/sensor | head -1 | jq -c '{msg, namespaces, detectorsOff}'
# expect {"msg":"sensor dialing","namespaces":["demo"],"detectorsOff":null}
```

## 2. An unpullable image: `ImagePullBackOff` and `StuckRollout`

```sh
T0=$(date -u +%FT%TZ)
make fault F=bad-image
sleep 240; detected "$T0"
# expect, in either order, about 2 minutes after the rollout started:
#   signal.received  detector:ImagePullBackOff/ic-target/demo/Deployment/orders  firing  warning
#   signal.received  detector:StuckRollout/ic-target/demo/Deployment/orders      firing  warning
# each followed by its triage.decision, all on one Incident
```

## 3. A Sensor restart resolves nothing and continues the episodes

With the fault still on:

```sh
T1=$(date -u +%FT%TZ)
sen rollout restart deploy/sensor && sen rollout status deploy/sensor
sleep 180; detected "$T1"
# expect StuckRollout firing at once and ImagePullBackOff firing 2 minutes later (the API does not say
# how long a container has waited for its image), each with triage.decision "repeat" on the same
# Incident, and no resolved Signal
```

## 4. Clearing the fault resolves both

```sh
T2=$(date -u +%FT%TZ)
make clear
sleep 120; detected "$T2"
# expect StuckRollout resolved as soon as the rollback completed, and ImagePullBackOff resolved about a
# minute after the bad pod went, each once
audit | jq -c --arg t "$T2" 'select(.time > $t and .type == "triage.decision" and .data.kind == "resolve") | [.incident, .data.outcome]'
# expect outcome "resolved" once every alert has ended too, not "expired", despite the restart in step 3
```

## 5. An unschedulable pod: `FailedScheduling`

```sh
T3=$(date -u +%FT%TZ)
make fault F=unschedulable
sleep 270; detected "$T3"
# expect StuckRollout firing after about 2 minutes and FailedScheduling firing after 3
make clear
sleep 120; detected "$T3" | grep resolved
# expect both resolved, FailedScheduling about a minute after the Pending pod went
```

## 6. OOM kills: `OOMKilled`

```sh
T4=$(date -u +%FT%TZ)
make fault F=oom
demo get pods -w   # wait until an orders pod has restarted, then Ctrl-C
sleep 20; detected "$T4"
# expect detector:OOMKilled/ic-target/demo/Deployment/orders firing critical within about 10 seconds of the
# restart. A CrashLoopBackOff Signal may follow as the kills repeat.
make clear
```

## 7. An OOM kill older than 15 minutes does not fire after a restart

This pod is OOM killed once, then runs:

```sh
T5=$(date -u +%FT%TZ)
demo apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata: { name: oom-once }
spec:
  containers:
    - name: app
      image: busybox:1.37
      command: [sh, -c, "if [ -f /s/done ]; then exec sleep 86400; fi; touch /s/done; exec tail /dev/zero"]
      resources: { limits: { memory: 16Mi } }
      volumeMounts: [{ name: s, mountPath: /s }]
  volumes: [{ name: s, emptyDir: {} }]
EOF
sleep 60; demo get pod oom-once -o jsonpath='{.status.containerStatuses[0].lastState.terminated}{"\n"}'
# expect "reason":"OOMKilled"
detected "$T5" | grep oom-once
# expect detector:OOMKilled/ic-target/demo/Pod/oom-once firing, on its own Incident
sleep 960; detected "$T5" | grep -E 'oom-once|orders'
# expect both OOMKilled Signals resolved, each 15 minutes after its Target's last OOM kill
T6=$(date -u +%FT%TZ)
sen rollout restart deploy/sensor && sen rollout status deploy/sensor
sleep 60; detected "$T6" | grep oom-once
# expect nothing, though the pod's last termination is still OOMKilled
demo delete pod oom-once
```

## 8. A Detector can be turned off

```sh
sen set env deploy/sensor IC_SENSOR_DETECTORS_OFF=StuckRollout && sen rollout status deploy/sensor
sen logs deploy/sensor | head -1 | jq -c .detectorsOff   # expect ["StuckRollout"]
T7=$(date -u +%FT%TZ)
make fault F=bad-image
sleep 240; detected "$T7" | grep signal.received
# expect ImagePullBackOff firing and no StuckRollout
make clear

# A misspelt name stops the new Sensor pod, while the old one keeps running.
sen set env deploy/sensor IC_SENSOR_DETECTORS_OFF=StuckRolout
sleep 15; sen logs "$(sen get pod -l app.kubernetes.io/name=sensor --sort-by=.metadata.creationTimestamp -o name | tail -1)" | tail -1 | jq -r .msg
# expect: fatal: no Detector "StuckRolout" to turn off, want one of StuckRollout, CrashLoopBackOff, ...
```

Turning off a Detector whose Signal is firing sends no resolution. The Signal expires 10 minutes after it was last sent.

## Clean up

```sh
sen set env deploy/sensor IC_SENSOR_DETECTORS_OFF- && sen rollout status deploy/sensor
make clear
```
