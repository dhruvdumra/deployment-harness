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

Out of scope until Phase 3 (and documented in the README): an agent that
deliberately uses its own shell to run kubectl, run devops-approve with the
agent variables removed, or edit the change files directly. Phase 3 adds the
Claude Code permission rules, hook and sandboxing that close those paths.

## Supported versions

Before 1.0, only the latest commit on `main` gets fixes.
