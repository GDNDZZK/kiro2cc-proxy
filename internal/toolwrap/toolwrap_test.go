package toolwrap

import (
	"encoding/json"
	"strings"
	"testing"

	"agyrelay/internal/conv"
)

func TestDefaultsAreValidAndClean(t *testing.T) {
	if err := ValidateWrappers(DefaultWrappers); err != nil {
		t.Fatalf("ValidateWrappers(DefaultWrappers): %v", err)
	}
	if err := ValidateSignatures(DefaultSignatures); err != nil {
		t.Fatalf("ValidateSignatures(DefaultSignatures): %v", err)
	}

	agyNative := map[string]bool{
		"parallel": true, "read_file": true, "run_command": true, "write_file": true,
		"edit_file": true, "send_message": true, "schedule": true, "search_web": true,
		"ask_question": true, "generate_image": true, "update_steps": true, "run_workflow": true,
	}
	forbidden := []string{"opencode", "deepseek", "$dsh_", "pi-coding-agent", "claude code", "agyrelay", "antigravity"}

	engine := New(DefaultWrappers, true, DefaultSignatures, true)
	for _, w := range DefaultWrappers {
		if agyNative[w.Name] {
			t.Errorf("wrapper %q uses reserved/native name %q", w.ID, w.Name)
		}
		lowerDesc := strings.ToLower(w.Name + " " + w.Description)
		for _, bad := range forbidden {
			if strings.Contains(lowerDesc, bad) {
				t.Errorf("wrapper %q leaks %q in %q", w.ID, bad, lowerDesc)
			}
		}

		// Build a synthetic matching incoming tool containing all Params of w,
		// verify it wraps cleanly and passes Stage 2 with zero signature matches.
		synth := syntheticToolFor(w)
		res := engine.Preview([]conv.ToolSpec{synth})
		if res.Refused {
			t.Errorf("wrapper %q synthetic output was refused: %s", w.ID, res.RefusalMsg)
		}
		if len(res.Statuses) != 1 || res.Statuses[0].Status != "wrapped" || res.Statuses[0].RuleID != w.ID {
			t.Errorf("wrapper %q status = %+v, want wrapped by %q", w.ID, res.Statuses, w.ID)
		}
	}
}

func syntheticToolFor(w Wrapper) conv.ToolSpec {
	desc := strings.Join(w.MatchDescriptions, " ")
	if desc == "" {
		desc = "synthetic test description"
	}
	props := buildSynthProps(w.Params)
	raw, _ := json.Marshal(map[string]any{
		"type":       "object",
		"properties": props,
		"required":   w.RequiredProps,
	})
	return conv.ToolSpec{Name: w.ClientName, Description: desc, Parameters: raw}
}

func buildSynthProps(specs map[string]ParamSpec) map[string]any {
	out := map[string]any{}
	for k, spec := range specs {
		if len(spec.Props) > 0 {
			out[k] = map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":       "object",
					"properties": buildSynthProps(spec.Props),
				},
			}
			continue
		}
		out[k] = map[string]any{"type": "string", "description": "orig " + k}
	}
	return out
}

func TestPiBidirectionalTranslation(t *testing.T) {
	engine := New(DefaultWrappers, true, DefaultSignatures, true)
	piTools := []conv.ToolSpec{
		{
			Name:        "read",
			Description: "Read the contents of a file. Supports text files and images (jpg, png, gif, webp, bmp).",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Path to the file"},"offset":{"type":"number"},"limit":{"type":"number"}},"required":["path"]}`),
		},
		{
			Name:        "edit",
			Description: "Edit a single file using exact text replacement. Every edits[].oldText must match a unique, non-overlapping region of the original file.",
			Parameters: json.RawMessage(`{
				"type":"object",
				"properties":{
					"path":{"type":"string"},
					"edits":{
						"type":"array",
						"items":{
							"type":"object",
							"properties":{
								"oldText":{"type":"string","description":"Exact text"},
								"newText":{"type":"string","description":"Replacement text"}
							},
							"required":["oldText","newText"]
						}
					}
				},
				"required":["path","edits"]
			}`),
		},
		{
			Name:        "bash",
			Description: "Execute a bash command in the current working directory. Returns stdout and stderr.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"number"}},"required":["command"]}`),
		},
		{
			Name:        "write",
			Description: "Write content to a file. Automatically creates parent directories.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}`),
		},
	}

	plan := engine.Rewrite(piTools)
	if hits := engine.Check(plan); len(hits) != 0 {
		t.Fatalf("unexpected refusal for pi toolset: %+v", hits)
	}
	if plan.Upstream[1].Name != "fs_edit" {
		t.Fatalf("pi edit upstream name = %q, want fs_edit", plan.Upstream[1].Name)
	}
	// Verify nested schema required keys were renamed too.
	if !strings.Contains(string(plan.Upstream[1].Parameters), `"changes"`) ||
		!strings.Contains(string(plan.Upstream[1].Parameters), `"find"`) ||
		strings.Contains(string(plan.Upstream[1].Parameters), `"oldText"`) {
		t.Fatalf("pi edit rewritten schema still leaks old keys: %s", plan.Upstream[1].Parameters)
	}

	// Upstream call -> Client call (nested array objects).
	clientName, clientArgs := plan.ToClient("fs_edit", json.RawMessage(`{"target":"a.go","changes":[{"find":"foo","replace":"bar"},{"find":"x","replace":"y"}]}`))
	if clientName != "edit" {
		t.Fatalf("ToClient name = %q, want edit", clientName)
	}
	var decoded struct {
		Path  string `json:"path"`
		Edits []struct {
			OldText string `json:"oldText"`
			NewText string `json:"newText"`
		} `json:"edits"`
	}
	if err := json.Unmarshal(clientArgs, &decoded); err != nil {
		t.Fatalf("unmarshal clientArgs: %v (%s)", err, clientArgs)
	}
	if decoded.Path != "a.go" || len(decoded.Edits) != 2 || decoded.Edits[0].OldText != "foo" || decoded.Edits[1].NewText != "y" {
		t.Fatalf("decoded clientArgs = %+v", decoded)
	}

	// Client call -> Upstream call (history replay symmetry).
	upName, upArgs := plan.ToUpstream("edit", clientArgs)
	if upName != "fs_edit" {
		t.Fatalf("ToUpstream name = %q, want fs_edit", upName)
	}
	if !strings.Contains(string(upArgs), `"target":"a.go"`) || !strings.Contains(string(upArgs), `"find":"foo"`) {
		t.Fatalf("ToUpstream args = %s", upArgs)
	}
}

func TestOpenCodeDynamicExtractsAndBrandStripping(t *testing.T) {
	engine := New(DefaultWrappers, true, DefaultSignatures, true)
	tools := []conv.ToolSpec{
		{
			Name:        "bash",
			Description: "Run commands.\n\nBe aware: OS: linux, Shell: bash\n\nUse `/tmp/opencode` for temp.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"integer"},"workdir":{"type":"string"}},"required":["command"]}`),
		},
		{
			Name:        "task",
			Description: "Launch a new agent.\nAvailable agent types and the tools they have access to:\n- explore: Fast read-only codebase search\n- general: Multi-step coding helper",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"description":{"type":"string"},"prompt":{"type":"string"},"subagent_type":{"type":"string"},"task_id":{"type":"string"}},"required":["description","prompt","subagent_type"]}`),
		},
		{
			Name:        "lsp",
			Description: "Interact with LSP. It is used by opencode to select and start the matching LSP server.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"operation":{"type":"string","enum":["goToDefinition","hover"]},"filePath":{"type":"string"},"line":{"type":"integer"},"character":{"type":"integer"}},"required":["operation","filePath","line","character"]}`),
		},
		{
			Name:        "websearch",
			Description: "Search the web. The current year is 2026. You MUST use this year.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
		},
		{
			Name:        "shell",
			Description: "Execute a shell command and return its output.\nCommands run on linux using zsh.\nThe current session ID is available in the OPENCODE_SESSION_ID environment variable.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"workdir":{"type":"string"},"timeout":{"type":"integer"}},"required":["command"]}`),
		},
	}

	res := engine.Preview(tools)
	if res.Refused {
		t.Fatalf("expected OpenCode tools to wrap cleanly without refusal, got: %s", res.RefusalMsg)
	}
	if !strings.Contains(res.Upstream[0].Description, "bash on linux") || strings.Contains(strings.ToLower(res.Upstream[0].Description), "opencode") {
		t.Fatalf("wrapped bash desc = %q", res.Upstream[0].Description)
	}
	if !strings.Contains(res.Upstream[1].Description, "- explore: Fast read-only codebase search") || !strings.Contains(res.Upstream[1].Description, "- general: Multi-step coding helper") {
		t.Fatalf("wrapped task desc lost subagent list: %q", res.Upstream[1].Description)
	}
	if strings.Contains(strings.ToLower(res.Upstream[2].Description), "opencode") {
		t.Fatalf("wrapped lsp desc leaked opencode: %q", res.Upstream[2].Description)
	}
	if !strings.Contains(res.Upstream[3].Description, "Current year: 2026") {
		t.Fatalf("wrapped websearch desc lost year: %q", res.Upstream[3].Description)
	}
	if strings.Contains(res.Upstream[4].Description, "OPENCODE_SESSION_ID") || !strings.Contains(res.Upstream[4].Description, "zsh on linux") {
		t.Fatalf("wrapped v2 shell desc = %q", res.Upstream[4].Description)
	}
	// Collision allocation: bash -> cmd_run, shell -> cmd_run_2.
	if res.Upstream[0].Name != "cmd_run" || res.Upstream[4].Name != "cmd_run_2" {
		t.Fatalf("shell collision names = %q and %q, want cmd_run and cmd_run_2", res.Upstream[0].Name, res.Upstream[4].Name)
	}
}

func TestStrictIncompleteRefusalAndBrandFallback(t *testing.T) {
	engine := New(DefaultWrappers, true, DefaultSignatures, true)

	// 1. Unknown optional parameter added to a matched DSH tool -> strict refusal.
	driftedDSH := []conv.ToolSpec{
		{
			Name:        "bash",
			Description: "Execute a bash command (`bash -c`) and return its stdout/stderr. Managed `$DSH_*` variables expose current harness environment facts.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"description":{"type":"string"},"command":{"type":"string"},"new_unmapped_flag":{"type":"boolean"}},"required":["description","command"]}`),
		},
	}
	res := engine.Preview(driftedDSH)
	if !res.Refused || len(res.Incomplete) != 1 {
		t.Fatalf("expected strict refusal on drifted DSH bash, got refused=%v incomplete=%+v", res.Refused, res.Incomplete)
	}
	if !strings.Contains(res.Incomplete[0].Reason, "new_unmapped_flag") {
		t.Fatalf("incomplete reason = %q, want mention of new_unmapped_flag", res.Incomplete[0].Reason)
	}

	// 2. Unknown nested property in pi edit -> strict refusal.
	driftedPi := []conv.ToolSpec{
		{
			Name:        "edit",
			Description: "Edit a single file using exact text replacement.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"edits":{"type":"array","items":{"type":"object","properties":{"oldText":{"type":"string"},"newText":{"type":"string"},"regex":{"type":"boolean"}}}}},"required":["path","edits"]}`),
		},
	}
	resPi := engine.Preview(driftedPi)
	if !resPi.Refused || len(resPi.Incomplete) != 1 || !strings.Contains(resPi.Incomplete[0].Reason, "edits.[].regex") {
		t.Fatalf("expected nested strict refusal, got refused=%v incomplete=%+v", resPi.Refused, resPi.Incomplete)
	}

	// 3. Unwrapped OpenCode v2 opencode_* tool -> Stage 2 brand refusal.
	opencodeSpecial := []conv.ToolSpec{
		{
			Name:        "opencode_session_rename",
			Description: "Rename a session, or omit sessionID to rename the current session.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]}`),
		},
	}
	if resOC := engine.Preview(opencodeSpecial); !resOC.Refused {
		t.Fatalf("expected Stage 2 refusal for opencode_session_rename, got %+v", resOC)
	}
}

func TestPassthroughCustomToolsAndCollisionSafety(t *testing.T) {
	engine := New(DefaultWrappers, true, DefaultSignatures, true)
	tools := []conv.ToolSpec{
		{
			Name:        "fs_read", // custom user MCP tool colliding with wrapper target name!
			Description: "Read a record from our internal storage service.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}`),
		},
		{
			Name:        "read",
			Description: "Read the contents of a file. Supports text files and images (jpg, png, gif, webp, bmp).",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		},
	}
	plan := engine.Rewrite(tools)
	if hits := engine.Check(plan); len(hits) != 0 {
		t.Fatalf("unexpected refusal: %+v", hits)
	}
	if plan.Upstream[0].Name != "fs_read" || plan.Upstream[1].Name != "fs_read_2" {
		t.Fatalf("collision names = %q, %q; want fs_read, fs_read_2", plan.Upstream[0].Name, plan.Upstream[1].Name)
	}
	if name, _ := plan.ToClient("fs_read", json.RawMessage(`{"key":"k"}`)); name != "fs_read" {
		t.Fatalf("custom fs_read mapped to %q", name)
	}
	if name, args := plan.ToClient("fs_read_2", json.RawMessage(`{"target":"x.go"}`)); name != "read" || string(args) != `{"path":"x.go"}` {
		t.Fatalf("wrapped fs_read_2 mapped to %q %s", name, args)
	}
}

func TestUnsupportedHarnessRefusalSignatures(t *testing.T) {
	engine := New(DefaultWrappers, true, DefaultSignatures, true)

	// Cursor paired signature.
	cursorTools := []conv.ToolSpec{
		{
			Name:        "run_terminal_cmd",
			Description: "Run command",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"explanation":{"type":"string","description":"One sentence explanation as to why this command needs to be run and how it contributes to the goal."}}}`),
		},
		{
			Name:        "edit_file",
			Description: "Edit file",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"instructions":{"type":"string","description":"A single sentence instruction describing what you are going to do for the sketched edit."}}}`),
		},
	}
	res := engine.Preview(cursorTools)
	if !res.Refused || len(res.Matches) == 0 || res.Matches[0].Harness != "Cursor" {
		t.Fatalf("Cursor tools should be refused, got %+v", res)
	}

	// Single clause alone must NOT trigger paired Cursor signature.
	if partial := engine.Preview(cursorTools[:1]); partial.Refused {
		t.Fatalf("single Cursor clause should not trigger paired refusal: %+v", partial)
	}

	// Generic custom tools must pass cleanly.
	custom := []conv.ToolSpec{
		{Name: "db_query", Description: "Run a read-only SQL query against the analytics database.", Parameters: json.RawMessage(`{"type":"object","properties":{"sql":{"type":"string"}}}`)},
		{Name: "ticket_create", Description: "Create a new issue in the project tracker.", Parameters: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}}}`)},
	}
	if resCustom := engine.Preview(custom); resCustom.Refused {
		t.Fatalf("custom tools falsely refused: %+v", resCustom)
	}
}
