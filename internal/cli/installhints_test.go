package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/creatorofuniverses/agent-queue/internal/config"
)

// The hints come from the config as aq loads it. What misled the text matching
// of the installer is ordinary TOML here.
func TestInstallHints(t *testing.T) {
	const (
		path         = "/cfg/config.toml"
		noOpenClaude = "hint: agent_processes in " + path + " does not list openclaude.\n" +
			"      add it, or OpenClaude's sessions are not counted and its commands belong to cli or to the session of an agent it was started from.\n"
		noOpenCode = "hint: agent_processes in " + path + " does not list opencode.\n" +
			"      add it, or OpenCode's processes are not counted and its commands are identified by the environment alone: an inherited variable of another agent can file them under that agent's session.\n"
		noAdapter = "hint: [[agents]] in " + path + " has no adapter for OpenCode.\n" +
			"      add one with identity_env = \"OPENCODE_SESSION_ID\" and delivery = \"client-wait\", or OpenCode's commands belong to cli and its MCP submissions are rejected with \"session identity unknown\".\n"
		twoAdapters = "hint: [[agents]] in " + path + " has 2 adapters with identity_env = \"OPENCODE_SESSION_ID\".\n" +
			"      keep exactly one, or OpenCode's MCP submissions are rejected with \"session identity unknown\".\n"
		noPiAdapter = "hint: [[agents]] in " + path + " has no adapter for Pi.\n" +
			"      add one with name = \"pi\", identity_env = \"PI_SESSION_ID\" and delivery = \"client-wait\" to associate Pi's commands with its session.\n"
		noPiAdapterTaken = "hint: [[agents]] in " + path + " has no adapter for Pi.\n" +
			"      add one with a unique name, identity_env = \"PI_SESSION_ID\" and delivery = \"client-wait\" (or update the existing \"pi\" adapter) to associate Pi's commands with its session.\n"
		twoPiAdapters = "hint: [[agents]] in " + path + " has 2 adapters with identity_env = \"PI_SESSION_ID\".\n" +
			"      keep exactly one to associate Pi's commands with its session.\n"
		noAgy = "hint: agent_processes in " + path + " does not list agy.\n" +
			"      add it, or Antigravity's processes are not counted and its commands are identified by the environment alone: an inherited variable of another agent can file them under that agent's session.\n"
		noAgyAdapter = "hint: [[agents]] in " + path + " has no adapter for Antigravity.\n" +
			"      add one with name = \"agy\", identity_env = \"ANTIGRAVITY_CONVERSATION_ID\" and delivery = \"client-wait\" to associate Antigravity's commands with its session.\n"
		noAgyAdapterTaken = "hint: [[agents]] in " + path + " has no adapter for Antigravity.\n" +
			"      add one with a unique name, identity_env = \"ANTIGRAVITY_CONVERSATION_ID\" and delivery = \"client-wait\" (or update the existing \"agy\" adapter) to associate Antigravity's commands with its session.\n"
		twoAgyAdapters = "hint: [[agents]] in " + path + " has 2 adapters with identity_env = \"ANTIGRAVITY_CONVERSATION_ID\".\n" +
			"      keep exactly one to associate Antigravity's commands with its session.\n"
		noT3Adapter = "hint: [[agents]] in " + path + " has no adapter for T3 Code.\n" +
			"      add one with name = \"t3\", identity_env = \"T3CODE_THREAD_ID\", delivery = \"push\" and command = [\"t3\", \"thread\", \"send\", \"{session}\", \"{text}\"] to wake T3 Code threads.\n"
		noT3AdapterTaken = "hint: [[agents]] in " + path + " has no adapter for T3 Code.\n" +
			"      add one with a unique name, identity_env = \"T3CODE_THREAD_ID\", delivery = \"push\" and command = [\"t3\", \"thread\", \"send\", \"{session}\", \"{text}\"] (or update the existing \"t3\" adapter) to wake T3 Code threads.\n"
		twoT3Adapters = "hint: [[agents]] in " + path + " has 2 adapters with identity_env = \"T3CODE_THREAD_ID\".\n" +
			"      keep exactly one to wake T3 Code threads.\n"
		all        = "[stats]\nagent_processes = [\"claude\", \"openclaude\", \"codex\", \"opencode\", \"pi\", \"agy\"]\n"
		allButName = "[stats]\nagent_processes = [\"claude\", \"codex\"]\n"
	)
	tests := []struct {
		name, config string
		want, not    []string
	}{
		{"default config", "[stats]\nsample_interval = \"30s\"\n", nil, []string{"hint:"}},
		{"a list of its own without both names", allButName, []string{noOpenClaude, noOpenCode, "does not list pi", noAgy}, []string{"[[agents]]"}},
		{"names only in a comment", "[stats]\nagent_processes = [\"claude\", \"codex\"] # \"openclaude\", \"opencode\"\n", []string{noOpenClaude, noOpenCode}, nil},
		{"a name counts as a whole string", "[stats]\nagent_processes = [\"claude\", \"openclaude-preview\", \"opencode-preview\"]\n", []string{noOpenClaude, noOpenCode}, nil},
		{"a quoted key", "[stats]\n\"agent_processes\" = [\"claude\", \"openclaude\", \"codex\"]\n", []string{noOpenCode}, []string{"does not list openclaude"}},
		{"an empty list of names", "[stats]\nagent_processes = []\n", []string{noOpenClaude, noOpenCode}, nil},
		{"own adapters without OpenCode, Pi, Antigravity and T3 Code", all + "\n[[agents]]\nname = \"claude\"\nidentity_env = \"CLAUDE_CODE_SESSION_ID\"\n", []string{noAdapter, noPiAdapter, noAgyAdapter, noT3Adapter}, []string{"agent_processes"}},
		{"Pi name already used by the old push example", all + "\n[[agents]]\nname = \"pi\"\nidentity_env = \"PI_SESSION\"\ndelivery = \"push\"\ncommand = [\"pi\", \"send\", \"{session}\", \"{text}\"]\n", []string{noPiAdapterTaken}, []string{`add one with name = "pi"`}},
		{"a renamed Pi adapter counts", "agents = [{ name = 'pi-local', identity_env = 'PI_SESSION_ID', delivery = 'client-wait' }]\n", nil, []string{"has no adapter for Pi", `with identity_env = "PI_SESSION_ID"`}},
		{"two adapters on the Pi variable", "agents = [{ name = 'pi', identity_env = 'PI_SESSION_ID' }, { name = 'pi-local', identity_env = 'PI_SESSION_ID' }]\n", []string{twoPiAdapters}, []string{"has no adapter for Pi"}},
		{"agents = [] keeps the default adapters", "agents = []\n", nil, []string{"hint:"}},
		{"agents = [] and a list of its own", "agents = []\n" + allButName, []string{noOpenClaude, noOpenCode}, []string{"[[agents]]"}},
		{"a header with a quoted key", "[[\"agents\"]]\nname = \"claude\"\nidentity_env = \"CLAUDE_CODE_SESSION_ID\"\n", []string{noAdapter}, nil},
		{"a command that contains the assignment", "[[agents]]\nname = \"codex\"\nidentity_env = \"CODEX_THREAD_ID\"\ndelivery = \"push\"\ncommand = [\"codex\", \"identity_env = 'OPENCODE_SESSION_ID'\", \"{session}\", \"{text}\"]\n", []string{noAdapter}, nil},
		{"a longer variable name", all + "\n[[agents]]\nname = \"opencode\"\nidentity_env = \"OPENCODE_SESSION_ID_OLD\"\ndelivery = \"client-wait\"\n", []string{noAdapter}, nil},
		{"a commented-out block", "# [[agents]]\n# name = \"claude\"\n# identity_env = \"CLAUDE_CODE_SESSION_ID\"\n", nil, []string{"hint:"}},
		{"the adapter as an inline table", "agents = [ { name = 'opencode', identity_env = 'OPENCODE_SESSION_ID', delivery = 'client-wait' } ]\n", nil, []string{"has no adapter for OpenCode"}},
		{"two adapters on the variable", "[[agents]]\nname = \"opencode\"\nidentity_env = \"OPENCODE_SESSION_ID\"\ndelivery = \"client-wait\"\n\n[[agents]]\nname = \"opencode2\"\nidentity_env = \"OPENCODE_SESSION_ID\"\ndelivery = \"client-wait\"\n", []string{twoAdapters}, []string{"has no adapter for OpenCode"}},
		{"two adapters on the agy variable", all + "\n[[agents]]\nname = \"agy\"\nidentity_env = \"ANTIGRAVITY_CONVERSATION_ID\"\ndelivery = \"client-wait\"\n\n[[agents]]\nname = \"agy2\"\nidentity_env = \"ANTIGRAVITY_CONVERSATION_ID\"\ndelivery = \"client-wait\"\n", []string{twoAgyAdapters}, []string{"has no adapter for Antigravity"}},
		{"adapter name agy already used with another variable", all + "\n[[agents]]\nname = \"agy\"\nidentity_env = \"CUSTOM_SESSION_ID\"\ndelivery = \"client-wait\"\n", []string{noAgyAdapterTaken}, []string{`name = "agy"`}},
		{"two adapters on the t3 variable", all + "\n[[agents]]\nname = \"t3\"\nidentity_env = \"T3CODE_THREAD_ID\"\ndelivery = \"push\"\ncommand = [\"t3\", \"thread\", \"send\", \"{session}\", \"{text}\"]\n\n[[agents]]\nname = \"t3-alt\"\nidentity_env = \"T3CODE_THREAD_ID\"\ndelivery = \"push\"\ncommand = [\"t3\", \"thread\", \"send\", \"{session}\", \"{text}\"]\n", []string{twoT3Adapters}, []string{"has no adapter for T3 Code"}},
		{"adapter name t3 already used with another variable", all + "\n[[agents]]\nname = \"t3\"\nidentity_env = \"CUSTOM_T3_ID\"\ndelivery = \"push\"\ncommand = [\"t3\", \"thread\", \"send\", \"{session}\", \"{text}\"]\n", []string{noT3AdapterTaken}, []string{`name = "t3"`}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(file, []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(file)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(installHints(cfg, path), "")
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("output lacks %q;\n%s", w, got)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(got, n) {
					t.Errorf("output has %q;\n%s", n, got)
				}
			}
		})
	}
	// Both names come before the adapter, and a missing file is the default config.
	if got := strings.Join(installHints(config.Default(), path), ""); got != "" {
		t.Errorf("default config: %q", got)
	}
}

func TestInstallHintsCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	env := func(string) string { return "" }
	var out, errb bytes.Buffer

	// A missing file is the default config: nothing to say.
	if code := Main([]string{"install-hints", "--config", path}, env, &out, &errb); code != exitOK || out.Len() > 0 || errb.Len() > 0 {
		t.Errorf("missing file: code %d, out %q, err %q", code, out.String(), errb.String())
	}
	// A config aq cannot read is said on stderr; the installer goes on, as the
	// daemon, not the installer, is what refuses it.
	os.WriteFile(path, []byte("[stats]\nagent_process = [\"claude\"]\n"), 0o600)
	out.Reset()
	errb.Reset()
	if code := Main([]string{"install-hints", "--config", path}, env, &out, &errb); code != exitOK {
		t.Errorf("unreadable config: code %d, want %d", code, exitOK)
	}
	if e := errb.String(); !strings.HasPrefix(e, "warning: config "+path+": unknown keys: stats.agent_process") {
		t.Errorf("stderr = %q", e)
	}
	if out.Len() > 0 {
		t.Errorf("unreadable config printed hints: %q", out.String())
	}
	// The hints go to stdout with the path the installer named.
	os.WriteFile(path, []byte("[stats]\nagent_processes = [\"claude\", \"codex\"]\n"), 0o600)
	out.Reset()
	errb.Reset()
	if code := Main([]string{"install-hints", "--config", path}, env, &out, &errb); code != exitOK {
		t.Errorf("code %d, want %d", code, exitOK)
	}
	if o, e := out.String(), errb.String(); !strings.HasPrefix(o, "hint: agent_processes in "+path+" does not list openclaude.\n") || e != "" {
		t.Errorf("out %q, err %q", o, e)
	}
	// The file to read is named, not guessed.
	out.Reset()
	if code := Main([]string{"install-hints"}, env, &out, &errb); code != exitUsage {
		t.Errorf("without --config: code %d, want %d", code, exitUsage)
	}
}
