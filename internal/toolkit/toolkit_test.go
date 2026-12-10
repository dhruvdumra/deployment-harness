package toolkit

import (
	"encoding/json"
	"strings"
	"testing"
)

func size(v any) int { b, _ := json.Marshal(v); return len(b) }

func TestCapLeavesSmallValuesAlone(t *testing.T) {
	v := map[string]any{"a": "b", "list": []any{"x", "y"}}
	got, cut := Cap(v, 1000)
	if cut || size(got) != size(v) {
		t.Errorf("cut=%v got=%v", cut, got)
	}
}

func TestCapHalvesLargestList(t *testing.T) {
	big := make([]any, 200)
	small := make([]any, 5)
	for i := range big {
		big[i] = strings.Repeat("p", 40)
	}
	for i := range small {
		small[i] = "s"
	}
	got, cut := Cap(map[string]any{"big": big, "small": small, "n": 1}, 1000)
	m := got.(map[string]any)
	if !cut || size(got) > 1000 {
		t.Fatalf("cut=%v size=%d", cut, size(got))
	}
	if len(m["small"].([]any)) != 5 || len(m["big"].([]any)) >= 200 || len(m["big"].([]any)) == 0 {
		t.Errorf("small=%d big=%d", len(m["small"].([]any)), len(m["big"].([]any)))
	}
}

func TestCapTopLevelListAndLongStrings(t *testing.T) {
	list := make([]any, 100)
	for i := range list {
		list[i] = map[string]any{"name": strings.Repeat("n", 30)}
	}
	got, cut := Cap(list, 500)
	if !cut || size(got) > 500 {
		t.Errorf("cut=%v size=%d", cut, size(got))
	}
	s, cut := Cap(strings.Repeat("z", 5000), 100)
	if !cut || !strings.Contains(s.(string), "[truncated 4900 chars]") {
		t.Errorf("cut=%v s=%v", cut, s)
	}
}

type out struct {
	Count     int      `json:"count"`
	Logs      string   `json:"logs"`
	Items     []string `json:"items"`
	Truncated bool     `json:"truncated,omitempty"`
}

func TestSanitizeKeepsTypeRedactsAndFlagsTruncation(t *testing.T) {
	items := make([]string, 300)
	for i := range items {
		items[i] = "item-with-some-length"
	}
	got, err := Sanitize(out{Count: 300, Logs: "password=hunter2", Items: items}, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if got.Logs != "password=[REDACTED]" || got.Count != 300 || !got.Truncated || len(got.Items) >= 300 || size(got) > 2000 {
		t.Errorf("got count=%d logs=%q truncated=%v items=%d size=%d", got.Count, got.Logs, got.Truncated, len(got.Items), size(got))
	}
	small, err := Sanitize(out{Count: 1, Items: []string{"a"}}, 2000)
	if err != nil || small.Truncated {
		t.Errorf("small result flagged truncated: %+v %v", small, err)
	}
}
