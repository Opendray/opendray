package catalog

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/opendray/opendray-v2/internal/session"
)

// Muse Code (Meta's `muse` CLI) takes every opendray injection per run, so a
// spawn never writes into the user's workspace or into ~/.config/muse:
//
//   - MCP servers go in as one `-c mcp_servers.<name>=<json>` per server.
//     Muse refuses `-c mcp_servers=<whole map>`. Its field rules (verified
//     against muse 1.5.1) decide how each value travels:
//       env     - every leaf is a secret: a literal (even "") is refused, a
//                 whole-value ${VAR} is expanded from muse's own env.
//       headers - secret-looking literals are refused; references are
//                 expanded from muse's own env.
//       url     - literal accepted and ${...} inside it expanded.
//       args    - literal accepted and never expanded.
//     A ${VAR} reference would put the secret into muse's process env, which
//     every shell command the agent runs inherits (verified live). So a
//     stdio server's env is written to a 0600 file in the per-session temp
//     dir — the same exposure as the claude/codex MCP config files — and a
//     /bin/sh launcher loads it for that server only. Only http headers,
//     which muse accepts in no other form, still travel as references.
//   - System-prompt text (skill index, memory guidance, banners, recap,
//     integration prompt) goes in as `-c run.developer_prompt=<json>`.
//     Muse refuses a repeated -c key, so each injector emits its own
//     fragment and session.CoalesceMuseDeveloperPrompt merges them into one
//     slot at the end of Prepare (and again over the final spawn args).

// museEnvPrefix namespaces the env vars that carry http header values, so
// they never collide with the CLI's or the user's own variables.
const museEnvPrefix = "OPENDRAY_MUSE_MCP_"

// museEnvLauncher is the /bin/sh -c script that starts a stdio MCP server
// with its env loaded from a file: $1 is the env file, the rest is the
// server command line. `set -a` exports every assignment in the file.
const museEnvLauncher = `set -a; . "$1" || exit 1; set +a; shift; exec "$@"`

var shellIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// museServerKey maps an MCP server name to a Muse settings key segment.
// Muse splits `-c` keys on '.', and `=` would end the key early, so both
// become '_'. Spaces and other characters are accepted as is.
func museServerKey(name string) string {
	return strings.NewReplacer(".", "_", "=", "_").Replace(name)
}

// renderMuseMCP renders servers as `-c mcp_servers.<key>=<json>` args, the
// env backing any header references, and one 0600 env file per stdio server
// in baseDir. Every server is "optional": muse's default ("required") aborts
// the whole run when one server fails to start, and one unreachable vault
// server must not brick a session. SSE servers are skipped — muse speaks
// only stdio and streamable HTTP. A server whose name muse already loads
// from the operator's own config (see museReservedMCPNames) is skipped too:
// muse refuses the whole run when -c redefines such a name, and it loads
// the operator's own definition of that server instead.
func renderMuseMCP(baseDir, cwd, home string, servers []MCPServer) ([]string, map[string]string, error) {
	var args []string
	env := map[string]string{}
	seen := map[string]string{}
	reserved := museReservedMCPNames(cwd, home)
	for i, s := range servers {
		key := museServerKey(s.Name)
		if key == "" {
			continue
		}
		if reserved[key] {
			slog.Warn("muse: skipping injected MCP server; the name is already defined in the operator's muse config", "server", s.Name)
			continue
		}
		if prev, dup := seen[key]; dup {
			return nil, nil, fmt.Errorf("MCP servers %q and %q map to the same Muse name %q; rename one", prev, s.Name, key)
		}
		// Empty values get a reference too: muse refuses a literal "" env
		// leaf, and a variable set to "" satisfies its "set variable" rule.
		ref := func(field, value string) string {
			name := fmt.Sprintf("%s%d_%s", museEnvPrefix, i, field)
			env[name] = museEscape(value)
			return "${" + name + "}"
		}
		var spec map[string]any
		switch s.Transport {
		case "sse":
			continue
		case "http":
			if s.URL == "" {
				continue
			}
			spec = map[string]any{"transport": "streamable_http", "url": museEscape(s.URL)}
			if len(s.Headers) > 0 {
				h := map[string]string{}
				for j, k := range sortedKeys(s.Headers) {
					h[k] = ref(fmt.Sprintf("H%d", j), s.Headers[k])
				}
				spec["headers"] = h
			}
		default: // stdio
			if s.Command == "" {
				continue
			}
			spec = map[string]any{"transport": "stdio", "command": s.Command}
			if len(s.Args) > 0 {
				spec["args"] = append([]string(nil), s.Args...)
			}
			fileEnv, refEnv := splitMuseEnv(s.Env)
			if len(fileEnv) > 0 {
				path := filepath.Join(baseDir, fmt.Sprintf("muse-mcp-%d.env", i))
				if err := writeMuseEnvFile(path, fileEnv); err != nil {
					return nil, nil, err
				}
				spec["command"] = "/bin/sh"
				spec["args"] = append([]string{"-c", museEnvLauncher, "opendray-muse-mcp", path, s.Command}, s.Args...)
			}
			if len(refEnv) > 0 {
				e := map[string]string{}
				for j, k := range sortedKeys(refEnv) {
					e[k] = ref(fmt.Sprintf("E%d", j), refEnv[k])
				}
				spec["env"] = e
			}
		}
		spec["mode"] = "optional"
		data, err := json.Marshal(spec)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal muse mcp %q: %w", s.Name, err)
		}
		seen[key] = s.Name
		args = append(args, "-c", "mcp_servers."+key+"="+string(data))
	}
	if len(args) == 0 {
		return nil, nil, nil
	}
	if len(env) == 0 {
		env = nil
	}
	return args, env, nil
}

// splitMuseEnv separates env entries a shell file can carry (valid shell
// identifiers) from the rare rest, which fall back to ${VAR} references.
func splitMuseEnv(in map[string]string) (file, ref map[string]string) {
	for k, v := range in {
		if shellIdent.MatchString(k) {
			if file == nil {
				file = map[string]string{}
			}
			file[k] = v
			continue
		}
		if ref == nil {
			ref = map[string]string{}
		}
		ref[k] = v
	}
	return file, ref
}

// writeMuseEnvFile writes KEY='value' lines (single-quoted, so the shell
// expands nothing) to path with mode 0600.
func writeMuseEnvFile(path string, env map[string]string) error {
	var b strings.Builder
	for _, k := range sortedKeys(env) {
		b.WriteString(k)
		b.WriteString("='")
		b.WriteString(strings.ReplaceAll(env[k], "'", `'\''`))
		b.WriteString("'\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("write muse mcp env: %w", err)
	}
	return nil
}

// museEscape makes a header value or a url reach the server literally.
// Muse interpolates those (including what a ${VAR} reference expands to):
// "${X}" is a variable and "$$" collapses to "$". An unresolved placeholder
// left by resolveMCPSecrets (e.g. "${NOTION_TOKEN}" when that secret is
// unset) would otherwise be rejected — and one rejected server disables MCP
// for the whole run — and a secret containing "$$" would arrive corrupted.
// Doubling every "$" covers both ("$${" is muse's documented escape).
func museEscape(value string) string {
	return strings.ReplaceAll(value, "$", "$$")
}

// museReservedMCPNames returns the MCP server names muse already defines for
// a run in cwd, which a `-c mcp_servers.<name>` may not redefine ("refusing
// run: the server name is reserved"). Verified with muse 1.5.1, exact and
// case-sensitive:
//   - keys of "mcpServers" (what `muse mcp add` writes) and of the legacy
//     "mcp_servers" in the user settings file ($XDG_CONFIG_HOME/muse/
//     settings.json, else ~/.config/muse/settings.json), even a disabled
//     entry;
//   - keys of "mcpServers" in every .mcp.json from cwd up to and including
//     the git repository root (a worktree's root counts). Outside a git
//     repository only cwd's .mcp.json is read; directories below cwd and
//     above the repository root are never read.
//
// Missing or unreadable files contribute nothing.
func museReservedMCPNames(cwd, home string) map[string]bool {
	out := map[string]bool{}
	add := func(path string, fields ...string) {
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		var doc map[string]json.RawMessage
		if json.Unmarshal(data, &doc) != nil {
			return
		}
		for _, field := range fields {
			var servers map[string]json.RawMessage
			if json.Unmarshal(doc[field], &servers) != nil {
				continue
			}
			for name := range servers {
				out[name] = true
			}
		}
	}
	cfg := os.Getenv("XDG_CONFIG_HOME")
	if cfg == "" {
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home != "" {
			cfg = filepath.Join(home, ".config")
		}
	}
	if cfg != "" {
		add(filepath.Join(cfg, "muse", "settings.json"), "mcpServers", "mcp_servers")
	}
	for _, dir := range museProjectMCPDirs(cwd) {
		add(filepath.Join(dir, ".mcp.json"), "mcpServers")
	}
	return out
}

// museProjectMCPDirs lists the directories whose .mcp.json muse reads for a
// run in cwd: cwd and its ancestors up to the git repository root, or just
// cwd outside a repository.
func museProjectMCPDirs(cwd string) []string {
	if cwd == "" {
		return nil
	}
	// muse walks the physical path, so a cwd reached through a symlink
	// into a repository must be resolved first.
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	cwd = filepath.Clean(cwd)
	var dirs []string
	for dir := cwd; ; {
		dirs = append(dirs, dir)
		if isGitRoot(dir) {
			return dirs
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return []string{cwd} // no repository: muse reads cwd only
		}
		dir = parent
	}
}

// isGitRoot reports whether dir is a git repository or worktree root: it
// holds a .git directory with a HEAD file, or a .git file (worktrees and
// submodules). An empty .git directory is not a repository to git or muse.
func isGitRoot(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	if !fi.IsDir() {
		return true
	}
	_, err = os.Stat(filepath.Join(dir, ".git", "HEAD"))
	return err == nil
}

// museDeveloperPromptArgs wraps text as one developer-prompt fragment.
func museDeveloperPromptArgs(text string) []string {
	return session.MuseDeveloperPromptArgs(text)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
