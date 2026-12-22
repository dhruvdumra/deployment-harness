package server_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

func TestTerraformTools(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := "environments:\n  dev: {terraform_dirs: [infra/dev]}\n  prod: {}\nmodules: {terraform: true}\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, server.Options{Runner: &fakeRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	for tool, risk := range map[string]policy.Risk{
		"tf_state_list": policy.RiskRead, "tf_state_show": policy.RiskRead, "tf_plan": policy.RiskRead,
		"propose_tf_apply": policy.RiskWrite,
	} {
		if !slices.Contains(srv.Tools, tool) || srv.Risk(tool) != risk {
			t.Errorf("%s: registered %v, risk %s", tool, slices.Contains(srv.Tools, tool), srv.Risk(tool))
		}
	}

	// Off by default, and with no terraform_dirs.
	cfg.Modules.Terraform = false
	cfg.Audit.Path, cfg.Changes.Dir = filepath.Join(dir, "a2.jsonl"), filepath.Join(dir, "c2")
	srv, err = server.New(cfg, server.Options{Runner: &fakeRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(srv.Tools, "tf_plan") {
		t.Error("terraform tools registered with the module off")
	}
}
