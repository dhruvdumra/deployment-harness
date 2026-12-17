package obs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Defaults and bounds for the Prometheus tools.
const (
	DefaultRange  = "1h"
	MaxRange      = 31 * 24 * time.Hour
	MaxLabelValue = 500
)

type PromQueryInput struct {
	Env   string `json:"env"`
	Query string `json:"query" jsonschema:"PromQL expression, e.g. sum by (pod) (rate(container_cpu_usage_seconds_total{namespace=\"shop\"}[5m]))"`
	Time  string `json:"time,omitempty" jsonschema:"Evaluation time: now (default), a duration ago such as 30m, or an RFC 3339 time"`
}

type PromQueryOutput struct {
	Env        string   `json:"env"`
	Query      string   `json:"query"`
	ResultType string   `json:"result_type"`
	Time       string   `json:"time"`
	Scalar     string   `json:"scalar,omitempty"`
	Total      int      `json:"total_series"`
	Series     []Series `json:"series"`
	Warnings   []string `json:"warnings,omitempty"`
	Note       string   `json:"note,omitempty"`
	Truncated  bool     `json:"truncated,omitempty"`
}

type PromQueryRangeInput struct {
	Env   string `json:"env"`
	Query string `json:"query" jsonschema:"PromQL expression"`
	Since string `json:"since,omitempty" jsonschema:"Start: a duration ago such as 1h or 7d, or an RFC 3339 time"`
	Until string `json:"until,omitempty" jsonschema:"End: now (default), a duration ago, or an RFC 3339 time"`
	Step  string `json:"step,omitempty" jsonschema:"Resolution such as 30s or 5m; by default chosen to give about max_points samples"`
}

type PromQueryRangeOutput struct {
	Env       string   `json:"env"`
	Query     string   `json:"query"`
	Start     string   `json:"start"`
	End       string   `json:"end"`
	Step      string   `json:"step"`
	Total     int      `json:"total_series"`
	Series    []Series `json:"series"`
	Warnings  []string `json:"warnings,omitempty"`
	Note      string   `json:"note,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

type PromAlertsInput struct {
	Env   string `json:"env"`
	State string `json:"state,omitempty" jsonschema:"firing (default), pending or all"`
}

type Alert struct {
	Name        string            `json:"name"`
	State       string            `json:"state"`
	Severity    string            `json:"severity,omitempty"`
	ActiveSince string            `json:"active_since,omitempty"`
	Value       string            `json:"value,omitempty"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type PromAlertsOutput struct {
	Env       string  `json:"env"`
	State     string  `json:"state"`
	Total     int     `json:"total"`
	Alerts    []Alert `json:"alerts"`
	Warning   string  `json:"warning"`
	Truncated bool    `json:"truncated,omitempty"`
}

type PromLabelValuesInput struct {
	Env      string `json:"env"`
	Label    string `json:"label" jsonschema:"Label name; __name__ lists metric names"`
	Match    string `json:"match,omitempty" jsonschema:"Optional series selector to narrow the values, e.g. {namespace=\"shop\"}"`
	Contains string `json:"contains,omitempty" jsonschema:"Optional case-insensitive substring the values must contain, e.g. http_request"`
}

type PromLabelValuesOutput struct {
	Env       string   `json:"env"`
	Label     string   `json:"label"`
	Total     int      `json:"total"`
	Values    []string `json:"values"`
	Truncated bool     `json:"truncated,omitempty"`
}

func (t *Tools) PromQuery(ctx context.Context, in PromQueryInput) (PromQueryOutput, error) {
	var out PromQueryOutput
	ep, err := t.endpoint(in.Env, "Prometheus", t.tk.Config.PrometheusEndpoint)
	if err != nil {
		return out, err
	}
	if err := validQuery(in.Query, "PromQL"); err != nil {
		return out, err
	}
	at, err := parseTime(in.Time, t.now())
	if err != nil {
		return out, fmt.Errorf("time: %w", err)
	}
	var resp apiResponse
	q := url.Values{"query": {in.Query}, "time": {fmt.Sprintf("%d", at.Unix())}}
	if err := t.getJSON(ctx, ep, "api/v1/query", q, &resp); err != nil {
		return out, err
	}
	out = PromQueryOutput{Env: in.Env, Query: in.Query, ResultType: resp.Data.ResultType,
		Time: at.UTC().Format(time.RFC3339), Warnings: resp.Warnings, Series: []Series{}}
	switch resp.Data.ResultType {
	case "scalar", "string":
		var s rawSample
		if err := json.Unmarshal(resp.Data.Result, &s); err != nil {
			return PromQueryOutput{}, fmt.Errorf("parsing the result: %w", err)
		}
		_, out.Scalar, _ = s.parse()
	default:
		lim := t.tk.Config.Limits
		out.Series, out.Total, err = seriesFrom(resp.Data.ResultType, resp.Data.Result, lim.MaxSeries, lim.MaxPoints)
		if err != nil {
			return PromQueryOutput{}, err
		}
		out.Truncated = out.Total > len(out.Series)
		out.Note = seriesNote(out.Total, len(out.Series))
	}
	return out, nil
}

func (t *Tools) PromQueryRange(ctx context.Context, in PromQueryRangeInput) (PromQueryRangeOutput, error) {
	var out PromQueryRangeOutput
	ep, err := t.endpoint(in.Env, "Prometheus", t.tk.Config.PrometheusEndpoint)
	if err != nil {
		return out, err
	}
	if err := validQuery(in.Query, "PromQL"); err != nil {
		return out, err
	}
	start, end, err := timeRange(in.Since, in.Until, DefaultRange, t.now(), MaxRange)
	if err != nil {
		return out, err
	}
	lim := t.tk.Config.Limits
	step := autoStep(end.Sub(start), lim.MaxPoints)
	if in.Step != "" {
		if step, err = parseDuration(in.Step); err != nil || step <= 0 {
			return out, fmt.Errorf("step: %v", err)
		}
		// Prometheus refuses more than 11,000 points per series.
		if end.Sub(start)/step > 11000 {
			return out, fmt.Errorf("step %s gives more than 11000 points over %s; use a larger step", in.Step, end.Sub(start))
		}
	}
	var resp apiResponse
	q := url.Values{"query": {in.Query}, "start": {fmt.Sprintf("%d", start.Unix())},
		"end": {fmt.Sprintf("%d", end.Unix())}, "step": {seconds(step)}}
	if err := t.getJSON(ctx, ep, "api/v1/query_range", q, &resp); err != nil {
		return out, err
	}
	series, total, err := seriesFrom(resp.Data.ResultType, resp.Data.Result, lim.MaxSeries, lim.MaxPoints)
	if err != nil {
		return out, err
	}
	return PromQueryRangeOutput{
		Env: in.Env, Query: in.Query, Start: start.UTC().Format(time.RFC3339), End: end.UTC().Format(time.RFC3339),
		Step: step.String(), Total: total, Series: series, Warnings: resp.Warnings,
		Note: seriesNote(total, len(series)), Truncated: total > len(series),
	}, nil
}

func seriesNote(total, shown int) string {
	if total > shown {
		return fmt.Sprintf("Showing %d of %d series. Aggregate (sum by, topk) or add label matchers to see the rest.", shown, total)
	}
	return ""
}

func (t *Tools) PromAlerts(ctx context.Context, in PromAlertsInput) (PromAlertsOutput, error) {
	var out PromAlertsOutput
	ep, err := t.endpoint(in.Env, "Prometheus", t.tk.Config.PrometheusEndpoint)
	if err != nil {
		return out, err
	}
	state := in.State
	if state == "" {
		state = "firing"
	}
	if !slices.Contains([]string{"firing", "pending", "all"}, state) {
		return out, fmt.Errorf("state must be firing, pending or all, not %q", in.State)
	}
	var resp struct {
		Data struct {
			Alerts []struct {
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
				State       string            `json:"state"`
				ActiveAt    string            `json:"activeAt"`
				Value       string            `json:"value"`
			} `json:"alerts"`
		} `json:"data"`
	}
	if err := t.getJSON(ctx, ep, "api/v1/alerts", nil, &resp); err != nil {
		return out, err
	}
	out = PromAlertsOutput{Env: in.Env, State: state, Alerts: []Alert{}, Warning: untrustedLabels}
	for _, a := range resp.Data.Alerts {
		if state != "all" && a.State != state {
			continue
		}
		labels := map[string]string{}
		for k, v := range a.Labels {
			if k != "alertname" && k != "severity" {
				labels[k] = v
			}
		}
		out.Alerts = append(out.Alerts, Alert{
			Name: a.Labels["alertname"], State: a.State, Severity: a.Labels["severity"],
			ActiveSince: a.ActiveAt, Value: a.Value, Labels: labels, Annotations: a.Annotations,
		})
	}
	// Firing first, then by severity and name.
	rank := map[string]int{"critical": 0, "error": 1, "warning": 2, "info": 3}
	slices.SortStableFunc(out.Alerts, func(a, b Alert) int {
		if a.State != b.State {
			return strings.Compare(a.State, b.State) // firing < pending
		}
		ra, oka := rank[a.Severity]
		rb, okb := rank[b.Severity]
		if !oka {
			ra = 9
		}
		if !okb {
			rb = 9
		}
		if ra != rb {
			return ra - rb
		}
		return strings.Compare(a.Name, b.Name)
	})
	out.Total = len(out.Alerts)
	if max := t.tk.Config.Limits.MaxEvents; len(out.Alerts) > max {
		out.Alerts, out.Truncated = out.Alerts[:max], true
	}
	return out, nil
}

func (t *Tools) PromLabelValues(ctx context.Context, in PromLabelValuesInput) (PromLabelValuesOutput, error) {
	var out PromLabelValuesOutput
	ep, err := t.endpoint(in.Env, "Prometheus", t.tk.Config.PrometheusEndpoint)
	if err != nil {
		return out, err
	}
	if err := validLabelName(in.Label); err != nil {
		return out, err
	}
	q := url.Values{}
	if in.Match != "" {
		if err := validQuery(in.Match, "a series selector"); err != nil {
			return out, err
		}
		q.Set("match[]", in.Match)
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := t.getJSON(ctx, ep, "api/v1/label/"+in.Label+"/values", q, &resp); err != nil {
		return out, err
	}
	out = PromLabelValuesOutput{Env: in.Env, Label: in.Label, Values: []string{}}
	needle := strings.ToLower(in.Contains)
	for _, v := range resp.Data {
		if needle == "" || strings.Contains(strings.ToLower(v), needle) {
			out.Values = append(out.Values, v)
		}
	}
	out.Total = len(out.Values)
	if len(out.Values) > MaxLabelValue {
		out.Values, out.Truncated = out.Values[:MaxLabelValue], true
	}
	return out, nil
}
