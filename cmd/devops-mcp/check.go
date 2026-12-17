package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/httpapi"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/scaffold"
	"github.com/dhruvdumra/deployment-harness/internal/server"
	"github.com/dhruvdumra/deployment-harness/internal/tools/runbooks"
)

// runCheck prints a human-readable report and returns the exit code.
func runCheck(cfg *config.Config, srv *server.Server) int {
	code := 0
	fmt.Printf("devops-mcp %s\n\n", version)
	fmt.Printf("config   %s\n", cfg.Path)
	if srv.Policy.Path != "" {
		fmt.Printf("policy   %s\n", srv.Policy.Path)
	} else {
		fmt.Printf("policy   built-in default (no policy.yaml next to the config)\n")
	}
	fmt.Printf("changes  %s (change_ttl %s)\n", srv.Changes.Store().Dir(), srv.Policy.ChangeTTL)
	fmt.Printf("audit    %s\n", srv.AuditPath)

	fmt.Println("\ntools")
	byRisk := map[policy.Risk][]string{}
	for _, t := range srv.Tools {
		byRisk[srv.Risk(t)] = append(byRisk[srv.Risk(t)], t)
	}
	for _, r := range []policy.Risk{policy.RiskRead, policy.RiskWrite, policy.RiskDestructive, policy.RiskNone} {
		if len(byRisk[r]) > 0 {
			label := string(r)
			if r == policy.RiskNone {
				label = "changes"
			}
			fmt.Printf("  %-12s %s\n", label, strings.Join(byRisk[r], ", "))
		}
	}
	for _, p := range srv.Policy.UnmatchedPatterns(srv.Tools) {
		fmt.Printf("  note: policy pattern %q matches no tool (a module that is disabled or not built yet)\n", p)
	}

	var have []string
	if cfg.Modules.K8s {
		ex := &executor.Executor{Timeout: 15 * time.Second}
		res, err := ex.Run(context.Background(), []string{"kubectl", "config", "get-contexts", "--output=name"}, executor.Options{})
		switch {
		case err != nil:
			fmt.Printf("\nkubectl: %v\n", err)
			code = 1
		case !res.OK():
			fmt.Printf("\nkubectl config get-contexts failed: %s\n", strings.TrimSpace(res.Stderr))
			code = 1
		default:
			have = strings.Fields(res.Stdout)
		}
	}

	fmt.Println("\nenvironments (what the policy does with each kind of tool call)")
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  ENV\tAUTONOMY\tREAD\tWRITE\tDESTRUCTIVE\tCONTEXT\tWRITE CONTEXT\tKUBECTL")
	for _, name := range cfg.EnvNames() {
		env := cfg.Environments[name]
		rule := srv.Policy.Rules[string(env.Autonomy)]
		status := "ok"
		if cfg.Modules.K8s && have != nil {
			switch {
			case env.K8sContext == "":
				status = "no k8s_context"
			case env.Kubeconfig != "":
				status = "own kubeconfig (not checked)"
			default:
				var missing []string
				for _, c := range []string{env.K8sContext, env.WriteContext()} {
					if !slices.Contains(have, c) && !slices.Contains(missing, c) {
						missing = append(missing, c)
					}
				}
				if len(missing) > 0 {
					status, code = "MISSING "+strings.Join(missing, ", "), 1
				}
			}
		}
		write := env.WriteContext()
		if write == env.K8sContext {
			write = "(same)"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, env.Autonomy,
			rule.Read, rule.Write, rule.Destructive, env.K8sContext, write, status)
	}
	_ = tw.Flush()

	if len(srv.Policy.DenyAlways) > 0 {
		fmt.Println("\ndenied in every environment")
		for _, d := range srv.Policy.DenyAlways {
			risks := "write, destructive"
			if len(d.Risks) > 0 {
				var rs []string
				for _, r := range d.Risks {
					rs = append(rs, string(r))
				}
				risks = strings.Join(rs, ", ")
			}
			fmt.Printf("  %s (%s): %s\n", d, risks, d.Reason)
		}
	}
	printObservability(cfg, srv)
	printTerraform(cfg)
	printGuardrails()
	if code != 0 {
		fmt.Println("\nProblems found: fix the config or your kubeconfig, then run check again.")
	}
	return code
}

// printGuardrails reports which of the agent-side guardrails (the guard hook,
// permission rules, the sandbox) are in force for the project in the working
// directory. They are warnings: they don't change the exit code.
func printGuardrails() {
	var paths []string
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".claude", "settings.json"))
	}
	paths = append(paths, filepath.Join(".claude", "settings.json"), filepath.Join(".claude", "settings.local.json"))
	files, notes := readSettingsFiles(paths)
	fmt.Println("\nguardrails (Claude Code settings for this directory)")
	for _, n := range notes {
		fmt.Printf("  note: %s\n", n)
	}
	for _, c := range scaffold.Posture(files) {
		status := "ok  "
		if !c.OK {
			status = "WARN"
		}
		fmt.Printf("  %s  %-15s %s\n", status, c.Name, c.Detail)
	}
}

// readSettingsFiles parses the settings files that exist, in order, and
// returns notes on the ones that can't be read.
func readSettingsFiles(paths []string) ([]scaffold.SettingsFile, []string) {
	var files []scaffold.SettingsFile
	var notes []string
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			if !os.IsNotExist(err) {
				notes = append(notes, fmt.Sprintf("%s: %v", p, err))
			}
			continue
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			continue
		}
		o, err := scaffold.ParseObject(data)
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s: %v (ignored)", p, err))
			continue
		}
		files = append(files, scaffold.SettingsFile{Path: p, Settings: o})
	}
	return files, notes
}

// printObservability shows each environment's Prometheus and Loki, whether
// they answer, and the runbooks. Unreachable endpoints are warnings: the
// rest of the server works without them.
func printObservability(cfg *config.Config, srv *server.Server) {
	var lines []string
	client := &httpapi.Client{Timeout: 5 * time.Second, UserAgent: "devops-mcp/" + version}
	probe := func(ep *config.Endpoint, path string) string {
		if ep == nil {
			return "-"
		}
		var info struct {
			Data struct {
				Version string `json:"version"`
			} `json:"data"`
			Version string `json:"version"` // Loki answers without the envelope
		}
		if err := client.GetJSON(context.Background(), ep, path, nil, &info); err != nil {
			return ep.URL + "  WARN " + err.Error()
		}
		v := info.Data.Version
		if v == "" {
			v = info.Version
		}
		return ep.URL + "  ok " + v
	}
	for _, name := range cfg.EnvNames() {
		prom, loki := cfg.PrometheusEndpoint(name), cfg.LokiEndpoint(name)
		if prom == nil && loki == nil {
			continue
		}
		lines = append(lines, fmt.Sprintf("  %s\n    prometheus  %s\n    loki        %s", name,
			probe(prom, "api/v1/status/buildinfo"), probe(loki, "loki/api/v1/status/buildinfo")))
	}
	if len(lines) > 0 {
		fmt.Println("\nmetrics and logs")
		for _, l := range lines {
			fmt.Println(l)
		}
		// A namespace hidden from reads by the policy is still visible to
		// PromQL and LogQL, which aren't namespace-scoped.
		for _, d := range srv.Policy.DenyAlways {
			if d.Namespace != "" && d.Tool == "" && slices.Contains(d.Risks, policy.RiskRead) {
				fmt.Printf("  note: %q hides namespace %s from reads, but PromQL and LogQL queries can still see it: "+
					"deny the prom_* and loki_* tools there too, or scope their credentials\n", d.String(), d.Namespace)
			}
		}
	}
	if len(cfg.Runbooks.Dirs) > 0 {
		var dirs []string
		for _, d := range cfg.Runbooks.Dirs {
			dirs = append(dirs, cfg.Resolve(d))
		}
		docs, notes, err := runbooks.Index(dirs)
		fmt.Printf("\nrunbooks  %d in %s\n", len(docs), strings.Join(dirs, ", "))
		if err != nil {
			notes = append(notes, err.Error())
		}
		for _, n := range notes {
			fmt.Printf("  WARN %s\n", n)
		}
	}
}

// printTerraform shows each environment's Terraform root modules: whether
// they exist and are initialized, and whether the binary is installed.
func printTerraform(cfg *config.Config) {
	if !cfg.Modules.Terraform {
		return
	}
	bin := cfg.Terraform.Binary
	path, err := exec.LookPath(bin)
	fmt.Printf("\nterraform (%s)\n", bin)
	if err != nil {
		fmt.Printf("  WARN %s is not on PATH: the Terraform tools will fail\n", bin)
	} else {
		fmt.Printf("  binary  %s\n", path)
	}
	for _, name := range cfg.EnvNames() {
		for _, d := range cfg.Environments[name].TerraformDirs {
			abs := cfg.Resolve(d)
			status := "ok"
			if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
				status = "WARN does not exist"
			} else if _, err := os.Stat(filepath.Join(abs, ".terraform")); err != nil {
				status = "not initialized yet (the first tool call runs init)"
			}
			fmt.Printf("  %-8s %s  %s\n", name, d, status)
		}
	}
}
