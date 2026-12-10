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
- From Phase 2: bypassing the policy engine or the approval flow

## Supported versions

Before 1.0, only the latest commit on `main` gets fixes.
