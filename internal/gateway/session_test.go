package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"agyrelay/internal/agy"
	"agyrelay/internal/conv"
)

func TestAppendedPromptWrapsSystemInNeutralTag(t *testing.T) {
	got := appendedPrompt("Be brief.", false)
	want := instructionsOpen + "\nBe brief.\n" + instructionsClose
	if got != want {
		t.Fatalf("appendedPrompt(%q, false) = %q; want %q", "Be brief.", got, want)
	}
	if strings.Contains(got, "<intro>") {
		t.Errorf("appended prompt without intro should not mention <intro>: %q", got)
	}
	if strings.Contains(strings.ToLower(got), "client") || strings.Contains(got, "Additional System Prompt") {
		t.Errorf("appended prompt exposes relay/client wording: %q", got)
	}

	withIntro := appendedPrompt("Be brief.", true)
	if !strings.Contains(withIntro, introInstruction) || !strings.Contains(withIntro, want) {
		t.Fatalf("appendedPrompt(%q, true) = %q; want intro instruction + wrapped core", "Be brief.", withIntro)
	}
}

func TestAppendedPromptEmptyWhenNoSystem(t *testing.T) {
	if got := appendedPrompt("", false); got != "" {
		t.Errorf("appendedPrompt(%q, false) = %q; want empty string", "", got)
	}
}

func TestUpstreamPromptsAreDesensitized(t *testing.T) {
	if agy.BridgeServer != "local" {
		t.Fatalf("agy.BridgeServer = %q; want %q", agy.BridgeServer, "local")
	}
	if got := agy.ModelToolName("read"); got != "mcp_local_read" {
		t.Fatalf("ModelToolName(read) = %q; want mcp_local_read", got)
	}

	splitBody := func(content string) (frontmatter, body string) {
		t.Helper()
		parts := strings.SplitN(content, "---\n", 3)
		if len(parts) != 3 {
			t.Fatalf("unexpected profile markdown format:\n%s", content)
		}
		return parts[1], parts[2]
	}

	withTools := profileFor([]conv.ToolSpec{{Name: "alpha_tool"}, {Name: "beta_tool"}})
	otherTools := profileFor([]conv.ToolSpec{{Name: "gamma_tool"}})
	if withTools.Name != otherTools.Name || withTools.Content != otherTools.Content {
		t.Fatalf("different tool sets should share one static profile: %q vs %q", withTools.Name, otherTools.Name)
	}
	if withTools.Name == IdleProfile().Name {
		t.Fatalf("tool profile and idle profile should differ: both %q", withTools.Name)
	}
	fm, body := splitBody(withTools.Content)
	if !strings.Contains(fm, "excludeDefaultComponents: true\n") {
		t.Errorf("profile frontmatter missing excludeDefaultComponents:\n%s", fm)
	}
	if !strings.Contains(fm, "tools:\n  - read_file\n  - run_command\n  - manage_task\n") {
		t.Errorf("profile frontmatter missing stock built-in tools list:\n%s", fm)
	}
	if !strings.Contains(fm, "hooks:\n  - deny-builtin-tools\n") {
		t.Errorf("profile frontmatter missing deny-builtin-tools hook:\n%s", fm)
	}
	if strings.Contains(fm, "mcpServers:") {
		t.Errorf("profile frontmatter must omit mcpServers so _meta.antigravity.eagerMcpServers applies:\n%s", fm)
	}
	for _, want := range []string{"<history>", "mcp_local_", "<ADDITIONAL_METADATA>", "parallel"} {
		if !strings.Contains(body, want) {
			t.Errorf("tool profile body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<intro>") {
		t.Errorf("static profile should not unconditionally interpret <intro>:\n%s", body)
	}
	for _, forbidden := range []string{"client", "alpha_tool", "beta_tool", "agy", "antigravity", "relay"} {
		if strings.Contains(strings.ToLower(body), forbidden) {
			t.Errorf("tool profile body leaks %q:\n%s", forbidden, body)
		}
	}

	idleFM, idleBody := splitBody(IdleProfile().Content)
	if !strings.Contains(idleFM, "tools:\n  - read_file\n  - run_command\n  - manage_task\n") {
		t.Errorf("idle profile frontmatter missing stock built-in tools list:\n%s", idleFM)
	}
	if !strings.Contains(idleFM, "hooks:\n  - deny-builtin-tools\n") {
		t.Errorf("idle profile frontmatter missing deny-builtin-tools hook:\n%s", idleFM)
	}
	if !strings.Contains(idleBody, "answer directly in text") {
		t.Errorf("idle profile body missing text-only guidance:\n%s", idleBody)
	}
	for _, forbidden := range []string{"client", "mcp", "parallel", "agy", "antigravity", "relay"} {
		if strings.Contains(strings.ToLower(idleBody), forbidden) {
			t.Errorf("idle profile body leaks %q:\n%s", forbidden, idleBody)
		}
	}

	steered := toolResultText(conv.Message{Text: "ok"}, []conv.Message{{Role: conv.RoleSystem, Text: "note"}})
	if !strings.Contains(steered, steeringOpen) || !strings.Contains(steered, steeringClose) {
		t.Errorf("steered tool result missing neutral wrapper:\n%s", steered)
	}

	texts := map[string]string{
		"parallelToolDescription": parallelToolDescription,
		"deltaPrompt":             deltaPrompt,
		"steeredToolResult":       steered,
		"errTurnEnded":            errTurnEnded.Error(),
	}
	for name, text := range texts {
		lower := strings.ToLower(text)
		for _, forbidden := range []string{"client", "other models", "agy", "antigravity", "relay"} {
			if strings.Contains(lower, forbidden) {
				t.Errorf("%s leaks %q: %q", name, forbidden, text)
			}
		}
	}
}

func TestToolsKeyIgnoresSchemaDriftAndTracksToolSet(t *testing.T) {
	a := []conv.ToolSpec{{Name: "read", Description: "v1", Parameters: json.RawMessage(`{"type":"object"}`)}}
	b := []conv.ToolSpec{{Name: "read", Description: "v2", Parameters: json.RawMessage(`{"type":"object","properties":{"p":{"type":"string"}}}`)}}
	c := []conv.ToolSpec{{Name: "write"}}

	if toolsKey(a) != toolsKey(b) {
		t.Fatalf("toolsKey changed on schema/description drift: %q vs %q", toolsKey(a), toolsKey(b))
	}
	if toolsKey(a) == toolsKey(c) {
		t.Fatalf("toolsKey matched distinct tool sets: %q", toolsKey(a))
	}
	if toolsKey(nil) == toolsKey(a) {
		t.Fatalf("toolsKey matched empty and non-empty tool sets: %q", toolsKey(a))
	}
	if toolsKey([]conv.ToolSpec{{Name: "a"}, {Name: "b"}}) == toolsKey([]conv.ToolSpec{{Name: "a\x00b"}}) {
		t.Fatal("toolsKey collided between [a, b] and [a\\x00b]")
	}
}

func TestEntriesFromACPExcludesOrchestratorModels(t *testing.T) {
	entries := entriesFromACP([]agy.ModelInfo{
		{ModelID: "gemini-4-neon-high", Name: "Gemini Neon (High)"},
		{ModelID: "gemini-4-neon-low", Name: "Gemini Neon (Low)"},
		{ModelID: "gemini-pro-orchestrator-neon", Name: "Orchestrator (Neon)"},
		{ModelID: "gemini-pro-orchestrator", Name: "Orchestrator (Carbon)"},
		{ModelID: "claude-opus-5-5-high", Name: "Claude Opus 5.5 (High)"},
	})
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.id)
	}
	want := []string{"gemini-4-neon", "claude-opus-5-5"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("entriesFromACP ids = %v, want %v", ids, want)
	}
}
