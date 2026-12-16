#!/usr/bin/env bash
# devops-mcp-dev.sh runs devops-mcp built from this working tree. This
# repository's guard hook (.claude/settings.json) goes through it, so
# contributors run the guard they are editing.
#
# A hook that fails blocks every tool call ("onFailure": "block"), so a
# compile error must not take the guard down with it: when the working tree
# doesn't build, this runs the last build that did (bin/dev/), and failing
# that, a devops-mcp installed on PATH. Only when there is neither does it
# fail, and then it says how to recover.
#
# Works with bash on Linux and macOS and with Git Bash on Windows.
#
#   scripts/devops-mcp-dev.sh guard -config config/config.yaml < event.json
set -u

root=$(cd "$(dirname "$0")/.." && pwd) || exit 2
exe=""
case "$(uname -s 2>/dev/null)" in
MINGW* | MSYS* | CYGWIN*) exe=".exe" ;;
esac
bin="$root/bin/dev/devops-mcp$exe"

warn() { printf 'devops-mcp-dev: %s\n' "$*" >&2; }

# stale reports whether a Go source, go.mod or go.sum is newer than the
# binary (or there is no binary).
stale() {
	[ -x "$bin" ] || return 0
	[ -n "$(cd "$root" && find cmd internal go.mod go.sum -newer "$bin" \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -name '*.md' -o -name '*.yaml' \) -print 2>/dev/null | head -n 1)" ]
}

if stale; then
	mkdir -p "$root/bin/dev" 2>/dev/null
	# Build next to the binary, then move it into place, so parallel hook
	# calls never run a half-written file.
	tmp="$bin.$$.tmp$exe"
	if out=$(cd "$root" && go build -o "$tmp" ./cmd/devops-mcp 2>&1); then
		if ! mv -f "$tmp" "$bin" 2>/dev/null; then
			# Windows won't replace a binary another hook call is running:
			# use the new one this time, and try again next time.
			trap 'rm -f "$tmp"' EXIT
			"$tmp" "$@"
			exit $?
		fi
	else
		rm -f "$tmp"
		if [ -x "$bin" ]; then
			warn "the working tree doesn't build; using the last build that did ($bin):"
			printf '%s\n' "$out" | head -n 20 >&2
		elif command -v devops-mcp >/dev/null 2>&1; then
			warn "the working tree doesn't build and there is no earlier build; using $(command -v devops-mcp):"
			printf '%s\n' "$out" | head -n 20 >&2
			exec devops-mcp "$@"
		else
			warn "the working tree doesn't build, and there is no earlier build of devops-mcp to fall back to."
			printf '%s\n' "$out" | head -n 20 >&2
			warn "To recover, in your own terminal: check out a commit that builds and run" \
				"'go build -o bin/dev/devops-mcp$exe ./cmd/devops-mcp' (or 'go install ./cmd/devops-mcp')," \
				"then return to your branch."
			exit 2
		fi
	fi
fi

exec "$bin" "$@"
