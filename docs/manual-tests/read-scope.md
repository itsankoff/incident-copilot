# Manual test: Read scope, tool health, and the Sensor's RBAC

This test checks the Sensor's `changes` and `list_workloads` tools against a real cluster, and the layers that keep an investigation read-only and in scope: the Sensor's namespace allowlist, its RBAC, and the Control plane's health checks. It shows that the Sensor reads only the namespaces in `IC_SENSOR_NAMESPACES`, plus nodes and cluster events; that its ServiceAccount cannot read Secrets or ConfigMaps or change anything; and that a tool that fails its health check, or a Location that is offline, ends up in the RCA's gaps. Run it whenever `internal/sensor`, `internal/kubernetes`, `internal/link`, `internal/controlplane/offer.go`, or `deploy/sensor` change.

It runs on the existing, long-lived clusters. It never deletes them.

## Before you start

- **Both clusters are up**, from `make cluster` (see [the two-cluster demo](two-cluster-demo.md#before-you-start) for the prerequisites), with `jq` installed.
- **`.env.demo` at the repository root**, with `OPENROUTER_API_KEY` for steps 6 and 7. Those open real issues in the tickets repository when it also names one, and the LLM investigates them.
- **Nobody else is using the clusters.** Steps 6 and 7 break the Sensor for a few minutes.

Run every command from the repository root, in bash, in one shell.

## 1. Deploy

`make deploy` comes first: it creates the `demo` namespace that the Sensor's RoleBinding lives in.

```sh
V="$(git rev-parse --short HEAD)-$(date +%s)"   # a new tag each time, so uncommitted changes roll out
make deploy control-plane sensor VERSION=$V
make status   # expect sensor and control-plane Running
```

Define the helpers:

```sh
target() { kubectl --context kind-ic-target "$@"; }
icp() { kubectl --context kind-ic-control-plane -n incident-copilot "$@"; }
audit() {
  icp debug "$(icp get pod -l app.kubernetes.io/name=control-plane -o name)" -q -i \
    --image=busybox:1.37 --target=control-plane --profile=general \
    -- cat /proc/1/root/var/lib/incident-copilot/audit.jsonl 2>/dev/null
}
ask() { # TOOL NAMESPACE KIND NAME [LOCATION]
  jq -nc --arg t "$1" --arg ns "$2" --arg k "$3" --arg n "$4" --arg l "${5:-ic-target}" \
    '{tool: $t, target: {platform: "kubernetes", location: $l, namespace: $ns, kind: $k, name: $n}}' |
    curl -s -m 25 -XPOST localhost:8081/debug/evidence -d @-
}
fire() { # ALERTNAME DEPLOYMENT [--end=...]
  target -n monitoring exec alertmanager-kps-alertmanager-0 -c alertmanager -- \
    amtool alert add "$1" severity=warning namespace=demo deployment="$2" "${@:3}" --alertmanager.url=http://localhost:9093
}
icp port-forward deploy/control-plane 8081:8081 >/dev/null 2>&1 & PF=$!; sleep 3
```

## 2. The tools are checked when the Location comes online

```sh
icp logs deploy/control-plane -c control-plane | jq -c 'select(.msg == "evidence.tools") | {location, offered, unavailable}'
# expect one line, for ic-target: offered workload_state, events, changes, list_workloads; unavailable null
audit | jq -c 'select(.type == "evidence.tools") | [.incident, .data]' | tail -1
# expect Incident 0 and the same lists
```

## 3. `changes` and `list_workloads` read the cluster

```sh
ask list_workloads demo Namespace demo | jq -c '.data[] | [.kind, .name, .status]'
# expect Deployments inventory, loadgen, and orders, each with its replicas ready
ask changes demo Deployment orders | jq '.data | {revision, annotations, configMaps, revisions: [.revisions[] | {name, revision, createdAt, images, annotations}]}'
# expect the current revision; change-cause, version, and commit from this `make deploy`; and one
# entry per ReplicaSet, oldest first, each with the annotations of its own rollout
target -n demo get rs -l app.kubernetes.io/name=orders   # the same ReplicaSets
```

ConfigMaps are listed by name only. `orders` reads `orders-config`:

```sh
ask changes demo Deployment orders | jq -c '.data.configMaps'   # expect ["orders-config"]
for key in $(target -n demo get configmap orders-config -o json | jq -r '.data | keys[]'); do
  ask changes demo Deployment orders | grep -c "$key"   # expect 0 for each: no contents
done
```

## 4. Reads outside the scope are refused

```sh
ask workload_state kube-system Deployment coredns
# expect: workload_state: namespace "kube-system" is outside the Sensor's allowlist: demo
ask workload_state "" Deployment orders
# expect: workload_state: kind "Deployment" needs a namespace, one of: demo; only these are read without one: Node, Cluster
ask workload_state demo Deployment orders aks-prod
# expect: unknown location "aks-prod"
ask bash demo Deployment orders
# expect: bash: no such tool
audit | jq -c 'select(.type == "evidence.query") | [.data.tool, .data.outcome, .data.ref.target.namespace]' | tail -4
# expect refused, refused, error, tool_error
```

Nodes and cluster events have no namespace, and are in scope:

```sh
ask workload_state "" Node ic-target-worker | jq -c '[.data.conditions[] | {type, status}]'   # expect Ready True
ask events "" Cluster ic-target | jq -c '[.data[] | {kind, name, reason}] | unique'
# expect only kinds without a namespace, such as Node; often [], because only the last hour is read
```

## 5. RBAC: the ServiceAccount can only read, and no Secrets or ConfigMaps

```sh
make test-rbac   # expect PASS: TestSensorRBACOnKind
```

It impersonates the Sensor's ServiceAccount without the Sensor's own read-only client, so only RBAC answers. Every write it tries is a dry run. By hand:

```sh
as=system:serviceaccount:incident-copilot:sensor
for q in "list secrets" "list configmaps" "create pods" "patch deployments" "delete pods" "create pods/exec"; do
  echo "$q: $(target auth can-i $q --as=$as -n demo)"   # expect no for each
done
target auth can-i list pods --as=$as -n demo          # expect yes
target auth can-i list pods --as=$as -n kube-system   # expect no
target get clusterrolebinding incident-copilot-sensor -o jsonpath='{.roleRef.name}{"\n"}'
target get clusterrole incident-copilot-sensor -o jsonpath='{.rules}{"\n"}'
# expect nodes only: an install from before this change is narrowed in place
```

## 6. An unhealthy tool is not offered, and is a gap

Take `events` away from the Sensor, then open an Incident on a Target that has none. If `inventory` has an open Incident, close its ticket first.

```sh
target patch clusterrole incident-copilot-sensor-namespace --type=json \
  -p '[{"op":"replace","path":"/rules/0/resources","value":["pods","pods/log"]}]'
T0=$(date -u +%FT%TZ)
fire ReadScopeCheck inventory; sleep 120
audit | jq -c --arg t "$T0" 'select(.time > $t and .type == "evidence.tools") | [.incident, .data]'
# expect the Incident's id, events under unavailable, and "events is forbidden" under problems
audit | jq -c --arg t "$T0" 'select(.time > $t and .type == "llm.request") | .data.tools' | head -1
# expect workload_state, changes, list_workloads, submit_rca: no events
audit | jq -r --arg t "$T0" 'select(.time > $t and .type == "llm.request") | .data.messages[1].content' | grep -A1 Unavailable | head -2
# expect events, "it failed its health check", and none of the API server's own words
audit | jq -c --arg t "$T0" 'select(.time > $t and .type == "evidence.refused") | .data'
# expect nothing, or the model's calls to tools it was not offered
```

Open the ticket. The RCA has a **Gaps** section: `` `events` was unavailable: it failed its health check ``. Restore the role and end the alert:

```sh
target apply -k build/sensor
fire ReadScopeCheck inventory --end="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
```

## 7. A Location that is offline caps confidence at low

```sh
target -n incident-copilot scale deploy/sensor --replicas=0; sleep 35
curl -s localhost:8081/debug/locations   # expect "online":false
T1=$(date -u +%FT%TZ)
fire ReadScopeOffline loadgen; sleep 120
audit | jq -c --arg t "$T1" 'select(.time > $t and (.type | IN("evidence.tools", "llm.request", "gate1.rca")))
  | [.type, (.data.offered // .data.tools // .data.confidence)]'
# expect evidence.tools [], llm.request ["submit_rca"], and gate1.rca low
```

The ticket's RCA has **Confidence:** low. If the model submitted an RCA, the line says why: Location ic-target is offline. Every tool is under **Gaps**.

```sh
target -n incident-copilot scale deploy/sensor --replicas=1
target -n incident-copilot rollout status deploy/sensor
fire ReadScopeOffline loadgen --end="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
sleep 10; icp logs deploy/control-plane -c control-plane | jq -c 'select(.msg == "evidence.tools") | .offered' | tail -1
# expect all four tools again: the checks run each time the Location comes online
```

## Clean up

```sh
kill $PF
make clear
```

Close the tickets this test opened.
