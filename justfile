set shell := ["bash", "-euo", "pipefail", "-c"]

# Destinations are overridable through the environment, e.g.
# `BINDIR=/tmp/x SYSTEMCTL=true just install` only lays the files out.
go := env("GO", "go")
bindir := env("BINDIR", home_directory() / ".local/bin")
unitdir := env("UNITDIR", home_directory() / ".config/systemd/user")
confdir := env("CONFDIR", home_directory() / ".config/agent-queue")
statedir := env("STATEDIR", home_directory() / ".local/state/agent-queue")
systemctl := env("SYSTEMCTL", "systemctl --user")
loginctl := env("LOGINCTL", "loginctl")

# Each agent gets its own copy of the aq skill: deploy/skills/<agent>/aq;
# OpenClaude uses the Claude Code skill, OpenCode and Antigravity have their
# own. An empty value skips that agent.
claude_skills := env("CLAUDE_SKILLS", home_directory() / ".claude/skills")
codex_skills := env("CODEX_SKILLS", home_directory() / ".codex/skills")
openclaude_skills := env("OPENCLAUDE_SKILLS", home_directory() / ".openclaude/skills")
opencode_skills := env("OPENCODE_SKILLS", home_directory() / ".config/opencode/skills")
agy_skills := env("AGY_SKILLS", home_directory() / ".gemini/config/skills")
pi_agent_dir := env("PI_CODING_AGENT_DIR", home_directory() / ".pi/agent")

default:
    @just --list

# Version from git (tag, commit, -dirty); 0.1.0-dev outside a git checkout.
version := `git describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev`

# bin/aq
build:
    {{ go }} build -ldflags "-X github.com/creatorofuniverses/agent-queue/internal/daemon.Version={{ version }}" -o bin/aq ./cmd/aq

# go test -race ./...
test:
    {{ go }} test -race ./...

# integration and e2e tests against the real systemd user manager
test-integration:
    {{ go }} test -tags integration -p 1 ./...

# install/uninstall recipes into a temporary tree
test-install:
    bash test/install_test.sh

# Shows what is in flight before the daemon restarts or stops. A restart is safe:
# tasks keep running and are picked up again, aq wait reconnects, and the
# in-memory run samples are saved and restored.
[private]
check-idle action:
    #!/usr/bin/env bash
    set -euo pipefail
    aq="{{ bindir }}/aq"
    [ -x "$aq" ] || exit 0
    out=$("$aq" list 2>/dev/null) || exit 0 # daemon not running
    n=$(($(printf '%s\n' "$out" | wc -l) - 1))
    [ "$n" -gt 0 ] || exit 0
    echo "note: {{ action }} aq with $n queued or running item(s):" >&2
    printf '%s\n' "$out" >&2
    echo "Tasks keep running and are picked up again; waiting clients reconnect." >&2

# build and install the binary, user units, config, skills; (re)start aq.service
install: build (check-idle "restarting")
    #!/usr/bin/env bash
    set -euo pipefail
    install -d "{{ bindir }}" "{{ unitdir }}" "{{ confdir }}"
    # Replace by rename: the old binary may still be running.
    install -m 0755 bin/aq "{{ bindir }}/.aq.new"
    mv -f "{{ bindir }}/.aq.new" "{{ bindir }}/aq"
    install -m 0644 deploy/systemd/aq.slice "{{ unitdir }}/aq.slice"
    if [ "{{ bindir }}" = "{{ home_directory() / ".local/bin" }}" ]; then
        install -m 0644 deploy/systemd/aq.service "{{ unitdir }}/aq.service"
    else
        sed 's|%h/.local/bin/aq|{{ bindir }}/aq|' deploy/systemd/aq.service > "{{ unitdir }}/aq.service"
        chmod 0644 "{{ unitdir }}/aq.service"
    fi
    test -e "{{ confdir }}/config.toml" || install -m 0600 deploy/config.example.toml "{{ confdir }}/config.toml"
    # What an existing config lacks for OpenClaude, OpenCode, Pi and Antigravity
    # is said by the binary just built, which reads the config as the daemon will: an existing
    # config keeps its own list of agent processes, and a non-empty list of
    # adapters replaces the defaults. The installer never edits the config.
    bin/aq install-hints --config "{{ confdir }}/config.toml"
    # A symlink whose target is gone is still an entry: -e alone says it is not.
    present() { test -e "$1" || test -L "$1"; }
    install_tree() (
        src=$1; dir=$2; name=${src##*/}
        [ -n "$dir" ] || exit 0
        install -d "$dir"
        stage=$(mktemp -d "$dir/.aq.XXXXXX")
        trap 'if present "$stage/old" && ! present "$dir/$name"; then mv "$stage/old" "$dir/$name"; fi; rm -rf "$stage"' EXIT
        cp -R "$src" "$stage/$name"
        if present "$dir/$name"; then mv "$dir/$name" "$stage/old"; fi
        mv "$stage/$name" "$dir/$name"
    )
    for target in "claude:{{ claude_skills }}" "codex:{{ codex_skills }}" "claude:{{ openclaude_skills }}" "opencode:{{ opencode_skills }}" "agy:{{ agy_skills }}"; do
        agent=${target%%:*}; dir=${target#*:}
        install_tree "deploy/skills/$agent/aq" "$dir"
    done
    if [ -n "{{ pi_agent_dir }}" ]; then
        install_tree deploy/skills/pi/aq "{{ pi_agent_dir }}/skills"
        install_tree deploy/pi/agent-queue "{{ pi_agent_dir }}/extensions"
    fi
    echo "hooks are opt-in: see deploy/hooks/claude-settings.json (Claude Code and OpenClaude, ~/.openclaude/settings.json) and deploy/hooks/codex-hooks.json; OpenCode, Pi and Antigravity have no hook"
    {{ systemctl }} daemon-reload
    {{ systemctl }} enable aq.service
    # restart rather than start: a reinstall must pick up the new binary.
    {{ systemctl }} restart aq.service
    if [ "$({{ loginctl }} show-user "$(id -un)" -p Linger --value 2>/dev/null)" != yes ]; then
        echo "hint: linger is off; aq and its tasks stop when you log out."
        echo "      enable it with: loginctl enable-linger $(id -un)"
    fi

# stop and remove the service, binary, units and skills; keeps the database, logs and config
uninstall: (check-idle "stopping")
    -{{ systemctl }} disable --now aq.service
    rm -f "{{ bindir }}/aq" "{{ unitdir }}/aq.service" "{{ unitdir }}/aq.slice"
    for dir in "{{ claude_skills }}" "{{ codex_skills }}" "{{ openclaude_skills }}" "{{ opencode_skills }}" "{{ agy_skills }}"; do [ -z "$dir" ] || rm -rf "$dir/aq"; done
    if [ -n "{{ pi_agent_dir }}" ]; then rm -rf "{{ pi_agent_dir }}/skills/aq" "{{ pi_agent_dir }}/extensions/agent-queue"; fi
    {{ systemctl }} daemon-reload

# uninstall, then delete the database and all task logs; the config is kept
purge: uninstall
    rm -rf "{{ statedir }}"
