package session

import (
	"context"
	"encoding/json"
	"os"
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

func TestMuseContinueContext(t *testing.T) {
	if MuseContinueFromContext(t.Context()) {
		t.Error("default context must not request resume")
	}
	if !MuseContinueFromContext(WithMuseContinue(t.Context())) {
		t.Error("WithMuseContinue must request resume")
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
		"--effort", "high",
	}
	got := stripMuseInjectionArgs(in)
	want := []string{"--model", "muse-spark-1.3", "--effort", "high"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stripMuseInjectionArgs = %q, want %q", got, want)
	}
}

func TestDropMuseResumeWithoutSessionLog(t *testing.T) {
	with := []string{"--yolo", "resume", "--last", "--no-session-log"}
	if got := dropMuseResumeWithoutSessionLog(with); !reflect.DeepEqual(got, []string{"--yolo", "--no-session-log"}) {
		t.Errorf("resume must be dropped when session logging is off; got %q", got)
	}
	keep := []string{"--yolo", "resume", "--last"}
	if got := dropMuseResumeWithoutSessionLog(keep); !reflect.DeepEqual(got, keep) {
		t.Errorf("resume must stay when session logging is on; got %q", got)
	}
}

func TestFinalizeSpawnArgs_MuseDropsResumeWithNoSessionLog(t *testing.T) {
	got := finalizeSpawnArgs("muse", []string{"resume", "--last"}, nil, []string{"--no-session-log"})
	for _, a := range got {
		if a == "resume" {
			t.Fatalf("muse refuses resume with --no-session-log; got %q", got)
		}
	}
}

func TestMuseHasRetainedSession_UsesExportProbe(t *testing.T) {
	bin := t.TempDir()
	// Fake muse: `export --last` succeeds only in a dir holding a marker.
	script := "#!/bin/sh\n[ \"$1\" = export ] && [ -f retained ] && exit 0\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "muse"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	with, without := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(with, "retained"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !museHasRetainedSession(context.Background(), with) {
		t.Error("want true when muse export --last succeeds")
	}
	if museHasRetainedSession(context.Background(), without) {
		t.Error("want false when muse export --last fails (no retained session)")
	}
	if museHasRetainedSession(context.Background(), "") {
		t.Error("want false for an empty work dir")
	}
	t.Setenv("PATH", t.TempDir())
	if museHasRetainedSession(context.Background(), with) {
		t.Error("want false when muse is not installed")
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
