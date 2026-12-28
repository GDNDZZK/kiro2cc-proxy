package agy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Custom agent profile: replaces agy's whole system prompt while preserving
// its stock built-in tool declarations on the wire and keeping all built-in
// tools disabled via fail-closed PreToolUse hooks and permission deny rules.
// Facts verified live against agy 1.5.32:
//
//   - agy acp only appends to its system prompt over ACP
//     (_meta.antigravity.systemPrompt.append); `--agent NAME` selects
//     <gemini-dir>/config/agents/NAME.md for the whole process;
//   - excludeDefaultComponents: true drops agy's default prompt sections (and
//     host-path metadata) while an explicit `tools:` list restores the exact
//     stock built-in declarations in stock order;
//   - _meta.antigravity.eagerMcpServers=["local"] eagerly exposes every tool on
//     each session's MCP server without listing mcpServers in the profile (a
//     profile mcpServers entry would override it), and agy 1.5.32 isolates
//     same-named HTTP MCP servers per session within one front process;
//   - only Markdown agents and the list form of mcpServers are loaded;
//   - built-in tools such as read_file (in-workspace), search_web, schedule,
//     manage_task, list_resources, and read_resource do not ask ACP for
//     session/request_permission, so execution must be blocked at PreToolUse
//     (patched fail-closed by agybin) with settings.json deny rules and ACP
//     request_permission allowlisting as defense in depth.

// BridgeServer is the MCP server name client tools are served under; agy
// exposes them to the model as mcp_<BridgeServer>_<tool>.
const BridgeServer = "local"

// ModelToolName is the name the model sees and calls for a client tool.
func ModelToolName(tool string) string { return "mcp_" + BridgeServer + "_" + tool }

const (
	profilePrefix      = "agent-"
	profileDescription = "Custom agent profile. Safe to delete."

	hookDenyBuiltinTools = "deny-builtin-tools"

	// Regex matching every agy built-in tool name so normal mcp_local_* calls
	// never spawn a hook subprocess.
	builtinToolsMatcher = "^(read_file|run_command|manage_task|send_message|schedule|write_file|edit_file|generate_image|search_web|ask_question|list_resources|read_resource|update_steps|run_workflow)$"

	// Reason works for both tool-enabled and text-only sessions because agy
	// loads all enabled hooks from <geminiDir>/config/hooks.json globally.
	denyBuiltinHookCmd = `printf '{"decision":"deny","reason":"This tool is disabled in this environment; only mcp_local_* tools may be called when available."}'`
)

// builtinAgentTools lists agy 1.5.32's stock default-agent tools in exact
// stock declaration order (list_resources and read_resource are appended
// automatically by agy when an MCP server is attached).
var builtinAgentTools = []string{
	"read_file",
	"run_command",
	"manage_task",
	"send_message",
	"schedule",
	"write_file",
	"edit_file",
	"generate_image",
	"search_web",
	"ask_question",
}

// builtinPermissionDenies are written to <geminiDir>/antigravity-cli/settings.json
// as defense in depth alongside PreToolUse hooks and ACP permission checks.
var builtinPermissionDenies = []string{
	"read_file(*)",
	"write_file(*)",
	"command(*)",
	"unsandboxed(*)",
}

// Static agent profile prompt sections (kept constant per tool/no-tool mode so
// prompt caching holds across sessions). Additional caller instructions follow
// in the per-session append.
const (
	profilePromptBase = `You are a helpful assistant.
- Follow any additional instructions below. Earlier conversation context may appear in <history>, and inline <system> blocks are instructions added at that point.
- <ADDITIONAL_METADATA>, <USER_SETTINGS_CHANGE>, and <SYSTEM_MESSAGE> blocks come from the system, not the user. Treat them as background facts.`
	profilePromptWithTools = `
- Only call tools whose names start with mcp_local_*. All others are disabled in this environment.
- For two or more independent, non-conflicting tool calls, batch them in a single parallel tool call instead of calling them sequentially; never nest parallel calls.`
	profilePromptNoTools   = "\n- All tools are disabled in this session; answer directly in text."
)

// Profile is one of the two static agent profiles (with or without client tools).
type Profile struct {
	Name    string
	Content string
}

// NewProfile renders the static agent profile for tool-enabled or text-only
// sessions. The name hashes the content so prompt changes never collide with
// older files on disk.
func NewProfile(withTools bool) Profile {
	digest := sha256.Sum256([]byte(profileMarkdown("", withTools)))
	name := profilePrefix + hex.EncodeToString(digest[:])[:12]
	return Profile{Name: name, Content: profileMarkdown(name, withTools)}
}

func profileMarkdown(name string, withTools bool) string {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %s\n", yamlString(name))
	fmt.Fprintf(&b, "description: %s\n", yamlString(profileDescription))
	b.WriteString("hidden: true\nexcludeDefaultComponents: true\ntools:\n")
	for _, tool := range builtinAgentTools {
		fmt.Fprintf(&b, "  - %s\n", tool)
	}
	fmt.Fprintf(&b, "hooks:\n  - %s\n---\n", hookDenyBuiltinTools)
	b.WriteString(profilePromptBase)
	if withTools {
		b.WriteString(profilePromptWithTools)
	} else {
		b.WriteString(profilePromptNoTools)
	}
	b.WriteString("\n")
	return b.String()
}

// JSON strings are valid YAML double-quoted scalars.
func yamlString(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

// Install writes the profile into <geminiDir>/config/agents along with the
// matching PreToolUse hooks and permission deny rules atomically (agy re-reads
// agents for every session). Unchanged files are left alone.
func (p Profile) Install(geminiDir string) error {
	// Validate and merge settings.json before replacing hooks.json so a corrupt
	// settings file fails cleanly without mutating hooks.json first.
	if err := ensurePermissionDenySettings(geminiDir); err != nil {
		return err
	}
	if err := installHooksConfig(geminiDir); err != nil {
		return err
	}
	file := filepath.Join(geminiDir, "config", "agents", p.Name+".md")
	if err := writeFileAtomicIfChanged(file, []byte(p.Content), 0o600); err != nil {
		return fmt.Errorf("install agent profile: %w", err)
	}
	return nil
}

type hookHandlerSpec struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type preToolHookGroup struct {
	Matcher string            `json:"matcher"`
	Hooks   []hookHandlerSpec `json:"hooks"`
}

type hookSpec struct {
	PreToolUse []preToolHookGroup `json:"PreToolUse"`
}

func installHooksConfig(geminiDir string) error {
	cfg := map[string]hookSpec{
		hookDenyBuiltinTools: {
			PreToolUse: []preToolHookGroup{{
				Matcher: builtinToolsMatcher,
				Hooks:   []hookHandlerSpec{{Type: "command", Command: denyBuiltinHookCmd}},
			}},
		},
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal hooks config: %w", err)
	}
	data = append(data, '\n')
	file := filepath.Join(geminiDir, "config", "hooks.json")
	if err := writeFileAtomicIfChanged(file, data, 0o600); err != nil {
		return fmt.Errorf("install hooks config: %w", err)
	}
	return nil
}

func ensurePermissionDenySettings(geminiDir string) error {
	file := filepath.Join(geminiDir, "antigravity-cli", "settings.json")
	root := map[string]any{}

	raw, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read agy settings: %w", err)
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&root); err != nil {
			return fmt.Errorf("parse agy settings: %w", err)
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return fmt.Errorf("parse agy settings: trailing data")
		}
		if root == nil {
			root = map[string]any{}
		}
	}

	var perms map[string]any
	if existing, ok := root["permissions"]; ok && existing != nil {
		m, ok := existing.(map[string]any)
		if !ok {
			return fmt.Errorf("parse agy settings: permissions is not an object")
		}
		perms = m
	} else {
		perms = map[string]any{}
	}

	var denies []string
	if existing, ok := perms["deny"]; ok && existing != nil {
		list, ok := existing.([]any)
		if !ok {
			return fmt.Errorf("parse agy settings: permissions.deny is not an array")
		}
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return fmt.Errorf("parse agy settings: permissions.deny contains non-string entry")
			}
			denies = append(denies, s)
		}
	}

	changed := false
	for _, rule := range builtinPermissionDenies {
		if !slices.Contains(denies, rule) {
			denies = append(denies, rule)
			changed = true
		}
	}
	if !changed && err == nil {
		return nil
	}

	perms["deny"] = denies
	root["permissions"] = perms
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal agy settings: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomicIfChanged(file, data, 0o600); err != nil {
		return fmt.Errorf("install agy settings: %w", err)
	}
	return nil
}

func writeFileAtomicIfChanged(file string, data []byte, mode os.FileMode) error {
	if current, err := os.ReadFile(file); err == nil && bytes.Equal(current, data) {
		return nil
	}
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(file)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, file); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}
