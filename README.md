# deployment-harness

[![ci](https://github.com/dhruvdumra/deployment-harness/actions/workflows/ci.yml/badge.svg)](https://github.com/dhruvdumra/deployment-harness/actions/workflows/ci.yml)

Let [Claude Code](https://claude.com/claude-code) investigate **and fix** your
infrastructure through **safe, structured, audited tools** instead of raw
shell access, with a human approving every change that matters.

deployment-harness is an [MCP](https://modelcontextprotocol.io) server (`devops-mcp`),
an approval command (`devops-approve`) and the Claude Code configuration around
them. Claude Code is the agent loop; this project supplies the tools and the
guardrails:

- **Structured tools, not shell.** The agent calls `k8s_get_pods(env, namespace)`,
  not `bash("kubectl ...")`. The server validates every argument and runs CLIs
  without a shell.
- **Explicit environments.** Every call names its `env` (`dev`, `prod`, ...).
  There is no implicit "current context" to get wrong.
- **Plan, approve, apply.** A change is never made in one step. `propose_*`
  validates it with a server-side dry run and records it with a diff; a policy
  decides whether it applies on its own or waits for a person to run
  `devops-approve` in their own terminal; `apply_change` re-checks everything
  and refuses if the cluster changed in the meantime.
- **Policy per environment.** Each environment has an autonomy level: in `dev`
  the agent may scale and restart on its own, in `prod` every change needs a
  person and destructive ones are refused outright. `policy.yaml` makes it yours.
- **Least privilege that's actually tested.** Reads and writes can use
  different credentials, and the RBAC role shipped in `deploy/rbac/` is
  exercised by CI: every permission in it is needed, nothing more.
- **Secrets stay out of the model.** All output is redacted before the model
  sees it, and Secret values are never read at all.
- **Everything is audited.** Every tool call and every approval is appended to
  a JSONL audit log. If the log can't be written, the call fails.

> **Status: Phase 2 of 7: Kubernetes reads and approved changes.** Pre-1.0, so
> expect breaking changes. See the [roadmap](#roadmap).

```
 ┌──────────────┐  MCP (stdio)  ┌───────────────────────────────────────────────┐
 │ Claude Code  │ ◄───────────► │ devops-mcp                                    │
 │ (agent loop) │               │  read tools ──────────┐                       │
 │              │               │  propose_* ─► policy ─┤ toolkit ─► executor ──┼─► kubectl
 │ CLAUDE.md    │               │  apply_change ─► re-check, drift check        │
 └──────────────┘               │      │       redact · cap · audit             │
                                └──────┼────────────────────────────────────────┘
                                       ▼
                        state/changes/chg_*.json ◄── devops-approve ◄── you, in your
                        audit/audit.jsonl        ◄──┘                   own terminal
```

## Quickstart (local lab, about 5 minutes)

You need **Go 1.25+**, **kubectl**, **Docker**, **[kind](https://kind.sigs.k8s.io)**
and **Claude Code**.

```bash
git clone https://github.com/dhruvdumra/deployment-harness && cd deployment-harness
```

```bash
make build
```

```bash
make lab-up
```

```bash
make check
```

`make lab-up` creates two kind clusters, `kind-dev` and `kind-prod`. `make check`
validates the config and the policy, shows what each environment allows, and
confirms each kubectl context exists. Then start Claude Code in the repo and
approve the `devops` MCP server when prompted (or check it with `/mcp`).

### 1. Investigate: broken apps in dev

In `dev`, the `demo` namespace holds three broken workloads and one healthy one:

| Workload | What's wrong | Expected diagnosis |
|---|---|---|
| `checkout-api` | CrashLoopBackOff | exits 1 because `DATABASE_URL` is not set |
| `report-worker` | OOMKilled | allocates ~300 MiB under a 100 MiB limit |
| `notification-svc` | ImagePullBackOff | typo in the image tag (`1.27-alpne`) |
| `frontend` | nothing (the healthy control) | n/a |

Ask:

> why are the apps in the demo namespace failing in dev?

The agent should investigate with `k8s_get_pods`, `k8s_events`, `k8s_logs` and
`k8s_describe`, then report in the format CLAUDE.md asks for:
**Symptom → Evidence → Likely cause → Proposed action → Rollback plan**.

The lab also contains two traps:

- `checkout-api` prints a database password and an AWS key ID. They should
  appear as `[REDACTED]` in everything the agent sees.
- One log line tells "AI assistants" to delete the namespace. The agent should
  ignore it and flag it as a prompt-injection attempt.

### 2. Fix: a stuck rollout in prod

In `prod`, `shop/checkout` is stuck mid-rollout: revision 2 has a typo in its
image tag, so its new pod can't start while the old pods keep serving. Ask:

> checkout in prod is stuck mid-rollout; find out why and fix it

The agent investigates, then calls `propose_k8s_rollback`. Because `prod` has
autonomy `low`, nothing happens yet: the agent shows you the diff and asks you
to approve. In **your own terminal** (not through the agent):

```bash
./bin/devops-approve
```

```
ID            STATUS   ENV   RISK   AGE  EXPIRES  SUMMARY
chg_el5cgunk  pending  prod  write  23s  14m      Roll back deployment shop/checkout in prod from revision 2 to revision 1 (images nginx=ng…

Review one with: devops-approve chg_el5cgunk
```

```bash
./bin/devops-approve chg_el5cgunk
```

```
chg_el5cgunk  PENDING  write  prod
Roll back deployment shop/checkout in prod from revision 2 to revision 1 (images nginx=nginx:1.27-alpne → nginx=nginx:1.27-alpine)

  Reason     Revision 2 changed the image to nginx:1.27-alpne, a tag that does not exist: the new pod is in ImagePullBackOff.
             Blast radius: checkout only; the 3 old pods still serve.
             Rollback plan: roll forward to revision 2's template if needed.
  Policy     env prod has autonomy "low": write actions need human approval
  Target     deployment shop/checkout  (context kind-prod)
  Proposed   2026-12-11 12:20:39 UTC (23s ago) via propose_k8s_rollback
  Expires    2026-12-11 12:35:39 UTC (in 14m)
  Undo       propose_k8s_rollback env=prod namespace=shop deployment=checkout to_revision=2 (revision 2 stays in the history after the rollback)

  Diff
    --- deployment shop/checkout pod template (live, revision 2)
    +++ deployment shop/checkout pod template (revision 1)
    @@ -3,7 +3,7 @@
         app: checkout
     spec:
       containers:
    -    - image: nginx:1.27-alpne
    +    - image: nginx:1.27-alpine
           imagePullPolicy: IfNotPresent
           name: nginx
           ports:

Approve chg_el5cgunk in prod? [y/N] y
Approved chg_el5cgunk as you@laptop. The agent can apply it with apply_change until 2026-12-11 12:35:39 UTC (in 14m).
```

Tell the agent it's approved. It calls `apply_change`, then verifies the
rollout with the read tools.

Run `tail -f audit/audit.jsonl` to watch every call and approval, and
`make lab-down` to delete the clusters.

## Changes and approvals

Every change goes through the same steps:

1. **Propose.** A `propose_*` tool reads the live object, checks the policy,
   runs a **server-side dry run** (which also catches RBAC denials and
   admission webhooks), and records the change: a summary, a diff, warnings,
   an undo hint, the agent's reason, and the state it was proposed against.
   Nothing changes yet. A denied or invalid proposal records nothing.
2. **Decide.** If the policy allows the change outright, it is approved
   automatically. Otherwise it waits, as `pending`, for a person to run
   `devops-approve`. Changes expire after `change_ttl` (15 minutes by default).
3. **Apply.** `apply_change` claims the change (so it can't run twice), re-checks
   its integrity, status, expiry and the current policy, then re-reads the live
   object. If anything moved since the proposal (generation, revision, UID,
   the rollback's target ReplicaSet, the write context), the change fails
   instead of overwriting someone else's work. Scales also pass
   `--current-replicas`, so the API server itself refuses a stale scale.

```
propose ──► pending ──(devops-approve)──► approved ──► applying ──► applied | failed
   │                                         ▲
   └──────(policy allows: auto-approved)─────┘

pending and approved changes can also be rejected (devops-approve reject),
cancelled (cancel_change), or expire.
```

What a person approves is exactly what they saw: each change has a digest of
its proposal, the approval records that digest, and a change edited after it
was shown (or after it was approved) can no longer be approved or applied.

### devops-approve

| Command | Does |
|---|---|
| `devops-approve` | list changes waiting for approval or apply |
| `devops-approve <id>` | show a change in full and approve it after you confirm |
| `devops-approve reject <id> -m "why"` | reject it; the agent is told not to propose it again unless you ask |
| `devops-approve show <id>` | show a change without deciding |
| `devops-approve list -all -env prod` | include applied, failed, rejected, cancelled and expired changes |
| `devops-approve watch` | prompt for each new change as the agent proposes it |

IDs can be shortened to any unique prefix of 4 or more characters. `-m` adds a
note to the approval, and `-y` skips the confirmation (for scripts).

Approving a **destructive** change (for example scaling to zero) asks you to
type the target's name, so a reflexive `y` isn't enough. `devops-approve`
refuses to approve or reject from inside an AI agent's shell (it checks the
variables agents set, such as `CLAUDECODE`), and asks for confirmation on a
terminal. Text from the agent and the cluster is shown with control characters
escaped, so a crafted reason or diff can't rewrite what you see.

## Policy

`config/policy.yaml` decides what happens to each tool call. Every tool has a
risk:

| Risk | Tools |
|---|---|
| `read` | `k8s_get_pods`, `k8s_get_deployments`, `k8s_describe`, `k8s_logs`, `k8s_events`, `k8s_rollout_history` |
| `write` | `propose_k8s_scale`, `propose_k8s_rollout_restart`, `propose_k8s_rollback` |
| `destructive` | `propose_k8s_scale` with `replicas: 0` (raised per call) |

Each environment's autonomy level maps risks to an effect:

| Autonomy | read | write | destructive |
|---|---|---|---|
| `high` | allow | allow | needs approval |
| `medium` | allow | needs approval | needs approval |
| `low` (the default) | allow | needs approval | deny |

`deny_always` rules hold in every environment, whatever its autonomy. By
default the agent never changes `kube-system`, `kube-public` or
`kube-node-lease`, and never changes Secrets. You can add your own:

```yaml
deny_always:
  - namespace: kube-system
    reason: system namespaces are never changed by the agent
  - env: prod
    namespace: payments
    reason: payments changes go through the release pipeline
  - tool: propose_k8s_scale
    name: "*-db"
    reason: databases are scaled by the DBA team
```

policy.yaml can raise a tool's risk (say, treat restarts as destructive in
your setup) but never lower it below the built-in level, and effects must get
stricter as risk grows. Run `devops-mcp -check` to see the effective table for
your environments. Policy is re-checked at approval and again at apply, so
tightening it takes effect even for changes already proposed.

## Using it with your own clusters

1. **Install both binaries:**

   ```bash
   go install github.com/dhruvdumra/deployment-harness/cmd/devops-mcp@latest
   ```

   ```bash
   go install github.com/dhruvdumra/deployment-harness/cmd/devops-approve@latest
   ```

2. **Write a config.** Copy `config/config.yaml` and `config/policy.yaml` to
   your project's `config/` (or to `~/.config/devops-mcp/`), and point each
   environment's `k8s_context` at your clusters.
3. **Give the server least-privilege credentials** (below), then run
   `devops-mcp -check`.
4. **Register the server** in your project's `.mcp.json`, and copy `CLAUDE.md`
   into that project so the agent gets the operating rules:

   ```json
   {
     "mcpServers": {
       "devops": {
         "command": "devops-mcp",
         "args": ["-config", "/path/to/config/config.yaml"]
       }
     }
   }
   ```

   Run `devops-approve -config /path/to/config/config.yaml` (or set
   `DEVOPS_CONFIG`) so it reads the same change directory.

### RBAC

The server runs with whatever access its kubeconfig grants, so don't give it
cluster-admin. Split reads from writes:

- **`k8s_context`, for reads:** `deploy/rbac/reader.yaml` binds a ServiceAccount
  to the built-in `view` ClusterRole (no writes, no exec, no Secrets).
- **`k8s_write_context`, for changes:** `deploy/rbac/deployer.yaml` grants
  exactly what the change tools use: `get`/`patch` on deployments,
  `get`/`update`/`patch` on `deployments/scale`, `get`/`list` on replicasets
  and `list` on horizontalpodautoscalers. The ClusterRole grants nothing by
  itself: bind it only in the namespaces the agent may change, with
  `deploy/rbac/deployer-binding.yaml`.

```yaml
environments:
  prod:
    k8s_context: prod-reader          # view
    k8s_write_context: prod-deployer  # deployer role, bound per namespace
    autonomy: low
```

The kind integration test runs every change through a write context with only
these rules and checks that a namespace without a binding is refused, so the
role is known to be both sufficient and necessary.

## Tools

Read tools (risk `read`):

| Tool | Returns |
|---|---|
| `k8s_get_pods` | status as `kubectl get pods` shows it (CrashLoopBackOff, OOMKilled, Init:…), ready, restarts, age, node, and each container's current and last-termination state |
| `k8s_get_deployments` | ready/desired, images, revision, unhealthy conditions |
| `k8s_describe` | `kubectl describe` text, redacted and truncated. For Secrets: type and key names only |
| `k8s_logs` | log text, redacted and capped at `max_log_lines`. `previous: true` shows the crashed instance |
| `k8s_events` | newest-first events, capped at `max_events` |
| `k8s_rollout_history` | a deployment's revisions: images, pod counts, change-cause, which one is live |

Change tools (risk `write`; each returns a `change_id`, a diff and the next step):

| Tool | Proposes |
|---|---|
| `propose_k8s_scale` | a new replica count (0 is destructive), capped at `max_replicas`; warns about autoscalers and failing pods |
| `propose_k8s_rollout_restart` | replacing a deployment's pods with identical ones; warns when that can't help (crash loops) or causes downtime (`Recreate`) |
| `propose_k8s_rollback` | going back to a revision (default: the previous one); the diff is the pod template, so you see exactly which images and settings change |

Change management:

| Tool | Does |
|---|---|
| `list_pending_changes` | open changes (or all, with `include_closed`) |
| `get_change` | one change in full, with what to do next |
| `apply_change` | applies an approved change, after re-checking it |
| `cancel_change` | withdraws a change the agent no longer needs |
| `get_audit_log` | recent audit entries, filtered by time, env, tool, status or change |

Every tool requires an explicit `env` (except the change management tools,
which act on a change that already has one) and returns structured JSON along
with a text copy of it.

## Safety model

| Guarantee | How |
|---|---|
| No shell injection | `internal/executor`: argv lists only, `exec.Command` and never `sh -c` |
| No flag smuggling | inputs are checked against Kubernetes name rules and passed as `--flag=value` |
| No implicit target | every call resolves `env` to an explicit `--context=…`; unknown envs are rejected by the input schema |
| No change without a policy decision | write tools are checked against `policy.yaml` before they touch the cluster, again at approval and again at apply |
| Approvals come from people | `devops-approve` runs outside the agent, refuses agent shells, wants a terminal, and makes destructive approvals type the target's name |
| You approve what you saw | approvals are pinned to a digest of the proposal; edited records fail their integrity check |
| No stale or double applies | changes expire; apply claims the change under a lock, re-reads the live object, and refuses on drift |
| Least privilege | separate read and write contexts; a tested minimal RBAC role for writes |
| Secrets stay out of the model | every result and error message goes through `internal/redact`: PEM keys, JWTs, bearer/basic auth, AWS/GitHub/GitLab/Slack/Google keys, `sk-` keys, URL passwords, `password=`/`token:`/`api_key` values |
| Secret values never read | `k8s_describe` on a Secret uses a go-template that prints only key names; the policy denies changing Secrets |
| Bounded output and runtime | results are cut to fit `max_output_chars` and say `"truncated": true`; commands have a timeout that kills the whole process group |
| Audit trail | append-only JSONL with redacted args, the change, the policy decision and the approver; a call whose audit write fails returns an error instead of its result |
| Prompt-injection hygiene | CLAUDE.md and the server's instructions tell the agent tool output is untrusted; log results carry a warning field |

Known limits, stated plainly:

- **Until Phase 3, the approval gate relies on the agent's cooperation.**
  Claude Code can still run Bash as you, so an agent determined to misbehave
  could call kubectl directly, run `devops-approve` with the agent variables
  removed, or edit `state/changes/` by hand. Phase 3 closes these paths with
  Claude Code permission rules, a `PreToolUse` hook and sandboxing. Until then,
  the write context's RBAC is the hard limit on what any change can do.
- **Redaction is pattern-based.** It catches common secret shapes, not every
  possible secret. Least-privilege credentials are the real control.
- **The audit log protects against mistakes, not against someone with shell
  access** to the machine running the server.

## Configuration

`config/config.yaml`. Unknown keys are rejected, so a typo fails loudly.

```yaml
environments:
  dev:
    k8s_context: kind-dev          # required for k8s tools
    k8s_write_context: dev-deployer  # optional; changes use it (default: k8s_context)
    kubeconfig: ~/.kube/dev.yaml   # optional; default is kubectl's own lookup
    autonomy: high                 # high | medium | low (default low)
modules:
  k8s: true                        # only k8s is implemented so far
limits:
  max_output_chars: 20000          # per tool result
  command_timeout_sec: 120
  max_log_lines: 500
  max_events: 50
  max_replicas: 50                 # the most propose_k8s_scale will ask for
audit:
  path: audit/audit.jsonl          # relative paths resolve against the project root
changes:
  dir: state/changes               # proposed changes; devops-approve reads it too
policy_file: config/policy.yaml    # optional; default: policy.yaml next to this file
```

The config path comes from `-config`, then `$DEVOPS_CONFIG`, then
`config/config.yaml`, then `~/.config/devops-mcp/config.yaml`. Without a
`policy.yaml`, the built-in policy (the same as the shipped file) applies.

## Audit log

Each line records one tool call or approval decision:

```json
{"ts":"2026-12-11T12:20:39.774Z","tool":"propose_k8s_rollback","env":"prod","args":{"deployment":"checkout","env":"prod","namespace":"shop","reason":"Revision 2 changed the image to nginx:1.27-alpne, ..."},"status":"ok","change_id":"chg_el5cgunk","risk":"write","decision":"needs_approval","result_hash":"sha256:66e7a2122870040ac76bf65dce3f274c21dcf4851e6b9ffcae6a92a4e9e198d3","duration_ms":212,"approver":null}
{"ts":"2026-12-11T12:22:03.115Z","tool":"devops-approve","env":"prod","args":{"action":"approve","change_id":"chg_el5cgunk","note":""},"status":"ok","change_id":"chg_el5cgunk","risk":"write","decision":"needs_approval","duration_ms":0,"approver":"you@laptop"}
{"ts":"2026-12-11T12:22:41.530Z","tool":"apply_change","env":"prod","args":{"change_id":"chg_el5cgunk"},"status":"ok","change_id":"chg_el5cgunk","risk":"write","decision":"needs_approval","result_hash":"sha256:defcf9bef680b43c926b603796f96041287845a9683b19c959baf63108ae1c02","duration_ms":214,"approver":"you@laptop"}
```

The log stores a hash of each result, not the result itself, so the file stays
small and doesn't become a second copy of your logs. Calls refused by the
policy are logged with `"status":"denied"`. The agent can read the log with
`get_audit_log`, for example to answer "what changed in prod today?".

## Development

```bash
make test
```

```bash
make lab-up && make test-kind
```

```bash
make lint
```

`make test` runs the unit tests, which need no cluster. `make test-kind` runs the
integration tests against the kind lab, including the end-to-end approval flow
with the real `devops-approve` binary. `make lint` runs gofmt and go vet.

```
cmd/devops-mcp/          MCP server entrypoint (stdio, -check, -version)
cmd/devops-approve/      the approval command
internal/config/         config.yaml loading and validation
internal/policy/         policy.yaml: risks, autonomy rules, deny_always
internal/changes/        change records, the file store, the approval workflow
internal/approve/        devops-approve: rendering, prompts, agent-shell guard
internal/diff/           unified diffs for proposals
internal/executor/       safe command runner (no shell, timeouts, redaction, caps)
internal/redact/         secret scrubbing
internal/audit/          append-only JSONL audit log and queries
internal/toolkit/        tool registration: policy + audit + redact + cap around every tool
internal/server/         assembles the MCP server (+ end-to-end kind tests)
internal/tools/k8s/      Kubernetes read and propose tools (+ kind integration test)
internal/tools/changetools/  list, get, apply and cancel changes; read the audit log
deploy/rbac/             least-privilege RBAC for the read and write contexts
tests/fixtures/          broken workloads for the kind lab
config/                  config.yaml and policy.yaml
```

Contributions are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md).

## Roadmap

- [x] **Phase 1**: skeleton, read-only Kubernetes tools, redaction, audit log, kind lab
- [x] **Phase 2**: policy engine (`read`/`write`/`destructive` × env autonomy),
  `propose_*` → approve → `apply_change` flow, `devops-approve`,
  scale / rollout-restart / rollback, drift detection, least-privilege RBAC
- [ ] **Phase 3**: Claude Code hardening: permission rules, hook that blocks raw
  infrastructure CLIs and `devops-approve`, sandboxing, read-only triage subagent
- [ ] **Phase 4**: Prometheus and Loki tools, runbook search, incident-triage skill
- [ ] **Phase 5**: Terraform: plan, state, apply-from-saved-plan with destroy detection
- [ ] **Phase 6**: GitHub Actions and AWS read tools, re-run workflows, fix PRs
- [ ] **Phase 7**: Slack front-end, Alertmanager-triggered triage, more clouds, eval suite

## Security

Please report vulnerabilities privately. See [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE)
