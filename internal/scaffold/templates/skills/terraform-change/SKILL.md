---
name: terraform-change
description: Apply a Terraform (or OpenTofu) change through the devops MCP server: read the state, preview the plan, propose the saved plan with a reason an approver can judge, and apply exactly that plan once approved. Use when infrastructure managed by Terraform should change, or to check whether it drifted from its configuration.
---

# Change infrastructure with Terraform

The configuration in the repository says what the infrastructure should be;
a plan says what applying it would do. Never apply what you haven't seen
planned, and never run terraform or tofu in a shell: the guard blocks it, and
the tools are what keep the plan, the approval and the audit log together.

## 1. Pick the environment and the root module

Use the environment the user named; if they didn't, ask. Each environment
lists its root modules in `terraform_dirs`; pass `dir` when it has more than
one. In `prod`, say you are about to plan a production change.

## 2. Understand the current state

- `tf_state_list` for what Terraform manages there (filter with a prefix such
  as `module.vpc`).
- `tf_state_show` for one resource's attributes. Sensitive attributes are
  hidden and secrets redacted: don't try to recover them.

## 3. Preview

`tf_plan` shows what applying would do without recording anything:

- the counts: to add, to change, to replace, to destroy;
- **drift**: resources changed outside Terraform since the last apply. An
  apply puts them back as configured, undoing those manual changes. Ask the
  user whether that is intended before going on;
- the plan text.

Read it the way a reviewer would. Replacements destroy the old resource:
for a database, a disk or a bucket that means its data. If the plan does more
than the user asked for, stop and say so rather than proposing it.

`targets` limits the plan to some resources. Use it only for an exceptional
reason, and say why: the rest of the configuration stays unapplied.

## 4. Propose

`propose_tf_apply` plans again, saves the plan and records it as a change.
Give a `reason` the approver can judge alone: what changes and why, and in
`prod` the blast radius and the rollback plan. Terraform has no undo: the
rollback plan is reverting the configuration and applying again, and data in
destroyed resources only comes back from backups.

A plan that destroys or replaces anything is **destructive**. With the
default policy that needs a person's approval everywhere and is refused in
`prod`; say so plainly instead of looking for another way.

## 5. Approve and apply

- `status: approved`: apply with `apply_change`.
- `status: pending`: show the user the summary, the plan and the warnings,
  and ask them to run `devops-approve <change_id>` in their own terminal.
  Never run it yourself.
- Denied: stop, and tell the user what was denied and why.

`apply_change` applies exactly the saved plan. If someone changed the state
in the meantime, Terraform refuses the stale plan: preview again and propose
a new change, don't retry the old one.

## 6. Verify and report

After applying, `tf_plan` should show no changes, and `tf_state_list` the
resources you expected. Report what changed (the counts and the notable
resources), the `change_id`, and what a person should do next (merge the
configuration change if it isn't merged yet).
