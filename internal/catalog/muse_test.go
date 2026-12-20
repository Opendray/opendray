package catalog

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/opendray/opendray-v2/internal/session"
	"github.com/opendray/opendray-v2/internal/skills"
)

// museSpec decodes the JSON value of one `-c mcp_servers.<key>=<json>` arg.
func museSpec(t *testing.T, args []string, key string) map[string]any {
	t.Helper()
	prefix := "mcp_servers." + key + "="
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-c" && strings.HasPrefix(args[i+1], prefix) {
			var spec map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(args[i+1], prefix)), &spec); err != nil {
				t.Fatalf("spec for %s is not JSON: %v", key, err)
			}
			return spec
		}
	}
	t.Fatalf("no -c mcp_servers.%s arg in %q", key, args)
	return nil
}

// expand resolves a ${VAR} reference against env, failing when the value is
// not a single whole-value reference backed by env (what muse requires).
func expand(t *testing.T, env map[string]string, v any) string {
	t.Helper()
	s, _ := v.(string)
	if !strings.HasPrefix(s, "${") || !strings.HasSuffix(s, "}") {
		t.Fatalf("value %q is not a whole-value ${VAR} reference", s)
	}
	name := s[2 : len(s)-1]
	val, ok := env[name]
	if !ok {
		t.Fatalf("reference %s has no env value", name)
	}
	if !strings.HasPrefix(name, museEnvPrefix) {
		t.Errorf("env var %s lacks the %s prefix", name, museEnvPrefix)
	}
	return val
}

func TestRenderMuseMCP_StdioUsesEnvReferences(t *testing.T) {
	args, env, err := renderMuseMCP([]MCPServer{{
		Name:    "opendray-memory",
		Command: "/usr/local/bin/opendray",
		Args:    []string{"mcp-memory", "--token=SECRET-ARG"},
		Env:     map[string]string{"OPENDRAY_API_KEY": "odk_live_SECRET", "EMPTY": ""},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range args {
		if strings.Contains(a, "odk_live_SECRET") {
			t.Fatalf("an env value leaked into argv: %q", a)
		}
	}
	spec := museSpec(t, args, "opendray-memory")
	if spec["transport"] != "stdio" || spec["command"] != "/usr/local/bin/opendray" {
		t.Errorf("want stdio + command, got %v", spec)
	}
	if spec["mode"] != "optional" {
		t.Errorf("every server must be optional so one failure cannot abort the run; got %v", spec["mode"])
	}
	// muse never expands ${VAR} in args, so they must be passed verbatim.
	a := spec["args"].([]any)
	if len(a) != 2 || a[0] != "mcp-memory" || a[1] != "--token=SECRET-ARG" {
		t.Errorf("args must be literal: %v", a)
	}
	e := spec["env"].(map[string]any)
	if expand(t, env, e["OPENDRAY_API_KEY"]) != "odk_live_SECRET" {
		t.Errorf("env did not round-trip: %v", e)
	}
	// muse refuses any literal env leaf, even "", so empties are references.
	if expand(t, env, e["EMPTY"]) != "" {
		t.Errorf("empty value must round-trip as an empty reference, got %v", e["EMPTY"])
	}
}

func TestRenderMuseMCP_HTTPAndSSE(t *testing.T) {
	args, env, err := renderMuseMCP([]MCPServer{
		{Name: "remote", Transport: "http", URL: "https://example.test/mcp?k=SECRET", Headers: map[string]string{"Authorization": "Bearer SECRET"}},
		{Name: "legacy", Transport: "sse", URL: "https://example.test/sse"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 {
		t.Fatalf("sse must be skipped (muse has no SSE transport); got %q", args)
	}
	spec := museSpec(t, args, "remote")
	if spec["transport"] != "streamable_http" {
		t.Errorf("http must map to streamable_http, got %v", spec["transport"])
	}
	if spec["url"] != "https://example.test/mcp?k=SECRET" {
		t.Errorf("url must be a literal, got %v", spec["url"])
	}
	h := spec["headers"].(map[string]any)
	if expand(t, env, h["Authorization"]) != "Bearer SECRET" {
		t.Errorf("header did not round-trip")
	}
}

func TestRenderMuseMCP_NameSanitizedAndCollisions(t *testing.T) {
	args, _, err := renderMuseMCP([]MCPServer{{Name: "a.b=c", Command: "x"}, {Name: "HashiCorp Vault", Command: "y"}})
	if err != nil {
		t.Fatal(err)
	}
	museSpec(t, args, "a_b_c")
	museSpec(t, args, "HashiCorp Vault")

	if _, _, err := renderMuseMCP([]MCPServer{{Name: "a.b", Command: "x"}, {Name: "a_b", Command: "y"}}); err == nil {
		t.Error("two names mapping to the same muse key must be rejected")
	}
}

func TestRenderMuseMCP_EmptyIsNil(t *testing.T) {
	args, env, err := renderMuseMCP([]MCPServer{{Name: "nocmd"}, {Name: "sse", Transport: "sse", URL: "u"}})
	if err != nil || args != nil || env != nil {
		t.Errorf("want nil,nil,nil for nothing renderable; got %q %v %v", args, env, err)
	}
}

func TestRenderMCP_DispatchesMuse(t *testing.T) {
	args, env, err := renderMCP("muse", t.TempDir(), t.TempDir(), t.TempDir(), []MCPServer{{Name: "s", Command: "c", Env: map[string]string{"K": "V"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 || args[0] != "-c" || len(env) != 1 {
		t.Errorf("renderMCP(muse) = %q %v", args, env)
	}
}

// The same injectors that feed grok's --rules feed muse's developer prompt.
func TestMuseInjectionsShareDeveloperPrompt(t *testing.T) {
	out := &session.PrepareOutput{}
	dir := t.TempDir()
	if err := injectSkillsFor("muse", dir, []skills.Skill{{ID: "brainstorming", Name: "brainstorming", Description: "explore intent"}}, out); err != nil {
		t.Fatal(err)
	}
	if err := injectMemoryGuidanceFor("muse", dir, out); err != nil {
		t.Fatal(err)
	}
	if err := injectAmbientMemoryFor("muse", dir, "AMBIENT_BANNER", out); err != nil {
		t.Fatal(err)
	}
	if len(out.Args) != 6 {
		t.Fatalf("want three -c fragments, got %q", out.Args)
	}
	merged := session.CoalesceMuseDeveloperPrompt(out.Args)
	if len(merged) != 2 || merged[0] != "-c" || !strings.HasPrefix(merged[1], "run.developer_prompt=") {
		t.Fatalf("want one merged fragment, got %q", merged)
	}
	var text string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(merged[1], "run.developer_prompt=")), &text); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"brainstorming", memoryGuidanceText, "AMBIENT_BANNER"} {
		if !strings.Contains(text, want) {
			t.Errorf("merged developer prompt missing %q", want)
		}
	}
	entries, _ := readDirNames(dir)
	if len(entries) != 0 {
		t.Errorf("muse injection must not write files; found %v", entries)
	}
}

func TestMuseSkillsAndBypass(t *testing.T) {
	if !providerSupportsSkills("muse") {
		t.Error("muse should support skills so the index auto-injects at spawn")
	}
	if got := bypassArgsFor("muse"); len(got) != 1 || got[0] != "--yolo" {
		t.Errorf("bypassArgsFor(muse) = %v, want [--yolo]", got)
	}
}

func TestInjectSessionIDFor_MuseResumesOnlyOnRestart(t *testing.T) {
	out := &session.PrepareOutput{}
	if injectSessionIDFor(t.Context(), "muse", out) || len(out.Args) != 0 {
		t.Errorf("fresh muse spawn must start clean; got %q", out.Args)
	}
	out = &session.PrepareOutput{}
	if !injectSessionIDFor(session.WithMuseContinue(t.Context()), "muse", out) {
		t.Fatal("restart must request resume")
	}
	if strings.Join(out.Args, " ") != "resume --last" {
		t.Errorf("want [resume --last], got %q", out.Args)
	}
}

func readDirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

// An unresolved secret placeholder must reach muse escaped, or muse rejects
// the server and disables MCP for the entire run.
func TestRenderMuseMCP_EscapesPlaceholders(t *testing.T) {
	_, env, err := renderMuseMCP([]MCPServer{{Name: "notion", Command: "npx", Env: map[string]string{
		"OPENAPI_MCP_HEADERS": `{"Authorization":"Bearer ${NOTION_TOKEN}"}`,
		"PLAIN":               "pa$$word$x",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	var headers, plain string
	for k, v := range env {
		switch {
		case strings.Contains(v, "NOTION_TOKEN"):
			headers = v
		case strings.HasPrefix(v, "pa"):
			plain = v
		}
		_ = k
	}
	if headers != `{"Authorization":"Bearer $${NOTION_TOKEN}"}` {
		t.Errorf("placeholder not escaped: %q", headers)
	}
	if plain != "pa$$word$x" {
		t.Errorf("values without ${ must pass through unchanged: %q", plain)
	}
}

// muse expands ${...} in urls, so an unresolved placeholder must be escaped;
// args are never expanded, so they must stay verbatim.
func TestRenderMuseMCP_URLEscapedArgsVerbatim(t *testing.T) {
	args, _, err := renderMuseMCP([]MCPServer{
		{Name: "h", Transport: "http", URL: "https://e.test/${UNSET}"},
		{Name: "s", Command: "c", Args: []string{"--x=${UNSET}"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if u := museSpec(t, args, "h")["url"]; u != "https://e.test/$${UNSET}" {
		t.Errorf("url placeholder not escaped: %v", u)
	}
	if a := museSpec(t, args, "s")["args"].([]any); a[0] != "--x=${UNSET}" {
		t.Errorf("args must be verbatim: %v", a)
	}
}
