// Package httpapi reads JSON from the HTTP APIs the server talks to
// (Prometheus, Loki). It is to HTTP what internal/executor is to commands:
// the one way tools make requests, with the same guarantees.
//
//   - GET only, to a path the tool chose, with query values encoded by
//     net/url: a model's input can't change the host, the method or the path.
//   - No redirects: a token sent to one host never follows a redirect to
//     another.
//   - A timeout, and a cap on the response size: a query that matches too
//     much fails with advice to narrow it instead of filling memory.
//   - Error messages carry the API's own explanation (a PromQL parse error,
//     say), so the model can fix its query, and are redacted by the toolkit
//     like everything else.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/config"
)

// DefaultMaxBytes caps a response body.
const DefaultMaxBytes = 16 << 20

// Client makes GET requests to configured endpoints.
type Client struct {
	// HTTP defaults to a client with Timeout and no redirects.
	HTTP *http.Client
	// Timeout bounds each request (default 30s).
	Timeout time.Duration
	// MaxBytes caps a response body (default DefaultMaxBytes).
	MaxBytes int64
	// UserAgent is sent with every request.
	UserAgent string
}

// ErrTooLarge is returned when a response exceeds MaxBytes.
var ErrTooLarge = errors.New("the response is too large")

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return fmt.Errorf("refusing to follow a redirect to %s: point the config at the API's final URL", req.URL.Redacted())
		},
	}
}

// Error is an HTTP error response.
type Error struct {
	Status  int
	Message string // the API's explanation, or the start of the body
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

// GetJSON requests path (relative to the endpoint's URL) with query, and
// decodes the JSON response into out.
func (c *Client) GetJSON(ctx context.Context, ep *config.Endpoint, path string, query url.Values, out any) error {
	body, err := c.Get(ctx, ep, path, query)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("parsing the response from %s: %w", path, err)
	}
	return nil
}

// Get requests path with query and returns the body of a 2xx response.
func (c *Client) Get(ctx context.Context, ep *config.Endpoint, path string, query url.Values) ([]byte, error) {
	body, _, err := c.do(ctx, http.MethodGet, ep, path, query, nil, false)
	return body, err
}

// Post sends body as JSON to path and returns the response body. Only
// appliers use it, to carry out an approved change; tools only read.
func (c *Client) Post(ctx context.Context, ep *config.Endpoint, path string, body any) ([]byte, error) {
	data := []byte("{}")
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	out, _, err := c.do(ctx, http.MethodPost, ep, path, nil, data, false)
	return out, err
}

// GetRedirected requests path, which answers with a redirect to a
// pre-signed download (GitHub's logs do), and fetches that download. The
// redirect is followed once, only to https on one of allowedHosts (a host
// or a ".suffix"), and without the endpoint's token or tenant: the signed
// URL carries its own authorization.
func (c *Client) GetRedirected(ctx context.Context, ep *config.Endpoint, path string, query url.Values, allowedHosts []string) ([]byte, error) {
	body, loc, err := c.do(ctx, http.MethodGet, ep, path, query, nil, true)
	if err != nil || loc == nil {
		return body, err
	}
	if loc.Scheme != "https" || !hostAllowed(loc.Hostname(), allowedHosts) {
		return nil, fmt.Errorf("refusing to follow a redirect to %s", loc.Redacted())
	}
	plain := &config.Endpoint{URL: (&url.URL{Scheme: loc.Scheme, Host: loc.Host}).String()}
	out, _, err := c.do(ctx, http.MethodGet, plain, loc.EscapedPath(), loc.Query(), nil, false)
	return out, err
}

func hostAllowed(host string, allowed []string) bool {
	for _, a := range allowed {
		if host == a || strings.HasPrefix(a, ".") && strings.HasSuffix(host, a) {
			return true
		}
	}
	return false
}

// do makes one request. With redirect set, a 3xx answer returns its
// Location instead of an error.
func (c *Client) do(ctx context.Context, method string, ep *config.Endpoint, path string, query url.Values, payload []byte, redirect bool) ([]byte, *url.URL, error) {
	if ep == nil || ep.URL == "" {
		return nil, nil, errors.New("no endpoint configured")
	}
	base, err := url.Parse(ep.URL)
	if err != nil {
		return nil, nil, fmt.Errorf("endpoint URL: %w", err)
	}
	u := base.JoinPath(path)
	u.RawQuery = query.Encode()

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reqBody io.Reader
	if payload != nil {
		reqBody = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reqBody)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if ep.Tenant != "" {
		req.Header.Set("X-Scope-OrgID", ep.Tenant)
	}
	if ep.BearerTokenFile != "" {
		tok, err := os.ReadFile(ep.BearerTokenFile)
		if err != nil {
			return nil, nil, fmt.Errorf("reading the bearer token file: %w", err)
		}
		if t := strings.TrimSpace(string(tok)); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}

	hc := c.httpClient()
	if redirect {
		noFollow := *hc
		noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &noFollow
	}
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, fmt.Errorf("%s did not answer within %s", base.Host, timeout)
		}
		return nil, nil, fmt.Errorf("requesting %s: %w", u.Redacted(), unwrapURLError(err))
	}
	defer resp.Body.Close()
	if redirect && resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		loc, err := resp.Location()
		if err != nil {
			return nil, nil, fmt.Errorf("a redirect without a usable Location: %w", err)
		}
		return nil, loc, nil
	}
	max := c.MaxBytes
	if max <= 0 {
		max = DefaultMaxBytes
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, nil, fmt.Errorf("reading the response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, nil, &Error{Status: resp.StatusCode, Message: apiMessage(body)}
	}
	if int64(len(body)) > max {
		return nil, nil, fmt.Errorf("%w (over %d MB): narrow the query (a shorter time range, more specific labels, a lower limit)", ErrTooLarge, max>>20)
	}
	return body, nil, nil
}

// unwrapURLError drops net/url's "Get <url>:" prefix: the URL is already in
// the message.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// apiMessage extracts an error message from a response body: Prometheus and
// Loki answer {"status":"error","error":"..."}; Loki also answers plain text.
func apiMessage(body []byte) string {
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil {
		if e.Error != "" {
			return e.Error
		}
		if e.Message != "" {
			return e.Message
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 500 {
		s = s[:500] + "..."
	}
	return s
}
