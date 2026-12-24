package catalog

import (
	"reflect"
	"testing"
)

func TestMigrateClaudePermissionConfig(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]any
		want any // permissionMode after migration; nil = absent
	}{
		{"legacy bypass on", map[string]any{"bypassPermissions": true}, "bypassPermissions"},
		{"legacy bypass off", map[string]any{"bypassPermissions": false}, nil},
		{"explicit mode wins over legacy", map[string]any{"bypassPermissions": true, "permissionMode": "auto"}, "auto"},
		{"nothing set", map[string]any{}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := migrateClaudePermissionConfig(tc.in)
			if got := out["permissionMode"]; got != tc.want {
				t.Errorf("permissionMode = %v, want %v", got, tc.want)
			}
		})
	}
	// The caller's map is never mutated.
	in := map[string]any{"bypassPermissions": true}
	_ = migrateClaudePermissionConfig(in)
	if _, set := in["permissionMode"]; set {
		t.Error("migrateClaudePermissionConfig mutated its input")
	}
}

func TestIntegrationPermissionArgs(t *testing.T) {
	cases := []struct {
		provider, mode string
		want           []string
	}{
		{"claude", "auto", []string{"--permission-mode", "auto"}},
		{"claude", "bypass", []string{"--dangerously-skip-permissions"}},
		{"claude", "default", nil},
		{"claude", "", nil},
		{"codex", "auto", nil},
		{"codex", "bypass", []string{"--dangerously-bypass-approvals-and-sandbox"}},
	}
	for _, tc := range cases {
		if got := integrationPermissionArgs(tc.provider, tc.mode); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("integrationPermissionArgs(%s, %s) = %v, want %v", tc.provider, tc.mode, got, tc.want)
		}
	}
}

func TestProviderConflicts_ClaudePermissionFlags(t *testing.T) {
	c := providerConflicts("claude")
	if got := c["--permission-mode"]; !reflect.DeepEqual(got, []string{"--dangerously-skip-permissions"}) {
		t.Errorf("--permission-mode conflicts = %v", got)
	}
	if got := c["--dangerously-skip-permissions"]; !reflect.DeepEqual(got, []string{"--permission-mode"}) {
		t.Errorf("--dangerously-skip-permissions conflicts = %v", got)
	}
}

func TestStripBoolFlags(t *testing.T) {
	got := stripBoolFlags([]string{"--dangerously-skip-permissions", "--model", "opus", "--verbose"}, "--dangerously-skip-permissions")
	want := []string{"--model", "opus", "--verbose"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stripBoolFlags = %v, want %v", got, want)
	}
}
