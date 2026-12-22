// Package bot is `devops-mcp bot`: an HTTP service that turns Alertmanager
// webhooks and a Slack slash command into read-only investigations, and
// posts the reports to Slack.
//
// It never changes anything. Investigations run through internal/triage
// with only the devops read tools; a report suggests an action, and a
// person decides (proposals and approvals still go through Claude Code and
// devops-approve). Every investigation is recorded in the audit log.
package bot

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/httpapi"
	"github.com/dhruvdumra/deployment-harness/internal/triage"
)

// Triager runs one investigation and returns its report.
type Triager interface {
	Run(ctx context.Context, req triage.Request) (string, error)
}

// Bot serves the webhooks and runs investigations one at a time.
type Bot struct {
	Cfg    *config.Config
	Triage Triager
	Audit  *audit.Logger
	HTTP   *httpapi.Client
	Logger *slog.Logger
	Now    func() time.Time
	// SlackHosts are where report replies may be posted (default
	// hooks.slack.com).
	SlackHosts []string

	queue chan job
	mu    sync.Mutex
	seen  map[string]time.Time
}

type job struct {
	source  string // alertmanager or slack
	env     string
	summary string // what is being investigated, for the audit log and the report title
	prompt  string
	replyTo string // a Slack response_url, or "" for the incoming webhook
}

const (
	maxBody      = 1 << 20
	queueSize    = 32
	maxSlackText = 3500
)

func (b *Bot) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// Handler serves POST /alertmanager, POST /slack/command and GET /healthz.
func (b *Bot) Handler() http.Handler {
	if b.queue == nil {
		b.queue = make(chan job, queueSize)
		b.seen = map[string]time.Time{}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /alertmanager", b.alertmanager)
	mux.HandleFunc("POST /slack/command", b.slackCommand)
	return mux
}

// Run works through the queue until ctx is done.
func (b *Bot) Run(ctx context.Context) {
	if b.queue == nil {
		b.Handler()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-b.queue:
			b.work(ctx, j)
		}
	}
}

func readSecret(path string) (string, error) {
	if path == "" {
		return "", errors.New("not configured")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", errors.New("empty")
	}
	return s, nil
}

func (b *Bot) enqueue(j job) bool {
	select {
	case b.queue <- j:
		return true
	default:
		return false
	}
}

// --- Alertmanager

type amPayload struct {
	Status       string            `json:"status"`
	GroupKey     string            `json:"groupKey"`
	CommonLabels map[string]string `json:"commonLabels"`
	Alerts       []struct {
		Status      string            `json:"status"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		StartsAt    string            `json:"startsAt"`
		Fingerprint string            `json:"fingerprint"`
	} `json:"alerts"`
}

func (b *Bot) alertmanager(w http.ResponseWriter, r *http.Request) {
	want, err := readSecret(b.Cfg.Bot.TokenFile)
	if err != nil {
		http.Error(w, "the bot has no token configured (bot.token_file)", http.StatusServiceUnavailable)
		return
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var p amPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&p); err != nil {
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	var firing []triage.Alert
	var keys, names []string
	env := p.CommonLabels[b.Cfg.Bot.EnvLabel]
	for _, a := range p.Alerts {
		if a.Status != "firing" {
			continue
		}
		if env == "" {
			env = a.Labels[b.Cfg.Bot.EnvLabel]
		}
		firing = append(firing, triage.Alert{Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt})
		keys = append(keys, a.Fingerprint)
		if n := a.Labels["alertname"]; n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(firing) == 0 {
		w.WriteHeader(http.StatusOK) // resolved: nothing to investigate
		return
	}
	if _, ok := b.Cfg.Environments[env]; !ok {
		b.log().Warn("alert for an unknown env", "env", env, "label", b.Cfg.Bot.EnvLabel)
		http.Error(w, fmt.Sprintf("label %s=%q is not a configured environment", b.Cfg.Bot.EnvLabel, env), http.StatusUnprocessableEntity)
		return
	}
	sort.Strings(keys)
	key := env + "|" + p.GroupKey + "|" + strings.Join(keys, ",")
	b.mu.Lock()
	last, recent := b.seen[key]
	recent = recent && b.now().Sub(last) < b.Cfg.Bot.Cooldown()
	if !recent {
		b.seen[key] = b.now()
	}
	b.mu.Unlock()
	if recent {
		w.WriteHeader(http.StatusOK) // already investigated within the cooldown
		return
	}
	j := job{source: "alertmanager", env: env, summary: strings.Join(names, ", "), prompt: triage.AlertPrompt(env, firing)}
	if !b.enqueue(j) {
		b.mu.Lock()
		delete(b.seen, key) // let Alertmanager's retry get in
		b.mu.Unlock()
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// --- Slack slash command: /devops <env> <question>

func (b *Bot) slackCommand(w http.ResponseWriter, r *http.Request) {
	secret, err := readSecret(b.Cfg.Bot.Slack.SigningSecretFile)
	if err != nil {
		http.Error(w, "the bot has no Slack signing secret configured", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !b.slackSigned(secret, r.Header.Get("X-Slack-Request-Timestamp"), r.Header.Get("X-Slack-Signature"), body) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	reply := func(text string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"response_type": "ephemeral", "text": text})
	}
	env, question, _ := strings.Cut(strings.TrimSpace(form.Get("text")), " ")
	question = strings.TrimSpace(question)
	if _, ok := b.Cfg.Environments[env]; !ok || question == "" {
		reply(fmt.Sprintf("Usage: /devops <env> <question>, with env one of: %s. I investigate read-only and "+
			"suggest what to do; changes go through Claude Code and devops-approve.", strings.Join(b.Cfg.EnvNames(), ", ")))
		return
	}
	if len(question) > 1000 {
		reply("That question is too long (1000 characters at most).")
		return
	}
	respURL := form.Get("response_url")
	if !b.slackURL(respURL) {
		http.Error(w, "bad response_url", http.StatusBadRequest)
		return
	}
	who := form.Get("user_name")
	if who == "" {
		who = "someone"
	}
	j := job{source: "slack", env: env, summary: question, prompt: triage.QuestionPrompt(env, question, who+" (on Slack)"), replyTo: respURL}
	if !b.enqueue(j) {
		reply("I'm busy with other investigations; try again in a few minutes.")
		return
	}
	reply(fmt.Sprintf("Looking into it in %s, read-only. I'll post what I find here.", env))
}

// slackSigned checks Slack's request signature: v0=HMAC-SHA256(secret,
// "v0:<timestamp>:<body>"), within five minutes.
func (b *Bot) slackSigned(secret, ts, sig string, body []byte) bool {
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	if d := b.now().Sub(time.Unix(sec, 0)); d > 5*time.Minute || d < -5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + ts + ":"))
	mac.Write(body)
	want := "v0=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(sig))
}

func (b *Bot) slackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	hosts := b.SlackHosts
	if hosts == nil {
		hosts = []string{"hooks.slack.com"}
	}
	return slices.Contains(hosts, u.Host)
}

// --- running and reporting

func (b *Bot) work(ctx context.Context, j job) {
	start := b.now()
	report, err := b.Triage.Run(ctx, triage.Request{Prompt: j.prompt})
	status := audit.StatusOK
	text := report
	if err != nil {
		status = audit.StatusError
		text = "The investigation failed: " + err.Error()
	}
	if aerr := b.Audit.Record(audit.Event{
		Tool: "bot.triage", Env: j.env, Status: status, Result: report, Duration: b.now().Sub(start),
		Args: map[string]string{"source": j.source, "about": j.summary}, Error: errString(err),
	}); aerr != nil {
		b.log().Error("audit write failed", "err", aerr)
		text = "The investigation finished, but it could not be written to the audit log, so its report is withheld."
	}
	title := fmt.Sprintf("*Investigation in %s* (%s): %s", j.env, j.source, j.summary)
	if err := b.post(ctx, j.replyTo, title+"\n\n"+clip(text, maxSlackText)); err != nil {
		b.log().Error("posting the report", "err", err)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n… (cut; the full report is in the bot's log)"
}

// post sends text to a Slack response_url, or to the incoming webhook.
func (b *Bot) post(ctx context.Context, replyTo, text string) error {
	target := replyTo
	if target == "" {
		u, err := readSecret(b.Cfg.Bot.Slack.WebhookURLFile)
		if err != nil {
			b.log().Info("report (no Slack webhook configured)", "text", text)
			return nil
		}
		if !b.slackURL(u) {
			return errors.New("bot.slack.webhook_url_file does not hold a Slack webhook URL")
		}
		target = u
	}
	u, err := url.Parse(target)
	if err != nil {
		return err
	}
	ep := &config.Endpoint{URL: u.Scheme + "://" + u.Host}
	_, err = b.HTTP.Post(ctx, ep, u.EscapedPath(), map[string]string{"text": text, "response_type": "in_channel"})
	return err
}

func (b *Bot) log() *slog.Logger {
	if b.Logger != nil {
		return b.Logger
	}
	return slog.Default()
}
