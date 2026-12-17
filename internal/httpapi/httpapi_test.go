package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/config"
)

func TestGetJSONSendsWhatTheEndpointSays(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(`{"status":"success","data":{"x":1}}`))
	}))
	defer srv.Close()
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("tok-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ep := &config.Endpoint{URL: srv.URL + "/prom/", BearerTokenFile: tok, Tenant: "team-a"}
	c := &Client{UserAgent: "devops-mcp/test"}
	var out struct{ Data struct{ X int } }
	q := url.Values{"query": {`up{job="a/../b"} & 1`}}
	if err := c.GetJSON(context.Background(), ep, "api/v1/query", q, &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.X != 1 {
		t.Errorf("decoded %+v", out)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/prom/api/v1/query" {
		t.Errorf("request %s %s", got.Method, got.URL.Path)
	}
	if got.URL.Query().Get("query") != q.Get("query") {
		t.Errorf("query = %q", got.URL.Query().Get("query"))
	}
	if got.Header.Get("Authorization") != "Bearer tok-123" || got.Header.Get("X-Scope-OrgID") != "team-a" ||
		got.Header.Get("User-Agent") != "devops-mcp/test" {
		t.Errorf("headers %v", got.Header)
	}
}

func TestErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":"error","errorType":"bad_data","error":"parse error at char 5: unexpected identifier"}`))
		case "/plain":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("parse error : syntax error: unexpected IDENTIFIER\n"))
		case "/redirect":
			http.Redirect(w, r, "http://elsewhere.example.com/steal", http.StatusFound)
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("x", 2000)))
		case "/slow":
			time.Sleep(500 * time.Millisecond)
		}
	}))
	defer srv.Close()
	ep := &config.Endpoint{URL: srv.URL}
	c := &Client{MaxBytes: 1000, Timeout: 100 * time.Millisecond}
	ctx := context.Background()

	_, err := c.Get(ctx, ep, "bad", nil)
	var he *Error
	if !errors.As(err, &he) || he.Status != 400 || !strings.Contains(he.Message, "parse error at char 5") {
		t.Errorf("API error: %v", err)
	}
	if _, err := c.Get(ctx, ep, "plain", nil); err == nil || !strings.Contains(err.Error(), "syntax error") {
		t.Errorf("plain-text error: %v", err)
	}
	if _, err := c.Get(ctx, ep, "redirect", nil); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Errorf("redirects must be refused: %v", err)
	}
	if _, err := c.Get(ctx, ep, "big", nil); !errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), "narrow the query") {
		t.Errorf("too large: %v", err)
	}
	if _, err := c.Get(ctx, ep, "slow", nil); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("timeout: %v", err)
	}
	if _, err := c.Get(ctx, nil, "x", nil); err == nil {
		t.Error("nil endpoint")
	}
	missing := &config.Endpoint{URL: srv.URL, BearerTokenFile: filepath.Join(t.TempDir(), "nope")}
	if _, err := c.Get(ctx, missing, "x", nil); err == nil || !strings.Contains(err.Error(), "bearer token file") {
		t.Errorf("missing token file: %v", err)
	}
}

func TestPathStaysUnderTheBase(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{}
	// Tools build paths from validated names; JoinPath cleans ".." anyway.
	if _, err := c.Get(context.Background(), &config.Endpoint{URL: srv.URL + "/loki"}, "api/v1/label/../../../admin", nil); err != nil {
		t.Fatal(err)
	}
	if path != "/loki/admin" {
		t.Errorf("path = %s, want /loki/admin", path)
	}
}
