# Manual test: ServiceNow tickets

This test checks the ServiceNow ticketing adapter: one ServiceNow incident per Incident, later Signals as work notes, a human's cancel stopping the Incident, and a recurrence that names the earlier incident. `curl` stands in for Alertmanager, so you need no cluster. Run it whenever the adapter or its configuration changes.

**Steps 3 to 7 need a real ServiceNow instance.** Steps 1 and 2 need none. No step has been run against a real instance yet: the adapter was built and tested against a fake Table API server only (`internal/servicenow/servicenowtest`).

## Before you start

- **Go 1.25+, `curl`, and `jq`.**
- For steps 3 to 7, **a non-production ServiceNow instance**, and in it:
  - A local account for incident-copilot that may use the Table API with basic authentication, and may read and create records in `incident` and write their `short_description`, `description`, `work_notes`, `state`, `close_code`, and `close_notes`. The `itil` role usually covers this.
  - Its resolution codes: the choices of `close_code` in the `incident` table. They differ between instances. If `No resolution provided` is not one of them, set `IC_SERVICENOW_CLOSE_CODE` to one that is.
  - No other mandatory field on new incidents, such as a caller. The adapter does not fill those in, and an instance that enforces them refuses the ticket.

## 1. The automated tests

```sh
go test ./internal/servicenow/... ./internal/github ./internal/localtickets
go test ./internal/controlplane -run 'ServiceNow'
```

Expect `ok` for each. The first line runs the same adapter contract against all three adapters.

## 2. The configuration refuses mistakes

```sh
RUN=$(mktemp -d)
go build -o "$RUN/incident-copilot" ./cmd/incident-copilot
cp_env() {
  env IC_LISTEN_ADDR=127.0.0.1:18090 IC_DEBUG_ADDR=127.0.0.1:18091 \
    IC_STATE_PATH="$RUN/state.db" IC_AUDIT_PATH="$RUN/audit.jsonl" \
    IC_ALERTMANAGER_INSTANCE=ic-target-alertmanager IC_ALERTMANAGER_TOKEN=manual-test-token \
    IC_ALERTMANAGER_LOCATION=ic-target "$@" "$RUN/incident-copilot" -role control-plane
}
SN=(IC_SERVICENOW_URL=https://example.invalid IC_SERVICENOW_USER=copilot)
cp_env "${SN[@]}"                                                       # set all three, or none
cp_env "${SN[@]}" IC_SERVICENOW_CREDENTIAL=not-a-variable                   # want the name of a set environment variable …
cp_env "${SN[@]}" IC_SERVICENOW_CREDENTIAL=PW PW=x IC_GITHUB_REPO=o/r       # choose one ticketing system
cp_env IC_SERVICENOW_URL=http://example.invalid IC_SERVICENOW_USER=copilot IC_SERVICENOW_CREDENTIAL=PW PW=x   # want the instance's https URL …
```

Each exits at once with a `fatal:` line that holds the text in the comment. None prints `not-a-variable`.

## 3. Start against the instance (needs a real instance)

```sh
export IC_SERVICENOW_URL=https://<instance>.service-now.com IC_SERVICENOW_USER=<account>
export IC_SERVICENOW_CREDENTIAL=SN_PASSWORD
read -rs SN_PASSWORD; export SN_PASSWORD      # type the password; it is not echoed
cp_env > "$RUN/control-plane.log" 2>&1 &
CP=$!
sleep 1; jq -c '{msg, ticketing}' "$RUN/control-plane.log"   # expect "control plane listening", "servicenow"
```

## 4. Open and join (needs a real instance)

```sh
NOW=$(date -u +%Y-%m-%dT%H:%M:%SZ)
send() {  # send <alertname> <fingerprint> [status]
  curl -s -o /dev/null -w '%{http_code}\n' -H 'Authorization: Bearer manual-test-token' \
    http://127.0.0.1:18090/webhook/alertmanager -d '{"version":"4","alerts":[{"status":"'"${3:-firing}"'",
    "labels":{"alertname":"'"$1"'","severity":"critical","namespace":"demo","deployment":"orders"},
    "startsAt":"'"$NOW"'","endsAt":"0001-01-01T00:00:00Z","generatorURL":"http://prometheus.example/graph","fingerprint":"'"$2"'"}]}'
}
send KubePodCrashLooping aaa               # 200
send KubeDeploymentReplicasMismatch bbb    # 200
jq -r 'select(.msg | startswith("ticket.")) | [.msg, .ref, .kind] | @tsv' "$RUN/control-plane.log"
```

Expect one `ticket.created` with a ref such as `INC0010001`, then one `ticket.commented` with the kind `join`. In ServiceNow, that incident:

- has the short description `[critical] KubePodCrashLooping on ic-target/demo/Deployment/orders`;
- lists the first Signal in its description, with its line breaks kept;
- has one **work note**, `Signal joined: …`, and no customer-visible comment.

The text is markdown, which ServiceNow shows as written.

## 5. A work note approves nothing (needs a real instance)

Add the work note `/approve` to the incident by hand and wait 90 seconds, for one Sweep. Expect no new line in the log and no new work note.

## 6. A human cancels, and the problem recurs (needs a real instance)

Set the incident's state to **Canceled** and wait up to a minute:

```sh
jq -c 'select(.type == "triage.decision") | .data' "$RUN/audit.jsonl" | tail -1
# expect "kind":"close", a reason that says a human closed it, and "ticketReason":"cancelled"
send KubePodCrashLooping ccc               # 200
```

A second incident opens. Its description starts with `**Recurrence of:** Incident 1, ticket INC…`, with the first incident's number. The first incident gets no further work note. Repeat with **Resolved** instead of Canceled, and expect `"ticketReason":"resolved"`.

## 7. incident-copilot closes an idle ticket (needs a real instance)

Send the last alert again as `resolved`, with `send KubePodCrashLooping <fingerprint> resolved`. The incident gets a work note that says **Resolved** and stays open in ServiceNow. Leave the Control plane running for 24 hours. Then expect a work note that starts with `**Closing:**`, and the incident in the state Resolved with your resolution code.

If the log shows `sweep: … resolve INC…` instead, the instance refused the change. Stop the Control plane before you look into it: every Sweep adds the closing note again.

To check a full RCA as a work note, also set `OPENROUTER_API_KEY` and a Sensor, as in [the two-cluster test](two-cluster-demo.md). Check that the note is not cut short.

## Clean up

```sh
kill $CP; rm -rf "$RUN"; unset SN_PASSWORD
```

Cancel the incidents the run created.
