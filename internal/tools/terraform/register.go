package terraform

import (
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

// Register adds the Terraform tools when the module is on and some
// environment has terraform_dirs.
func Register(tk *toolkit.Toolkit) {
	cfg := tk.Config
	if !cfg.Modules.Terraform {
		return
	}
	some := false
	for _, n := range cfg.EnvNames() {
		some = some || len(cfg.Environments[n].TerraformDirs) > 0
	}
	if !some {
		return
	}
	t := New(tk)

	toolkit.Add(tk, policy.RiskRead, &mcp.Tool{
		Name:        "tf_state_list",
		Description: "List the resources in a Terraform root module's state (addresses), optionally under a prefix such as module.vpc.",
		InputSchema: toolkit.InputSchema[StateListInput](tk, nil),
		Annotations: toolkit.ReadOnly("Terraform state list"),
	}, t.StateList)

	toolkit.Add(tk, policy.RiskRead, &mcp.Tool{
		Name:        "tf_state_show",
		Description: "Show one resource's attributes from the Terraform state (sensitive attributes hidden, secrets redacted).",
		InputSchema: toolkit.InputSchema[StateShowInput](tk, nil),
		Annotations: toolkit.ReadOnly("Terraform state show"),
	}, t.StateShow)

	toolkit.Add(tk, policy.RiskRead, &mcp.Tool{
		Name: toolPlan,
		Description: "Preview what applying a Terraform root module would change: counts of resources to add, change, " +
			"replace and destroy, what drifted outside Terraform, and the plan text. Changes nothing and records " +
			"nothing; use propose_tf_apply to make the change.",
		InputSchema: toolkit.InputSchema[PlanInput](tk, nil),
		Annotations: toolkit.ReadOnly("Terraform plan"),
	}, t.Plan)

	if tk.Changes == nil {
		return
	}
	tk.Changes.RegisterApplier(actionApply, applier{t: t})
	toolkit.Add(tk, policy.RiskWrite, &mcp.Tool{
		Name: toolApply,
		Description: "Propose applying a Terraform root module. Runs a plan, saves it, and records it as a change with " +
			"the plan as its diff; nothing changes yet. A plan that destroys or replaces anything counts as " +
			"destructive. Once approved (by the policy, or by a human with devops-approve), apply_change applies " +
			"exactly the saved plan. Preview with tf_plan first.",
		InputSchema: toolkit.InputSchema[ProposeApplyInput](tk, nil),
		Annotations: toolkit.Proposes("Propose Terraform apply"),
	}, t.ProposeApply)
}
