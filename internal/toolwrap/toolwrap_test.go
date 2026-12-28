package toolwrap

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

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
		var checkBrand func(where, text string)
		checkBrand = func(where, text string) {
			low := strings.ToLower(text)
			for _, bad := range forbidden {
				if strings.Contains(low, bad) {
					t.Errorf("wrapper %q leaks %q in %s: %q", w.ID, bad, where, text)
				}
			}
		}
		checkBrand("name/description", w.Name+" "+w.Description)
		var walkParams func(prefix string, params map[string]ParamSpec)
		walkParams = func(prefix string, params map[string]ParamSpec) {
			for k, spec := range params {
				p := prefix + "." + k
				checkBrand(p, spec.Name+" "+spec.Description)
				if len(spec.Props) > 0 {
					walkParams(p, spec.Props)
				}
			}
		}
		walkParams("params", w.Params)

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
	schemaObj := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(w.RequiredProps) > 0 {
		schemaObj["required"] = w.RequiredProps
	}
	raw, _ := json.Marshal(schemaObj)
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
	clientName, clientArgs, err := plan.ToClient("fs_edit", json.RawMessage(`{"target":"a.go","changes":[{"find":"foo","replace":"bar"},{"find":"x","replace":"y"}]}`))
	if err != nil {
		t.Fatalf("ToClient err = %v", err)
	}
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
	upName, upArgs, err := plan.ToUpstream("edit", clientArgs)
	if err != nil {
		t.Fatalf("ToUpstream err = %v", err)
	}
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
	if name, _, err := plan.ToClient("fs_read", json.RawMessage(`{"key":"k"}`)); err != nil || name != "fs_read" {
		t.Fatalf("custom fs_read mapped to %q err=%v", name, err)
	}
	if name, args, err := plan.ToClient("fs_read_2", json.RawMessage(`{"target":"x.go"}`)); err != nil || name != "read" || string(args) != `{"path":"x.go"}` {
		t.Fatalf("wrapped fs_read_2 mapped to %q %s err=%v", name, args, err)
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

func TestAuditRegressionSuite(t *testing.T) {
	// H1: Engine owns immutable copies of wrappers & signatures.
	wCopy := CloneWrappers(DefaultWrappers)
	eImm := New(wCopy, true, DefaultSignatures, true)
	wCopy[0].Params["path"] = ParamSpec{Name: "mutated", Description: "mutated"}
	piRead := conv.ToolSpec{
		Name:        "read",
		Description: "Read the contents of a file. Supports text files and images (jpg, png, gif, webp, bmp).",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"number","maximum":9007199254740993}},"required":["path"]}`),
	}
	piWrite := conv.ToolSpec{
		Name:        "write",
		Description: "Write content to a file. Automatically creates parent directories.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}`),
	}
	p1 := eImm.Rewrite([]conv.ToolSpec{piRead, piWrite})
	if strings.Contains(string(p1.Upstream[0].Parameters), `"mutated"`) {
		t.Fatalf("Engine shared caller map: %s", p1.Upstream[0].Parameters)
	}
	// M9: Exact 64-bit integer precision preserved in rewritten schema.
	if !strings.Contains(string(p1.Upstream[0].Parameters), "9007199254740993") {
		t.Fatalf("precision lost in rewritten schema: %s", p1.Upstream[0].Parameters)
	}

	// H2 + H3: Fingerprint is order-independent, and changes on param or description edits.
	pReordered := eImm.Rewrite([]conv.ToolSpec{piWrite, piRead})
	if p1.Key != pReordered.Key {
		t.Fatalf("reordering tools changed plan.Key: %q vs %q", p1.Key, pReordered.Key)
	}
	wParamEdit := CloneWrappers(DefaultWrappers)
	wParamEdit[0].Params["path"] = ParamSpec{Name: "file", Description: "Path."}
	pParamEdit := New(wParamEdit, true, DefaultSignatures, true).Rewrite([]conv.ToolSpec{piRead, piWrite})
	if p1.Key == pParamEdit.Key {
		t.Fatal("editing wrapper parameter mapping did not change plan.Key")
	}
	wDescEdit := CloneWrappers(DefaultWrappers)
	wDescEdit[0].Description = "Updated neutral description."
	pDescEdit := New(wDescEdit, true, DefaultSignatures, true).Rewrite([]conv.ToolSpec{piRead, piWrite})
	if p1.Key == pDescEdit.Key {
		t.Fatal("editing wrapper description did not change plan.Key")
	}

	// H4: Conflicting mixed wrapper/client keys must error explicitly.
	if _, _, err := p1.ToClient("fs_write", json.RawMessage(`{"target":"a.go","path":"b.go","body":"hi"}`)); err == nil {
		t.Fatal("expected conflict error when both target and path are supplied")
	}

	// H5 + M4: Composed/ref/nested/malformed schemas must fail closed (Incomplete).
	badSchemas := []string{
		`false`,
		`[1]`,
		`{"type":"string"}`,
		`{"type":"object","properties":42}`,
		`{"type":"object","required":["path"]}`,
		`{"type":"object","properties":{"path":false}}`,
		`{"type":"object","properties":{"path":{"type":"string"}},"anyOf":[{"required":["path"]}]}`,
		`{"type":"object","properties":{"path":{"type":"string"}},"oneOf":[{"description":"Claude Code helper"}]}`,
		`{"type":"object","properties":{"path":{"$ref":"#/$defs/p"}},"$defs":{"p":{"type":"string"}}}`,
	}
	for _, raw := range badSchemas {
		bad := piRead
		bad.Parameters = json.RawMessage(raw)
		res := eImm.Preview([]conv.ToolSpec{bad})
		if !res.Refused || len(res.Incomplete) == 0 {
			t.Errorf("schema %s should be marked Incomplete and refused, got %+v", raw, res)
		}
	}

	// H6: Deterministic Stage 2 — duplicate nested property names & no cross-field concat.
	dupQuery := []conv.ToolSpec{
		{
			Name:        "codebase_search_agent",
			Description: "Search",
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"a":{"type":"object","properties":{"query":{"type":"string","description":"The search query describing to the agent what it should."}}},
				"b":{"type":"object","properties":{"query":{"type":"string","description":"Benign secondary query."}}}
			}}`),
		},
		{
			Name:        "oracle",
			Description: "Ask oracle",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"task":{"type":"string","description":"The task or question you want the Oracle to help with."}}}`),
		},
	}
	for range 50 {
		if r := eImm.Preview(dupQuery); !r.Refused {
			t.Fatal("duplicate nested query parameter nondeterministically bypassed Amp signature")
		}
	}
	splitFields := []conv.ToolSpec{{
		Name:        "my_tool",
		Description: "Helper",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"a":{"type":"string","description":"Ask Claude"},
			"Code":{"type":"string","description":"Source snippet"}
		}}`),
	}}
	for range 50 {
		if r := eImm.Preview(splitFields); r.Refused {
			t.Fatalf("separate fields falsely matched 'Claude Code': %+v", r)
		}
	}

	// H7: Extract substitution must not re-expand captured placeholders.
	evilBash := conv.ToolSpec{
		Name:        "bash",
		Description: "Run.\nBe aware: OS: " + strings.Repeat("{{shell}}", 20) + ", Shell: " + strings.Repeat("X", 200),
		Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`),
	}
	resEvil := eImm.Preview([]conv.ToolSpec{evilBash})
	if got := resEvil.Upstream[0].Description; strings.Count(got, "X") != 200 || !strings.Contains(got, strings.Repeat("{{shell}}", 20)) {
		t.Fatalf("captured {{shell}} placeholder was re-expanded: len=%d x_count=%d desc=%q", len(got), strings.Count(got, "X"), got)
	}

	// M3: Generic custom tools named send_message / find must NOT be misidentified.
	genericCustom := []conv.ToolSpec{
		{
			Name:        "send_message",
			Description: "Post a message to a team chat channel.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"},"channel":{"type":"string"}},"required":["message","channel"]}`),
		},
		{
			Name:        "find",
			Description: "Search products in the store catalog.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"}},"required":["pattern"]}`),
		},
	}
	resGeneric := eImm.Preview(genericCustom)
	if resGeneric.Refused || resGeneric.Statuses[0].Status != "passthrough" || resGeneric.Statuses[1].Status != "passthrough" {
		t.Fatalf("generic custom tools misidentified: %+v", resGeneric)
	}

	// M5: Incomplete tool name reserved so wrapped alias cannot collide with it.
	customRules := []Wrapper{
		DefaultWrappers[0], // pi/read -> fs_read
		{
			ID: "custom/fs_read", Harness: "Custom", ClientName: "fs_read",
			Name: "other_read", Description: "Other read",
			Params: map[string]ParamSpec{"known": {Name: "k", Description: "k"}},
		},
	}
	eNoRefuse := New(customRules, true, DefaultSignatures, false)
	pColl := eNoRefuse.Rewrite([]conv.ToolSpec{
		piRead,
		{Name: "fs_read", Description: "x", Parameters: json.RawMessage(`{"type":"object","properties":{"unknown":{"type":"string"}}}`)},
	})
	if pColl.Upstream[0].Name == pColl.Upstream[1].Name {
		t.Fatalf("incomplete tool collided with wrapped alias: both %q", pColl.Upstream[0].Name)
	}

	// M7 + L2: ValidateWrappers rejects reserved targets, toolSummary, empty match_descriptions, duplicates.
	for name, bad := range map[string][]Wrapper{
		"reserved target parallel": {{ID: "a", Harness: "H", ClientName: "x", Name: "parallel", Description: "d"}},
		"reserved top param":       {{ID: "a", Harness: "H", ClientName: "x", Name: "ok_tool", Description: "d", Params: map[string]ParamSpec{"p": {Name: "toolSummary", Description: "d"}}}},
		"empty match_desc":         {{ID: "a", Harness: "H", ClientName: "x", MatchDescriptions: []string{"   "}, Name: "ok_tool", Description: "d"}},
		"contradictory props":      {{ID: "a", Harness: "H", ClientName: "x", RequiredProps: []string{"p"}, DisallowedProps: []string{"p"}, Name: "ok_tool", Description: "d"}},
		"duplicate selectors": {
			{ID: "a", Harness: "H", ClientName: "x", RequiredProps: []string{"p"}, Name: "ok1", Description: "d"},
			{ID: "b", Harness: "H", ClientName: "x", RequiredProps: []string{"p"}, Name: "ok2", Description: "d"},
		},
	} {
		if err := ValidateWrappers(bad); err == nil {
			t.Errorf("ValidateWrappers(%s) succeeded, want error", name)
		}
	}

	// L1: Non-ASCII role preserved & OpenCode followed by period caught by Stage 2.
	taskTool := conv.ToolSpec{
		Name:        "task",
		Description: "Launch a new agent.\n- 中文: helper role\n- bad: Works with OpenCode.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"description":{"type":"string"},"prompt":{"type":"string"},"subagent_type":{"type":"string"}},"required":["description","prompt","subagent_type"]}`),
	}
	resTask := eImm.Preview([]conv.ToolSpec{taskTool})
	if !strings.Contains(resTask.Upstream[0].Description, "中文: helper role") {
		t.Fatalf("non-ASCII role dropped: %q", resTask.Upstream[0].Description)
	}
	if !resTask.Refused {
		t.Fatalf("OpenCode. with trailing period was not caught by Stage 2: %+v", resTask)
	}
}

func TestAuthenticToolRefsAndReviewRegressions(t *testing.T) {
	raw, err := os.ReadFile("../admin/static/tool_refs.json")
	if err != nil {
		t.Fatalf("read tool_refs.json: %v", err)
	}
	var refs map[string]conv.ToolSpec
	if err := json.Unmarshal(raw, &refs); err != nil {
		t.Fatalf("unmarshal tool_refs.json: %v", err)
	}
	if len(refs) != len(DefaultWrappers) {
		t.Fatalf("tool_refs count = %d, want %d", len(refs), len(DefaultWrappers))
	}

	engine := New(DefaultWrappers, true, DefaultSignatures, true)

	// 1. Every authentic reference wraps individually to its exact rule with zero refusals.
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		res := engine.Preview([]conv.ToolSpec{refs[id]})
		if res.Refused {
			t.Errorf("ref %s refused: %s", id, res.RefusalMsg)
			continue
		}
		if len(res.Statuses) != 1 || res.Statuses[0].Status != "wrapped" || res.Statuses[0].RuleID != id {
			t.Errorf("ref %s status = %+v, want wrapped/%s", id, res.Statuses, id)
		}
	}

	// 2. Realistic per-harness cohorts wrap with zero collisions or refusals.
	cohorts := map[string][]string{}
	for _, id := range ids {
		switch {
		case strings.HasPrefix(id, "pi/"):
			cohorts["pi"] = append(cohorts["pi"], id)
		case strings.HasPrefix(id, "opencode-v1/"):
			cohorts["opencode-v1"] = append(cohorts["opencode-v1"], id)
		case strings.HasPrefix(id, "opencode-v2/"):
			cohorts["opencode-v2"] = append(cohorts["opencode-v2"], id)
		case strings.HasPrefix(id, "dsh/"):
			if id != "dsh/bash_persistent" && id != "dsh/pwsh_persistent" {
				cohorts["dsh-fresh"] = append(cohorts["dsh-fresh"], id)
			}
			if id != "dsh/bash" && id != "dsh/pwsh" {
				cohorts["dsh-persistent"] = append(cohorts["dsh-persistent"], id)
			}
		}
	}
	for name, memberIDs := range cohorts {
		specs := make([]conv.ToolSpec, 0, len(memberIDs))
		for _, id := range memberIDs {
			specs = append(specs, refs[id])
		}
		res := engine.Preview(specs)
		if res.Refused || len(res.Incomplete) != 0 {
			t.Errorf("cohort %s refused=%v incomplete=%+v msg=%s", name, res.Refused, res.Incomplete, res.RefusalMsg)
		}
		for i, st := range res.Statuses {
			if st.Status != "wrapped" || st.RuleID != memberIDs[i] {
				t.Errorf("cohort %s[%d] = %+v, want wrapped/%s", name, i, st, memberIDs[i])
			}
		}
	}

	// 3. H1: Cross-tool references inside both tool descriptions and parameter
	// descriptions update when a companion alias collides with a custom tool.
	customFSRead := conv.ToolSpec{
		Name:        "fs_read",
		Description: "Read a record from internal storage.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}`),
	}
	resOC := engine.Preview([]conv.ToolSpec{customFSRead, refs["opencode-v1/read"], refs["opencode-v1/write"]})
	if resOC.Refused {
		t.Fatalf("collision preview refused: %s", resOC.RefusalMsg)
	}
	if resOC.Upstream[1].Name != "fs_read_2" {
		t.Fatalf("opencode-v1/read name = %q, want fs_read_2", resOC.Upstream[1].Name)
	}
	writeDesc := resOC.Upstream[2].Description
	if !strings.Contains(writeDesc, "fs_read_2") || regexp.MustCompile(`\bfs_read\b`).MatchString(writeDesc) {
		t.Fatalf("opencode-v1/write description still points to collided fs_read: %q", writeDesc)
	}

	customBGStop := conv.ToolSpec{
		Name:        "bg_stop",
		Description: "Stop an external telemetry job.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`),
	}
	resDSH := engine.Preview([]conv.ToolSpec{customBGStop, refs["dsh/bash"], refs["dsh/job_kill"]})
	if resDSH.Refused {
		t.Fatalf("dsh collision preview refused: %s", resDSH.RefusalMsg)
	}
	if resDSH.Upstream[2].Name != "bg_stop_2" {
		t.Fatalf("dsh/job_kill name = %q, want bg_stop_2", resDSH.Upstream[2].Name)
	}
	bashParams := string(resDSH.Upstream[1].Parameters)
	if !strings.Contains(bashParams, "bg_stop_2") || regexp.MustCompile(`\bbg_stop\b`).MatchString(bashParams) {
		t.Fatalf("dsh/bash param description still points to collided bg_stop: %s", bashParams)
	}

	// 4. M2: opencode-v1/grep regex example compiles and matches a function header.
	grepRes := engine.Preview([]conv.ToolSpec{refs["opencode-v1/grep"]})
	if !strings.Contains(grepRes.Upstream[0].Description, `"function\s+\w+"`) {
		t.Fatalf("opencode-v1/grep regex example broken: %q", grepRes.Upstream[0].Description)
	}
	if !regexp.MustCompile(`function\s+\w+`).MatchString("function foo") {
		t.Fatal("regex sanity failed")
	}

	// 5. M7: Dynamic shell extraction handles multiword OS, dotted shells,
	// unrelated "using", and empty OS/Shell lines without crossing newlines.
	for _, tc := range []struct {
		name string
		spec conv.ToolSpec
		want string
	}{
		{
			name: "v1-empty-os-shell",
			spec: conv.ToolSpec{
				Name:        "bash",
				Description: "Be aware: OS:\nNext line\nShell:\nUse pipes",
				Parameters:  refs["opencode-v1/bash"].Parameters,
			},
			want: "(shell on unknown OS)",
		},
		{
			name: "v2-windows-pwsh-exe",
			spec: conv.ToolSpec{
				Name:        "shell",
				Description: "Execute a shell command and return its output.\nCommands run on Windows using pwsh.exe.",
				Parameters:  refs["opencode-v2/shell"].Parameters,
			},
			want: "(pwsh.exe on Windows)",
		},
		{
			name: "v2-macos-path",
			spec: conv.ToolSpec{
				Name:        "shell",
				Description: "Execute a shell command and return its output.\nCommands run on Mac OS X using /bin/zsh.",
				Parameters:  refs["opencode-v2/shell"].Parameters,
			},
			want: "(/bin/zsh on Mac OS X)",
		},
		{
			name: "v2-prior-using",
			spec: conv.ToolSpec{
				Name:        "shell",
				Description: "Execute a shell command and return its output. Avoid using scripts.\nCommands run on linux using zsh.",
				Parameters:  refs["opencode-v2/shell"].Parameters,
			},
			want: "(zsh on linux)",
		},
	} {
		got := engine.Preview([]conv.ToolSpec{tc.spec}).Upstream[0].Description
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q, want substring %q", tc.name, got, tc.want)
		}
	}

	// 6. M9: Oversized multibyte role list truncates on a valid UTF-8 boundary.
	bigTask := refs["opencode-v1/task"]
	bigTask.Description = "Launch a new agent.\nAvailable agent types:\n- 中文: " + strings.Repeat("测", 8000)
	bigRes := engine.Preview([]conv.ToolSpec{bigTask})
	if len(bigRes.Upstream[0].Description) > maxRenderedDescBytes {
		t.Fatalf("oversized desc len = %d > %d", len(bigRes.Upstream[0].Description), maxRenderedDescBytes)
	}
	if !utf8.ValidString(bigRes.Upstream[0].Description) {
		t.Fatal("truncated description contains invalid UTF-8")
	}

	// 7. L1: websearch year requires an exact 4-digit word and avoids dangling antecedent.
	wsBadYear := refs["opencode-v1/websearch"]
	wsBadYear.Description = "Search the web. The current year is 12345."
	wsDesc := engine.Preview([]conv.ToolSpec{wsBadYear}).Upstream[0].Description
	if strings.Contains(wsDesc, "Current year:") || strings.Contains(wsDesc, "1234") {
		t.Fatalf("websearch extracted truncated 5-digit year: %q", wsDesc)
	}
}

func TestStage2WordBoundariesAndExcerpts(t *testing.T) {
	engine := New(DefaultWrappers, true, DefaultSignatures, true)

	// 1. Custom Words signatures follow sysprompt.StandsAlone: paths and punctuation-attached
	// tokens pass while standalone and CJK-adjacent words refuse.
	wordEngine := New(nil, false, []Signature{{Name: "Custom", Words: []string{"pi"}}}, true)
	for _, desc := range []string{
		"Outputs are cached under /home/alice/.local/share/pi/tool-output/.",
		"Use /tmp/pi for scratch files.",
		`Store artifacts in C:\Users\dev\pi\cache.`,
		"See pi.json, (pi), api, and my-pi-runner.",
	} {
		res := wordEngine.Preview([]conv.ToolSpec{{
			Name:        "sandbox_bash",
			Description: desc,
			Parameters:  json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}}}`),
		}})
		if res.Refused {
			t.Errorf("word signature falsely refused attached text: desc=%q msg=%s", desc, res.RefusalMsg)
		}
	}
	for _, tc := range []struct {
		desc, want string
	}{
		{"Run commands in pi sandbox.", "Run commands in >>pi<< sandbox."},
		{"路径 /tmp/pi/out，再用pi执行", "路径 /tmp/pi/out，再用>>pi<<执行"},
	} {
		res := wordEngine.Preview([]conv.ToolSpec{{Name: "sandbox_bash", Description: tc.desc}})
		if !res.Refused || len(res.Matches) != 1 || res.Matches[0].Excerpt != tc.want {
			t.Errorf("word signature on %q = refused:%v matches:%+v, want %q", tc.desc, res.Refused, res.Matches, tc.want)
		}
	}

	// 2. Default OpenCode ("opencode" phrase) and pi ("/.pi/", `\.pi\`) signatures
	// catch paths while avoiding false positives on unrelated api/pip/pid paths.
	for _, safeDesc := range []string{
		"Calls POST /api/v1/users and reads src/openapi/spec.yaml.",
		"Runs /usr/bin/pip3 and checks /proc/1/pid, /var/run/app.pid, and /home/pi/work.",
	} {
		if res := engine.Preview([]conv.ToolSpec{{Name: "sandbox_bash", Description: safeDesc}}); res.Refused {
			t.Errorf("default signatures falsely refused %q: %s", safeDesc, res.RefusalMsg)
		}
	}
	for _, tc := range []struct {
		name        string
		tool        conv.ToolSpec
		wantHarness string
		wantField   string
		wantExcerpt string
	}{
		{
			name: "opencode path substring",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Outputs are cached under /home/alice/.local/share/opencode/tool-output/.",
			},
			wantHarness: "OpenCode",
			wantField:   "description",
			wantExcerpt: "Outputs are cached under /home/alice/.local/share/>>opencode<</tool-output/.",
		},
		{
			name: "pi unix dotdir path",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Reads config from ~/.pi/agent/settings.json.",
			},
			wantHarness: "pi",
			wantField:   "description",
			wantExcerpt: "Reads config from ~>>/.pi/<<agent/settings.json.",
		},
		{
			name: "pi windows dotdir path in JSON param",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Run a command.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"cfg":{"type":"string","description":"Reads C:\\Users\\alice\\.pi\\agent\\settings.json."}}}`),
			},
			wantHarness: "pi",
			wantField:   `param "cfg"`,
			wantExcerpt: `Reads C:\Users\alice>>\.pi\<<agent\settings.json.`,
		},
		{
			name: "anomalyco/opencode keeps full phrase span",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Report bugs at https://github.com/anomalyco/opencode.",
			},
			wantHarness: "OpenCode",
			wantField:   "description",
			wantExcerpt: "Report bugs at https://github.com/>>anomalyco/opencode<<.",
		},
		{
			name: "standalone brand",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Run commands in OpenCode sandbox.",
			},
			wantHarness: "OpenCode",
			wantField:   "description",
			wantExcerpt: "Run commands in >>OpenCode<< sandbox.",
		},
		{
			name: "cjk adjacent brand",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "再用opencode执行",
			},
			wantHarness: "OpenCode",
			wantField:   "description",
			wantExcerpt: "再用>>opencode<<执行",
		},
		{
			name: "trailing period",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Works with OpenCode.",
			},
			wantHarness: "OpenCode",
			wantField:   "description",
			wantExcerpt: "Works with >>OpenCode<<.",
		},
		{
			name: "dotted config",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Reads settings from opencode.json at startup.",
			},
			wantHarness: "OpenCode",
			wantField:   "description",
			wantExcerpt: "Reads settings from >>opencode<<.json at startup.",
		},
		{
			name: "underscore tool name",
			tool: conv.ToolSpec{
				Name:        "opencode_session_rename",
				Description: "Rename a session.",
			},
			wantHarness: "OpenCode",
			wantField:   "name",
			wantExcerpt: ">>opencode<<_session_rename",
		},
		{
			name: "longer phrase beats shorter prefix",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Session id is in OPENCODE_SESSION_ID env var.",
			},
			wantHarness: "OpenCode",
			wantField:   "description",
			wantExcerpt: "Session id is in >>OPENCODE_SESSION_ID<< env var.",
		},
		{
			name: "multiline whitespace phrase",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Helper Used   by\n\topencode internally.",
			},
			wantHarness: "OpenCode",
			wantField:   "description",
			wantExcerpt: "Helper >>Used   by\n\topencode<< internally.",
		},
		{
			name: "nested param description and name labels",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Run a command.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"cfg":{"type":"object","properties":{"mode":{"type":"string","description":"Mode for opencode runner."}}}}}`),
			},
			wantHarness: "OpenCode",
			wantField:   `param "cfg.mode"`,
			wantExcerpt: "Mode for >>opencode<< runner.",
		},
		{
			name: "nested param name",
			tool: conv.ToolSpec{
				Name:        "sandbox_bash",
				Description: "Run a command.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"cfg":{"type":"object","properties":{"opencode_flag":{"type":"boolean"}}}}}`),
			},
			wantHarness: "OpenCode",
			wantField:   `param "cfg.opencode_flag" name`,
			wantExcerpt: ">>opencode<<_flag",
		},
	} {
		res := engine.Preview([]conv.ToolSpec{tc.tool})
		if !res.Refused || len(res.Matches) != 1 {
			t.Fatalf("%s: refused=%v matches=%+v, want 1 match", tc.name, res.Refused, res.Matches)
		}
		m := res.Matches[0]
		if m.Harness != tc.wantHarness || m.Field != tc.wantField || m.Excerpt != tc.wantExcerpt {
			t.Errorf("%s: got harness=%q field=%q excerpt=%q, want harness=%q field=%q excerpt=%q", tc.name, m.Harness, m.Field, m.Excerpt, tc.wantHarness, tc.wantField, tc.wantExcerpt)
		}
	}

	// 3. Multiple matches in the same paragraph share one excerpt; separate paragraphs produce separate excerpts.
	multiRes := engine.Preview([]conv.ToolSpec{{
		Name:        "sandbox_bash",
		Description: "Use /tmp/opencode/out, OpenCode here and opencode.json too.\n\nSecond paragraph mentions OpenCode again.",
	}})
	if !multiRes.Refused || len(multiRes.Matches) != 2 {
		t.Fatalf("multi paragraph matches = %+v, want 2", multiRes.Matches)
	}
	if multiRes.Matches[0].Excerpt != "Use /tmp/>>opencode<</out, >>OpenCode<< here and >>opencode<<.json too." {
		t.Errorf("para 0 excerpt = %q", multiRes.Matches[0].Excerpt)
	}
	if multiRes.Matches[1].Excerpt != "Second paragraph mentions >>OpenCode<< again." {
		t.Errorf("para 1 excerpt = %q", multiRes.Matches[1].Excerpt)
	}

	// 4. Paired clause signature reports each matched tool with its own accurate field and excerpt.
	cursorRes := engine.Preview([]conv.ToolSpec{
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
	})
	if !cursorRes.Refused || len(cursorRes.Matches) != 2 {
		t.Fatalf("cursor paired matches = %+v, want 2", cursorRes.Matches)
	}
	if cursorRes.Matches[0].Tool != "run_terminal_cmd" || cursorRes.Matches[0].Field != `param "explanation"` || !strings.Contains(cursorRes.Matches[0].Excerpt, ">>One sentence explanation") {
		t.Errorf("cursor match[0] = %+v", cursorRes.Matches[0])
	}
	if cursorRes.Matches[1].Tool != "edit_file" || cursorRes.Matches[1].Field != `param "instructions"` || !strings.Contains(cursorRes.Matches[1].Excerpt, ">>A single sentence instruction") {
		t.Errorf("cursor match[1] = %+v", cursorRes.Matches[1])
	}

	// 5. FormatRefusal: empty, mixed incomplete + excerpt, and truncation past maxRefusalEntries.
	if got := FormatRefusal(nil); got != "" {
		t.Errorf("FormatRefusal(nil) = %q, want empty", got)
	}

	mixed := FormatRefusal([]Match{
		{Harness: "DeepSeek Harness", Tool: "bash", Detail: `wrapper dsh/bash incomplete: unknown parameter "x"`},
		{Harness: "OpenCode", Tool: "sandbox_bash", Field: "description", Detail: `matched phrase "opencode"`, Excerpt: "Run in >>opencode<< mode."},
	})
	wantMixed := "request rejected: tool definitions matched 'DeepSeek Harness', 'OpenCode' and could not be safely wrapped\n\n" +
		"- tool \"bash\" (DeepSeek Harness): wrapper dsh/bash incomplete: unknown parameter \"x\"\n\n" +
		"matched text (marked with >> <<):\n\n" +
		"tool \"sandbox_bash\" description (OpenCode):\nRun in >>opencode<< mode."
	if mixed != wantMixed {
		t.Errorf("mixed FormatRefusal =\n%s\nwant:\n%s", mixed, wantMixed)
	}

	many := make([]conv.ToolSpec, 7)
	for i := range many {
		many[i] = conv.ToolSpec{
			Name:        fmt.Sprintf("custom_%d", i),
			Description: fmt.Sprintf("Tool %d for OpenCode.", i),
		}
	}
	manyRes := engine.Preview(many)
	if !manyRes.Refused || len(manyRes.Matches) != 7 {
		t.Fatalf("many refused=%v matches=%d, want 7", manyRes.Refused, len(manyRes.Matches))
	}
	if strings.Count(manyRes.RefusalMsg, ">>OpenCode<<") != maxRefusalEntries || !strings.HasSuffix(manyRes.RefusalMsg, "\n\nand 2 more") {
		t.Errorf("truncated RefusalMsg =\n%s", manyRes.RefusalMsg)
	}

	// 6. foldText parity with foldWithSpans and UTF-8 byte-length-changing case folding.
	for _, sample := range []string{
		"",
		"   \t\n\u00a0  ",
		"  OpenCode\t\n  v2  ",
		"İstanbul \u023a OpenCode \u3000 末尾",
	} {
		if got, want := foldText(sample), foldWithSpans(sample).text; got != want {
			t.Errorf("foldText(%q) = %q, foldWithSpans = %q", sample, got, want)
		}
	}
	utf8Res := engine.Preview([]conv.ToolSpec{{
		Name:        "sandbox_bash",
		Description: "İstanbul \u023a OpenCode\u3000done",
	}})
	if !utf8Res.Refused || len(utf8Res.Matches) != 1 || utf8Res.Matches[0].Excerpt != "İstanbul \u023a >>OpenCode<<\u3000done" {
		t.Errorf("utf8 byte-length-changing case fold = %+v", utf8Res.Matches)
	}
}
