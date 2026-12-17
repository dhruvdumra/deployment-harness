package obs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

// Defaults for the Loki tools.
const (
	DefaultLokiSince = "15m"
	DefaultLokiLimit = 100
	MaxLokiRange     = 7 * 24 * time.Hour
)

type LokiQueryInput struct {
	Env       string `json:"env"`
	Query     string `json:"query" jsonschema:"LogQL, e.g. {namespace=\"shop\", app=\"checkout\"} |= \"error\", or a metric query such as sum by (app) (count_over_time({namespace=\"shop\"} |= \"error\" [5m]))"`
	Since     string `json:"since,omitempty" jsonschema:"Start: a duration ago such as 15m or 2h, or an RFC 3339 time"`
	Until     string `json:"until,omitempty" jsonschema:"End: now (default), a duration ago, or an RFC 3339 time"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Max log lines (log queries only)"`
	Direction string `json:"direction,omitempty" jsonschema:"backward (newest first, default) or forward (oldest first)"`
}

// LogLine is one line of a log stream.
type LogLine struct {
	Time string `json:"time"`
	Line string `json:"line"`
}

// Stream is the lines of one label set.
type Stream struct {
	Labels map[string]string `json:"labels"`
	Lines  []LogLine         `json:"lines"`
}

type LokiQueryOutput struct {
	Env        string   `json:"env"`
	Query      string   `json:"query"`
	Start      string   `json:"start"`
	End        string   `json:"end"`
	ResultType string   `json:"result_type"`
	LineCount  int      `json:"line_count,omitempty"`
	Streams    []Stream `json:"streams,omitempty"`
	Total      int      `json:"total_series,omitempty"`
	Series     []Series `json:"series,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	Note       string   `json:"note,omitempty"`
	Warning    string   `json:"warning"`
	Truncated  bool     `json:"truncated,omitempty"`
}

type LokiLabelsInput struct {
	Env   string `json:"env"`
	Label string `json:"label,omitempty" jsonschema:"A label name to list its values (e.g. app, namespace); omit to list label names"`
	Since string `json:"since,omitempty" jsonschema:"Look back this far (default 1h)"`
}

type LokiLabelsOutput struct {
	Env       string   `json:"env"`
	Label     string   `json:"label,omitempty"`
	Total     int      `json:"total"`
	Values    []string `json:"values"`
	Truncated bool     `json:"truncated,omitempty"`
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

func (t *Tools) LokiQuery(ctx context.Context, in LokiQueryInput) (LokiQueryOutput, error) {
	var out LokiQueryOutput
	ep, err := t.endpoint(in.Env, "Loki", t.tk.Config.LokiEndpoint)
	if err != nil {
		return out, err
	}
	if err := validQuery(in.Query, "LogQL"); err != nil {
		return out, err
	}
	start, end, err := timeRange(in.Since, in.Until, DefaultLokiSince, t.now(), MaxLokiRange)
	if err != nil {
		return out, err
	}
	lim := t.tk.Config.Limits
	limit := in.Limit
	if limit <= 0 {
		limit = DefaultLokiLimit
	}
	limit = min(limit, lim.MaxLogLines)
	dir := in.Direction
	if dir == "" {
		dir = "backward"
	}
	if dir != "backward" && dir != "forward" {
		return out, toolkit.Invalid("direction must be backward or forward, not %q", in.Direction)
	}
	q := url.Values{
		"query": {in.Query}, "start": {nanos(start)}, "end": {nanos(end)},
		"limit": {strconv.Itoa(limit)}, "direction": {dir},
		"step": {seconds(autoStep(end.Sub(start), lim.MaxPoints))}, // used by metric queries only
	}
	var resp apiResponse
	if err := t.getJSON(ctx, ep, "loki/api/v1/query_range", q, &resp); err != nil {
		return out, err
	}
	out = LokiQueryOutput{
		Env: in.Env, Query: in.Query, Start: start.UTC().Format(time.RFC3339), End: end.UTC().Format(time.RFC3339),
		ResultType: resp.Data.ResultType, Warnings: resp.Warnings, Warning: untrustedLogs,
	}
	switch resp.Data.ResultType {
	case "streams":
		var raw []struct {
			Stream map[string]string `json:"stream"`
			Values [][2]string       `json:"values"` // [ns, line]
		}
		if err := json.Unmarshal(resp.Data.Result, &raw); err != nil {
			return LokiQueryOutput{}, fmt.Errorf("parsing the streams: %w", err)
		}
		out.Streams = make([]Stream, 0, len(raw))
		for _, r := range raw {
			s := Stream{Labels: r.Stream, Lines: make([]LogLine, 0, len(r.Values))}
			for _, v := range r.Values {
				s.Lines = append(s.Lines, LogLine{Time: lokiTime(v[0]), Line: v[1]})
			}
			out.LineCount += len(s.Lines)
			out.Streams = append(out.Streams, s)
		}
		slices.SortStableFunc(out.Streams, func(a, b Stream) int {
			return strings.Compare(labelString(a.Labels), labelString(b.Labels))
		})
		if out.LineCount >= limit {
			out.Note = fmt.Sprintf("Returned the limit of %d lines; there may be more. Narrow the time range or filter "+
				"(|= \"text\", | json | level=\"error\").", limit)
		}
	case "matrix", "vector":
		out.Series, out.Total, err = seriesFrom(resp.Data.ResultType, resp.Data.Result, lim.MaxSeries, lim.MaxPoints)
		if err != nil {
			return LokiQueryOutput{}, err
		}
		out.Note = seriesNote(out.Total, len(out.Series))
		out.Truncated = out.Total > len(out.Series)
	default:
		return LokiQueryOutput{}, fmt.Errorf("unexpected result type %q", resp.Data.ResultType)
	}
	return out, nil
}

// lokiTime turns a nanosecond timestamp into RFC 3339.
func lokiTime(ns string) string {
	n, err := strconv.ParseInt(ns, 10, 64)
	if err != nil {
		return ns
	}
	return time.Unix(0, n).UTC().Format(time.RFC3339Nano)
}

func (t *Tools) LokiLabels(ctx context.Context, in LokiLabelsInput) (LokiLabelsOutput, error) {
	var out LokiLabelsOutput
	ep, err := t.endpoint(in.Env, "Loki", t.tk.Config.LokiEndpoint)
	if err != nil {
		return out, err
	}
	start, end, err := timeRange(in.Since, "", "1h", t.now(), MaxLokiRange)
	if err != nil {
		return out, err
	}
	path := "loki/api/v1/labels"
	if in.Label != "" {
		if err := validLabelName(in.Label); err != nil {
			return out, err
		}
		path = "loki/api/v1/label/" + in.Label + "/values"
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := t.getJSON(ctx, ep, path, url.Values{"start": {nanos(start)}, "end": {nanos(end)}}, &resp); err != nil {
		return out, err
	}
	out = LokiLabelsOutput{Env: in.Env, Label: in.Label, Total: len(resp.Data), Values: resp.Data}
	if out.Values == nil {
		out.Values = []string{}
	}
	slices.Sort(out.Values)
	if len(out.Values) > MaxLabelValue {
		out.Values, out.Truncated = out.Values[:MaxLabelValue], true
	}
	return out, nil
}
