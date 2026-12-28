package toolwrap

// DefaultSignatures are the Stage 2 fail-closed refusal rules evaluated on the
// post-wrap upstream tool definitions:
//  1. Verified paired tool-definition signatures for unsupported harnesses
//     (Amp, Augment Code, Cursor, Trae, Copilot/VS Code, Windsurf, Void,
//     CodeBuddy) with zero collisions across inspected negative controls.
//  2. Brand/harness-leak phrases & words that must never appear inside any
//     upstream tool name, description, or parameter description.
//  3. Verbatim boilerplate fallbacks for OpenCode, pi, and DeepSeek Harness so
//     unwrapped or newly added harness tools cannot slip through if Stage 1
//     is disabled or misses a variant.
var DefaultSignatures = []Signature{
	// --- Unsupported harnesses: verified paired tool-definition signatures ---
	{
		Name: "Amp",
		Clauses: []Clause{
			{Tool: "codebase_search_agent", Param: "query", Contains: "The search query describing to the agent what it should."},
			{Tool: "oracle", Param: "task", Contains: "The task or question you want the Oracle to help with."},
		},
	},
	{
		Name: "Augment Code",
		Clauses: []Clause{
			{Tool: "list-processes", Contains: "List all known terminals created with the launch-process tool"},
			{Tool: "update_tasks", Contains: "Update one or more tasks' properties (state, name, description)."},
		},
	},
	{
		Name: "Cursor",
		Clauses: []Clause{
			{Tool: "run_terminal_cmd", Param: "explanation", Contains: "One sentence explanation as to why this command needs to be run and how it contributes to the goal."},
			{Tool: "edit_file", Param: "instructions", Contains: "A single sentence instruction describing what you are going to do for the sketched edit."},
		},
	},
	{
		Name: "Trae",
		Clauses: []Clause{
			{Tool: "search_codebase", Contains: "This tool is Trae's context engine."},
			{Tool: "view_files", Contains: "View up to 3 files simultaneously in batch mode for faster information gathering."},
		},
	},
	{
		Name: "GitHub Copilot",
		Clauses: []Clause{
			{Tool: "get_vscode_api", Param: "query", Contains: "The query to search vscode documentation for. Should contain all relevant context."},
			{Tool: "create_new_workspace", Contains: "Get steps to help the user create any project in a VS Code workspace."},
		},
	},
	{
		Name: "Windsurf",
		Clauses: []Clause{
			{Tool: "check_deploy_status", Param: "WindsurfDeploymentId", Contains: "The Windsurf deployment ID for the deploy we want to check status for."},
			{Tool: "trajectory_search", Param: "ID", Contains: "The ID of the trajectory to search or retrieve: cascade ID for conversations, trajectory ID for user activities."},
		},
	},
	{
		Name: "Void",
		Clauses: []Clause{
			{Tool: "search_pathnames_only", Contains: "Returns all pathnames that match a given query (searches ONLY file names)."},
			{Tool: "search_for_files", Param: "search_in_folder", Contains: "ONLY fill this in if your previous search with the same query was truncated."},
		},
	},
	{
		Name: "CodeBuddy",
		Phrases: []string{
			"CodeBuddy",
		},
		Clauses: []Clause{
			{Tool: "Artifact", Contains: "Upload a local HTML or Markdown file and publish it as an artifact:"},
			{Tool: "ArtifactControl", Contains: "Unpublish an artifact created by the Artifact tool:"},
		},
	},

	// --- Brand-leak & unwrapped boilerplate guards ---------------------------
	{
		Name: "OpenCode",
		Phrases: []string{
			"opencode_",
			"opencode.",
			"OPENCODE_SESSION_ID",
			"used by opencode",
			"anomalyco/opencode",
		},
		Words: []string{
			"opencode",
		},
		Clauses: []Clause{
			{Tool: "glob", Contains: "Fast file pattern matching tool that works with any codebase size"},
			{Tool: "grep", Contains: "Fast content search tool that works with any codebase size"},
		},
	},
	{
		Name: "OpenCode (Code Mode)",
		Clauses: []Clause{
			{Tool: "execute", Contains: "confined Code Mode runtime"},
		},
	},
	{
		Name: "OpenCode (Orchestration)",
		Clauses: []Clause{
			{Tool: "execute", Contains: "Run a confined orchestration script with access to connected MCP tools."},
		},
	},
	{
		Name: "pi",
		Phrases: []string{
			"pi-coding-agent",
		},
		Clauses: []Clause{
			{Tool: "edit", Contains: "Every edits[].oldText must match a unique, non-overlapping region of the original file."},
		},
	},
	{
		Name: "DeepSeek Harness",
		Phrases: []string{
			"$DSH_",
			"$env:DSH_",
			"Unmet DSH version",
			"exact DSH version",
			"cordis.yml",
			"DeepSeek Harness",
		},
		Clauses: []Clause{
			{Tool: "bash", Contains: "Execute a bash command (`bash -c`) and return its stdout/stderr."},
			{Tool: "read", Contains: "Read a UTF-8 text file and return line-numbered content."},
		},
	},
	{
		Name: "DeepSeek Harness (Workflow)",
		Clauses: []Clause{
			{Tool: "workflow", Contains: "Run a JavaScript workflow script that orchestrates subagents at scale."},
		},
	},
	{
		Name: "DeepSeek Harness (REPL)",
		Clauses: []Clause{
			{Tool: "run_code", Contains: "Execute a TypeScript program against the available tools."},
		},
	},
	{
		Name: "Claude Code",
		Phrases: []string{
			"Claude Code",
			"Anthropic's official CLI",
		},
	},
	{
		Name: "Codex",
		Phrases: []string{
			"Codex CLI",
			"Searches over apps/connectors tool metadata with BM25",
		},
	},
	{
		Name: "Cline / Roo / Kilo",
		Phrases: []string{
			"Kilo Code",
			"Roo Code",
		},
	},
}
