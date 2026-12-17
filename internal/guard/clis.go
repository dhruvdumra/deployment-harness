package guard

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// cli describes one command-line tool the agent must not run in its own
// shell. Everything it does is denied unless the arguments match one of its
// allow patterns: commands that stay local (render, format, validate, print
// help) or only print the CLI's own version.
type cli struct {
	name string
	// verbs are the tool's subcommands. They tell a mention of the tool
	// ("trivy config terraform") apart from a run of it ("sudo terraform
	// apply") when it appears inside another command. Nil means any plain
	// word may be a subcommand (kubectx prod, stern my-pod).
	verbs []string
	// allow lists the argument patterns that may run: each pattern is matched
	// against the arguments after the tool name. A trailing "*" matches any
	// remaining arguments; without it the arguments must match exactly.
	allow [][]string
	// skipPrefix are leading options that don't change what runs, such as
	// terraform's -chdir=DIR; they are skipped before matching.
	skipPrefix []string
	// always denies every use, whatever the arguments (devops-approve).
	always bool
}

// Patterns every guarded tool allows: printing its version or help.
var versionAndHelp = [][]string{
	{}, // the bare command prints usage
	{"version", "*"}, {"--version"}, {"-version"}, {"help", "*"}, {"--help"}, {"-h"}, {"-help"},
}

func patterns(extra ...string) [][]string {
	out := slices.Clone(versionAndHelp)
	for _, p := range extra {
		out = append(out, strings.Fields(p))
	}
	return out
}

var kubectlVerbs = []string{
	"create", "expose", "run", "set", "explain", "get", "edit", "delete", "rollout", "scale", "autoscale",
	"certificate", "cluster-info", "top", "cordon", "uncordon", "drain", "taint", "describe", "logs", "attach",
	"exec", "port-forward", "proxy", "cp", "auth", "debug", "events", "diff", "apply", "patch", "replace", "wait",
	"kustomize", "label", "annotate", "completion", "api-resources", "api-versions", "config", "plugin",
	"version", "alpha", "options",
}

// Local or harmless kubectl commands: API schema and discovery, rendering
// kustomizations, and listing (not printing) kubeconfig contexts.
var kubectlAllow = []string{
	"explain *", "api-resources *", "api-versions *", "kustomize *", "completion *", "plugin list *",
	"config get-contexts *", "config current-context", "config get-clusters",
}

var terraformVerbs = []string{
	"init", "validate", "plan", "apply", "destroy", "console", "fmt", "force-unlock", "get", "graph", "import",
	"login", "logout", "metadata", "modules", "output", "providers", "refresh", "show", "state", "taint", "test",
	"untaint", "version", "workspace", "stacks",
}

// Local terraform commands: formatting, validation, fetching modules, and an
// init that doesn't touch the backend (needed before validate).
var terraformAllow = []string{"fmt *", "validate *", "get *", "init -backend=false *", "workspace show"}

var awsServices = []string{
	"s3", "s3api", "s3control", "ec2", "iam", "sts", "eks", "ecs", "ecr", "ecr-public", "lambda", "rds", "dynamodb",
	"cloudformation", "cloudwatch", "logs", "events", "ssm", "secretsmanager", "kms", "route53", "elb", "elbv2",
	"autoscaling", "application-autoscaling", "sns", "sqs", "kinesis", "firehose", "apigateway", "apigatewayv2",
	"cloudfront", "acm", "organizations", "configure", "sso", "sso-admin", "efs", "elasticache", "es",
	"opensearch", "redshift", "glue", "athena", "emr", "stepfunctions", "codebuild", "codepipeline", "codedeploy",
	"codecommit", "backup", "batch", "cognito-idp", "wafv2", "guardduty", "securityhub", "config", "ce",
	"budgets", "resourcegroupstaggingapi", "servicediscovery", "eks-auth", "lightsail", "ram", "transfer",
	"cloudtrail", "deploy", "ecs-tasks", "help",
}

var gcloudGroups = []string{
	"compute", "container", "iam", "projects", "auth", "config", "sql", "storage", "functions", "run", "app",
	"pubsub", "secrets", "kms", "dns", "deployment-manager", "services", "logging", "monitoring", "beta",
	"alpha", "artifacts", "builds", "dataproc", "dataflow", "bigtable", "spanner", "redis", "filestore",
	"organizations", "resource-manager", "scheduler", "tasks", "workflows", "firestore", "help", "version",
	"info", "components", "init",
}

var azGroups = []string{
	"account", "group", "vm", "vmss", "aks", "acr", "storage", "network", "keyvault", "webapp", "functionapp",
	"sql", "cosmosdb", "monitor", "role", "ad", "login", "logout", "deployment", "resource", "identity",
	"postgres", "mysql", "redis", "servicebus", "eventhubs", "containerapp", "appservice", "policy", "lock",
	"snapshot", "disk", "image", "help", "version", "upgrade", "extension", "config",
}

// builtinCLIs are blocked in the agent's shell by default.
var builtinCLIs = []cli{
	{name: "devops-approve", always: true},

	// Kubernetes
	{name: "kubectl", verbs: kubectlVerbs, allow: patterns(kubectlAllow...)},
	{name: "oc", verbs: append(slices.Clone(kubectlVerbs), "login", "logout", "project", "projects", "new-app", "new-project", "adm", "start-build", "whoami"),
		allow: patterns(kubectlAllow...)},
	{name: "helm", verbs: []string{"completion", "create", "dependency", "dep", "env", "get", "help", "history", "install",
		"lint", "list", "ls", "package", "plugin", "pull", "push", "registry", "repo", "rollback", "search", "show",
		"status", "template", "test", "uninstall", "delete", "upgrade", "verify", "version"},
		// Rendering, linting and packaging charts never touch a cluster.
		allow: patterns("template *", "lint *", "create *", "package *", "show *", "search *", "pull *",
			"dependency build *", "dependency update *", "dependency list *", "dep build *", "dep update *",
			"dep list *", "repo list *", "plugin list *", "completion *", "env *")},
	{name: "helmfile", verbs: []string{"apply", "sync", "destroy", "diff", "template", "lint", "build", "deps", "repos",
		"list", "status", "write-values", "fetch", "init", "test", "delete", "charts"},
		allow: patterns("template *", "lint *", "build *")},
	{name: "flux", verbs: []string{"bootstrap", "check", "create", "delete", "diff", "export", "get", "install", "logs",
		"reconcile", "resume", "suspend", "trace", "tree", "uninstall", "version", "build", "push", "pull", "tag",
		"events", "stats", "migrate"}, allow: patterns()},
	{name: "argocd", verbs: []string{"app", "account", "admin", "appset", "cert", "cluster", "context", "gpg", "login",
		"logout", "proj", "relogin", "repo", "repocreds", "version"}, allow: patterns()},
	{name: "istioctl", verbs: []string{"install", "uninstall", "upgrade", "manifest", "analyze", "proxy-config",
		"proxy-status", "dashboard", "kube-inject", "experimental", "x", "verify-install", "profile", "tag",
		"waypoint", "version"}, allow: patterns()},
	{name: "velero", verbs: []string{"backup", "restore", "schedule", "install", "uninstall", "create", "delete", "get",
		"describe", "snapshot-location", "backup-location", "plugin", "version"}, allow: patterns()},
	{name: "eksctl", verbs: []string{"create", "delete", "get", "update", "upgrade", "scale", "drain", "set", "unset",
		"utils", "anywhere", "enable", "info", "register", "deregister", "version"}, allow: patterns()},
	{name: "kubectx", allow: patterns()}, // switches the kubeconfig's current context
	{name: "kubens", allow: patterns()},
	{name: "k9s", allow: patterns()},
	{name: "stern", allow: patterns()}, // tails raw, unredacted logs

	// Infrastructure as code
	{name: "terraform", verbs: terraformVerbs, allow: patterns(terraformAllow...), skipPrefix: []string{"-chdir="}},
	{name: "tofu", verbs: terraformVerbs, allow: patterns(terraformAllow...), skipPrefix: []string{"-chdir="}},
	{name: "terragrunt", verbs: append(slices.Clone(terraformVerbs), "run-all", "run", "hclfmt", "hcl", "render-json",
		"render", "stack", "graph-dependencies", "output-module-groups", "catalog", "scaffold", "find", "list",
		"info", "dag", "backend", "exec"),
		allow: patterns("hclfmt *", "hcl fmt *", "hcl format *", "hcl validate *")},
	{name: "pulumi", verbs: []string{"up", "down", "destroy", "preview", "refresh", "stack", "config", "login", "logout",
		"new", "import", "cancel", "state", "whoami", "about", "plugin", "policy", "org", "env", "watch", "logs",
		"console", "convert", "install", "version"}, allow: patterns()},

	// Clouds
	{name: "aws", verbs: awsServices, allow: patterns("sts get-caller-identity *")},
	{name: "gcloud", verbs: gcloudGroups, allow: patterns("info *", "config list *", "auth list *")},
	{name: "gsutil", verbs: []string{"cp", "mv", "rm", "ls", "cat", "rsync", "mb", "rb", "acl", "iam", "defacl",
		"setmeta", "stat", "du", "hash", "signurl", "version"}, allow: patterns()},
	{name: "az", verbs: azGroups, allow: patterns()},
	{name: "doctl", verbs: []string{"account", "apps", "auth", "balance", "billing-history", "compute", "databases",
		"kubernetes", "monitoring", "projects", "registry", "serverless", "vpcs", "1-click", "invoice", "spaces",
		"version"}, allow: patterns()},

	// Secrets
	{name: "vault", verbs: []string{"read", "write", "delete", "list", "login", "logout", "kv", "secrets", "auth",
		"policy", "token", "operator", "status", "lease", "audit", "server", "agent", "unwrap", "path-help", "print",
		"namespace", "pki", "ssh", "transit", "version"}, allow: patterns()},
	// Metrics and logs: their read tools go through the server, redacted
	// and audited. amtool can also silence alerts.
	{name: "promtool", verbs: []string{"check", "query", "debug", "push", "test", "tsdb", "promql"},
		allow: patterns("check *", "test *", "promql format *")},
	{name: "logcli", verbs: []string{"query", "instant-query", "labels", "series", "fmt", "stats", "volume",
		"volume_range", "detected-fields"}, allow: patterns("fmt *")},
	{name: "amtool", verbs: []string{"alert", "silence", "check-config", "cluster", "config", "template"},
		allow: patterns("check-config *", "template render *")},
}

// clis is the effective table: the built-in tools plus the ones config.yaml
// adds, with config.yaml's extra allow patterns.
type clis map[string]*cli

func newCLIs(block, allow []string) (clis, error) {
	t := clis{}
	for _, c := range builtinCLIs {
		c := c
		t[c.name] = &c
	}
	for _, name := range block {
		if _, ok := t[name]; !ok {
			t[name] = &cli{name: name, allow: patterns()}
		}
	}
	for _, p := range allow {
		words := strings.Fields(p)
		if len(words) == 0 {
			return nil, fmt.Errorf("guard.allow: empty pattern")
		}
		c, ok := t[words[0]]
		if !ok {
			// Allowing a tool that isn't blocked changes nothing.
			continue
		}
		if c.always {
			return nil, fmt.Errorf("guard.allow: %q can't be allowed: approvals must come from a person", p)
		}
		c.allow = append(c.allow, words[1:])
	}
	return t, nil
}

// lookup returns the guarded tool argv0 names, if any. kubectl plugins
// (kubectl-foo) count as kubectl.
func (t clis) lookup(argv0 string) *cli {
	name := filepath.Base(argv0)
	if c, ok := t[name]; ok {
		return c
	}
	if strings.HasPrefix(name, "kubectl-") || strings.HasPrefix(name, "oc-") {
		return t["kubectl"]
	}
	return nil
}

// isVerb reports whether word could be a subcommand of c.
func (c *cli) isVerb(word string) bool {
	if c.always {
		return true
	}
	if c.verbs == nil {
		return plainWordRE.MatchString(word)
	}
	return slices.Contains(c.verbs, word)
}

// permits reports whether c may run with args (the arguments after its name).
func (c *cli) permits(args []string) bool {
	if c.always {
		return false
	}
	for len(args) > 0 && slices.ContainsFunc(c.skipPrefix, func(p string) bool { return strings.HasPrefix(args[0], p) }) {
		args = args[1:]
	}
	for _, p := range c.allow {
		if matchPattern(p, args) {
			return true
		}
	}
	return false
}

func matchPattern(p, args []string) bool {
	if n := len(p); n > 0 && p[n-1] == "*" {
		return len(args) >= n-1 && slices.Equal(p[:n-1], args[:n-1])
	}
	return slices.Equal(p, args)
}

// allowedSummary lists what c allows, for the message shown to the agent:
// "kubectl explain, kustomize, config get-contexts".
func (c *cli) allowedSummary() string {
	var out []string
	for _, p := range c.allow {
		if len(p) == 0 || slices.Contains([]string{"version", "--version", "-version", "help", "--help", "-h", "-help"}, p[0]) {
			continue
		}
		s := strings.TrimSuffix(strings.Join(p, " "), " *")
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return c.name + " " + strings.Join(out, ", ")
}
