package catalog

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
	id := "01a292c6-c701-75c1-b98c-31cad33d4166"
	if !injectSessionIDFor(session.WithMuseResumeSession(t.Context(), id), "muse", out) {
		t.Fatal("restart must request resume")
	}
	if strings.Join(out.Args, " ") != "resume "+id {
		t.Errorf("want [resume %s], got %q", id, out.Args)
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

// runLauncher executes a rendered stdio spec the way muse would (command +
// args, no extra env) with the server replaced by `env`, and returns the
// server's environment as a map.
func runLauncher(t *testing.T, spec map[string]any) map[string]string {
	t.Helper()
	raw := spec["args"].([]any)
	args := make([]string, len(raw))
	for i, a := range raw {
		args[i] = a.(string)
	}
	// args = [-c script $0 envfile cmd args...]: swap cmd+args for `env`.
	args = append(args[:4], "env")
	out, err := exec.Command(spec["command"].(string), args...).Output()
	if err != nil {
		t.Fatalf("launcher failed: %v", err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			got[k] = v
		}
	}
	return got
}

func TestRenderMuseMCP_StdioEnvInFileNotArgvOrMuseEnv(t *testing.T) {
	dir := t.TempDir()
	args, env, err := renderMuseMCP(dir, "", "", []MCPServer{{
		Name:    "opendray-memory",
		Command: "/usr/local/bin/opendray",
		Args:    []string{"mcp-memory", "--flag=${UNSET}"},
		Env: map[string]string{
			"OPENDRAY_API_KEY": "odk_live_SECRET",
			"EMPTY":            "",
			"QUOTED":           `it's "${NOTION_TOKEN}" $HOME` + "\nline2",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if env != nil {
		t.Errorf("stdio env must not reach muse's process env (agent shells inherit it); got %v", env)
	}
	for _, a := range args {
		if strings.Contains(a, "odk_live_SECRET") {
			t.Fatalf("an env value leaked into argv: %q", a)
		}
	}
	spec := museSpec(t, args, "opendray-memory")
	if spec["command"] != "/bin/sh" || spec["mode"] != "optional" || spec["env"] != nil {
		t.Fatalf("want an optional /bin/sh launcher with no env block, got %v", spec)
	}
	a := spec["args"].([]any)
	if a[3] != filepath.Join(dir, "muse-mcp-0.env") || a[4] != "/usr/local/bin/opendray" || a[5] != "mcp-memory" || a[6] != "--flag=${UNSET}" {
		t.Errorf("launcher must carry the env file then the verbatim command line: %v", a)
	}
	st, err := os.Stat(filepath.Join(dir, "muse-mcp-0.env"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("env file must exist with mode 0600: %v %v", st, err)
	}
	got := runLauncher(t, spec)
	if got["OPENDRAY_API_KEY"] != "odk_live_SECRET" {
		t.Errorf("secret did not reach the server")
	}
	if v, ok := got["EMPTY"]; !ok || v != "" {
		t.Errorf("empty value must be set and empty, got %q %v", v, ok)
	}
	if !strings.HasPrefix(got["QUOTED"], `it's "${NOTION_TOKEN}" $HOME`) {
		t.Errorf("value must reach the server verbatim (no expansion), got %q", got["QUOTED"])
	}
}

func TestRenderMuseMCP_InvalidEnvNameFallsBackToReference(t *testing.T) {
	args, env, err := renderMuseMCP(t.TempDir(), "", "", []MCPServer{{Name: "s", Command: "c", Env: map[string]string{"bad-name": "v"}}})
	if err != nil {
		t.Fatal(err)
	}
	spec := museSpec(t, args, "s")
	if spec["command"] != "c" {
		t.Errorf("no file-able env, so no launcher: %v", spec)
	}
	if expand(t, env, spec["env"].(map[string]any)["bad-name"]) != "v" {
		t.Errorf("non-identifier key must fall back to a reference")
	}
}

func TestRenderMuseMCP_HTTPAndSSE(t *testing.T) {
	args, env, err := renderMuseMCP(t.TempDir(), "", "", []MCPServer{
		{Name: "remote", Transport: "http", URL: "https://example.test/mcp/${UNSET}", Headers: map[string]string{"Authorization": "Bearer SECRET", "X-Empty": ""}},
		{Name: "legacy", Transport: "sse", URL: "https://example.test/sse"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 {
		t.Fatalf("sse must be skipped (muse has no SSE transport); got %q", args)
	}
	if strings.Contains(args[1], "SECRET") {
		t.Fatalf("header value leaked into argv")
	}
	spec := museSpec(t, args, "remote")
	if spec["transport"] != "streamable_http" {
		t.Errorf("http must map to streamable_http, got %v", spec["transport"])
	}
	if spec["url"] != "https://example.test/mcp/$${UNSET}" { // muse reads "$$" as "$"
		t.Errorf("url must be a literal with ${ escaped, got %v", spec["url"])
	}
	h := spec["headers"].(map[string]any)
	if expand(t, env, h["Authorization"]) != "Bearer SECRET" || expand(t, env, h["X-Empty"]) != "" {
		t.Errorf("headers must round-trip through references")
	}
}

func TestRenderMuseMCP_NameSanitizedAndCollisions(t *testing.T) {
	args, _, err := renderMuseMCP(t.TempDir(), "", "", []MCPServer{{Name: "a.b=c", Command: "x"}, {Name: "HashiCorp Vault", Command: "y"}})
	if err != nil {
		t.Fatal(err)
	}
	museSpec(t, args, "a_b_c")
	museSpec(t, args, "HashiCorp Vault")
	if _, _, err := renderMuseMCP(t.TempDir(), "", "", []MCPServer{{Name: "a.b", Command: "x"}, {Name: "a_b", Command: "y"}}); err == nil {
		t.Error("two names mapping to the same muse key must be rejected")
	}
}

func TestRenderMuseMCP_EmptyIsNil(t *testing.T) {
	args, env, err := renderMuseMCP(t.TempDir(), "", "", []MCPServer{{Name: "nocmd"}, {Name: "sse", Transport: "sse", URL: "u"}})
	if err != nil || args != nil || env != nil {
		t.Errorf("want nil,nil,nil for nothing renderable; got %q %v %v", args, env, err)
	}
}

func TestRenderMCP_DispatchesMuse(t *testing.T) {
	base := t.TempDir()
	args, env, err := renderMCP("muse", base, t.TempDir(), t.TempDir(), []MCPServer{{Name: "s", Command: "c", Env: map[string]string{"K": "V"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 || args[0] != "-c" || env != nil {
		t.Errorf("renderMCP(muse) = %q %v", args, env)
	}
	if _, err := os.Stat(filepath.Join(base, "muse-mcp-0.env")); err != nil {
		t.Errorf("env file must land in the per-session baseDir: %v", err)
	}
}

func TestMuseEscape(t *testing.T) {
	for in, want := range map[string]string{
		"plain":        "plain",
		"${TOKEN}":     "$${TOKEN}",
		"a$$b$c$":      "a$$$$b$$c$$",
		"https://h/q$": "https://h/q$$",
	} {
		if got := museEscape(in); got != want {
			t.Errorf("museEscape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderMuseMCP_SkipsNamesMuseAlreadyDefines(t *testing.T) {
	cfg, cwd := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	if err := os.MkdirAll(filepath.Join(cfg, "muse"), 0o700); err != nil {
		t.Fatal(err)
	}
	settings := `{"schema_version":1,"mcp_servers":{"github":{"transport":"stdio","command":"gh","enabled":false}}}`
	if err := os.WriteFile(filepath.Join(cfg, "muse", "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".mcp.json"), []byte(`{"mcpServers":{"context7":{"command":"x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	args, _, err := renderMuseMCP(t.TempDir(), cwd, "", []MCPServer{
		{Name: "github", Command: "a"},
		{Name: "context7", Command: "b"},
		{Name: "Context7", Command: "c"}, // case differs: muse treats it as a new name
		{Name: "opendray-memory", Command: "d"},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, "\n")
	for _, gone := range []string{"mcp_servers.github=", "mcp_servers.context7="} {
		if strings.Contains(joined, gone) {
			t.Errorf("%s clashes with the operator's muse config and must be skipped", gone)
		}
	}
	museSpec(t, args, "Context7")
	museSpec(t, args, "opendray-memory")
}

func TestMuseReservedMCPNames_HomeFallbackAndBadFiles(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	if err := os.MkdirAll(filepath.Join(home, ".config", "muse"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "muse", "settings.json"), []byte(`{"schema_version":1,"mcp_servers":{"x":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".mcp.json"), []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := museReservedMCPNames(cwd, home)
	if len(got) != 1 || !got["x"] {
		t.Errorf("want only x from ~/.config/muse/settings.json, got %v", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMuseReservedMCPNames_SettingsBothKeys(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	writeFile(t, filepath.Join(cfg, "muse", "settings.json"),
		`{"schema_version":1,"mcpServers":{"added":{"transport":"stdio","command":"x"}},"mcp_servers":{"legacy":{"enabled":false}}}`)
	got := museReservedMCPNames(t.TempDir(), "")
	if !got["added"] || !got["legacy"] || len(got) != 2 {
		t.Errorf("want both the mcpServers (muse mcp add) and legacy mcp_servers keys; got %v", got)
	}
}

func TestMuseReservedMCPNames_ProjectLevels(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	mcp := func(name string) string { return `{"mcpServers":{"` + name + `":{"command":"x"}}}` }

	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(repo, ".mcp.json"), mcp("root"))
	writeFile(t, filepath.Join(repo, "a", ".mcp.json"), mcp("middle"))
	writeFile(t, filepath.Join(repo, "a", "b", "c", ".mcp.json"), mcp("cwd"))
	writeFile(t, filepath.Join(repo, "a", "b", "c", "below", ".mcp.json"), mcp("below"))
	writeFile(t, filepath.Join(filepath.Dir(repo), ".mcp.json"), mcp("above"))
	got := museReservedMCPNames(filepath.Join(repo, "a", "b", "c"), "")
	for _, want := range []string{"root", "middle", "cwd"} {
		if !got[want] {
			t.Errorf("in a repo, .mcp.json from cwd up to the root is read; missing %q in %v", want, got)
		}
	}
	if got["below"] || got["above"] {
		t.Errorf("dirs below cwd and above the repo root are not read; got %v", got)
	}

	wt := t.TempDir() // worktree: .git is a file
	writeFile(t, filepath.Join(wt, ".git"), "gitdir: /elsewhere\n")
	writeFile(t, filepath.Join(wt, ".mcp.json"), mcp("wtroot"))
	if !museReservedMCPNames(filepath.Join(wt, "sub"), "")["wtroot"] {
		t.Error("a worktree root (.git file) bounds the walk and its .mcp.json is read")
	}

	plain := t.TempDir() // no repo, and an empty .git dir is not one
	if err := os.MkdirAll(filepath.Join(plain, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(plain, ".mcp.json"), mcp("parent"))
	writeFile(t, filepath.Join(plain, "a", ".mcp.json"), mcp("here"))
	got = museReservedMCPNames(filepath.Join(plain, "a"), "")
	if !got["here"] || got["parent"] {
		t.Errorf("outside a repo only cwd's .mcp.json is read; got %v", got)
	}
}

func TestMuseReservedMCPNames_SymlinkedCwdUsesPhysicalPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(repo, ".mcp.json"), `{"mcpServers":{"root":{"command":"x"}}}`)
	if err := os.MkdirAll(filepath.Join(repo, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(repo, "a", "b"), link); err != nil {
		t.Fatal(err)
	}
	if !museReservedMCPNames(link, "")["root"] {
		t.Error("a cwd symlinked into a repo must walk the physical path up to the repo root")
	}
}
