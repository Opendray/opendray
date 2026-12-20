package session

import (
	"encoding/json"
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
