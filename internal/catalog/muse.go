package catalog

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/opendray/opendray-v2/internal/session"
)

// Muse Code (Meta's `muse` CLI) takes every opendray injection on the
// command line, so a spawn never writes into the user's workspace or into
// ~/.config/muse:
//
//   - MCP servers go in as one `-c mcp_servers.<name>=<json>` per server.
//     Muse refuses `-c mcp_servers=<whole map>`. Its field rules (verified
//     against muse 1.5.1) decide how each value travels:
//       env     - every leaf is a secret: a literal (even "") is refused, a
//                 whole-value ${VAR} is expanded. Passed as a reference.
//       headers - secret-looking literals are refused; references are
//                 expanded. Passed as a reference.
//       url     - literal accepted and ${...} inside it expanded. Passed as
//                 an escaped literal.
//       args    - literal accepted and never expanded (a reference would
//                 reach the server as the text "${VAR}"). Passed verbatim.
//     Referenced values go into the spawn env, never into argv.
//   - System-prompt text (skill index, memory guidance, banners, recap,
//     integration prompt) goes in as `-c run.developer_prompt=<json>`.
//     Muse refuses a repeated -c key, so each injector emits its own
//     fragment and session.CoalesceMuseDeveloperPrompt merges them into one
//     slot at the end of Prepare (and again over the final spawn args).

// museEnvPrefix namespaces the env vars that carry MCP values, so they
// never collide with the CLI's or the user's own variables.
const museEnvPrefix = "OPENDRAY_MUSE_MCP_"

// museServerKey maps an MCP server name to a Muse settings key segment.
// Muse splits `-c` keys on '.', and `=` would end the key early, so both
// become '_'. Spaces and other characters are accepted as is.
func museServerKey(name string) string {
	return strings.NewReplacer(".", "_", "=", "_").Replace(name)
}

// renderMuseMCP renders servers as `-c mcp_servers.<key>=<json>` args plus
// the env that backs their ${VAR} references. Every server is "optional":
// Muse's default ("required") aborts the whole run when one server fails
// to start, and one unreachable vault server must not brick a session.
// SSE servers are skipped — Muse speaks only stdio and streamable HTTP.
func renderMuseMCP(servers []MCPServer) ([]string, map[string]string, error) {
	var args []string
	env := map[string]string{}
	seen := map[string]string{}
	for i, s := range servers {
		key := museServerKey(s.Name)
		if key == "" {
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
			if len(s.Env) > 0 {
				e := map[string]string{}
				for j, k := range sortedKeys(s.Env) {
					e[k] = ref(fmt.Sprintf("E%d", j), s.Env[k])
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
	return args, env, nil
}

// museEscape protects a literal "${" inside an env/header value or a url.
// Muse interpolates those (including what a ${VAR} reference expands to), so
// an unresolved placeholder left
// by resolveMCPSecrets (e.g. "${NOTION_TOKEN}" when that secret is unset)
// would otherwise be rejected — and one rejected server disables MCP for
// the whole run. "$${" is muse's documented escape for a literal "${".
func museEscape(value string) string {
	return strings.ReplaceAll(value, "${", "$${")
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
