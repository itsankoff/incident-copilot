# Manual test: The GitHub MCP server as an Evidence source

This test checks that an investigation reads a commit diff through the real GitHub MCP server and cites it, that only allowlisted tools are offered, and that a write-capable source is rejected and audited unless it is acknowledged (ADR 0002 D7, ADR 0003 D7 and D8). Run it whenever `internal/mcpclient`, `internal/controlplane/sources.go`, the RCA loop's prompt or tools, or the pinned MCP Go SDK change.

Steps 1 to 5 run the Control plane on your machine, with the local ticketing adapter: they need no cluster and open no GitHub issue. Step 6 repeats the check on the existing demo clusters and needs no `make down`.

## Before you start

- **A fine-grained GitHub token** with read-only **Contents**, **Pull requests**, and **Actions** on the repositories to read. For public repositories, a fine-grained token with "Public repositories" access and no added permissions is enough.
- **`.env.demo` at the repository root** with `OPENROUTER_API_KEY`. This test reads no other variable from it.
- **Go 1.25+, `curl`, and `jq`.**

Run every command from the repository root, in bash or zsh, in one shell.

## 1. The unit seams

```sh
go test ./internal/mcpclient ./internal/redact
go test ./internal/controlplane -run 'MCP|Allowlist|OwnLLM|NewSources|EvidenceSources|IntroducedBy|SensorSource' -v | grep -E '^(--- |ok|FAIL)'
```

All pass. They cover what a run against GitHub cannot show on demand: secrets in a tool description, in an error, and in a pre-signed URL.

## 2. Start the Control plane

```sh
RUN=$(mktemp -d)
go build -o "$RUN/incident-copilot" ./cmd/incident-copilot
printf 'GitHub token: '; read -rs GH_MCP; echo

NOTE='orders and inventory are built from the GitHub repository itsankoff/incident-copilot, branch master, path internal/demo. To find a code change, list the latest commits for that path, then read the newest one with detail full_patch.'
BASE="name: github, backend: github, scope: central, route: mcp, url: 'https://api.githubcopilot.com/mcp/', credential: IC_GITHUB_MCP_TOKEN, note: '$NOTE'"
TOOLS='[get_commit, list_commits, pull_request_read, actions_list, get_job_logs]'

start() { # NAME PORT SOURCES
  mkdir -p "$RUN/$1"
  ( set -a; . ./.env.demo; set +a; unset IC_GITHUB_REPO IC_GITHUB_TOKEN
    IC_GITHUB_MCP_TOKEN="$GH_MCP" IC_EVIDENCE_SOURCES="$3" \
    IC_LISTEN_ADDR=127.0.0.1:$2 IC_DEBUG_ADDR=127.0.0.1:$(($2 + 1)) \
    IC_STATE_PATH="$RUN/$1/state.db" IC_AUDIT_PATH="$RUN/$1/audit.jsonl" \
    IC_ALERTMANAGER_INSTANCE=manual IC_ALERTMANAGER_TOKEN=manual-test-token IC_ALERTMANAGER_LOCATION=ic-target \
    IC_LOCATIONS=ic-target:demo:no-sensor \
    exec "$RUN/incident-copilot" -role control-plane ) > "$RUN/$1/log" 2>&1
}
start main 18090 "[{$BASE, readOnlyCredential: true, tools: $TOOLS}]" & CP=$!
sleep 2; tail -1 "$RUN/main/log" | jq -r .msg                         # expect: control plane listening
jq -r .type "$RUN/main/audit.jsonl"                                  # expect: evidence.source.accepted
```

To run the GitHub MCP server yourself instead of using the hosted one, start `github-mcp-server http --read-only --toolsets repos,pull_requests,actions --listen-host 127.0.0.1 --port 18082` and use `http://127.0.0.1:18082/` as the `url`. Leave `--toolsets` out and the server never lists its Actions tools, whatever our headers ask for.

## 3. An investigation reads a commit and cites it

No Sensor is linked, so the Kubernetes tools fail and GitHub is the only source left.

```sh
curl -s -o /dev/null -w '%{http_code}\n' -H 'Authorization: Bearer manual-test-token' http://127.0.0.1:18090/webhook/alertmanager -d '{
  "version":"4","status":"firing","alerts":[{"status":"firing","fingerprint":"m1","startsAt":"'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'",
  "labels":{"alertname":"OrdersErrorsAfterCodeChange","severity":"warning","namespace":"demo","deployment":"orders"}}]}'   # expect 200
until grep -qE 'rca.posted|investigation.failed' "$RUN/main/log"; do sleep 3; done    # up to 5 minutes
jq -c 'select(.type == "evidence.source.listed") | .data' "$RUN/main/audit.jsonl"
jq -c 'select(.type == "evidence.query") | [.data.ref.callId, .data.ref.source, .data.tool, .data.arguments, .data.outcome]' "$RUN/main/audit.jsonl"
jq -c 'select(.type == "gate1.rca") | .data | {passed, confidence, introduced_by: .rca.introduced_by}' "$RUN/main/audit.jsonl"
open http://127.0.0.1:18090/tickets     # Linux: xdg-open
```

- `evidence.source.listed` offers exactly the five tools of `$TOOLS`, and `allowlistedButMissing` is `null`.
- `evidence.query` shows `get_commit` with its arguments and outcome `ok`, from source `github`.
- `introduced_by` has type `commit`, and its claims cite the `callId` of that `get_commit` query. The ticket shows it under **Introduced by**.

The free models behind `openrouter/free` vary. If one ends without `introduced_by`, or runs out of budget, start again with a new name and port, such as `start second 18094 …`, or set `IC_LLM_MODEL` to a stronger model.

## 4. A write-capable source is rejected unless acknowledged

Each start ends at once, with the reason in its log and its audit log.

```sh
rejected() { start "$1" 18190 "$2"; jq -r 'select(.type == "evidence.source.rejected") | .data.reason' "$RUN/$1/audit.jsonl"; }
rejected no-ack   "[{$BASE, tools: $TOOLS}]"                            # its credential can write: …
rejected no-tools "[{$BASE, acknowledgeWriteCapable: true, tools: []}]" # … needs a non-empty tool allowlist …
rejected twice    "[{$BASE, readOnlyCredential: true}, {name: gh2, backend: github, scope: central, route: mcp, url: 'https://mcp.example/', readOnlyCredential: true}]"   # … exactly one Evidence source
rejected relay    "[{name: gl, backend: gitlab, scope: central, route: relay}]"   # route relay is designed but not built yet
```

With both `acknowledgeWriteCapable: true` and `tools: $TOOLS`, the Control plane starts as in step 2.

## 5. Nothing leaked, and clean up

```sh
grep -cF "$GH_MCP" "$RUN"/*/audit.jsonl "$RUN"/*/log                   # expect 0 for every file
grep -cE '[?&]sig=[^[]' "$RUN"/*/audit.jsonl                           # expect 0 for every file
kill $CP; unset GH_MCP; rm -rf "$RUN"
```

## 6. On the demo clusters

Add `IC_GITHUB_MCP_TOKEN` and `IC_EVIDENCE_SOURCES` to `.env.demo`, as in [`.env.demo.example`](../../.env.demo.example), keeping the double quotes around the list. Then deploy and roll out a fault:

```sh
make control-plane VERSION=$(git rev-parse --short HEAD)-$(date +%s)
make fault F=crash-loop
kubectl --context kind-ic-control-plane -n incident-copilot logs deploy/control-plane -c control-plane -f | jq -c '[.msg, .tool, .ok]'
```

Expect `investigation.step` lines for both the Sensor's tools and `github_…` tools, then `rca.posted`. The fault opens a new Incident only if `orders` has none open. Finish with `make clear`.
