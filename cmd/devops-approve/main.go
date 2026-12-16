// Command devops-approve lets a person approve or reject changes that the
// agent proposed through the devops MCP server.
//
// Run it in your own terminal, never through the agent:
//
//	devops-approve list
//	devops-approve chg_k3x9q2ab
//	devops-approve reject chg_k3x9q2ab -m "not during the freeze"
//	devops-approve watch
package main

import (
	"context"
	"os"
	"os/signal"
	"os/user"
	"syscall"

	"github.com/dhruvdumra/deployment-harness/internal/approve"
)

// version is set at build time: -ldflags "-X main.version=v0.2.0".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	app := &approve.App{
		Stdin:       os.Stdin,
		Stdout:      os.Stdout,
		Stderr:      os.Stderr,
		Getenv:      os.Getenv,
		Interactive: isTerminal(os.Stdin) && isTerminal(os.Stdout),
		Color:       isTerminal(os.Stdout) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb",
		User:        approver(),
		Version:     version,
		FindAgent:   approve.AgentAncestor,
	}
	code := app.Run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// approver names the person running the command, as user@host.
func approver() string {
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	if name == "" {
		name = "unknown"
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		return name + "@" + host
	}
	return name
}
