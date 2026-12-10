package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

// Credential-shaped test values are assembled from pieces so that secret
// scanners (GitHub secret scanning, gitleaks, ...) never see a contiguous token
// in the source. The AWS values are AWS's published documentation examples.
const (
	awsKeyID     = "AKIA" + "IOSFODNN7EXAMPLE"
	awsTempKeyID = "ASIA" + "IOSFODNN7EXAMPLE"
	awsSecretKey = "wJalrXUtnFEMI/K7MDENG/" + "bPxRfiCYEXAMPLEKEY"
	slackToken   = "xoxb-" + "1234567890-abcdefghij"
)

func TestRedactsSecrets(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"aws access key id", "key " + awsKeyID + " used", "key [REDACTED] used"},
		{"aws temporary key id", awsTempKeyID, "[REDACTED]"},
		{"aws secret by name", "aws_secret_access_key=" + awsSecretKey, "aws_secret_access_key=[REDACTED]"},
		{"bearer header", "Authorization: Bearer abcdefghijklmnop1234", "Authorization: Bearer [REDACTED]"},
		{"basic header", "-H 'Authorization: Basic dXNlcjpwYXNzd29yZA=='", "-H 'Authorization: Basic [REDACTED]'"},
		{"bearer in prose", "sending bearer 0123456789abcdef0123 now", "sending bearer [REDACTED] now"},
		{"jwt", "token eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJzeXN0ZW0ifQ.c2lnbmF0dXJl end", "token [REDACTED] end"},
		{"url credentials", "postgres://app:hunter2@db.internal:5432/orders", "postgres://app:[REDACTED]@db.internal:5432/orders"},
		{"password kv", "password=hunter2", "password=[REDACTED]"},
		{"password colon", "DB_PASSWORD: s3cr3t!", "DB_PASSWORD: [REDACTED]"},
		{"json api key", `{"api_key": "abc123", "user": "bob"}`, `{"api_key": "[REDACTED]", "user": "bob"}`},
		{"client secret", "client_secret=xyz789&grant_type=client_credentials", "client_secret=[REDACTED]&grant_type=client_credentials"},
		{"query token", "GET /cb?access_token=abc123&state=ok", "GET /cb?access_token=[REDACTED]&state=ok"},
		{"github token", "ghp_" + strings.Repeat("a", 36), "[REDACTED]"},
		{"github pat", "github_pat_" + strings.Repeat("B", 30), "[REDACTED]"},
		{"gitlab token", "glpat-" + strings.Repeat("x", 20), "[REDACTED]"},
		{"slack token", slackToken, "[REDACTED]"},
		{"slack webhook", "https://hooks.slack.com/services/T000/B000/XXXX", "https://hooks.slack.com/services/[REDACTED]"},
		{"google api key", "AIza" + strings.Repeat("Z", 35), "[REDACTED]"},
		{"sk api key", "sk-ant-" + strings.Repeat("k", 30), "[REDACTED]"},
		{"stripe live key", "sk_live_" + strings.Repeat("4", 24), "[REDACTED]"},
		{
			"pem block",
			"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\nIBAAK\n-----END RSA PRIVATE KEY-----",
			"-----BEGIN PRIVATE KEY-----[REDACTED]-----END PRIVATE KEY-----",
		},
		{"pem cut off", "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "-----BEGIN PRIVATE KEY-----[REDACTED]"},
		{"pem in json", `"key":"-----BEGIN EC PRIVATE KEY-----\nMHcC\n-----END EC PRIVATE KEY-----\n"`, `"key":"-----BEGIN PRIVATE KEY-----[REDACTED]-----END PRIVATE KEY-----\n"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := String(tc.in); got != tc.want {
				t.Errorf("\n in:   %q\n got:  %q\n want: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestLeavesNonSecretsAlone(t *testing.T) {
	for _, in := range []string{
		"using basic authentication for the admin UI",
		"Back-off restarting failed container api in pod checkout-api",
		"Last State: Terminated  Reason: OOMKilled  Exit Code: 137",
		"SecretName:  checkout-db-credentials",
		"TokenExpirationSeconds:  3607",
		"DB_PASSWORD:  <set to the key 'password' in secret 'checkout-db-credentials'>  Optional: false",
		"password: <none>",
		"require_password: true",
		"password_file=/run/secrets/db",
		"Image: nginx:1.27-alpine",
		"https://example.com/path?page=2",
		"",
	} {
		if got := String(in); got != in {
			t.Errorf("changed non-secret:\n in:  %q\n got: %q", in, got)
		}
	}
}

func TestIdempotent(t *testing.T) {
	in := "Authorization: Bearer abcdefghijklmnop1234 password=x postgres://a:b@h " + awsKeyID
	once := String(in)
	if twice := String(once); twice != once {
		t.Errorf("not idempotent:\n once:  %q\n twice: %q", once, twice)
	}
}

func TestValueAndAny(t *testing.T) {
	type nested struct {
		Logs  []string       `json:"logs"`
		Meta  map[string]any `json:"meta"`
		Count int            `json:"count"`
	}
	got, err := Any(nested{
		Logs:  []string{"ok", "password=hunter2"},
		Meta:  map[string]any{"token=abc": "Bearer abcdefghijklmnop1234", "n": 3},
		Count: 12345678901,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	s := string(b)
	if strings.Contains(s, "hunter2") || strings.Contains(s, "abcdefghijklmnop1234") {
		t.Errorf("secret survived: %s", s)
	}
	if !strings.Contains(s, `"token=abc"`) {
		t.Errorf("map keys must not be rewritten: %s", s)
	}
	if !strings.Contains(s, "12345678901") {
		t.Errorf("numbers must round-trip exactly: %s", s)
	}
}
