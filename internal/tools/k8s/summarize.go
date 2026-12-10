package k8s

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// --- minimal views of the Kubernetes JSON we read (no client-go dependency)

// kubeTime tolerates the null / "" / RFC3339(Nano) timestamps found in API objects.
type kubeTime struct{ time.Time }

func (t *kubeTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		return nil
	}
	if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
		t.Time = parsed
	}
	return nil // never fail a whole listing over one odd timestamp
}

type objectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	CreationTimestamp kubeTime          `json:"creationTimestamp"`
	DeletionTimestamp *kubeTime         `json:"deletionTimestamp"`
	Annotations       map[string]string `json:"annotations"`
}

type containerState struct {
	Waiting *struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"waiting"`
	Running *struct {
		StartedAt kubeTime `json:"startedAt"`
	} `json:"running"`
	Terminated *struct {
		Reason     string   `json:"reason"`
		Message    string   `json:"message"`
		ExitCode   int      `json:"exitCode"`
		Signal     int      `json:"signal"`
		StartedAt  kubeTime `json:"startedAt"`
		FinishedAt kubeTime `json:"finishedAt"`
	} `json:"terminated"`
}

type containerStatus struct {
	Name         string         `json:"name"`
	Image        string         `json:"image"`
	Ready        bool           `json:"ready"`
	RestartCount int            `json:"restartCount"`
	State        containerState `json:"state"`
	LastState    containerState `json:"lastState"`
}

type pod struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		NodeName       string                  `json:"nodeName"`
		Containers     []struct{ Name string } `json:"containers"`
		InitContainers []struct{ Name string } `json:"initContainers"`
	} `json:"spec"`
	Status struct {
		Phase                 string            `json:"phase"`
		Reason                string            `json:"reason"`
		Message               string            `json:"message"`
		ContainerStatuses     []containerStatus `json:"containerStatuses"`
		InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

type deployment struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		Replicas *int `json:"replicas"`
		Template struct {
			Spec struct {
				Containers []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ReadyReplicas       int `json:"readyReplicas"`
		UpdatedReplicas     int `json:"updatedReplicas"`
		AvailableReplicas   int `json:"availableReplicas"`
		UnavailableReplicas int `json:"unavailableReplicas"`
		Conditions          []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

type event struct {
	Metadata       objectMeta `json:"metadata"`
	InvolvedObject struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"involvedObject"`
	Reason         string   `json:"reason"`
	Message        string   `json:"message"`
	Type           string   `json:"type"`
	Count          int      `json:"count"`
	FirstTimestamp kubeTime `json:"firstTimestamp"`
	LastTimestamp  kubeTime `json:"lastTimestamp"`
	EventTime      kubeTime `json:"eventTime"`
	Series         *struct {
		Count            int      `json:"count"`
		LastObservedTime kubeTime `json:"lastObservedTime"`
	} `json:"series"`
}

// --- tool output types

// StateSummary describes one container state (current or last termination).
type StateSummary struct {
	State      string `json:"state"` // waiting | running | terminated
	Reason     string `json:"reason,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Message    string `json:"message,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// ContainerSummary is one container in a pod.
type ContainerSummary struct {
	Name            string        `json:"name"`
	Image           string        `json:"image"`
	Ready           bool          `json:"ready"`
	Restarts        int           `json:"restarts"`
	State           *StateSummary `json:"state,omitempty"`
	LastTermination *StateSummary `json:"last_termination,omitempty"`
}

// PodSummary is one row of k8s_get_pods.
type PodSummary struct {
	Name       string             `json:"name"`
	Status     string             `json:"status"`
	Ready      string             `json:"ready"`
	Restarts   int                `json:"restarts"`
	Age        string             `json:"age,omitempty"`
	Node       string             `json:"node,omitempty"`
	Message    string             `json:"message,omitempty"`
	Containers []ContainerSummary `json:"containers"`
}

// Condition is a deployment condition that is not True.
type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// DeploymentSummary is one row of k8s_get_deployments.
type DeploymentSummary struct {
	Name                string      `json:"name"`
	Ready               string      `json:"ready"`
	Desired             int         `json:"desired"`
	Updated             int         `json:"updated"`
	Available           int         `json:"available"`
	Images              []string    `json:"images"`
	Revision            string      `json:"revision,omitempty"`
	Age                 string      `json:"age,omitempty"`
	UnhealthyConditions []Condition `json:"unhealthy_conditions,omitempty"`
}

// EventSummary is one row of k8s_events.
type EventSummary struct {
	LastSeen string `json:"last_seen,omitempty"`
	Time     string `json:"time,omitempty"`
	Type     string `json:"type"`
	Reason   string `json:"reason"`
	Object   string `json:"object"`
	Count    int    `json:"count"`
	Message  string `json:"message"`
}

// --- summarizers

func age(t kubeTime, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	secs := max(int(now.Sub(t.Time).Seconds()), 0)
	switch {
	case secs >= 86400:
		return fmt.Sprintf("%dd", secs/86400)
	case secs >= 3600:
		return fmt.Sprintf("%dh", secs/3600)
	case secs >= 60:
		return fmt.Sprintf("%dm", secs/60)
	}
	return fmt.Sprintf("%ds", secs)
}

func stamp(t kubeTime) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func summarizeState(s containerState) *StateSummary {
	switch {
	case s.Waiting != nil:
		return &StateSummary{State: "waiting", Reason: s.Waiting.Reason, Message: s.Waiting.Message}
	case s.Running != nil:
		return &StateSummary{State: "running", StartedAt: stamp(s.Running.StartedAt)}
	case s.Terminated != nil:
		code := s.Terminated.ExitCode
		return &StateSummary{
			State: "terminated", Reason: s.Terminated.Reason, ExitCode: &code,
			Message: s.Terminated.Message, StartedAt: stamp(s.Terminated.StartedAt),
			FinishedAt: stamp(s.Terminated.FinishedAt),
		}
	}
	return nil
}

func terminatedReason(reason string, signal, exitCode int) string {
	switch {
	case reason != "":
		return reason
	case signal != 0:
		return fmt.Sprintf("Signal:%d", signal)
	}
	return fmt.Sprintf("ExitCode:%d", exitCode)
}

// podStatus approximates the STATUS column of `kubectl get pods`.
func podStatus(p pod) string {
	if p.Metadata.DeletionTimestamp != nil && !p.Metadata.DeletionTimestamp.IsZero() {
		return "Terminating"
	}
	reason := cmp.Or(p.Status.Reason, p.Status.Phase, "Unknown")

	for i, cs := range p.Status.InitContainerStatuses {
		if t := cs.State.Terminated; t != nil {
			if t.ExitCode == 0 {
				continue
			}
			return "Init:" + terminatedReason(t.Reason, t.Signal, t.ExitCode)
		}
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "PodInitializing" {
			return "Init:" + w.Reason
		}
		return fmt.Sprintf("Init:%d/%d", i, len(p.Spec.InitContainers))
	}

	running := false
	for i := len(p.Status.ContainerStatuses) - 1; i >= 0; i-- {
		cs := p.Status.ContainerStatuses[i]
		switch {
		case cs.State.Waiting != nil && cs.State.Waiting.Reason != "":
			reason = cs.State.Waiting.Reason
		case cs.State.Terminated != nil:
			t := cs.State.Terminated
			reason = terminatedReason(t.Reason, t.Signal, t.ExitCode)
		case cs.Ready && cs.State.Running != nil:
			running = true
		}
	}
	if reason == "Completed" && running {
		reason = "Running"
	}
	return reason
}

func summarizePod(p pod, now time.Time) PodSummary {
	ps := PodSummary{
		Name:       p.Metadata.Name,
		Status:     podStatus(p),
		Age:        age(p.Metadata.CreationTimestamp, now),
		Node:       p.Spec.NodeName,
		Message:    p.Status.Message,
		Containers: make([]ContainerSummary, 0, len(p.Status.ContainerStatuses)),
	}
	ready := 0
	for _, cs := range p.Status.ContainerStatuses {
		if cs.Ready {
			ready++
		}
		ps.Restarts += cs.RestartCount
		ps.Containers = append(ps.Containers, ContainerSummary{
			Name: cs.Name, Image: cs.Image, Ready: cs.Ready, Restarts: cs.RestartCount,
			State: summarizeState(cs.State), LastTermination: summarizeState(cs.LastState),
		})
	}
	total := len(p.Spec.Containers)
	if total == 0 {
		total = len(p.Status.ContainerStatuses)
	}
	ps.Ready = fmt.Sprintf("%d/%d", ready, total)
	return ps
}

func summarizeDeployment(d deployment, now time.Time) DeploymentSummary {
	desired := 1
	if d.Spec.Replicas != nil {
		desired = *d.Spec.Replicas
	}
	ds := DeploymentSummary{
		Name:      d.Metadata.Name,
		Ready:     fmt.Sprintf("%d/%d", d.Status.ReadyReplicas, desired),
		Desired:   desired,
		Updated:   d.Status.UpdatedReplicas,
		Available: d.Status.AvailableReplicas,
		Images:    make([]string, 0, len(d.Spec.Template.Spec.Containers)),
		Revision:  d.Metadata.Annotations["deployment.kubernetes.io/revision"],
		Age:       age(d.Metadata.CreationTimestamp, now),
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		ds.Images = append(ds.Images, c.Name+"="+c.Image)
	}
	for _, c := range d.Status.Conditions {
		if c.Status != "True" {
			ds.UnhealthyConditions = append(ds.UnhealthyConditions, Condition{
				Type: c.Type, Status: c.Status, Reason: c.Reason, Message: c.Message,
			})
		}
	}
	return ds
}

func eventTime(e event) kubeTime {
	for _, t := range []kubeTime{e.LastTimestamp, seriesTime(e), e.EventTime, e.FirstTimestamp, e.Metadata.CreationTimestamp} {
		if !t.IsZero() {
			return t
		}
	}
	return kubeTime{}
}

func seriesTime(e event) kubeTime {
	if e.Series == nil {
		return kubeTime{}
	}
	return e.Series.LastObservedTime
}

func summarizeEvent(e event, now time.Time) EventSummary {
	t := eventTime(e)
	count := e.Count
	if count == 0 && e.Series != nil {
		count = e.Series.Count
	}
	return EventSummary{
		LastSeen: age(t, now),
		Time:     stamp(t),
		Type:     e.Type,
		Reason:   e.Reason,
		Object:   cmp.Or(e.InvolvedObject.Kind, "?") + "/" + cmp.Or(e.InvolvedObject.Name, "?"),
		Count:    max(count, 1),
		Message:  strings.TrimSpace(e.Message),
	}
}

// newestEvents sorts events newest first and keeps at most limit.
func newestEvents(items []event, limit int, now time.Time) []EventSummary {
	slices.SortStableFunc(items, func(a, b event) int {
		return eventTime(b).Compare(eventTime(a).Time)
	})
	out := make([]EventSummary, 0, min(len(items), limit))
	for _, e := range items[:min(len(items), limit)] {
		out = append(out, summarizeEvent(e, now))
	}
	return out
}
