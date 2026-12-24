# Manual test: The Executor runs `rollback_deployment`

This test sends single steps by hand to `ic-target`'s Executor (#57), on the two long-lived demo clusters. After `make fault F=crash-loop`, a step rolls `orders` back one revision and its mechanical check passes. The test also checks the Preview, that a wrong Target version or revision changes nothing, that a rollout that never completes fails the step, that the audit chain verifies, and that the Executor's Role allows nothing else. Run it whenever `internal/executor`, `internal/kubernetes/rollback.go`, `internal/audit`, or `deploy/executor` change.

The Control plane does not send steps yet (#58), so they go through the Executor's debug listener. It has no authentication and **checks no approval**, so it is off unless `IC_DEBUG_ADDR` is set, it accepts only a loopback address, and this test turns it off again at the end.

A failing audit write is covered by unit tests only (`TestAFailingIntentWriteBlocksTheRollback`, `TestAFailedAppendLeavesTheChainIntact`): a full or broken disk is hard to stage in the cluster.

**Not yet run live:** the demo clusters were down when #57 was built, so its behaviour so far rests on unit tests against a fake Kubernetes API. Remove this paragraph after the first full run.

## Before you start

- The clusters `ic-target` and `ic-control-plane` exist and run the demo, Sensor, and Control plane (`make status`). This test does not create or delete them. Never run `make down` on clusters other people use.
- `.env.demo` is at the repository root if the Control plane uses it. The fault opens or joins a real Incident on `orders`, as any `make fault` does.
- `jq` is installed. Run every command from the repository root, in bash, in one shell.

## 1. Deploy

`make deploy` comes first: the Executor's Role lives in the `demo` namespace.

```sh
V="$(git rev-parse --short HEAD)-$(date +%s)"   # a fresh tag, so a rebuilt image always rolls out
make deploy control-plane executor VERSION=$V
sen()  { kubectl --context kind-ic-target -n incident-copilot "$@"; }
demo() { kubectl --context kind-ic-target -n demo "$@"; }
sen logs deploy/executor | jq -r .msg   # expect "executor dialing", and nothing about IC_DEBUG_ADDR
```

The Control plane is redeployed too, because it offers an Action only when the Executor's declaration equals its own, and the declaration now carries the check's timeout.

Turn the debug listener on and define the helpers:

```sh
sen set env deploy/executor IC_DEBUG_ADDR=127.0.0.1:8081
sen rollout status deploy/executor
sen logs deploy/executor | jq -r .msg
# expect "IC_DEBUG_ADDR set: steps sent to the debug listener run with no approval"
sen port-forward deploy/executor 18081:8081 >/dev/null 2>&1 &
sleep 3

generation() { demo get deploy orders -o jsonpath='{.metadata.generation}'; }
revision()   { demo get deploy orders -o jsonpath='{.metadata.annotations.deployment\.kubernetes\.io/revision}'; }
previous() { # the highest revision of orders before the current one
  demo get rs -l app.kubernetes.io/name=orders -o json | jq --argjson now "$(revision)" \
    '[.items[].metadata.annotations["deployment.kubernetes.io/revision"] | tonumber | select(. < $now)] | max'
}
send() { # preview|step REVISION TARGET_VERSION
  jq -n --argjson r "$2" --arg v "$3" '{incident: 1, plan: "manual-1", action: "rollback_deployment", args: {revision: $r},
      targetVersion: $v, target: {platform: "kubernetes", location: "ic-target", namespace: "demo", kind: "Deployment", name: "orders"}}' \
    | curl -s -H 'Content-Type: application/json' -d @- "localhost:18081/debug/$1"
}
audit() { # the Executor is distroless, so its chain is read through a debug container
  sen debug "$(sen get pod -l app.kubernetes.io/name=executor -o name)" -q -i \
    --image=busybox:1.37 --target=executor --profile=general \
    -- cat /proc/1/root/var/lib/incident-copilot/audit.jsonl 2>/dev/null
}
```

## 2. Roll out the fault

```sh
make fault F=crash-loop
sleep 30
demo get pods -l app.kubernetes.io/name=orders   # expect one new pod in Error or CrashLoopBackOff, two Running
G=$(generation); P=$(previous); echo "generation $G, revision $(revision), previous $P"
```

## 3. The Preview shows the change and makes none

```sh
send preview $P "" | jq .
# expect targetVersion equal to $G, and these fields: the change-cause annotation going back from "orders: pin
# order TTL in the manifest", and /spec/template/spec/containers/0/env with ORDER_TTL 15x before and no after
[ "$(generation)" = "$G" ] && echo unchanged   # expect unchanged
```

## 4. Steps that must change nothing

```sh
send step $P $((G - 1)) | jq -c .   # expect aborted, "Target changed: its version is $G, not the expected ..."
send step $(revision) $G | jq -c .  # expect aborted, "revision_is_one_back: ..."
send step 99999 $G | jq -c .        # expect aborted, "revision 99999 does not belong to the Target"
send step 0 $G | jq -c .            # expect rejected, "outside 1 to ..."
[ "$(generation)" = "$G" ] && echo unchanged   # expect unchanged
```

## 5. The step rolls `orders` back

```sh
send step $P $G | jq -c .
# expect, within a few seconds: {"outcome":"succeeded","targetVersion":"<G + 1>"}
demo get pods -l app.kubernetes.io/name=orders   # expect two Running, Ready pods and no crashing one
demo get deploy orders -o json | jq '.spec.template.spec.containers[0].env'   # expect null: ORDER_TTL is gone
send step $P $G | jq -c .                        # the same step again: expect aborted, "Target changed"
```

`PodCrashLooping` and `DeploymentRolloutStuck`, if they fired, resolve within a few minutes. `make clear` in step 7 waits for that.

## 6. A rollout that never completes fails the step

One revision back is now the crash-looping one, because a rollback makes the revision it restores the newest. Rolling back to it gives a rollout that cannot complete:

```sh
time send step $(previous) $(generation) | jq -c .
# expect after 5 minutes: failed, "applied, but the check rollout_complete did not pass: context deadline
# exceeded; last seen: 2 replicas wanted, 1 updated, 2 available, 3 in total", with a targetVersion.
# orders keeps serving from its old pods. Nothing is retried or undone.
send step $(previous) $(generation) | jq -c .   # back to the healthy revision: expect succeeded
```

## 7. The audit chain

```sh
audit | jq -c '[.seq, .type, .incident, .data.plan, .data.targetVersion, .data.result.outcome // ""]'
# expect a step.intent followed by a step.result for every step above except the rejected one, all with
# incident 1 and plan manual-1. The Previews are not there.
sen rollout restart deploy/executor && sen rollout status deploy/executor
sen logs deploy/executor | jq -r .msg | tail -1
# expect "executor dialing": on start the Executor verifies its whole chain and refuses to run on a broken one
```

## 8. The Role allows only the rollback

```sh
can() { kubectl --context kind-ic-target auth can-i "$@" --as=system:serviceaccount:incident-copilot:executor; }
can get deployments.apps -n demo; can patch deployments.apps -n demo; can list replicasets.apps -n demo   # expect yes, yes, yes
can delete deployments.apps -n demo; can patch replicasets.apps -n demo; can get secrets -n demo; can delete pods -n demo   # expect no, four times
can patch deployments.apps -n incident-copilot; can patch deployments.apps -n monitoring   # expect no, no
```

## Clean up

```sh
kill %1   # the port-forward
sen set env deploy/executor IC_DEBUG_ADDR-
sen rollout status deploy/executor
sen logs deploy/executor | jq -r .msg   # expect no IC_DEBUG_ADDR line
make clear
```

To go back to a build whose Executor runs nothing, apply it with `make executor` from that checkout, then delete what it does not know: `demo delete role,rolebinding incident-copilot-executor`, and in `incident-copilot` the ServiceAccount `executor` and the PVC `executor-state`. Deleting the PVC deletes the Executor's audit log.
