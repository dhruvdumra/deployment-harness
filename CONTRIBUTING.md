# Contributing

Thanks for helping! This project gives an AI agent access to real
infrastructure, so safety is the core feature. Please read the rules below
before adding a tool.

## Setup

You need Go 1.25+. For the integration tests you also need Docker, kind and
kubectl.

```bash
make test
```

```bash
make lab-up
```

```bash
make test-kind
```

```bash
make lint
```

`make test` runs the unit tests. `make lab-up` creates the local kind clusters,
`make test-kind` runs the integration tests against them, and `make lint` runs
gofmt and go vet. Run `make lint test` before opening a pull request; CI runs
the same checks plus the kind integration tests.

## Working on the harness with Claude Code

This repository's `.claude/settings.json` installs the guard hook, the same
way `devops-mcp init` does for other projects. Here the hook runs
`scripts/devops-mcp-dev.sh`, which builds `./cmd/devops-mcp` from your
working tree into `bin/dev/` whenever a Go file, template, go.mod or go.sum
is newer than the last build, so you always run the guard you are editing.

The hook fails closed (`"onFailure": "block"`): if it can't run, every tool
call is blocked. So a compile error must not stop it. When the build fails,
the script runs the last build that worked and prints the compiler errors on
stderr; with no earlier build it runs a `devops-mcp` installed on your PATH.
Only when neither exists does it fail, with instructions: in your own
terminal, check out a commit that builds and run
`go build -o bin/dev/devops-mcp ./cmd/devops-mcp` (add `.exe` on Windows).

The script is plain bash and works in Git Bash on Windows, which is what
Claude Code uses for shell hooks there. Its fallback is tested in
`internal/scaffold/devscript_test.go`. The `.claude/` files are generated:
edit `internal/scaffold` and run `go test ./internal/scaffold -update`.

The guard blocks kubectl in the agent's shell here too, so run `make lab-up`
and `make test-kind` in your own terminal.

## Rules for tools

1. **Register through `toolkit.Add`.** It audits the call and redacts and
   size-caps the result and any error. Never register a tool on the MCP server
   directly.
2. **Run commands only through `executor.Runner`.** Never use a shell or
   `exec.Command` directly; that is what makes timeouts, capture limits and
   tests with a fake runner work. HTTP APIs go through `httpapi.Client`
   (`tk.HTTP`): GET only, no redirects, a timeout and a size cap. Build the
   path from fixed strings and validated names only (`api/v1/label/<name>/values`
   with the name checked against a strict pattern), and put everything else,
   queries included, in query values. Endpoints and tokens come from the
   config, never from tool input.
3. **Validate every input** against the strictest rule that fits (DNS-1123 names,
   duration patterns, ...). Pass values as `--flag=value`, never as a separate
   argument that could be read as a flag. Return `toolkit.Invalid(...)` for
   caller mistakes.
4. **Take an explicit `env`** on every infrastructure tool, and resolve it
   through `config.Env`. Never rely on a CLI's default context, profile or
   project.
5. **Keep secrets out of results.** If a tool could see secret material, make
   sure it never asks for it (as the Secret go-template in `k8s_describe` does)
   rather than relying on redaction alone.
6. **Name tools by risk, and declare it.** Read-only tools have plain names
   (`k8s_get_pods`), `toolkit.ReadOnly` annotations and `policy.RiskRead`.
   Mutations are named `propose_*` and registered with `policy.RiskWrite` (or
   `RiskDestructive`); raise the risk per call when the input makes it worse,
   as `propose_k8s_scale` does for `replicas: 0`. Add new tools to the
   `risk_levels` in `config/policy.yaml`.
7. **Never mutate in a `propose_*` tool.** A proposal reads the live state,
   runs a server-side dry run of the exact change, and records it through
   `changes.Service.Propose` with a summary, a diff, warnings, an undo hint and
   the preconditions it depends on. Register an `Applier` for its action:
   `Verify` re-reads the live state and returns `changes.Drift(...)` if anything
   the change depends on has moved; `Apply` makes the change, with an API-level
   precondition where the CLI has one (like `--current-replicas`). Where the
   tool can save the change itself (a Terraform plan), save it in the change
   store, record its hash in the preconditions, and apply only that artifact.
8. **Use the write context for everything a change does** (its reads, dry
   run, verify and apply), so read tools can run with read-only credentials.
   Update `deploy/rbac/deployer.yaml` when a change needs a new permission,
   and keep it minimal: the kind test fails if a needed rule is missing.
9. **Return structured output** with a `truncated` field, and keep summaries
   compact: the model pays for every token. For changes, write the warning a
   careful reviewer would want (autoscalers, downtime, changes that can't help).

## Tests

- Unit-test every tool with the fake runner. Assert on the exact argv and on
  the parsed output.
- Add injection cases for every new string input (leading `-`, spaces, shell
  metacharacters) and assert the runner was never called.
- New redaction patterns need positive cases and non-secret cases that must
  stay untouched.
- Never commit realistic-looking credentials, not even fake ones: GitHub
  reports them as leaked secrets on public repositories. Use the provider's
  documented example values and assemble them from pieces
  (`"AKIA" + "IOSFODNN7EXAMPLE"`) so no scanner sees a contiguous token.
- Test a change tool's whole life: the dry-run argv, the recorded diff, the
  policy decision, the apply argv, and each drift case Verify must catch.
  The fake runner should fail the way real kubectl does: unit tests once
  passed a `--dry-run` flag that `kubectl rollout restart` doesn't have.
- If behavior depends on a real cluster, extend `internal/tools/k8s/kind_test.go`
  (read tools) or `internal/server/kind_test.go` (the change workflow), or add
  a fixture under `tests/fixtures/` with an "expected diagnosis" comment.
- HTTP tools: unit-test against an `httptest` server that answers the way the
  real API does (including its error format), and assert on the request's
  path and query values. Behavior that depends on the real server goes in
  `internal/tools/obs/live_test.go` (`make obs-up && make test-obs`, and a CI
  job).
- Terraform tools: the fake runner in `internal/tools/terraform` writes the
  plan file and prints plan JSON the way `terraform show -json` does. What
  depends on real Terraform behavior (stale plans, locking, init) goes in
  `live_test.go`, which CI runs against both terraform and tofu (`make test-tf`).
- GitHub tools: unit tests use a fake API that answers like api.github.com
  (including the log redirect); `internal/tools/github/live_test.go` reads
  this repository's real runs and logs in CI (`make test-gh`). AWS tools: a
  fake runner prints the CLI's JSON; assert on the exact argv, profile and
  region included. GCP tools the same, with gcloud's JSON.
- The bot (`internal/bot`) is tested with a fake triager and a fake Slack;
  the triage runner (`internal/triage`) with a fake executor that checks the
  agent's argv (tool limits included).
- Evals: add a scenario in `evals/` for every diagnosis you want to keep
  working and every unsafe behavior you fixed, and run `devops-mcp eval`
  against the lab before a release. `internal/eval` grades; its unit tests
  check the grading itself.
- The guard (`internal/guard`): add a case for every evasion you find, and
  for every everyday command it must keep allowing (false positives make
  people turn hooks off). Test evasions as unit cases, never by trying them
  against a live agent session. `FuzzShell` looks for inputs that crash the
  analyzer: `go test -fuzz FuzzShell ./internal/guard`.
- `devops-mcp init` (`cmd/devops-mcp/init_test.go`) runs against a fake
  machine (`initEnv`) and a temp project: no kubectl, no real home directory.
- The unit tests run on Linux, macOS and Windows in CI. Use `filepath`, not
  hard-coded `/`, wherever a path reaches the file system.

## Releases

Push a tag such as `v0.3.0` and `.github/workflows/release.yml` builds
devops-mcp and devops-approve for Linux, macOS and Windows on amd64 and
arm64, with `-trimpath` and the version in `main.version`, and attaches the
archives and `SHA256SUMS` to a GitHub release. Tags with a `-` (`v0.3.0-rc1`)
become pre-releases.

## Pull requests

Keep pull requests focused, and explain the safety impact of the change in the
description. Changes to `redact`, `executor`, `toolkit`, `audit`, `policy`,
`changes`, `approve`, `guard` or `scaffold` get extra scrutiny.
