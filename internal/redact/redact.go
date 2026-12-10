// Package redact scrubs secrets from text before it reaches the model or the
// audit log. It is deliberately aggressive: a masked non-secret costs a little
// context, a leaked secret costs a rotation and an incident.
package redact

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

// Mask replaces every secret.
const Mask = "[REDACTED]"

type rule struct {
	re   *regexp.Regexp
	repl string                  // used with ReplaceAllString when fn is nil
	fn   func(m []string) string // receives the submatches of one match
}

// Keys whose names contain these words have their values masked.
const secretKeyWords = `password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credentials?`

// Key suffixes that name or describe a secret rather than hold one
// (secretName, tokenExpirationSeconds, password_file, ...).
var nonSecretKeySuffixes = []string{
	"name", "names", "ref", "refs", "seconds", "path", "file", "files", "dir",
	"type", "count", "length", "url", "ttl", "expiry", "expires", "expiration",
}

var rules = []rule{
	// PEM private keys, including ones cut off before the END line.
	{
		re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:.*?-----END [A-Z0-9 ]*PRIVATE KEY-----|[A-Za-z0-9+/=\s\\]*)`),
		fn: func(m []string) string {
			if strings.Contains(m[0], "-----END") {
				return "-----BEGIN PRIVATE KEY-----" + Mask + "-----END PRIVATE KEY-----"
			}
			return "-----BEGIN PRIVATE KEY-----" + Mask
		},
	},
	// JWTs (Kubernetes service account tokens, OIDC tokens, ...).
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]+`), repl: Mask},
	// Bearer tokens anywhere.
	{re: regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9\-._~+/]{16,}=*`), repl: "${1} " + Mask},
	// Authorization headers with any scheme.
	{
		re: regexp.MustCompile(`(?i)\b(authorization["']?\s*[:=]\s*["']?)((?:basic|bearer|digest|token|negotiate)\s+)?([^\s"',;]+)`),
		fn: func(m []string) string {
			if strings.HasPrefix(m[3], "[REDACTED") {
				return m[0]
			}
			return m[1] + m[2] + Mask
		},
	},
	// Cloud and SaaS credentials with recognizable shapes.
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b`), repl: Mask},                                  // AWS access key IDs
	{re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,})`), repl: Mask},            // GitHub
	{re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`), repl: Mask},                                               // GitLab
	{re: regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), repl: Mask},                                          // Slack tokens
	{re: regexp.MustCompile(`(hooks\.slack\.com/services/)[A-Za-z0-9/]+`), repl: "${1}" + Mask},                      // Slack webhooks
	{re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`), repl: Mask},                                                  // Google API keys
	{re: regexp.MustCompile(`\b(?:sk|rk)[-_](?:live[-_]|test[-_]|proj[-_]|ant[-_])?[A-Za-z0-9_-]{20,}`), repl: Mask}, // sk-... API keys
	// Credentials embedded in URLs: scheme://user:pass@host
	{re: regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^/\s:@]+):[^/\s@]+@`), repl: "${1}:" + Mask + "@"},
	// key=value, key: value and "key": "value" for secret-sounding keys.
	{
		re: regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:` + secretKeyWords + `)[A-Za-z0-9_.-]*)(["']?\s*[:=]\s*["']?)([^\s"',;&}\])]+)`),
		fn: func(m []string) string {
			key, val := strings.ToLower(m[1]), m[3]
			if strings.HasPrefix(val, "[REDACTED") || strings.HasPrefix(val, "<") {
				return m[0] // already masked, or a placeholder like <none> / <set to the key ...>
			}
			for _, s := range nonSecretKeySuffixes {
				if strings.HasSuffix(key, s) {
					return m[0]
				}
			}
			switch strings.ToLower(val) {
			case "true", "false", "null", "nil", "none", "required", "optional":
				return m[0]
			}
			return m[1] + m[2] + Mask
		},
	},
}

// String returns s with secrets replaced by [REDACTED]. It is idempotent.
func String(s string) string {
	if s == "" {
		return s
	}
	for _, r := range rules {
		if r.fn == nil {
			s = r.re.ReplaceAllString(s, r.repl)
			continue
		}
		re, fn := r.re, r.fn
		s = re.ReplaceAllStringFunc(s, func(match string) string {
			return fn(re.FindStringSubmatch(match))
		})
	}
	return s
}

// Value redacts every string inside a JSON-like value (map[string]any, []any,
// string). Map keys are left alone. Other types pass through unchanged.
func Value(v any) any {
	switch t := v.(type) {
	case string:
		return String(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = Value(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = Value(val)
		}
		return out
	default:
		return v
	}
}

// Any converts an arbitrary value to its JSON-generic form and redacts it.
// Numbers are kept as json.Number so they round-trip exactly.
func Any(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var g any
	if err := dec.Decode(&g); err != nil {
		return nil, err
	}
	return Value(g), nil
}
