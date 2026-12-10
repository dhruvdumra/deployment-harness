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
`make test-kind` runs the integration test against them, and `make lint` runs
gofmt and go vet. Run `make lint test` before opening a pull request; CI runs
the same checks plus the kind integration test.

## Rules for tools

1. **Register through `toolkit.Add`.** It audits the call and redacts and
   size-caps the result and any error. Never register a tool on the MCP server
   directly.
2. **Run commands only through `executor.Runner`.** Never use a shell or
   `exec.Command` directly; that is what makes timeouts, capture limits and
   tests with a fake runner work.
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
6. **Name tools by risk.** Read-only tools have plain names
   (`k8s_get_pods`) and `toolkit.ReadOnly` annotations. Mutations, from Phase 2
   on, are named `propose_*`, only create a pending change, and go through the
   policy engine.
7. **Return structured output** with a `truncated` field, and keep summaries
   compact: the model pays for every token.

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
- If behavior depends on a real cluster, extend `internal/tools/k8s/kind_test.go`
  or add a fixture under `tests/fixtures/` with an "expected diagnosis" comment.

## Pull requests

Keep pull requests focused, and explain the safety impact of the change in the
description. Changes to `redact`, `executor`, `toolkit` or `audit` get extra
scrutiny.
