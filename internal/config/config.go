// Package config loads and validates config/config.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// EnvVar names the environment variable that points at the config file.
const EnvVar = "DEVOPS_CONFIG"

// DefaultPath is tried when neither a flag nor $DEVOPS_CONFIG is given.
const DefaultPath = "config/config.yaml"

// UserPath is tried last: $XDG_CONFIG_HOME/devops-mcp/config.yaml, or else
// ~/.config/devops-mcp/config.yaml (macOS included, as most CLIs do), or
// %AppData%\devops-mcp\config.yaml on Windows. It lets devops-approve find
// the config from any directory.
func UserPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" || !filepath.IsAbs(dir) {
		var err error
		if runtime.GOOS == "windows" {
			dir, err = os.UserConfigDir()
		} else {
			dir, err = os.UserHomeDir()
			dir = filepath.Join(dir, ".config")
		}
		if err != nil {
			return ""
		}
	}
	return filepath.Join(dir, "devops-mcp", "config.yaml")
}

// Autonomy controls how much the agent may do without a human; policy.yaml
// maps each level to an effect per risk.
type Autonomy string

const (
	AutonomyHigh   Autonomy = "high"
	AutonomyMedium Autonomy = "medium"
	AutonomyLow    Autonomy = "low"
)

// Environment is one target (dev, staging, prod, ...). Every infra tool takes an
// explicit env name; there is no implicit "current context".
type Environment struct {
	K8sContext string `yaml:"k8s_context"`
	// K8sWriteContext, if set, is used for everything a change does (its
	// dry run, re-checks and apply), so read tools can run with read-only
	// credentials. Defaults to K8sContext.
	K8sWriteContext string `yaml:"k8s_write_context"`
	Kubeconfig      string `yaml:"kubeconfig"` // optional; default is kubectl's own lookup
	AWSProfile      string `yaml:"aws_profile"`
	// AWSRegion is the region the AWS tools read (default: the profile's).
	AWSRegion     string   `yaml:"aws_region"`
	TerraformDirs []string `yaml:"terraform_dirs"`
	// GitHubRepos are the repositories (owner/name) the GitHub tools may use
	// in this environment. Default: modules.github.repo.
	GitHubRepos []string `yaml:"github_repos"`
	// GCPProject is the Google Cloud project the GCP tools read, and
	// GCPConfiguration the gcloud configuration whose credentials they use
	// (default: gcloud's active one).
	GCPProject       string   `yaml:"gcp_project"`
	GCPConfiguration string   `yaml:"gcp_configuration"`
	Autonomy         Autonomy `yaml:"autonomy"`
	// Prometheus and Loki override the module's URL for this environment.
	Prometheus *Endpoint `yaml:"prometheus"`
	Loki       *Endpoint `yaml:"loki"`
}

// Endpoint is an HTTP API the server reads from (Prometheus, Loki).
type Endpoint struct {
	// URL is the API's base, e.g. https://prometheus.example.com or
	// http://loki:3100. Credentials never go in it: use BearerTokenFile.
	URL string `yaml:"url"`
	// BearerTokenFile holds a token sent as "Authorization: Bearer". The
	// file is read on every call, so rotation needs no restart. Like a
	// kubeconfig, it is hidden from the agent's shell.
	BearerTokenFile string `yaml:"bearer_token_file"`
	// Tenant is sent as X-Scope-OrgID (multi-tenant Loki and Mimir).
	Tenant string `yaml:"tenant"`
}

// PrometheusEndpoint is where the environment's Prometheus is, or nil when
// the module is off or no URL is configured for it.
func (c *Config) PrometheusEndpoint(env string) *Endpoint {
	return c.endpoint(c.Modules.Prometheus, c.Environments[env].Prometheus)
}

// LokiEndpoint is where the environment's Loki is, or nil.
func (c *Config) LokiEndpoint(env string) *Endpoint {
	return c.endpoint(c.Modules.Loki, c.Environments[env].Loki)
}

func (c *Config) endpoint(m ModuleHTTP, own *Endpoint) *Endpoint {
	if !m.Enabled {
		return nil
	}
	e := Endpoint{URL: m.URL, BearerTokenFile: m.BearerTokenFile, Tenant: m.Tenant}
	if own != nil {
		if own.URL != "" {
			// Another server: the module's credentials don't carry over.
			e = Endpoint{URL: own.URL}
		}
		if own.BearerTokenFile != "" {
			e.BearerTokenFile = own.BearerTokenFile
		}
		if own.Tenant != "" {
			e.Tenant = own.Tenant
		}
	}
	if e.URL == "" {
		return nil
	}
	e.BearerTokenFile = c.Resolve(e.BearerTokenFile)
	return &e
}

// CredentialFiles are the files holding credentials the config points at:
// kubeconfigs and API tokens. The agent's shell must not read them.
func (c *Config) CredentialFiles() []string {
	var out []string
	add := func(p string) {
		if p = c.Resolve(p); p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	add(c.Modules.Prometheus.BearerTokenFile)
	add(c.Modules.Loki.BearerTokenFile)
	add(c.Modules.GitHub.BearerTokenFile)
	add(c.Bot.TokenFile)
	add(c.Bot.Slack.WebhookURLFile)
	add(c.Bot.Slack.SigningSecretFile)
	for _, name := range c.EnvNames() {
		e := c.Environments[name]
		add(e.Kubeconfig)
		for _, ep := range []*Endpoint{e.Prometheus, e.Loki} {
			if ep != nil {
				add(ep.BearerTokenFile)
			}
		}
	}
	return out
}

// WriteContext is the kubectl context changes run with.
func (e Environment) WriteContext() string {
	if e.K8sWriteContext != "" {
		return e.K8sWriteContext
	}
	return e.K8sContext
}

// ModuleGitHub configures the GitHub tools.
type ModuleGitHub struct {
	Enabled bool `yaml:"enabled"`
	// Repo is the default repository (owner/name) for environments that
	// don't list github_repos.
	Repo string `yaml:"repo"`
	// URL is the API base: https://api.github.com (default), or
	// https://HOST/api/v3 for GitHub Enterprise Server.
	URL string `yaml:"url"`
	// BearerTokenFile holds the token. Give it read access to Actions and
	// pull requests, and write access to Actions only if re-runs are wanted.
	BearerTokenFile string `yaml:"bearer_token_file"`
}

// GitHubRepos are the repositories env may use, or nil when the module is off.
func (c *Config) GitHubRepos(env string) []string {
	if !c.Modules.GitHub.Enabled {
		return nil
	}
	if r := c.Environments[env].GitHubRepos; len(r) > 0 {
		return r
	}
	if c.Modules.GitHub.Repo != "" {
		return []string{c.Modules.GitHub.Repo}
	}
	return nil
}

// GitHubEndpoint is the GitHub API with its token.
func (c *Config) GitHubEndpoint() *Endpoint {
	u := c.Modules.GitHub.URL
	if u == "" {
		u = "https://api.github.com"
	}
	return &Endpoint{URL: u, BearerTokenFile: c.Resolve(c.Modules.GitHub.BearerTokenFile)}
}

// ModuleHTTP configures an HTTP-backed module: Prometheus or Loki. URL,
// BearerTokenFile and Tenant apply to every environment that doesn't set
// its own endpoint.
type ModuleHTTP struct {
	Enabled         bool   `yaml:"enabled"`
	URL             string `yaml:"url"`
	BearerTokenFile string `yaml:"bearer_token_file"`
	Tenant          string `yaml:"tenant"`
}

// Terraform configures the Terraform tools. Each environment lists its root
// modules in terraform_dirs.
type Terraform struct {
	// Binary is terraform (default) or tofu.
	Binary string `yaml:"binary"`
	// TimeoutSec bounds a plan or an apply (default 900): they take longer
	// than the other commands.
	TimeoutSec float64 `yaml:"timeout_sec"`
}

// Timeout returns TimeoutSec as a Duration.
func (t Terraform) Timeout() time.Duration { return time.Duration(t.TimeoutSec * float64(time.Second)) }

// Triage configures read-only investigations run by the bot and the evals:
// a headless coding agent (Claude Code by default) started in the project
// with only the devops read tools allowed.
type Triage struct {
	// Command starts the agent; the prompt and tool restrictions are
	// appended (default: [claude]).
	Command []string `yaml:"command"`
	// TimeoutSec bounds one investigation (default 600).
	TimeoutSec float64 `yaml:"timeout_sec"`
}

// Timeout returns TimeoutSec as a Duration.
func (t Triage) Timeout() time.Duration { return time.Duration(t.TimeoutSec * float64(time.Second)) }

// Bot configures `devops-mcp bot`: Alertmanager webhooks and Slack.
type Bot struct {
	// Listen is the address to serve on (default 127.0.0.1:8090).
	Listen string `yaml:"listen"`
	// TokenFile holds the bearer token Alertmanager must send.
	TokenFile string `yaml:"token_file"`
	// EnvLabel is the alert label naming the environment (default env).
	EnvLabel string `yaml:"env_label"`
	// CooldownSec skips an alert group triaged this recently (default 1800).
	CooldownSec float64 `yaml:"cooldown_sec"`
	Slack       struct {
		// WebhookURLFile holds a Slack incoming-webhook URL for reports.
		WebhookURLFile string `yaml:"webhook_url_file"`
		// SigningSecretFile holds the Slack app's signing secret, for the
		// /devops slash command.
		SigningSecretFile string `yaml:"signing_secret_file"`
	} `yaml:"slack"`
}

// Cooldown returns CooldownSec as a Duration.
func (b Bot) Cooldown() time.Duration { return time.Duration(b.CooldownSec * float64(time.Second)) }

// Runbooks configures the runbook search tools.
type Runbooks struct {
	// Dirs hold Markdown runbooks, searched recursively. Relative paths
	// resolve against the project root.
	Dirs []string `yaml:"dirs"`
}

// Modules toggles tool groups.
type Modules struct {
	K8s        bool         `yaml:"k8s"`
	Terraform  bool         `yaml:"terraform"`
	AWS        bool         `yaml:"aws"`
	GCP        bool         `yaml:"gcp"`
	GitHub     ModuleGitHub `yaml:"github"`
	Prometheus ModuleHTTP   `yaml:"prometheus"`
	Loki       ModuleHTTP   `yaml:"loki"`
}

// Limits bound how much work a single tool call can do and return.
type Limits struct {
	MaxOutputChars    int     `yaml:"max_output_chars"`
	CommandTimeoutSec float64 `yaml:"command_timeout_sec"`
	MaxLogLines       int     `yaml:"max_log_lines"`
	MaxEvents         int     `yaml:"max_events"`
	// MaxReplicas caps what propose_k8s_scale accepts, so a typo can't ask
	// for thousands of pods.
	MaxReplicas int `yaml:"max_replicas"`
	// MaxSeries caps the time series a Prometheus or Loki metric query
	// returns, and MaxPoints the samples kept per series in a range query.
	MaxSeries int `yaml:"max_series"`
	MaxPoints int `yaml:"max_points"`
}

// CommandTimeout returns the per-command timeout as a Duration.
func (l Limits) CommandTimeout() time.Duration {
	return time.Duration(l.CommandTimeoutSec * float64(time.Second))
}

// Audit configures the audit log.
type Audit struct {
	Path string `yaml:"path"`
}

// Changes configures where proposed changes are kept.
type Changes struct {
	// Dir holds one JSON file per change. devops-mcp and devops-approve must
	// use the same directory.
	Dir string `yaml:"dir"`
}

// Guard configures `devops-mcp guard`, the hook that keeps the agent's own
// shell away from infrastructure CLIs.
type Guard struct {
	// Block adds CLIs to the built-in list (kubectl, helm, terraform, aws, ...).
	Block []string `yaml:"block"`
	// Allow lets the agent run more commands in its shell, as argument
	// patterns: "aws s3 ls *" allows `aws s3 ls` with any arguments. Their
	// output is neither redacted nor audited, so allow only what is harmless.
	Allow []string `yaml:"allow"`
}

// Config is the whole config file.
type Config struct {
	Environments map[string]Environment `yaml:"environments"`
	Modules      Modules                `yaml:"modules"`
	Limits       Limits                 `yaml:"limits"`
	Audit        Audit                  `yaml:"audit"`
	Changes      Changes                `yaml:"changes"`
	Guard        Guard                  `yaml:"guard"`
	Runbooks     Runbooks               `yaml:"runbooks"`
	Terraform    Terraform              `yaml:"terraform"`
	Triage       Triage                 `yaml:"triage"`
	Bot          Bot                    `yaml:"bot"`
	// PolicyFile is policy.yaml. When empty, policy.yaml next to this file is
	// used if it exists, and the built-in policy otherwise.
	PolicyFile string `yaml:"policy_file"`

	// Path is the absolute path the config was loaded from.
	Path string `yaml:"-"`
	// Root is the directory relative paths resolve against: the project root
	// (parent of config/) when the file lives in a config/ directory, otherwise
	// the file's own directory.
	Root string `yaml:"-"`
}

func defaults() Config {
	return Config{
		Modules: Modules{K8s: true},
		Limits: Limits{
			MaxOutputChars:    20000,
			CommandTimeoutSec: 120,
			MaxLogLines:       500,
			MaxEvents:         50,
			MaxReplicas:       50,
			MaxSeries:         50,
			MaxPoints:         60,
		},
		Terraform: Terraform{Binary: "terraform", TimeoutSec: 900},
		Triage:    Triage{Command: []string{"claude"}, TimeoutSec: 600},
		Bot:       Bot{Listen: "127.0.0.1:8090", EnvLabel: "env", CooldownSec: 1800},
		Audit:     Audit{Path: "audit/audit.jsonl"},
		Changes:   Changes{Dir: "state/changes"},
	}
}

var (
	envNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	cliNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
)

// Load reads the config from path, or $DEVOPS_CONFIG, or config/config.yaml
// in the working directory, or UserPath.
func Load(path string) (*Config, error) {
	if path == "" {
		path = os.Getenv(EnvVar)
	}
	if path == "" {
		path = DefaultPath
		if !isDevopsConfig(path) {
			// No config/config.yaml here, or it belongs to something else
			// (an application's own config): use the user's config.
			if user := UserPath(); user != "" {
				if _, err := os.Stat(user); err == nil {
					path = user
				}
			}
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("config path %q: %w", path, err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("no config at %s: pass -config, set $%s, or create %s or %s", abs, EnvVar, DefaultPath, UserPath())
		}
		return nil, fmt.Errorf("reading config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", abs, err)
	}
	cfg.Path = abs
	cfg.Root = rootFor(abs)
	return cfg, nil
}

// isDevopsConfig reports whether path exists and looks like a devops config
// (it has an environments key), so ./config/config.yaml in an application
// repository isn't mistaken for one.
func isDevopsConfig(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var top map[string]any
	if yaml.Unmarshal(data, &top) != nil {
		return true // ours or not, report its errors rather than skip it
	}
	_, ok := top["environments"]
	return ok
}

var (
	gcpProjectRE = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	gcpConfigRE  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
)

var labelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,127}$`)

var tenantRE = regexp.MustCompile(`^[A-Za-z0-9!._*'()|-]{1,150}$`)

// validEndpoint checks an endpoint's URL (http or https, no credentials, no
// query) and tenant. An empty URL is fine: the endpoint inherits the
// module's.
func validEndpoint(key string, e Endpoint) []error {
	var errs []error
	if e.URL != "" {
		u, err := url.Parse(e.URL)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s.url: %v", key, err))
		case u.Scheme != "http" && u.Scheme != "https":
			errs = append(errs, fmt.Errorf("%s.url: %q must start with http:// or https://", key, e.URL))
		case u.Host == "":
			errs = append(errs, fmt.Errorf("%s.url: %q has no host", key, e.URL))
		case u.User != nil:
			errs = append(errs, fmt.Errorf("%s.url: credentials don't belong in the URL; put a token in bearer_token_file", key))
		case u.RawQuery != "" || u.Fragment != "":
			errs = append(errs, fmt.Errorf("%s.url: %q must not have a query or fragment", key, e.URL))
		}
	}
	if e.Tenant != "" && !tenantRE.MatchString(e.Tenant) {
		errs = append(errs, fmt.Errorf("%s.tenant: %q is not a valid tenant ID", key, e.Tenant))
	}
	return errs
}

// Parse decodes and validates YAML config. Unknown keys are rejected so a typo
// in a safety setting fails loudly instead of being ignored.
func Parse(data []byte) (*Config, error) {
	cfg := defaults()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("invalid YAML: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	wd, _ := os.Getwd()
	cfg.Root = wd
	return &cfg, nil
}

func (c *Config) validate() error {
	var errs []error
	if len(c.Environments) == 0 {
		errs = append(errs, errors.New("environments: at least one environment is required"))
	}
	for name, env := range c.Environments {
		if !envNameRE.MatchString(name) {
			errs = append(errs, fmt.Errorf("environments: invalid name %q (lowercase letters, digits, '-')", name))
		}
		switch env.Autonomy {
		case "":
			env.Autonomy = AutonomyLow // safest default
			c.Environments[name] = env
		case AutonomyHigh, AutonomyMedium, AutonomyLow:
		default:
			errs = append(errs, fmt.Errorf("environments.%s.autonomy: %q is not one of high, medium, low", name, env.Autonomy))
		}
		for key, ep := range map[string]*Endpoint{"prometheus": env.Prometheus, "loki": env.Loki} {
			if ep != nil {
				errs = append(errs, validEndpoint("environments."+name+"."+key, *ep)...)
			}
		}
	}
	for key, m := range map[string]ModuleHTTP{"prometheus": c.Modules.Prometheus, "loki": c.Modules.Loki} {
		errs = append(errs, validEndpoint("modules."+key, Endpoint{URL: m.URL, BearerTokenFile: m.BearerTokenFile, Tenant: m.Tenant})...)
	}
	l := c.Limits
	if l.MaxSeries <= 0 {
		errs = append(errs, errors.New("limits.max_series must be > 0"))
	}
	if l.MaxPoints < 2 {
		errs = append(errs, errors.New("limits.max_points must be >= 2"))
	}
	if c.Terraform.Binary != "terraform" && c.Terraform.Binary != "tofu" {
		errs = append(errs, fmt.Errorf("terraform.binary: %q is not terraform or tofu", c.Terraform.Binary))
	}
	if len(c.Triage.Command) == 0 || strings.TrimSpace(c.Triage.Command[0]) == "" {
		errs = append(errs, errors.New("triage.command must name a program"))
	}
	if c.Triage.TimeoutSec <= 0 || c.Bot.CooldownSec < 0 {
		errs = append(errs, errors.New("triage.timeout_sec must be > 0 and bot.cooldown_sec >= 0"))
	}
	if !labelNameRE.MatchString(c.Bot.EnvLabel) {
		errs = append(errs, fmt.Errorf("bot.env_label: %q is not a label name", c.Bot.EnvLabel))
	}
	if c.Terraform.TimeoutSec <= 0 {
		errs = append(errs, errors.New("terraform.timeout_sec must be > 0"))
	}
	for _, name := range c.EnvNames() {
		for _, d := range c.Environments[name].TerraformDirs {
			if strings.TrimSpace(d) == "" || strings.HasPrefix(d, "-") {
				errs = append(errs, fmt.Errorf("environments.%s.terraform_dirs: %q is not a directory", name, d))
			}
		}
	}
	repoRE := regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)
	if r := c.Modules.GitHub.Repo; r != "" && !repoRE.MatchString(r) {
		errs = append(errs, fmt.Errorf("modules.github.repo: %q is not owner/name", r))
	}
	errs = append(errs, validEndpoint("modules.github", Endpoint{URL: c.Modules.GitHub.URL})...)
	regionRE := regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d$`)
	for _, name := range c.EnvNames() {
		e := c.Environments[name]
		for _, r := range e.GitHubRepos {
			if !repoRE.MatchString(r) {
				errs = append(errs, fmt.Errorf("environments.%s.github_repos: %q is not owner/name", name, r))
			}
		}
		if e.AWSRegion != "" && !regionRE.MatchString(e.AWSRegion) {
			errs = append(errs, fmt.Errorf("environments.%s.aws_region: %q is not an AWS region", name, e.AWSRegion))
		}
		if p := e.GCPProject; p != "" && !gcpProjectRE.MatchString(p) {
			errs = append(errs, fmt.Errorf("environments.%s.gcp_project: %q is not a project ID", name, p))
		}
		if c := e.GCPConfiguration; c != "" && !gcpConfigRE.MatchString(c) {
			errs = append(errs, fmt.Errorf("environments.%s.gcp_configuration: %q is not a gcloud configuration name", name, c))
		}
		if p := e.AWSProfile; p != "" && (strings.HasPrefix(p, "-") || strings.ContainsAny(p, " \t\n")) {
			errs = append(errs, fmt.Errorf("environments.%s.aws_profile: %q is not a profile name", name, p))
		}
	}
	for _, d := range c.Runbooks.Dirs {
		if strings.TrimSpace(d) == "" {
			errs = append(errs, errors.New("runbooks.dirs: empty path"))
		}
	}
	if l.MaxOutputChars <= 0 {
		errs = append(errs, errors.New("limits.max_output_chars must be > 0"))
	}
	if l.CommandTimeoutSec <= 0 {
		errs = append(errs, errors.New("limits.command_timeout_sec must be > 0"))
	}
	if l.MaxLogLines <= 0 {
		errs = append(errs, errors.New("limits.max_log_lines must be > 0"))
	}
	if l.MaxEvents <= 0 {
		errs = append(errs, errors.New("limits.max_events must be > 0"))
	}
	if l.MaxReplicas <= 0 {
		errs = append(errs, errors.New("limits.max_replicas must be > 0"))
	}
	if strings.TrimSpace(c.Audit.Path) == "" {
		errs = append(errs, errors.New("audit.path must not be empty"))
	}
	if strings.TrimSpace(c.Changes.Dir) == "" {
		errs = append(errs, errors.New("changes.dir must not be empty"))
	}
	for _, name := range c.Guard.Block {
		if !cliNameRE.MatchString(name) {
			errs = append(errs, fmt.Errorf("guard.block: %q is not a command name", name))
		}
	}
	for _, p := range c.Guard.Allow {
		words := strings.Fields(p)
		switch {
		case len(words) == 0:
			errs = append(errs, errors.New("guard.allow: empty pattern"))
		case words[0] == "devops-approve":
			errs = append(errs, fmt.Errorf("guard.allow: %q: devops-approve can't be allowed; approvals must come from a person", p))
		case !cliNameRE.MatchString(words[0]):
			errs = append(errs, fmt.Errorf("guard.allow: %q must start with a command name", p))
		}
	}
	return errors.Join(errs...)
}

// Env returns the named environment or an error listing the valid names.
func (c *Config) Env(name string) (Environment, error) {
	env, ok := c.Environments[name]
	if !ok {
		return Environment{}, fmt.Errorf("unknown env %q; valid envs: %s", name, strings.Join(c.EnvNames(), ", "))
	}
	return env, nil
}

// EnvNames returns the configured environment names, sorted.
func (c *Config) EnvNames() []string {
	names := make([]string, 0, len(c.Environments))
	for n := range c.Environments {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Resolve makes p absolute relative to Root.
func (c *Config) Resolve(p string) string {
	if p == "" {
		return p
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return filepath.Join(c.Root, p)
}

// AuditPath is the absolute path of the audit log.
func (c *Config) AuditPath() string { return c.Resolve(c.Audit.Path) }

// ChangesDir is the absolute path of the change store.
func (c *Config) ChangesDir() string { return c.Resolve(c.Changes.Dir) }

// PolicyPath returns where to load policy.yaml from, and whether the file is
// required (set explicitly) or optional (the default location). An empty path
// means the built-in policy.
func (c *Config) PolicyPath() (path string, required bool) {
	if c.PolicyFile != "" {
		return c.Resolve(c.PolicyFile), true
	}
	if c.Path == "" {
		return "", false
	}
	return filepath.Join(filepath.Dir(c.Path), "policy.yaml"), false
}

func rootFor(configPath string) string {
	dir := filepath.Dir(configPath)
	if filepath.Base(dir) == "config" {
		return filepath.Dir(dir)
	}
	return dir
}
