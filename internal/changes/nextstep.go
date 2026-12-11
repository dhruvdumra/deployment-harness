package changes

import (
	"fmt"
	"time"
)

// NextStep tells the agent what to do with a change in its current status.
func NextStep(c *Change, now time.Time) string {
	switch st := c.EffectiveStatus(now); st {
	case StatusPending:
		return fmt.Sprintf("This change needs human approval (%s). Show the user the summary, diff and warnings, "+
			"and ask them to run `devops-approve %s` in their own terminal. Never run devops-approve yourself. "+
			"When they confirm, call apply_change. The change expires at %s.",
			c.Policy.Reason, c.ID, c.ExpiresAt.Format(time.RFC3339))
	case StatusApproved:
		if c.AutoApproved() {
			return fmt.Sprintf("The policy approved this change automatically (%s). Apply it with apply_change, "+
				"then verify the result with the read tools.", c.Policy.Reason)
		}
		return fmt.Sprintf("Approved by %s. Apply it with apply_change, then verify the result with the read tools.", c.ApprovedBy())
	case StatusApplying:
		return "The change is being applied. Check again with get_change."
	case StatusApplied:
		return "Applied. Verify the outcome with the read tools (for example k8s_get_deployments, k8s_get_pods, " +
			"k8s_events) and report it to the user, including how to undo it."
	case StatusFailed:
		return "The change failed and nothing more will happen to it. Investigate the error with the read tools; " +
			"if a change is still needed, propose a new one."
	case StatusRejected:
		return "A human rejected this change. Do not propose it again unless the user asks."
	case StatusCancelled:
		return "The change was cancelled."
	case StatusExpired:
		return "The change expired before it was applied. If it is still needed, propose it again so it is checked against the current state."
	default:
		return "The change record failed its integrity check and can't be used. Propose the change again if it is still needed."
	}
}
