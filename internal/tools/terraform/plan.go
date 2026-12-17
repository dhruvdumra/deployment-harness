package terraform

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// planJSON is the part of `terraform show -json <planfile>` the tools use.
type planJSON struct {
	ResourceChanges []resourceChange `json:"resource_changes"`
	ResourceDrift   []resourceChange `json:"resource_drift"`
	OutputChanges   map[string]struct {
		Actions []string `json:"actions"`
	} `json:"output_changes"`
	Errored bool `json:"errored"`
}

type resourceChange struct {
	Address      string `json:"address"`
	Type         string `json:"type"`
	Mode         string `json:"mode"` // managed or data
	ActionReason string `json:"action_reason"`
	Change       struct {
		Actions []string `json:"actions"`
	} `json:"change"`
}

func parsePlan(data []byte) (planJSON, error) {
	var p planJSON
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("parsing the plan: %w", err)
	}
	return p, nil
}

// Kinds of resource change, as Terraform's plan summary names them.
const (
	actCreate  = "create"
	actUpdate  = "update"
	actReplace = "replace"
	actDelete  = "delete"
	actRead    = "read"
	actForget  = "forget"
)

// classify maps a change's actions to one kind, or "" for no-op.
func classify(actions []string) string {
	switch {
	case slices.Equal(actions, []string{"create"}):
		return actCreate
	case slices.Equal(actions, []string{"update"}):
		return actUpdate
	case slices.Equal(actions, []string{"delete"}):
		return actDelete
	case slices.Equal(actions, []string{"read"}):
		return actRead
	case slices.Equal(actions, []string{"forget"}):
		return actForget
	case len(actions) == 2 && slices.Contains(actions, "delete") && slices.Contains(actions, "create"):
		return actReplace
	case slices.Contains(actions, "delete"):
		return actDelete // anything else that deletes counts as one
	}
	return ""
}

// Summary is what a plan would do.
type Summary struct {
	Create  int `json:"create"`
	Update  int `json:"update"`
	Replace int `json:"replace"`
	Delete  int `json:"delete"`
	Forget  int `json:"forget,omitempty"`
	// Addresses by kind, at most maxListed each.
	Creates  []string `json:"creates,omitempty"`
	Updates  []string `json:"updates,omitempty"`
	Replaces []string `json:"replaces,omitempty"`
	Deletes  []string `json:"deletes,omitempty"`
	// Drifted lists resources that changed outside Terraform since the last
	// apply (they differ from the state), at most maxListed.
	Drifted        []string `json:"drifted,omitempty"`
	DriftCount     int      `json:"drift_count,omitempty"`
	OutputsChanged []string `json:"outputs_changed,omitempty"`
}

const maxListed = 50

func listed(list []string, s string) []string {
	if len(list) < maxListed {
		return append(list, s)
	}
	return list
}

func summarize(p planJSON) Summary {
	var s Summary
	for _, rc := range p.ResourceChanges {
		if rc.Mode == "data" {
			continue // reads of data sources change nothing
		}
		label := rc.Address
		if rc.ActionReason != "" && rc.ActionReason != "replace_because_cannot_update" {
			label += " (" + strings.TrimPrefix(rc.ActionReason, "delete_because_") + ")"
		}
		switch classify(rc.Change.Actions) {
		case actCreate:
			s.Create++
			s.Creates = listed(s.Creates, label)
		case actUpdate:
			s.Update++
			s.Updates = listed(s.Updates, label)
		case actReplace:
			s.Replace++
			s.Replaces = listed(s.Replaces, label)
		case actDelete:
			s.Delete++
			s.Deletes = listed(s.Deletes, label)
		case actForget:
			s.Forget++
		}
	}
	for _, rc := range p.ResourceDrift {
		if classify(rc.Change.Actions) != "" {
			s.DriftCount++
			s.Drifted = listed(s.Drifted, rc.Address)
		}
	}
	for name, oc := range p.OutputChanges {
		if classify(oc.Actions) != "" {
			s.OutputsChanged = append(s.OutputsChanged, name)
		}
	}
	slices.Sort(s.OutputsChanged)
	return s
}

// Changes counts the resources the plan would change.
func (s Summary) Changes() int { return s.Create + s.Update + s.Replace + s.Delete + s.Forget }

// Destructive reports whether the plan destroys anything, replacements
// included: their data is gone even though a new resource takes their place.
func (s Summary) Destructive() bool { return s.Delete+s.Replace > 0 }

// Line is the one-line summary: "2 to add, 1 to change, 1 to replace, 1 to destroy".
func (s Summary) Line() string {
	parts := []string{fmt.Sprintf("%d to add", s.Create), fmt.Sprintf("%d to change", s.Update)}
	if s.Replace > 0 {
		parts = append(parts, fmt.Sprintf("%d to replace", s.Replace))
	}
	parts = append(parts, fmt.Sprintf("%d to destroy", s.Delete))
	if s.Forget > 0 {
		parts = append(parts, fmt.Sprintf("%d to forget", s.Forget))
	}
	return strings.Join(parts, ", ")
}

// warnings explain what applying would destroy.
func (s Summary) warnings() []string {
	var w []string
	if s.Delete > 0 {
		w = append(w, fmt.Sprintf("DESTROYS %d resource(s): %s. Their data is gone unless backed up elsewhere.",
			s.Delete, more(s.Deletes, s.Delete)))
	}
	if s.Replace > 0 {
		w = append(w, fmt.Sprintf("REPLACES %d resource(s) (destroyed, then created anew, often with a new ID or address): %s. "+
			"Anything stored in them is lost, and whatever refers to them may break.", s.Replace, more(s.Replaces, s.Replace)))
	}
	if s.DriftCount > 0 {
		w = append(w, fmt.Sprintf("%d resource(s) changed outside Terraform since the last apply (%s); this plan includes "+
			"putting them back as configured, undoing those manual changes.", s.DriftCount, more(s.Drifted, s.DriftCount)))
	}
	return w
}

func more(list []string, total int) string {
	s := strings.Join(list, ", ")
	if total > len(list) {
		s += fmt.Sprintf(" and %d more", total-len(list))
	}
	return s
}
