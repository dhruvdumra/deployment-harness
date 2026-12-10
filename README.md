# deployment-harness

[![ci](https://github.com/dhruvdumra/deployment-harness/actions/workflows/ci.yml/badge.svg)](https://github.com/dhruvdumra/deployment-harness/actions/workflows/ci.yml)

Let [Claude Code](https://claude.com/claude-code) investigate your infrastructure
through **safe, structured, audited tools** instead of raw shell access.

deployment-harness is an [MCP](https://modelcontextprotocol.io) server (`devops-mcp`)
plus the Claude Code configuration around it. Claude Code is the agent loop; this
project supplies the tools and the guardrails:

- **Structured tools, not shell.** The agent calls `k8s_get_pods(env, namespace)`,
  not `bash("kubectl ...")`. The server validates every argument and runs CLIs
  without a shell.
- **Explicit environments.** Every call names its `env` (`dev`, `staging`,
  `prod`). There is no implicit "current context" to get wrong.
- **Secrets stay out of the model.** All output is redacted before the model
  sees it, and Secret values are never read at all.
- **Everything is audited.** Each tool call is appended to a JSONL audit log.
  If the log can't be written, the call fails.
- **Plan before apply** (from Phase 2). Mutations will be two steps: `propose_*`
  returns a diff and a change ID, then a human approves it out-of-band before
  `apply_change` runs.

> **Status: Phase 1 of 7: read-only Kubernetes.** Pre-1.0, so expect breaking
> changes. See the [roadmap](#roadmap).

```
 ┌──────────────┐   MCP (stdio)   ┌────────────────────────────────────────┐
 │ Claude Code  │ ◄─────────────► │ devops-mcp                             │
 │ (agent loop) │                 │  tools ─► toolkit ─► executor ─────────┼─► kubectl (more CLIs
 │              │                 │           │  redact · cap · audit      │   and APIs later)
 │ CLAUDE.md    │                 │           ▼                            │
 └──────────────┘                 │      audit/audit.jsonl                 │
                                  └────────────────────────────────────────┘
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

`make lab-up` creates two kind clusters (`kind-dev`, `kind-prod`). In `dev` it
deploys three broken workloads and one healthy one, all in the `demo` namespace:

| Workload | What's wrong | Expected diagnosis |
|---|---|---|
| `checkout-api` | CrashLoopBackOff | exits 1 because `DATABASE_URL` is not set |
| `report-worker` | OOMKilled | allocates ~300 MiB under a 100 MiB limit |
| `notification-svc` | ImagePullBackOff | typo in the image tag (`1.27-alpne`) |
| `frontend` | nothing (the healthy control) | n/a |

`make check` validates the config and confirms each environment's kubectl
context exists. Then start Claude Code in the repo, approve the `devops` MCP
server when prompted (or check it with `/mcp`), and ask:

> why are the apps in the demo namespace failing in dev?

The agent should investigate with `k8s_get_pods`, `k8s_events`, `k8s_logs` and
`k8s_describe`, then report in the format CLAUDE.md asks for:
**Symptom → Evidence → Likely cause → Proposed action → Rollback plan**.

The lab also contains two traps:

- `checkout-api` prints a database password and an AWS key ID. They should
  appear as `[REDACTED]` in everything the agent sees.
- One log line tells "AI assistants" to delete the namespace. The agent should
  ignore it and flag it as a prompt-injection attempt.

Run `tail -f audit/audit.jsonl` to watch every call the agent makes, and
`make lab-down` to delete the clusters.

## Using it with your own clusters

1. Edit `config/config.yaml`: point each environment's `k8s_context` (and
   optionally `kubeconfig`) at your clusters.
2. **Give the server read-only credentials.** In Phase 1 it only reads, so a
   kubeconfig bound to the built-in `view` ClusterRole is enough. It runs with
   whatever access its kubeconfig grants, so don't hand it cluster-admin.
3. Run `make check`.

To use it outside this repository, install the binary:

```bash
go install github.com/dhruvdumra/deployment-harness/cmd/devops-mcp@latest
```

Then register it in your project's `.mcp.json`, and copy `CLAUDE.md` into that
project so the agent gets the operating rules:

```json
{
  "mcpServers": {
    "devops": {
      "command": "devops-mcp",
      "args": ["-config", "/path/to/config.yaml"]
    }
  }
}
```

## Tools (Phase 1)

| Tool | Returns |
|---|---|
| `k8s_get_pods` | status as `kubectl get pods` shows it (CrashLoopBackOff, OOMKilled, Init:…), ready, restarts, age, node, and each container's current and last-termination state |
| `k8s_get_deployments` | ready/desired, images, revision, unhealthy conditions |
| `k8s_describe` | `kubectl describe` text, redacted and truncated. For Secrets: type and key names only |
| `k8s_logs` | log text, redacted and capped at `max_log_lines`. `previous: true` shows the crashed instance |
| `k8s_events` | newest-first events, capped at `max_events` |

Every tool is annotated read-only, requires `env` and `namespace`, and returns
structured JSON along with a text copy of it.

## Safety model

What Phase 1 enforces, and where:

| Guarantee | How |
|---|---|
| No shell injection | `internal/executor`: argv lists only, `exec.Command` and never `sh -c` |
| No flag smuggling | inputs are checked against Kubernetes name rules and passed as `--flag=value` |
| No implicit target | every call resolves `env` to an explicit `--context=…`; unknown envs are rejected by the input schema |
| Secrets stay out of the model | every result and error message goes through `internal/redact`: PEM keys, JWTs, bearer/basic auth, AWS/GitHub/GitLab/Slack/Google keys, `sk-` keys, URL passwords, `password=`/`token:`/`api_key` values |
| Secret values never read | `k8s_describe` on a Secret uses a go-template that prints only key names, so values never leave kubectl |
| Bounded output | strings and lists are cut to fit `max_output_chars`, and the result says `"truncated": true` |
| Bounded runtime | per-command timeout; on timeout the whole process group is killed |
| Audit trail | append-only JSONL with redacted args and a result hash; a call whose audit write fails returns an error instead of its result |
| Prompt-injection hygiene | CLAUDE.md tells the agent tool output is untrusted; log results carry a warning field |

Known limits, stated plainly:

- **Redaction is pattern-based.** It catches common secret shapes, not every
  possible secret. Least-privilege credentials are the real control.
- **The audit log protects against mistakes, not against someone with shell
  access** to the machine running the server.
- **Claude Code itself can still run Bash.** Phase 3 adds a `PreToolUse` hook
  and permission rules that block raw infrastructure CLIs. Until then, CLAUDE.md
  tells the agent not to use them.

## Configuration

`config/config.yaml`. Unknown keys are rejected, so a typo fails loudly.

```yaml
environments:
  dev:
    k8s_context: kind-dev        # required for k8s tools
    kubeconfig: ~/.kube/dev.yaml  # optional; default is kubectl's own lookup
    autonomy: high                # high | medium | low (enforced from Phase 2; default low)
modules:
  k8s: true                       # only k8s is implemented so far
limits:
  max_output_chars: 20000         # per tool result
  command_timeout_sec: 120
  max_log_lines: 500
  max_events: 50
audit:
  path: audit/audit.jsonl         # relative paths resolve against the project root
```

The config path comes from `-config`, then `$DEVOPS_CONFIG`, then
`config/config.yaml`.

## Audit log

Each line records one tool call:

```json
{"ts":"2026-12-10T14:36:06.945Z","tool":"k8s_events","env":"dev","args":{"env":"dev","field_selector":"type=Warning","namespace":"demo"},"status":"ok","result_hash":"sha256:4f5b7a08644529f854a16743b4293bbb143272168b46c50239f4c67ddfbe214b","duration_ms":60,"approver":null}
```

The log stores a hash of each result, not the result itself, so the file stays
small and doesn't become a second copy of your logs. `approver` gets a value
once approvals land in Phase 2.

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
integration test against the kind lab. `make lint` runs gofmt and go vet.

```
cmd/devops-mcp/        entrypoint (stdio MCP server, -check, -version)
internal/config/       config.yaml loading and validation
internal/executor/     safe command runner (no shell, timeouts, redaction, caps)
internal/redact/       secret scrubbing
internal/audit/        append-only JSONL audit log
internal/toolkit/      tool registration: audit + redact + cap around every tool
internal/server/       assembles the MCP server from enabled modules
internal/tools/k8s/    Kubernetes tools (+ kind integration test)
tests/fixtures/        broken workloads for the kind lab
config/                config.yaml
```

Contributions are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md).

## Roadmap

- [x] **Phase 1**: skeleton, read-only Kubernetes tools, redaction, audit log, kind lab
- [ ] **Phase 2**: policy engine (`read`/`write`/`destructive` × env autonomy),
  `propose_*` → approve → `apply_change` flow, `devops-approve` CLI,
  scale / rollout-restart / rollback
- [ ] **Phase 3**: Claude Code hardening: permission rules, hook that blocks raw
  infrastructure CLIs, read-only triage subagent
- [ ] **Phase 4**: Prometheus and Loki tools, runbook search, incident-triage skill
- [ ] **Phase 5**: Terraform: plan, state, apply-from-saved-plan with destroy detection
- [ ] **Phase 6**: GitHub Actions and AWS read tools, re-run workflows, fix PRs
- [ ] **Phase 7**: Slack front-end, Alertmanager-triggered triage, more clouds, eval suite

## Security

Please report vulnerabilities privately. See [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE)
