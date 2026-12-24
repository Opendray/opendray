package session

import (
	"strings"
	"testing"
)

func TestPermissionPromptOnScreen(t *testing.T) {
	claudeBash := strings.Join([]string{
		"⏺ I'll restart the service.",
		"",
		"╭──────────────────────────────────────────────╮",
		"│ Bash command                                 │",
		"│                                              │",
		"│   systemctl restart opendray                 │",
		"│   Restart the gateway                        │",
		"│                                              │",
		"│ Do you want to proceed?                      │",
		"│ ❯ 1. Yes                                     │",
		"│   2. Yes, and don't ask again for this       │",
		"│   3. No, and tell Claude what to do (esc)    │",
		"╰──────────────────────────────────────────────╯",
	}, "\n")
	ok, block := permissionPromptOnScreen(claudeBash)
	if !ok {
		t.Fatal("Claude bash approval dialog not detected")
	}
	for _, want := range []string{"systemctl restart opendray", "Do you want to proceed?", "1. Yes"} {
		if !strings.Contains(block, want) {
			t.Errorf("prompt block missing %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "I'll restart the service") {
		t.Errorf("prompt block kept more context than promptContextLines:\n%s", block)
	}

	plainEdit := "Do you want to make this edit to main.go?\n> 1. Yes\n  2. No"
	if ok, _ := permissionPromptOnScreen(plainEdit); !ok {
		t.Error("edit approval with '>' cursor not detected")
	}

	negatives := map[string]string{
		"ordinary output":         "Build finished.\n✓ 42 tests passed",
		"question without option": "Do you want to deploy now? Let me know.",
		"option without question": "Steps:\n1. Yes we did it\n2. Next",
		"empty":                   "",
	}
	for name, screen := range negatives {
		if ok, _ := permissionPromptOnScreen(screen); ok {
			t.Errorf("%s: false positive", name)
		}
	}
}

// A user-chosen Claude permission flag replaces the provider config's,
// whichever form each side uses (catalog.providerConflicts("claude")).
func TestDropConflictingFlags_ClaudePermission(t *testing.T) {
	conflicts := map[string][]string{
		"--permission-mode":              {"--dangerously-skip-permissions"},
		"--dangerously-skip-permissions": {"--permission-mode"},
	}
	got := dropConflictingFlags(
		[]string{"--dangerously-skip-permissions", "--model", "opus"},
		[]string{"--permission-mode", "auto"}, conflicts)
	if strings.Join(got, " ") != "--model opus" {
		t.Errorf("user --permission-mode: provider args = %v", got)
	}
	got = dropConflictingFlags(
		[]string{"--permission-mode", "auto", "--model", "opus"},
		[]string{"--dangerously-skip-permissions"}, conflicts)
	if strings.Join(got, " ") != "--model opus" {
		t.Errorf("user bypass: provider args = %v", got)
	}
}
