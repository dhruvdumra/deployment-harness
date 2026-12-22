# Security policy

deployment-harness gives an AI agent access to infrastructure, so we treat
weaknesses in its guardrails as security issues.

## Reporting a vulnerability

Please **do not open a public issue**. Report it privately through GitHub's
[private vulnerability reporting](https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing-information-about-vulnerabilities/privately-reporting-a-security-vulnerability):
on the repository, open **Security → Report a vulnerability**.

Include what you found, how to reproduce it, and the impact you expect. We aim
to acknowledge reports within a few days.

## In scope

- Ways to make a tool run a command, flag or target other than the one intended
  (argument injection, env/context confusion)
- Secret material reaching tool output despite redaction, or Secret values being
  read at all
- Bypassing the audit log, or making a tool call without an audit entry
- Bypassing the policy engine: a call that should be denied or need approval
  but isn't
- Applying a change that was not approved, was approved in a different form
  than the one applied, expired, or was applied twice
- Making `devops-approve` show something other than what will be applied
  (for example through terminal escape sequences in a reason or diff)
- Getting `devops-approve` to approve or reject without a person at a
  terminal, or from a process an AI agent started, on Linux or macOS
- Making a Prometheus or Loki tool send a request other than a GET to the
  configured endpoint and the tool's own path (another host, another path,
  a header), sending a bearer token anywhere else (a redirect, say), or
  returning more than the configured caps
- Making `runbook_get` open a file that isn't a runbook in a configured
  directory
- Getting `apply_change` to apply a Terraform plan other than the saved plan
  that was approved, a plan that destroys or replaces resources without the
  change being `destructive`, or any Terraform command in a directory that
  isn't one of the environment's `terraform_dirs`
- Reading or writing a saved plan from the agent's shell or file tools
- Making a GitHub tool reach a repository that isn't in the environment's
  `github_repos`, send the GitHub token to any host but the configured API,
  or re-run a workflow without an approved change
- Making an AWS or GCP tool run with credentials other than the
  environment's `aws_profile` or `gcp_project` and `gcp_configuration`, or
  run anything but its read-only calls
- Getting `devops-mcp bot` to investigate without a valid Alertmanager token
  or Slack signature, to post anywhere but Slack, or to run an investigation
  with more than the devops read tools (a shell, file edits, proposals,
  `apply_change`)

### The guard

Phase 3 closed the paths that were out of scope before: an agent using its
own shell to run kubectl, run `devops-approve`, or edit the change files. The
guard (`devops-mcp guard`, the Claude Code hook) is now in scope. Report:

- a shell command the guard allows that runs a guarded CLI against
  infrastructure, runs `devops-approve`, writes the change store or the audit
  log, or reads credentials, through any spelling, wrapper, expansion,
  script or make target it claims to follow;
- a crash, hang or malformed input that makes the guard allow a call instead
  of blocking it;
- an edit to the config, the policy or Claude Code's settings that the guard
  lets through without asking;
- settings written by `devops-mcp init` that leave a gap the README says is
  closed.

Out of scope, because the README states these limits: a program the agent
writes that talks to an API directly (the sandbox, credentials the agent's
shell can't read, and RBAC are the boundaries there, not the guard); anything
that needs the user to turn hooks off, allow the command in `guard.allow`, or
run the agent unsandboxed; and the ancestry check on Windows, where only the
agent variables and the terminal requirement apply.

Also out of scope, for the same reason: data a PromQL or LogQL query can see
although a `deny_always` rule hides its namespace from reads (namespace rules
don't parse queries; deny the tools or scope their credentials), content
in your own runbooks, which is trusted like CLAUDE.md, and code a Terraform
configuration runs when it is planned (providers, data sources, external
programs): the configuration is part of what a person reviews, and the
server's credentials bound what a plan can do.

## Supported versions

Before 1.0, only the latest commit on `main` gets fixes.
