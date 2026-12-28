package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestProfileInstallWritesProfileHooksAndSettings(t *testing.T) {
	geminiDir := t.TempDir()

	// Seed an existing settings.json with unrelated keys and one existing deny rule.
	settingsPath := filepath.Join(geminiDir, "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := `{"theme":"dark","large_id":9007199254740993,"permissions":{"allow":["mcp(*)"],"deny":["read_file(*)","custom(*)"]}}`
	if err := os.WriteFile(settingsPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	withTools := NewProfile(true)
	if err := withTools.Install(geminiDir); err != nil {
		t.Fatalf("Install(withTools): %v", err)
	}

	// Verify agent profile file.
	agentPath := filepath.Join(geminiDir, "config", "agents", withTools.Name+".md")
	gotAgent, err := os.ReadFile(agentPath)
	if err != nil {
		t.Fatalf("read agent profile: %v", err)
	}
	if string(gotAgent) != withTools.Content {
		t.Fatalf("agent profile content mismatch")
	}

	// Verify hooks.json parses, has both hooks, and regex matches all built-ins but not mcp_local_*.
	hooksPath := filepath.Join(geminiDir, "config", "hooks.json")
	hooksRaw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	var hooks map[string]hookSpec
	if err := json.Unmarshal(hooksRaw, &hooks); err != nil {
		t.Fatalf("parse hooks.json: %v", err)
	}
	builtinHook, ok := hooks[hookDenyBuiltinTools]
	if !ok || len(builtinHook.PreToolUse) != 1 {
		t.Fatalf("missing %s hook: %+v", hookDenyBuiltinTools, hooks)
	}
	re, err := regexp.Compile(builtinHook.PreToolUse[0].Matcher)
	if err != nil {
		t.Fatalf("invalid builtinToolsMatcher: %v", err)
	}
	for _, tool := range append(slices.Clone(builtinAgentTools), "list_resources", "read_resource", "update_steps", "run_workflow") {
		if !re.MatchString(tool) {
			t.Errorf("matcher did not match built-in %q", tool)
		}
	}
	for _, mcpTool := range []string{"mcp_local_read", "mcp_local_run_command", "mcp_local_fs_read"} {
		if re.MatchString(mcpTool) {
			t.Errorf("matcher must not match client tool %q", mcpTool)
		}
	}
	if len(hooks) != 1 {
		t.Fatalf("hooks.json must only contain %s so mcp_local_* is never matched globally, got %d entries", hookDenyBuiltinTools, len(hooks))
	}

	// Verify settings.json preserved existing fields and merged all deny rules without duplicates.
	settingsRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var settings map[string]any
	if err := json.Unmarshal(settingsRaw, &settings); err != nil {
		t.Fatalf("parse settings.json: %v", err)
	}
	if settings["theme"] != "dark" {
		t.Fatalf("theme = %v, want dark", settings["theme"])
	}
	if !strings.Contains(string(settingsRaw), `"large_id": 9007199254740993`) {
		t.Fatalf("settings.json lost precision on large integer:\n%s", settingsRaw)
	}
	perms := settings["permissions"].(map[string]any)
	allow := perms["allow"].([]any)
	if len(allow) != 1 || allow[0] != "mcp(*)" {
		t.Fatalf("permissions.allow = %v, want [mcp(*)]", allow)
	}
	var gotDeny []string
	for _, item := range perms["deny"].([]any) {
		gotDeny = append(gotDeny, item.(string))
	}
	wantDeny := []string{"read_file(*)", "custom(*)", "write_file(*)", "command(*)", "unsandboxed(*)"}
	if !slices.Equal(gotDeny, wantDeny) {
		t.Fatalf("permissions.deny = %v, want %v", gotDeny, wantDeny)
	}

	// Second Install must be a no-op (preserve mtimes).
	statHooksBefore, _ := os.Stat(hooksPath)
	statSettingsBefore, _ := os.Stat(settingsPath)
	if err := withTools.Install(geminiDir); err != nil {
		t.Fatalf("second Install: %v", err)
	}
	statHooksAfter, _ := os.Stat(hooksPath)
	statSettingsAfter, _ := os.Stat(settingsPath)
	if !statHooksAfter.ModTime().Equal(statHooksBefore.ModTime()) || !statSettingsAfter.ModTime().Equal(statSettingsBefore.ModTime()) {
		t.Fatal("unchanged hooks.json or settings.json was rewritten")
	}
}

func TestProfileInstallRejectsCorruptSettings(t *testing.T) {
	geminiDir := t.TempDir()
	hooksPath := filepath.Join(geminiDir, "config", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o700); err != nil {
		t.Fatal(err)
	}
	const existingHooks = `{"custom":{"PreToolUse":[]}}`
	if err := os.WriteFile(hooksPath, []byte(existingHooks), 0o600); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(geminiDir, "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewProfile(true).Install(geminiDir); err == nil {
		t.Fatal("want error when settings.json is corrupt")
	}
	gotHooks, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json after failed install: %v", err)
	}
	if string(gotHooks) != existingHooks {
		t.Fatalf("hooks.json was modified before settings validation failed: %s", gotHooks)
	}
}
