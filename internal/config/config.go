// Package config loads and validates config/config.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// EnvVar names the environment variable that points at the config file.
const EnvVar = "DEVOPS_CONFIG"

// DefaultPath is used when neither a flag nor $DEVOPS_CONFIG is given.
const DefaultPath = "config/config.yaml"

// Autonomy controls how much the agent may do without a human (enforced from Phase 2).
type Autonomy string

const (
	AutonomyHigh   Autonomy = "high"
	AutonomyMedium Autonomy = "medium"
	AutonomyLow    Autonomy = "low"
)

// Environment is one target (dev, staging, prod, ...). Every infra tool takes an
// explicit env name; there is no implicit "current context".
type Environment struct {
	K8sContext    string   `yaml:"k8s_context"`
	Kubeconfig    string   `yaml:"kubeconfig"` // optional; default is kubectl's own lookup
	AWSProfile    string   `yaml:"aws_profile"`
	TerraformDirs []string `yaml:"terraform_dirs"`
	Autonomy      Autonomy `yaml:"autonomy"`
}

// ModuleGitHub configures the GitHub Actions module (Phase 6).
type ModuleGitHub struct {
	Enabled bool   `yaml:"enabled"`
	Repo    string `yaml:"repo"`
}

// ModuleHTTP configures an HTTP-backed module such as Prometheus or Loki (Phase 4).
type ModuleHTTP struct {
	Enabled bool   `yaml:"enabled"`
	URL     string `yaml:"url"`
}

// Modules toggles tool groups. Only K8s is implemented in Phase 1.
type Modules struct {
	K8s        bool         `yaml:"k8s"`
	Terraform  bool         `yaml:"terraform"`
	AWS        bool         `yaml:"aws"`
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
}

// CommandTimeout returns the per-command timeout as a Duration.
func (l Limits) CommandTimeout() time.Duration {
	return time.Duration(l.CommandTimeoutSec * float64(time.Second))
}

// Audit configures the audit log.
type Audit struct {
	Path string `yaml:"path"`
}

// Config is the whole config file.
type Config struct {
	Environments map[string]Environment `yaml:"environments"`
	Modules      Modules                `yaml:"modules"`
	Limits       Limits                 `yaml:"limits"`
	Audit        Audit                  `yaml:"audit"`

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
		},
		Audit: Audit{Path: "audit/audit.jsonl"},
	}
}

var envNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// Load reads the config from path, or $DEVOPS_CONFIG, or config/config.yaml.
func Load(path string) (*Config, error) {
	if path == "" {
		path = os.Getenv(EnvVar)
	}
	if path == "" {
		path = DefaultPath
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("config path %q: %w", path, err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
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
	}
	l := c.Limits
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
	if strings.TrimSpace(c.Audit.Path) == "" {
		errs = append(errs, errors.New("audit.path must not be empty"))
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
	if p == "" || filepath.IsAbs(p) {
		return p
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

func rootFor(configPath string) string {
	dir := filepath.Dir(configPath)
	if filepath.Base(dir) == "config" {
		return filepath.Dir(dir)
	}
	return dir
}
