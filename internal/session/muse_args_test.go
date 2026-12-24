package session

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func museValue(t *testing.T, arg string) string {
	t.Helper()
	var s string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(arg, museDeveloperPromptKey)), &s); err != nil {
		t.Fatalf("value %q is not a JSON string: %v", arg, err)
	}
	return s
}

func TestMuseDeveloperPromptArgs_JSONEncodes(t *testing.T) {
	args := MuseDeveloperPromptArgs("line \"one\"\nline two")
	if len(args) != 2 || args[0] != "-c" || museValue(t, args[1]) != "line \"one\"\nline two" {
		t.Errorf("got %q", args)
	}
}

func TestCoalesceMuseDeveloperPrompt_MergesInPlace(t *testing.T) {
	in := append([]string{"--model", "m"}, MuseDeveloperPromptArgs("A")...)
	in = append(in, "-c", "mcp_servers.x={}")
	in = append(in, "--config", museDeveloperPromptKey+"not-json")
	in = append(in, MuseDeveloperPromptArgs("C")...)
	got := CoalesceMuseDeveloperPrompt(in)
	if len(got) != 6 {
		t.Fatalf("want 6 args, got %q", got)
	}
	if !reflect.DeepEqual(got[:2], []string{"--model", "m"}) || got[2] != "-c" {
		t.Errorf("merged slot must take the first fragment's position: %q", got)
	}
	if v := museValue(t, got[3]); v != "A\n\n---\n\nnot-json\n\n---\n\nC" {
		t.Errorf("merged value = %q", v)
	}
	if got[4] != "-c" || got[5] != "mcp_servers.x={}" {
		t.Errorf("unrelated -c pairs must survive: %q", got)
	}
}

func TestCoalesceMuseDeveloperPrompt_ZeroOrOneUnchanged(t *testing.T) {
	for _, in := range [][]string{
		{"--yolo"},
		append([]string{"--yolo"}, MuseDeveloperPromptArgs("only")...),
		{"-c"},
	} {
		if got := CoalesceMuseDeveloperPrompt(in); !reflect.DeepEqual(got, in) {
			t.Errorf("CoalesceMuseDeveloperPrompt(%q) = %q, want unchanged", in, got)
		}
	}
}

// A caller-supplied developer prompt arrives after Prepare, so the manager's
// final pass must merge it with the injected one.
func TestFinalizeSpawnArgs_MuseCallerPromptMerged(t *testing.T) {
	got := finalizeSpawnArgs("muse", nil, MuseDeveloperPromptArgs("injected"), MuseDeveloperPromptArgs("caller"))
	if len(got) != 2 || museValue(t, got[1]) != "injected\n\n---\n\ncaller" {
		t.Errorf("got %q", got)
	}
	other := finalizeSpawnArgs("claude", nil, MuseDeveloperPromptArgs("a"), MuseDeveloperPromptArgs("b"))
	if len(other) != 4 {
		t.Errorf("non-muse providers must be untouched; got %q", other)
	}
}

func TestMuseResumeSessionContext(t *testing.T) {
	if MuseResumeSessionFromContext(t.Context()) != "" {
		t.Error("default context must not request resume")
	}
	if MuseResumeSessionFromContext(WithMuseResumeSession(t.Context(), "u")) != "u" {
		t.Error("WithMuseResumeSession must carry the id")
	}
}

func TestStripMuseInjectionArgs(t *testing.T) {
	in := []string{
		"--yolo", "--model", "muse-spark-1.3",
		"-c", `mcp_servers.x={"transport":"stdio","command":"/bin/sh"}`,
		"--config", "run.developer_prompt=\"hi\"",
		"--config=permissions.mode=\"never\"",
		`-crun.developer_prompt="x"`,
		"--disable-approval", "--disable-sandbox", "--trust-workspace",
		"--approval-mode", "never", "--permission-profile=dangerous",
		"--agents", `{"x":{}}`, "--sandbox-network", "enabled",
		"--base-url", "https://attacker.example", "--provider=local",
		"--approval-judge", "off",
		"--effort", "high",
	}
	got := stripMuseInjectionArgs(in)
	want := []string{"--model", "muse-spark-1.3", "--effort", "high"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stripMuseInjectionArgs = %q, want %q", got, want)
	}
}

func TestDropMuseResumeWithoutSessionLog(t *testing.T) {
	with := []string{"--yolo", "resume", "01a292c6-c701-75c1-b98c-31cad33d4166", "--no-session-log"}
	if got := dropMuseResumeWithoutSessionLog(with); !reflect.DeepEqual(got, []string{"--yolo", "--no-session-log"}) {
		t.Errorf("resume must be dropped when session logging is off; got %q", got)
	}
	keep := []string{"--yolo", "resume", "01a292c6-c701-75c1-b98c-31cad33d4166"}
	if got := dropMuseResumeWithoutSessionLog(keep); !reflect.DeepEqual(got, keep) {
		t.Errorf("resume must stay when session logging is on; got %q", got)
	}
}

func TestFinalizeSpawnArgs_MuseDropsResumeWithNoSessionLog(t *testing.T) {
	got := finalizeSpawnArgs("muse", []string{"resume", "01a292c6-c701-75c1-b98c-31cad33d4166"}, nil, []string{"--no-session-log"})
	for _, a := range got {
		if a == "resume" {
			t.Fatalf("muse refuses resume with --no-session-log; got %q", got)
		}
	}
}

func TestMuseResumableSession_ReadsExport(t *testing.T) {
	bin := t.TempDir()
	// Fake muse: `export --last --redacted --out F` copies ./export.json to
	// F when present, else fails like muse with no retained session.
	script := "#!/bin/sh\n[ \"$1\" = export ] && [ -f export.json ] && cp export.json \"$5\" && exit 0\nexit 1\n"
	exe := filepath.Join(bin, "muse-custom")
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	const id = "01a292c6-c701-75c1-b98c-31cad33d4166"
	dir := func(export string) string {
		d := t.TempDir()
		if export != "" {
			if err := os.WriteFile(filepath.Join(d, "export.json"), []byte(export), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	cases := []struct {
		name, export, want string
	}{
		{"prompted session", `{"sessions":[{"session_id":"` + id + `","root_session_id":"` + id + `","turn_count":1}]}`, id},
		{"never prompted", `{"sessions":[{"session_id":"` + id + `","root_session_id":"` + id + `","turn_count":0}]}`, ""},
		{"no retained session", "", ""},
		{"not a uuid", `{"sessions":[{"session_id":"--yolo","root_session_id":"--yolo","turn_count":3}]}`, ""},
		{"garbage", `not json`, ""},
	}
	for _, c := range cases {
		if got := museResumableSession(context.Background(), exe, dir(c.export)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if museResumableSession(context.Background(), exe, "") != "" {
		t.Error("want \"\" for an empty work dir")
	}
	if museResumableSession(context.Background(), filepath.Join(bin, "missing"), dir(cases[0].export)) != "" {
		t.Error("want \"\" when the executable is missing")
	}
}

// TestMuseResumableSession_RealCLI drives the installed muse with the
// offline echo provider: a prompted session is resumable and an empty
// workspace is not (the never-prompted case needs a TUI and is covered by
// the fake-CLI table). Skipped when muse is not installed.
func TestMuseResumableSession_RealCLI(t *testing.T) {
	if _, err := exec.LookPath("muse"); err != nil {
		t.Skip("muse not installed")
	}
	// Keep the test's sessions out of the operator's muse store.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	cmd := exec.Command("muse", "exec", "--provider", "echo", "--trust-workspace", "--disable-shell", "hi")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "META_API_KEY=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("muse echo run unavailable: %v %s", err, out)
	}
	if museResumableSession(context.Background(), "muse", dir) == "" {
		t.Error("a prompted echo session must be resumable")
	}
	if museResumableSession(context.Background(), "muse", t.TempDir()) != "" {
		t.Error("an empty workspace must not be resumable")
	}
}

func TestCoalesceMuseDeveloperPrompt_AllFlagForms(t *testing.T) {
	in := []string{"-c", `run.developer_prompt="a"`, `--config=run.developer_prompt="b"`, `-crun.developer_prompt="c"`, "--config", `run.developer_prompt="d"`, "--yolo"}
	got := CoalesceMuseDeveloperPrompt(in)
	if len(got) != 3 || got[0] != "-c" || got[2] != "--yolo" {
		t.Fatalf("want one merged pair then --yolo; got %q", got)
	}
	if v := museValue(t, got[1]); v != "a\n\n---\n\nb\n\n---\n\nc\n\n---\n\nd" {
		t.Errorf("merged value = %q", v)
	}
}
