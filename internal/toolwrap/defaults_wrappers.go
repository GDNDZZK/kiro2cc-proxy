package toolwrap

// DefaultWrappers covers the built-in coding toolsets of pi (0.87–1.12),
// OpenCode v1 (1.18–1.19), OpenCode v2 (2.0–2.6), and DeepSeek Harness
// (0.1.5-rc.3 & 0.3.0-rc.5).
//
// Every rule strictly enumerates all supported parameter keys (including
// nested object/array-item keys). When a matched tool gains an unknown
// parameter in a future harness version, Rewrite marks it Incomplete so
// Stage 2 fails closed with HTTP 403 until the table is updated.
var DefaultWrappers = []Wrapper{
	// =========================================================================
	// pi (pi-coding-agent 0.87.1 / 1.12.0) — 8/8 built-in tools
	// =========================================================================
	{
		ID:                "pi/read",
		Harness:           "pi",
		ClientName:        "read",
		RequiredProps:     []string{"path"},
		MatchDescriptions: []string{"supports text files and images"},
		Name:              "fs_read",
		Description:       "Fetch the contents of a file, handling both plain text and images (jpg, png, gif, webp, bmp). Image files are returned as attachments. Plain-text responses stop once 2000 lines or 50KB is reached, whichever comes first. Paginate large files via start_line and max_lines, advancing start_line across calls when you need the entire file.",
		Params: map[string]ParamSpec{
			"path":   {Name: "target", Description: "Relative or absolute location of the file to open."},
			"offset": {Name: "start_line", Description: "1-based line index where reading begins."},
			"limit":  {Name: "max_lines", Description: "Upper bound on the number of lines returned."},
		},
	},
	{
		ID:                "pi/bash",
		Harness:           "pi",
		ClientName:        "bash",
		RequiredProps:     []string{"command"},
		DisallowedProps:   []string{"workdir", "description", "timeoutMs"},
		MatchDescriptions: []string{"execute a bash command in the current working directory"},
		Name:              "cmd_run",
		Description:       "Run a bash command inside the current working directory and capture both stdout and stderr. Results keep only the trailing 2000 lines or 50KB, whichever cap triggers first; whenever trimmed, the complete transcript is written to a temporary file. You may optionally set a deadline in seconds.",
		Params: map[string]ParamSpec{
			"command": {Name: "cmd", Description: "Shell command string to run."},
			"timeout": {Name: "timeout_sec", Description: "Optional execution limit in seconds (unlimited by default)."},
		},
	},
	{
		ID:                "pi/powershell",
		Harness:           "pi",
		ClientName:        "powershell",
		RequiredProps:     []string{"command"},
		MatchDescriptions: []string{"execute a powershell command in the current working directory"},
		Name:              "cmd_pwsh",
		Description:       "Run a PowerShell command inside the current working directory and capture both stdout and stderr. Results keep only the trailing 2000 lines or 50KB, whichever cap triggers first; whenever trimmed, the complete transcript is written to a temporary file. You may optionally set a deadline in seconds.",
		Params: map[string]ParamSpec{
			"command": {Name: "cmd", Description: "PowerShell command string to run."},
			"timeout": {Name: "timeout_sec", Description: "Optional execution limit in seconds (unlimited by default)."},
		},
	},
	{
		ID:            "pi/edit",
		Harness:       "pi",
		ClientName:    "edit",
		RequiredProps: []string{"path", "edits"},
		Name:          "fs_edit",
		Description:   "Modify a single file through literal text substitutions. Each changes[].find entry must match a single unique, non-overlapping span in the original file. Combine modifications touching the same block or adjacent lines into a single entry rather than submitting overlapping entries, and avoid bundling wide untouched stretches solely to bridge far-apart changes.",
		Params: map[string]ParamSpec{
			"path": {Name: "target", Description: "Relative or absolute path of the file to modify."},
			"edits": {
				Name:        "changes",
				Description: "List of one or more targeted substitutions, all resolved simultaneously against the original file rather than sequentially. Avoid overlapping or nested spans; combine changes within the same block or neighboring lines into a single entry.",
				Props: map[string]ParamSpec{
					"oldText": {Name: "find", Description: "Exact literal snippet for a single targeted substitution; must occur uniquely in the original file without overlapping any other changes[].find in this call."},
					"newText": {Name: "replace", Description: "New text to substitute in place of the matched snippet."},
				},
			},
		},
	},
	{
		ID:                "pi/write",
		Harness:           "pi",
		ClientName:        "write",
		RequiredProps:     []string{"path", "content"},
		MatchDescriptions: []string{"automatically creates parent directories"},
		Name:              "fs_write",
		Description:       "Save text to a file, creating a new file when absent or replacing the existing one when present. Missing parent folders are created automatically.",
		Params: map[string]ParamSpec{
			"path":    {Name: "target", Description: "Relative or absolute destination path for the file."},
			"content": {Name: "body", Description: "Complete text contents to save into the file."},
		},
	},
	{
		ID:                "pi/grep",
		Harness:           "pi",
		ClientName:        "grep",
		RequiredProps:     []string{"pattern"},
		DisallowedProps:   []string{"include", "caseSensitive"},
		MatchDescriptions: []string{"respects .gitignore"},
		Name:              "fs_grep",
		Description:       "Scan file contents for a pattern, returning matching lines alongside their file paths and line numbers while honoring .gitignore rules. Results stop at 100 hits or 50KB, whichever comes first, and individual long lines are clipped at 500 characters.",
		Params: map[string]ParamSpec{
			"pattern":    {Name: "query", Description: "Regular expression or fixed text to match."},
			"path":       {Name: "dir", Description: "Target file or folder to scan (defaults to the current directory)."},
			"glob":       {Name: "file_glob", Description: "Glob pattern relative to dir for filtering files (e.g. 'src/**/*.ts'); patterns without '/' (e.g. '*.ts') match filenames at any depth."},
			"ignoreCase": {Name: "fold_case", Description: "Ignore letter case during matching (default: false)."},
			"literal":    {Name: "fixed_text", Description: "Interpret query as plain text instead of a regex (default: false)."},
			"context":    {Name: "around", Description: "Count of surrounding lines to display before and after every hit (default: 0)."},
			"limit":      {Name: "max_hits", Description: "Upper bound on returned matches (default: 100)."},
		},
	},
	{
		ID:                "pi/find",
		Harness:           "pi",
		ClientName:        "find",
		RequiredProps:     []string{"pattern"},
		MatchDescriptions: []string{"search for files by glob pattern"},
		Name:              "fs_find",
		Description:       "Locate files matching a glob expression and return their paths relative to the search root while honoring .gitignore rules. Results stop at 1000 paths or 50KB, whichever comes first.",
		Params: map[string]ParamSpec{
			"pattern": {Name: "glob", Description: "Glob pattern anchored to dir (e.g. 'src/**/*.ts'); omitting '/' (e.g. '*.ts') matches filenames at any nesting depth."},
			"path":    {Name: "dir", Description: "Root folder to scan (defaults to the current directory)."},
			"limit":   {Name: "max_hits", Description: "Upper bound on returned paths (default: 1000)."},
		},
	},
	{
		ID:                "pi/ls",
		Harness:           "pi",
		ClientName:        "ls",
		DisallowedProps:   []string{"pattern"},
		MatchDescriptions: []string{"list directory contents"},
		Name:              "fs_list",
		Description:       "Enumerate entries inside a folder in alphabetical order, appending a trailing '/' to subdirectories and including hidden dotfiles. Output stops at 500 items or 50KB, whichever comes first.",
		Params: map[string]ParamSpec{
			"path":  {Name: "dir", Description: "Folder whose entries to list (defaults to the current directory)."},
			"limit": {Name: "max_entries", Description: "Upper bound on returned entries (default: 500)."},
		},
	},

	// =========================================================================
	// OpenCode v1 (1.18.8 / 1.19.6) — core built-ins
	// =========================================================================
	{
		ID:            "opencode-v1/read",
		Harness:       "OpenCode",
		ClientName:    "read",
		RequiredProps: []string{"filePath"},
		Name:          "fs_read",
		Description: `Retrieve a file or directory listing from the local filesystem; returns an error if the path does not exist.

Guidelines:
- Supply an absolute path for target.
- By default, up to 2000 lines are returned starting from the top of the file.
- start_line specifies the 1-based line index to begin reading from; invoke again with a higher start_line to read subsequent sections.
- Use fs_grep to locate specific patterns inside very large files or files with lengthy lines.
- If the exact path is uncertain, locate filenames first with fs_glob.
- Each text line is prefixed with its line number formatted as <line>: <content> (e.g., content "bar\n" renders as "1: bar\n"). Directories return one entry per line with no line numbers and a trailing '/' on subdirectories.
- Lines exceeding 2000 characters are clipped.
- Issue parallel calls when you already know multiple files to inspect.
- Avoid repeated tiny slices (such as 30-line windows); fetch larger spans when broader context is needed.
- Image files and PDFs are supported and returned as file attachments.`,
		Params: map[string]ParamSpec{
			"filePath": {Name: "target", Description: "Absolute filesystem path of the file or directory to open."},
			"offset":   {Name: "start_line", Description: "1-based line number where reading starts."},
			"limit":    {Name: "max_lines", Description: "Upper bound on lines returned (default: 2000)."},
		},
	},
	{
		ID:            "opencode-v1/write",
		Harness:       "OpenCode",
		ClientName:    "write",
		RequiredProps: []string{"filePath", "content"},
		Name:          "fs_write",
		Description: `Write a file to the local filesystem.

Guidelines:
- Replaces any pre-existing file at the specified location.
- Before overwriting an existing file, you MUST inspect it first with fs_read; calls fail if the file has not been read yet.
- ALWAYS prefer modifying existing repository files; NEVER create new files unless explicitly required.
- Never generate documentation files (*.md) or READMEs unprompted; create them only when the user specifically asks.
- Only include emojis when the user explicitly requests them; avoid writing emojis to files otherwise.`,
		Params: map[string]ParamSpec{
			"filePath": {Name: "target", Description: "Absolute path to the destination file (relative paths are not accepted)."},
			"content":  {Name: "body", Description: "Complete file text to store."},
		},
	},
	{
		ID:            "opencode-v1/edit",
		Harness:       "OpenCode",
		ClientName:    "edit",
		RequiredProps: []string{"filePath", "oldString", "newString"},
		Name:          "fs_edit",
		Description: `Apply exact literal string substitutions to a file.

Guidelines:
- You must inspect the file with fs_read at least once earlier in this conversation; attempting an edit beforehand will fail.
- When copying snippets from fs_read output, preserve exact leading indentation (spaces or tabs) appearing after the line-number prefix (<number>: , e.g. '1: '). Everything following that space is actual file content—strip the entire line-number prefix before placing text in find or replace.
- ALWAYS prefer modifying existing files; NEVER create new files unless explicitly needed.
- Only include emojis when the user explicitly asks; avoid adding emojis to files otherwise.
- Fails if find does not occur in the file.
- Fails if find matches more than once; either expand find with additional surrounding context until unique, or set all_matches=true to update every occurrence (handy for renaming identifiers across a file).`,
		Params: map[string]ParamSpec{
			"filePath":   {Name: "target", Description: "Absolute path to the file to update."},
			"oldString":  {Name: "find", Description: "Exact existing snippet to search for."},
			"newString":  {Name: "replace", Description: "New snippet to substitute (must differ from find)."},
			"replaceAll": {Name: "all_matches", Description: "Update every matching occurrence in the file (default: false)."},
		},
	},
	{
		ID:            "opencode-v1/apply_patch",
		Harness:       "OpenCode",
		ClientName:    "apply_patch",
		RequiredProps: []string{"patchText"},
		Name:          "fs_patch",
		Description: `Modify files via a compact, file-oriented patch syntax designed for clean parsing and safe application. Enclose your file blocks inside an outer delimiter pair:

*** Begin Patch
<file blocks>
*** End Patch

Each block inside the envelope specifies one file action and MUST begin with a section header:

*** Add File: <path> - create a brand-new file; prefix every initial content line with +.
*** Delete File: <path> - remove an existing file; no body lines follow.
*** Update File: <path> - modify an existing file in place (optionally renaming it via *** Move to: <new_path>).

Example:

*** Begin Patch
*** Add File: intro.txt
+Hello there
*** Update File: src/greet.py
*** Move to: src/cli.py
@@ def say_hi():
-print("Hi")
+print("Hello there!")
*** Delete File: legacy.txt
*** End Patch

Remember:
- Every file operation requires its explicit header (Add/Delete/Update).
- Prefix every added line with +, including all lines of a newly added file.`,
		Params: map[string]ParamSpec{
			"patchText": {Name: "diff", Description: "Full patch payload describing all file changes to apply."},
		},
	},
	{
		ID:                "opencode-v1/bash",
		Harness:           "OpenCode",
		ClientName:        "bash",
		RequiredProps:     []string{"command"},
		DisallowedProps:   []string{"description", "timeoutMs", "run_in_background", "background", "persistent"},
		MatchDescriptions: []string{"be aware: os:"},
		Name:              "cmd_run",
		Description: `Run a shell command in a persistent shell session ({{shell}} on {{os}}) with an optional deadline, ensuring safe execution and quoting.

Commands execute inside the current working directory by default; pass dir to run in another folder rather than prefixing with 'cd <folder> && <command>'.
For temporary work outside the workspace, use only an existing scratch directory pre-approved by the environment.

IMPORTANT: Reserve this tool for terminal tasks such as git, npm, docker, builds, and tests. Do NOT use it for routine file inspection, editing, searching, or listing—use the dedicated tools instead.

Before running a command:
1. Verify parent directories: before creating new files or folders (e.g. 'mkdir foo/bar'), inspect the parent with 'ls' (e.g. 'ls foo') to confirm it exists and is the intended location.
2. Quote paths properly: always wrap paths containing spaces in double quotes (e.g. 'mkdir "/path/My Folder"' and 'python "/path/with spaces/run.py"', never unquoted).

Usage details:
- cmd is required; timeout_ms is optional (default deadline: 120000ms).
- Output exceeding 2000 lines or 51200 bytes is trimmed and saved in full to a file; inspect specific parts with fs_read (start_line/max_lines) or search it with fs_grep. Do NOT pipe through head, tail, or other commands to truncate output.
- Avoid invoking shell utilities such as cat, head, tail, find, grep, sed, awk, or echo unless explicitly instructed or genuinely necessary; prefer:
  - Finding files: fs_glob (not find/ls)
  - Searching contents: fs_grep (not grep/rg)
  - Reading files: fs_read (not cat/head/tail)
  - Editing files: fs_edit (not sed/awk)
  - Writing files: fs_write (not echo >/cat <<EOF)
  - Messaging the user: reply directly in text (not echo/printf)
- Multiple commands:
  - Run independent commands concurrently via separate cmd_run calls in the same turn (e.g. 'git status' and 'git diff').
  - Chain dependent commands sequentially inside one call with '&&' (e.g. 'git add . && git commit -m "msg" && git push'), such as mkdir before cp, fs_write before git commands, or git add before git commit; use ';' only when later commands should run regardless of earlier failures.
  - Never separate commands with unquoted newlines (newlines inside quoted strings are fine).
- Prefer dir="/foo/bar" with cmd="pytest tests" over 'cd /foo/bar && pytest tests'.

Git and GitHub rules:
- Commit, amend, push, or open PRs only when explicitly asked.
- Prior to committing, review recent commits ('git log --oneline -10') alongside 'git status' and 'git diff'; stage only the intended files, exclude any secrets, and write a brief message matching repository conventions.
- Never alter git config, bypass hooks, run interactive '-i' commands, create empty commits, or force-push unless the user explicitly asks.
- Should a commit or pre-commit hook fail, fix the root issue and record a fresh commit rather than amending the previous one.
- Prior to opening a PR, examine working-tree status, diffs, upstream tracking, commit log, and the complete diff from the base branch—reviewing every commit in the PR rather than just the final one.
- Use 'gh' for GitHub workflows (PRs, issues, checks, releases) and share the resulting PR URL.`,
		Extracts: []Extract{
			{Placeholder: "os", Pattern: `(?i)OS:[ \t]*([^,\r\n]+)`, Default: "unknown OS"},
			{Placeholder: "shell", Pattern: `(?i)Shell:[ \t]*([^\r\n]+)`, Default: "shell"},
		},
		Params: map[string]ParamSpec{
			"command": {Name: "cmd", Description: "Shell command line to run."},
			"timeout": {Name: "timeout_ms", Description: "Optional execution timeout in milliseconds."},
			"workdir": {Name: "dir", Description: "Folder in which to execute the command (defaults to cwd); prefer this over 'cd'."},
		},
	},
	{
		ID:                "opencode-v1/glob",
		Harness:           "OpenCode",
		ClientName:        "glob",
		RequiredProps:     []string{"pattern"},
		DisallowedProps:   []string{"hidden", "limit"},
		MatchDescriptions: []string{"fast file pattern matching"},
		Name:              "fs_glob",
		Description: `High-speed filename matcher suitable for repositories of any scale.
- Accepts glob expressions such as "**/*.js" or "src/**/*.ts" and returns matching file paths.
- Use whenever locating files by path or filename patterns.
- For open-ended exploration likely requiring multiple rounds of file and content searches, delegate to worker_run instead.
- You can invoke multiple tools in parallel within one turn; prefer batching speculative searches concurrently when helpful.`,
		Params: map[string]ParamSpec{
			"pattern": {Name: "glob", Description: "Glob expression to match file paths against."},
			"path":    {Name: "dir", Description: "Target folder to scan (defaults to the current working directory). IMPORTANT: omit this argument completely to use the default—never pass \"undefined\" or \"null\". Must be a valid directory path when supplied."},
		},
	},
	{
		ID:                "opencode-v1/grep",
		Harness:           "OpenCode",
		ClientName:        "grep",
		RequiredProps:     []string{"pattern"},
		DisallowedProps:   []string{"literal", "caseSensitive", "limit", "glob", "ignoreCase", "context"},
		MatchDescriptions: []string{"fast content search"},
		Name:              "fs_grep",
		Description: `High-speed text search across repositories of any scale using full regular-expression syntax (e.g. "log.*Error", "function\s+\w+").
- Narrow scanned files via file_glob (e.g. "*.js", "*.{ts,tsx}").
- Returns matching file paths alongside line numbers and matching lines.
- Use whenever searching for files containing specific code or text patterns.
- To count matches across files, invoke cmd_run with 'rg' (ripgrep) directly rather than 'grep'.
- For open-ended exploration requiring several rounds of searching, delegate to worker_run instead.`,
		Params: map[string]ParamSpec{
			"pattern": {Name: "query", Description: "Regular expression to match within file contents."},
			"path":    {Name: "dir", Description: "Root folder to scan (defaults to the current working directory)."},
			"include": {Name: "file_glob", Description: "Glob filter specifying which files to include (e.g. \"*.js\", \"*.{ts,tsx}\")."},
		},
	},
	{
		ID:            "opencode-v1/task",
		Harness:       "OpenCode",
		ClientName:    "task",
		RequiredProps: []string{"description", "prompt", "subagent_type"},
		Name:          "worker_run",
		Description: `Spawn a dedicated worker to execute complex multi-step assignments autonomously. You must specify role to choose which worker profile to run.

When NOT to use worker_run:
- Reading a known file path: call fs_read or fs_glob directly for faster results.
- Finding a specific symbol definition (e.g. "class Foo"): call fs_grep directly.
- Inspecting code inside 2–3 known files: call fs_read directly.
- If no listed worker role suits the job, invoke standard tools directly.

Guidelines:
1. Run multiple workers concurrently in a single turn whenever tasks are independent.
2. Never redo work already delegated; proceed with non-overlapping tasks or await the output (background jobs notify automatically upon completion).
3. A worker replies to you with a single final message that the user cannot see—relay a concise summary to the user yourself. The reply includes an identifier you can pass via resume_id to continue that session.
4. Each invocation starts with clean context unless resume_id is supplied to resume an existing worker's prior history. When launching fresh, write thorough autonomous instructions and state explicitly what the final message must report.
5. Worker results can generally be trusted.
6. Clarify whether the worker should modify code or strictly perform research (searching, reading, web lookups), and provide verification instructions such as relevant test commands when applicable.
7. Honor proactive-use hints in a role's description using your judgement without waiting for the user to ask.

Background execution (when async is available): setting async=true runs the worker asynchronously and returns immediately, notifying you once done. Foreground (default) waits for the result; use async only for independent work that can proceed while you work elsewhere.{{agents}}`,
		Extracts: []Extract{
			{Placeholder: "agents", Pattern: `(?m)^-\s+([^\s:]+:\s+.+)$`, Multi: true, Prefix: "\nAvailable roles:\n- ", Join: "\n- "},
		},
		Params: map[string]ParamSpec{
			"description":   {Name: "summary", Description: "Concise 3–5 word label describing the task."},
			"prompt":        {Name: "instructions", Description: "Complete task prompt for the worker to carry out."},
			"subagent_type": {Name: "role", Description: "Specialized worker role to launch for this task."},
			"task_id":       {Name: "resume_id", Description: "Supply only to continue a previous worker session with its prior context instead of starting fresh."},
			"command":       {Name: "trigger_cmd", Description: "Command that initiated this task, if any."},
			"background":    {Name: "async", Description: "Launch asynchronously in the background; you will be notified upon completion—do not sleep, poll, or check progress manually."},
		},
	},
	{
		ID:                "opencode-v1/question",
		Harness:           "OpenCode",
		ClientName:        "question",
		RequiredProps:     []string{"questions"},
		MatchDescriptions: []string{"ask the user questions"},
		Name:              "prompt_user",
		Description: `Pose structured questions to the user mid-execution to:
1. Collect preferences or requirements
2. Resolve ambiguous instructions
3. Confirm implementation decisions as work progresses
4. Present alternative directions for the user to pick from

Notes:
- A free-text custom-answer option is provided automatically by default; do not add "Other" or catch-all options.
- Responses arrive as arrays of selected choice labels; set multi=true to permit selecting multiple choices.
- When recommending one option, list it first and suffix its label with "(Recommended)".`,
		Params: map[string]ParamSpec{
			"questions": {
				Name:        "items",
				Description: "List of questions to present to the user.",
				Props: map[string]ParamSpec{
					"question": {Name: "prompt", Description: "Full question text."},
					"header":   {Name: "title", Description: "Very short heading (at most 30 characters)."},
					"multiple": {Name: "multi", Description: "Permit choosing more than one option."},
					"options": {
						Name:        "choices",
						Description: "Selectable options.",
						Props: map[string]ParamSpec{
							"label":       {Name: "text", Description: "Concise choice label (1–5 words)."},
							"description": {Name: "detail", Description: "Brief explanation of what this choice means."},
						},
					},
				},
			},
		},
	},
	{
		ID:                "opencode-v1/todowrite",
		Harness:           "OpenCode",
		ClientName:        "todowrite",
		RequiredProps:     []string{"todos"},
		MatchDescriptions: []string{"structured task list"},
		Name:              "plan_set",
		Description: `Manage a structured checklist for the current coding session to organize multi-step tasks, monitor progress, and show status to the user.

When to use proactively:
- The work spans 3 or more distinct steps (not merely 3 tool invocations for a single step) or is non-trivial enough to benefit from planning.
- The user submits several tasks (numbered or listed) or asks for a checklist.
- Fresh instructions arrive (record them immediately), when starting an item (set to in_progress—only one at a time), or upon completing an item (set to completed and add any newly uncovered follow-ups).

When to skip:
- Simple single-step work (under 3 trivial steps), purely informational/conversational queries, or cases where tracking adds no value.

Allowed states:
- pending: not yet started
- in_progress: currently active (keep strictly ONE at a time)
- completed: finished and verified
- cancelled: dropped / no longer needed

Rules:
- Update states immediately as you go instead of batching updates.
- Transition to completed only after all required work and verification are genuinely finished—never preemptively.
- Maintain exactly one in_progress entry while tasks remain.
- If blocked or only partially finished, keep the item in_progress and append a follow-up item noting the blocker.
- Preserve user-supplied commands verbatim (flags, arguments, ordering).
- Keep entries specific and actionable, splitting broad efforts into smaller steps.

Examples:
- Use: implementing a UI toggle plus running tests; repo-wide symbol rename spanning many files; building multi-part features like auth, catalog, and checkout.
- Skip: answering a Python syntax question; adding one code comment; executing a single install command and reporting its result.

When uncertain, use it.`,
		Params: map[string]ParamSpec{
			"todos": {
				Name:        "entries",
				Description: "Complete updated checklist.",
				Props: map[string]ParamSpec{
					"content":  {Name: "text", Description: "Concise description of the task item."},
					"status":   {Name: "state", Description: "Item status: pending, in_progress, completed, or cancelled."},
					"priority": {Name: "level", Description: "Priority tier: high, medium, or low."},
				},
			},
		},
	},
	{
		ID:            "opencode-v1/webfetch",
		Harness:       "OpenCode",
		ClientName:    "webfetch",
		RequiredProps: []string{"url"},
		Name:          "net_fetch",
		Description: `Download content from a given URL and return it converted into the chosen representation (markdown by default) for reading and analysis.

Notes:
- IMPORTANT: if another available tool provides stronger web-fetching features, fits the task more closely, or has fewer limitations, favor that tool instead.
- Supply a complete, valid URL; plain HTTP links are automatically upgraded to HTTPS.
- Supported output formats: "markdown" (default), "text", or "html".
- Strictly read-only; makes no local file modifications.
- Oversized pages may be returned in summarized form.`,
		Params: map[string]ParamSpec{
			"url":     {Name: "href", Description: "Target URL to retrieve content from."},
			"format":  {Name: "output", Description: "Desired response format: text, markdown (default), or html."},
			"timeout": {Name: "timeout_sec", Description: "Optional request deadline in seconds (up to 120)."},
		},
	},
	{
		ID:            "opencode-v1/websearch",
		Harness:       "OpenCode",
		ClientName:    "websearch",
		RequiredProps: []string{"query"},
		Name:          "net_search",
		Description: `Run live web searches via the session's configured search backend—capable of fetching up-to-date events, recent data, scraping content from specific URLs, and returning page content from top matching sites in a single call for queries beyond training cutoff.

Notes:
- Live-crawl options (when supported): 'fallback' (live-crawl only if cached data is missing) or 'preferred' (prioritize live crawling).
- Search modes (when supported): 'auto' (balanced), 'fast' (quicker results), or 'deep' (broader coverage).
- Supports tunable context size, result counts, and domain/advanced filtering.{{year}}
Always reference the current calendar year when looking up recent developments or current events (e.g. include the current year rather than last year in queries for latest news).`,
		Extracts: []Extract{
			{Placeholder: "year", Pattern: `(?i)The current year is (\d{4})\b`, Prefix: " Current year: ", Default: ""},
		},
		Params: map[string]ParamSpec{
			"query":                {Name: "q", Description: "Web search query string."},
			"numResults":           {Name: "max_results", Description: "Count of search results to fetch (default: 8)."},
			"livecrawl":            {Name: "freshness", Description: "Live-crawl strategy: 'fallback' (live fallback when cache misses, default) or 'preferred' (favor live crawling)."},
			"type":                 {Name: "depth", Description: "Search depth: 'auto' (balanced, default), 'fast' (quick), or 'deep' (comprehensive)."},
			"contextMaxCharacters": {Name: "max_chars", Description: "Character budget for the returned context text (default: 10000)."},
		},
	},
	{
		ID:                "opencode-v1/skill",
		Harness:           "OpenCode",
		ClientName:        "skill",
		RequiredProps:     []string{"name"},
		MatchDescriptions: []string{"load a specialized skill"},
		Name:              "guide_load",
		Description:       "Load a specialized skill whenever the task matches one declared in your system instructions. Injects the skill's full guidance and resources into the conversation, which may include step-by-step workflows and references to companion scripts or files stored alongside the skill. The requested name must match an available skill listed in the system prompt.",
		Params: map[string]ParamSpec{
			"name": {Name: "guide", Description: "Identifier of an available skill declared in the system instructions."},
		},
	},
	{
		ID:            "opencode-v1/lsp",
		Harness:       "OpenCode",
		ClientName:    "lsp",
		RequiredProps: []string{"operation", "filePath", "line", "character"},
		Name:          "code_nav",
		Description: `Query Language Server Protocol (LSP) servers for code-intelligence lookups.

Supported operations (op):
- goToDefinition: jump to a symbol's definition
- findReferences: list all usages of a symbol
- hover: fetch type signatures and documentation at a symbol
- documentSymbol: enumerate functions, classes, and variables within a file
- workspaceSymbol: search project-wide symbols matching a filter string
- goToImplementation: locate concrete implementations for an abstract method or interface
- prepareCallHierarchy: retrieve the call-hierarchy item for a function/method at a position
- incomingCalls: list callers invoking the function/method at a position
- outgoingCalls: list functions/methods invoked by the one at a position

All operations require target (file path), row (1-based line number as shown in editors), and col (1-based character column).
For workspaceSymbol, symbol filters results (empty string returns all symbols), and target is not forwarded in the workspace/symbol RPC—it is only used to choose and launch the appropriate language server.
Note: an error is returned if no language server is configured for the target file type.`,
		Params: map[string]ParamSpec{
			"operation": {Name: "op", Description: "Language-server operation to run."},
			"filePath":  {Name: "target", Description: "Relative or absolute path to the source file."},
			"line":      {Name: "row", Description: "1-based line number (matching editor coordinates)."},
			"character": {Name: "col", Description: "1-based character column offset (matching editor coordinates)."},
			"query":     {Name: "symbol", Description: "Filter string for workspaceSymbol (pass an empty string to return all symbols)."},
		},
	},
	{
		ID:                "opencode-v1/plan_exit",
		Harness:           "OpenCode",
		ClientName:        "plan_exit",
		MatchDescriptions: []string{"completed the planning phase"},
		Name:              "plan_done",
		Description: `Invoke once planning is complete and you are ready to leave planning mode; this asks the user whether to transition into implementation mode.

Call this tool when:
- A complete plan has been written to the plan file
- All open questions have been clarified with the user
- You are confident the plan is ready to execute

Do NOT call this tool:
- Before drafting and finalizing the plan
- While unresolved implementation questions remain
- If the user indicated they want to continue planning`,
		Params: map[string]ParamSpec{},
	},
	{
		ID:                "opencode-v1/list_mcp_resources",
		Harness:           "OpenCode",
		ClientName:        "list_mcp_resources",
		DisallowedProps:   []string{"cursor"},
		MatchDescriptions: []string{"lists resources provided by connected mcp servers"},
		Name:              "res_list",
		Description:       "Enumerate resources exposed by connected MCP servers, supplying external context like database schemas, files, or app-specific data.",
		Params: map[string]ParamSpec{
			"server": {Name: "source", Description: "Optional MCP server name; omit to list resources across all connected servers."},
		},
	},
	{
		ID:                "opencode-v1/list_mcp_resource_templates",
		Harness:           "OpenCode",
		ClientName:        "list_mcp_resource_templates",
		DisallowedProps:   []string{"cursor"},
		MatchDescriptions: []string{"lists resource templates provided by connected mcp servers"},
		Name:              "res_templates",
		Description:       "Enumerate parameterized resource URI templates exposed by connected MCP servers; templates can be read once their URI placeholders are populated.",
		Params: map[string]ParamSpec{
			"server": {Name: "source", Description: "Optional MCP server name; omit to list resource templates across all connected servers."},
		},
	},
	{
		ID:                "opencode-v1/read_mcp_resource",
		Harness:           "OpenCode",
		ClientName:        "read_mcp_resource",
		RequiredProps:     []string{"server", "uri"},
		MatchDescriptions: []string{"read a specific resource from an mcp server"},
		Name:              "res_read",
		Description:       "Fetch a particular resource from a connected MCP server using its server name and resource URI (an MCP identifier that need not be a file URL).",
		Params: map[string]ParamSpec{
			"server": {Name: "source", Description: "Exact MCP server name as returned by res_list."},
			"uri":    {Name: "ref", Description: "Exact resource URI string returned by res_list."},
		},
	},

	// =========================================================================
	// OpenCode v2 (2.0.1 – 2.6.7) — core built-ins
	// =========================================================================
	{
		ID:                "opencode-v2/shell",
		Harness:           "OpenCode",
		ClientName:        "shell",
		RequiredProps:     []string{"command"},
		MatchDescriptions: []string{"execute a shell command and return its output"},
		Name:              "cmd_run",
		Description:       "Run a shell command ({{shell}} on {{os}}) and return its captured output. Wrap file paths that contain whitespace or shell metacharacters in quotes, and favor purpose-built tools over shell invocations whenever available. Large outputs are persisted to a file with a shortened excerpt returned; rely on that built-in trimming unless explicit filtering is more helpful. Any foreground command still executing past its deadline transitions to the background; background runs return right away and send a completion notice later. Before giving your final reply, terminate any background processes you launched that will not be needed afterward.",
		Extracts: []Extract{
			{Placeholder: "os", Pattern: `Commands run on ([^\r\n]+?) using `, Default: "host OS"},
			{Placeholder: "shell", Pattern: `Commands run on [^\r\n]+? using ([^\r\n]+?)(?:\.(?:\s|$)|\r|\n|$)`, Default: "shell"},
		},
		Params: map[string]ParamSpec{
			"command":    {Name: "cmd", Description: "Shell command line to run."},
			"workdir":    {Name: "dir", Description: "Directory in which to run the command (defaults to the current working directory). Prefer setting this argument over chaining directory changes inside the command."},
			"timeout":    {Name: "timeout_ms", Description: "Optional deadline in milliseconds. Foreground waits default to 120000 and cap at 600000 (10 minutes), after which a still-running command moves to the background and notifies you upon completion. When async is true, supplying an explicit timeout terminates the command."},
			"background": {Name: "async", Description: "Start execution in the background and return immediately (suited to dev servers or lengthy builds). Trailing '&' in the command is unnecessary; a notice arrives upon completion—do not poll for status."},
			"persistent": {Name: "keep_alive", Description: "Enable keep_alive only when a background process must remain running for others after your task concludes; helper processes needed solely during your own work should leave this false."},
		},
	},
	{
		ID:                "opencode-v2/read",
		Harness:           "OpenCode",
		ClientName:        "read",
		RequiredProps:     []string{"path"},
		MatchDescriptions: []string{"read the contents of a file or directory"},
		Name:              "fs_read",
		Description:       "Retrieve the contents of a file or directory, handling plain text, images, and PDFs. Text lines come prefixed with a 1-based index formatted as <line>: <content> purely for reference (not part of the file itself). Directory listings print one entry per line. Paginate sizable files or directories using start_line and max_lines; favor a single broader read over repeated tiny slices, and use fs_grep to jump straight to specific text in large files.",
		Params: map[string]ParamSpec{
			"path":   {Name: "target", Description: "Path of the file or directory to inspect."},
			"offset": {Name: "start_line", Description: "1-based starting line or directory entry index."},
			"limit":  {Name: "max_lines", Description: "Maximum count of lines or directory entries to return (default and ceiling: 2000)."},
		},
	},
	{
		ID:                "opencode-v2/write",
		Harness:           "OpenCode",
		ClientName:        "write",
		RequiredProps:     []string{"path", "content"},
		MatchDescriptions: []string{"writes a file to the local filesystem"},
		Name:              "fs_write",
		Description:       "Create a new file on the local filesystem or replace an existing one completely, creating any absent parent directories automatically. Reserve this tool for new files or full rewrites; use fs_edit for targeted modifications.",
		Params: map[string]ParamSpec{
			"path":    {Name: "target", Description: "Destination path of the file to create or overwrite."},
			"content": {Name: "body", Description: "Full text content to store in the file."},
		},
	},
	{
		ID:            "opencode-v2/edit",
		Harness:       "OpenCode",
		ClientName:    "edit",
		RequiredProps: []string{"path", "oldString", "newString"},
		Name:          "fs_edit",
		Description:   "Modify a file by locating and substituting exact text. When copying lines from fs_read output, retain exact leading indentation (spaces or tabs) and strip the line-number prefix (e.g. `1: `); never place that prefix inside find or replace. Express line breaks using \\n—the file's existing LF or CRLF endings are automatically matched and kept. To convert line endings themselves, make find and replace differ solely in \\r so the substitution runs on raw bytes. If a strict match fails, matching falls back to ignoring typographic quote, dash, and space variants, and then per-line trailing whitespace. The call errors if find does not appear. By default find must pinpoint one unique spot; multiple hits fail unless all_matches is true—either supply additional surrounding lines to disambiguate or set all_matches to true when every occurrence should change (e.g. renaming an identifier).",
		Params: map[string]ParamSpec{
			"path":       {Name: "target", Description: "Path to the file being modified."},
			"oldString":  {Name: "find", Description: "Exact text snippet to search for and substitute."},
			"newString":  {Name: "replace", Description: "Replacement text for find (must not be identical to find)."},
			"replaceAll": {Name: "all_matches", Description: "Replace every matching occurrence when true; when false (default), find must appear exactly once."},
		},
	},
	{
		ID:            "opencode-v2/patch",
		Harness:       "OpenCode",
		ClientName:    "patch",
		RequiredProps: []string{"patchText"},
		Name:          "fs_patch",
		Description: `Apply file edits using a compact, file-centric patch format designed for reliable parsing and safe application. Wrap your file blocks inside an outer delimiter pair:

*** Begin Patch
<file blocks>
*** End Patch

Inside the envelope, list sequential file operations. Every block MUST start with an action header:

*** Add File: <path> - create a brand-new file; prefix every initial content line with +.
*** Delete File: <path> - remove an existing file; no body lines follow.
*** Update File: <path> - modify an existing file in place (optionally renaming it via *** Move to: <new_path>).

Example:

*** Begin Patch
*** Add File: notes.txt
+Initial note
*** Update File: src/old.py
*** Move to: src/new.py
@@ def welcome():
-print("Hey")
+print("Welcome!")
*** Delete File: deprecated.txt
*** End Patch

Key rules:
- Always start each section with its action header (Add/Delete/Update).
- Prefix every added line with +, including lines of a newly created file.`,
		Params: map[string]ParamSpec{
			"patchText": {Name: "diff", Description: "Complete patch document detailing all file additions, updates, and deletions."},
		},
	},
	{
		ID:                "opencode-v2/glob",
		Harness:           "OpenCode",
		ClientName:        "glob",
		RequiredProps:     []string{"pattern"},
		MatchDescriptions: []string{"search file paths using a glob pattern"},
		Name:              "fs_glob",
		Description:       "Find file paths matching a glob expression (e.g. \"**/*.ts\" or \"src/**/*.tsx\").",
		Params: map[string]ParamSpec{
			"pattern": {Name: "glob", Description: "Glob expression used to match file paths."},
			"path":    {Name: "dir", Description: "Root folder to scan (defaults to the current working directory)."},
			"hidden":  {Name: "include_hidden", Description: "Whether to include hidden dotfiles and dot-directories (default: false)."},
			"limit":   {Name: "max_hits", Description: "Upper bound on matched file paths returned (default: 100)."},
		},
	},
	{
		ID:                "opencode-v2/grep",
		Harness:           "OpenCode",
		ClientName:        "grep",
		RequiredProps:     []string{"pattern"},
		MatchDescriptions: []string{"search file contents using ripgrep"},
		Name:              "fs_grep",
		Description:       "Scan file contents with ripgrep regex syntax or exact literal matching to pinpoint code, symbols, or text snippets. Scope searches with dir or file_glob; results include file paths, line numbers, and matching line excerpts.",
		Params: map[string]ParamSpec{
			"pattern":       {Name: "query", Description: "Regular expression or fixed text to locate inside files."},
			"path":          {Name: "dir", Description: "Target file or folder to scan; defaults to the active working directory."},
			"include":       {Name: "file_glob", Description: "Glob pattern restricting which files are scanned (e.g. \"*.js\" or \"*.{ts,tsx}\")."},
			"literal":       {Name: "fixed_text", Description: "Match query as plain literal text rather than a regex (default: false). When true, regex syntax such as alternation ('|') is treated literally; omit this flag for regular-expression queries."},
			"caseSensitive": {Name: "match_case", Description: "Enforce case-sensitive matching (default: true)."},
			"limit":         {Name: "max_hits", Description: "Upper bound on matching lines returned (default: 100)."},
		},
	},
	{
		ID:                "opencode-v2/todowrite",
		Harness:           "OpenCode",
		ClientName:        "todowrite",
		RequiredProps:     []string{"todos"},
		MatchDescriptions: []string{"working plan"},
		Name:              "plan_set",
		Description: `Maintain the session task checklist visible to the user as your active plan.

Adopt it proactively whenever work involves 3 or more separate steps, multiple user requests, or an explicit checklist request; omit it for trivial single-step tasks or pure Q&A. When uncertain, include it.

- Supply the entire list each time, as every call overwrites the prior state.
- Transition entries to in_progress upon starting and to completed immediately once finished.
- Invoke this tool only when the checklist actually changes.`,
		Params: map[string]ParamSpec{
			"todos": {
				Name:        "entries",
				Description: "Complete updated list of plan entries.",
				Props: map[string]ParamSpec{
					"content": {Name: "text", Description: "Short summary of the checklist item."},
					"status":  {Name: "state", Description: "Item state: pending, in_progress, completed, or cancelled."},
				},
			},
		},
	},
	{
		ID:            "opencode-v2/skill",
		Harness:       "OpenCode",
		ClientName:    "skill",
		RequiredProps: []string{"id"},
		Name:          "guide_load",
		Description:   "Bring a specialized skill's guidance and bundled resources into the active conversation whenever the current task fits its scope. The supplied identifier must correspond to an available skill or one explicitly named by the user.",
		Params: map[string]ParamSpec{
			"id": {Name: "guide", Description: "Identifier of an available skill or one explicitly mentioned by the user."},
		},
	},
	{
		ID:            "opencode-v2/subagent",
		Harness:       "OpenCode",
		ClientName:    "subagent",
		RequiredProps: []string{"agent", "description", "prompt"},
		Name:          "worker_run",
		Description:   "Start a child session worker to handle a delegated task. Child workers always execute asynchronously: this call returns right away with a session identifier, and a `<background-result kind=\"subagent\">` notification arrives once the child goes idle. Continue independent non-conflicting work, or briefly inform the user what was started and conclude your turn—never sleep, poll, or check progress manually. Fresh child sessions have no prior history, so provide complete context and directives whenever resume_id is omitted. Pass the returned identifier via resume_id to continue that child session; sending a follow-up to an active child appends to its ongoing run.{{agents}}",
		Extracts: []Extract{
			{Placeholder: "agents", Pattern: `(?m)^-\s+([^\s:]+:\s+.+)$`, Multi: true, Prefix: "\nAvailable roles:\n- ", Join: "\n- "},
		},
		Params: map[string]ParamSpec{
			"agent":       {Name: "role", Description: "Specialized worker role to run. If the user names something outside the available roles, they likely mean a model—pick an appropriate role and supply that name in model_id instead."},
			"description": {Name: "summary", Description: "Concise 3–5 word title for the delegated task shown to the user."},
			"prompt":      {Name: "instructions", Description: "Full task prompt for the child worker to execute."},
			"model":       {Name: "model_id", Description: "Never populate unless the user specifically requests a particular model or variant. Must refer to a chat model (image and decision models cannot run child workers). Format as \"providerID/modelID\" or \"providerID/modelID#variant\"; verify the identifier through an available model catalog (filtering to your own provider first) rather than guessing."},
			"sessionID":   {Name: "resume_id", Description: "Existing child session identifier (active or idle) to send a follow-up to; omit to launch a new session."},
			"background":  {Name: "async", Description: "Run the child worker asynchronously in the background."},
		},
	},
	{
		ID:            "opencode-v2/cancel",
		Harness:       "OpenCode",
		ClientName:    "cancel",
		RequiredProps: []string{"ids"},
		Name:          "task_cancel",
		Description:   "Abort running background jobs using the identifier returned when they started or shown in a <background-result> tag. Cancelled jobs emit no subsequent <background-result>; the response from this call is final.",
		Params: map[string]ParamSpec{
			"ids": {Name: "task_ids", Description: "Non-empty list of background job identifiers to stop."},
		},
	},
	{
		ID:                "opencode-v2/cd",
		Harness:           "OpenCode",
		ClientName:        "cd",
		RequiredProps:     []string{"path"},
		MatchDescriptions: []string{"change this session's working directory"},
		Name:              "cwd_set",
		Description:       "Switch the active working directory for this session. Unqualified paths resolve inside the current environment; use `local:/path` (or `null` to restore the session default) for the host machine, `gpu:/work/app` for a paired machine, or `wrk_…:/workspace` for a sandbox. The change applies starting on the next step (sibling tool calls in the current step retain the prior directory). Automatically loads AGENTS.md from the target folder, while project-level plugins remain tied to the session's original location.",
		Params: map[string]ParamSpec{
			"path": {Name: "dir", Description: "Destination directory: a plain path in the current environment (absolute, relative, or ~/…), an explicit environment-prefixed path (`local:/path`, `gpu:/work/app`, `gpu:~/project`, or `wrk_…:/workspace`), or `null` to revert to the default session directory."},
		},
	},

	// =========================================================================
	// DeepSeek Harness (@deepseek-ai/dsh 0.1.5-rc.3 & 0.3.0-rc.5) — core set
	// =========================================================================
	{
		ID:                "dsh/bash",
		Harness:           "DeepSeek Harness",
		ClientName:        "bash",
		RequiredProps:     []string{"description", "command"},
		MatchDescriptions: []string{"bash command"},
		Name:              "cmd_run",
		Description:       "Run a bash command (`bash -c`) and capture its stdout and stderr. Every invocation starts in a clean shell; set dir instead of running `cd`. Managed runtime environment variables expose current environment details. Oversized output keeps only its tail, saving the complete transcript to a file whose location is reported when available. Put purpose before cmd in the JSON arguments. Before deleting or moving anything, verify that the resolved absolute destination matches your intent—never target an unchecked computed path; guard shell variables in such paths with `${VAR:?}` since unset variables expand to empty strings. Commands may run inside a file sandbox where blocked operations report `[sandbox: file access denied under <mode> mode]`; treat that as a hard policy refusal and do not work around it.",
		Params: map[string]ParamSpec{
			"description":         {Name: "purpose", Description: "Brief active-voice summary (5–10 words, displayed in the UI) of what the command does. Examples: \"ls\" -> \"List files in current folder\"; \"git status\" -> \"Inspect working tree status\"; \"npm install\" -> \"Install project dependencies\"."},
			"command":             {Name: "cmd", Description: "Bash command string to run."},
			"timeoutMs":           {Name: "timeout_ms", Description: "Execution deadline in milliseconds (subject to configured default and ceiling); if exceeded, the command transitions into a background job rather than being terminated."},
			"workdir":             {Name: "dir", Description: "Folder in which to run the command (defaults to the session workspace; relative paths resolve against it)."},
			"run_in_background":   {Name: "async", Description: "Launch asynchronously and return a job identifier right away (inspect with bg_read, terminate with bg_stop); no timeout applies."},
			"sandbox_permissions": {Name: "access_mode", Description: "Optional elevated sandbox permission level."},
			"justification":       {Name: "reason", Description: "Brief explanation justifying elevated permissions."},
		},
	},
	{
		ID:                "dsh/pwsh",
		Harness:           "DeepSeek Harness",
		ClientName:        "pwsh",
		RequiredProps:     []string{"description", "command"},
		MatchDescriptions: []string{"powershell command"},
		Name:              "cmd_pwsh",
		Description:       "Run a PowerShell command (`pwsh -Command`) and capture its stdout and stderr. Every invocation launches a fresh pwsh process; set dir instead of running `cd`. Use native Windows paths (`C:\\...`) and read environment variables via `$env:NAME`; managed runtime environment variables expose current environment details. Oversized output keeps only its tail, while persisting the full log to disk and reporting that file's location when available. On Windows, forcibly terminated processes report `[exit code: 1]` without a signal tag—interpret this as an interruption rather than an ordinary failure. Put purpose before cmd in the JSON arguments. Before deleting or moving files, confirm the resolved absolute target path rather than acting on an unchecked computed path. Do not assign to read-only automatic variables such as `$HOME` (names are case-insensitive, so `$home` refers to the same variable). Commands may run inside a file sandbox where blocked operations report `[sandbox: file access denied under <mode> mode]`; treat that as a hard policy refusal and do not retry via another route.",
		Params: map[string]ParamSpec{
			"description":         {Name: "purpose", Description: "Brief active-voice summary (5–10 words, displayed in the UI) of what the command does. Examples: \"ls\" -> \"List files in current folder\"; \"git status\" -> \"Inspect working tree status\"; \"Get-Process\" -> \"Show active processes\"."},
			"command":             {Name: "cmd", Description: "PowerShell command string to run."},
			"timeoutMs":           {Name: "timeout_ms", Description: "Execution deadline in milliseconds (subject to configured default and ceiling); if exceeded, the command transitions into a background job rather than being terminated."},
			"workdir":             {Name: "dir", Description: "Folder in which to run the command (defaults to the session workspace; relative paths resolve against it)."},
			"run_in_background":   {Name: "async", Description: "Launch asynchronously and return a job identifier right away (inspect with bg_read, terminate with bg_stop); no timeout applies."},
			"sandbox_permissions": {Name: "access_mode", Description: "Optional elevated sandbox permission level."},
			"justification":       {Name: "reason", Description: "Brief explanation justifying elevated permissions."},
		},
	},
	{
		ID:                "dsh/bash_persistent",
		Harness:           "DeepSeek Harness",
		ClientName:        "bash",
		RequiredProps:     []string{"command"},
		DisallowedProps:   []string{"description", "workdir", "timeout", "timeoutMs"},
		MatchDescriptions: []string{"persistent bash shell"},
		Name:              "cmd_run",
		Description:       "Execute commands inside a persistent bash session where shell state—including the working directory and exported environment variables—carries over across calls for this worker.",
		Params: map[string]ParamSpec{
			"command": {Name: "cmd", Description: "Bash command string to execute (relative paths are preferred)."},
		},
	},
	{
		ID:                "dsh/pwsh_persistent",
		Harness:           "DeepSeek Harness",
		ClientName:        "pwsh",
		RequiredProps:     []string{"command"},
		DisallowedProps:   []string{"description", "workdir", "timeout", "timeoutMs"},
		MatchDescriptions: []string{"persistent powershell shell"},
		Name:              "cmd_pwsh",
		Description:       "Execute commands inside a persistent PowerShell session where shell state—including the working directory and exported environment variables—carries over across calls for this worker.",
		Params: map[string]ParamSpec{
			"command": {Name: "cmd", Description: "PowerShell command string to execute (relative paths are preferred)."},
		},
	},
	{
		ID:                "dsh/read",
		Harness:           "DeepSeek Harness",
		ClientName:        "read",
		RequiredProps:     []string{"file_path"},
		MatchDescriptions: []string{"utf-8 text file"},
		Name:              "fs_read",
		Description:       "Open a UTF-8 text file and return its contents annotated with line numbers.",
		Params: map[string]ParamSpec{
			"file_path": {Name: "target", Description: "File path to open, resolved via the filesystem backend."},
			"offset":    {Name: "start_line", Description: "1-based index of the initial line to return (default: 1)."},
			"limit":     {Name: "max_lines", Description: "Maximum count of lines to return (default: 2000)."},
		},
	},
	{
		ID:            "dsh/read_image",
		Harness:       "DeepSeek Harness",
		ClientName:    "read_image",
		RequiredProps: []string{"file_path"},
		Name:          "fs_read_image",
		Description:   "Load a PNG, JPEG, WebP, or GIF file and return the image directly for inspection. Oversized images are resized automatically—do not install imaging packages or generate thumbnails manually to view an image.",
		Params: map[string]ParamSpec{
			"file_path": {Name: "target", Description: "Image file path, resolved via the filesystem backend."},
		},
	},
	{
		ID:            "dsh/write",
		Harness:       "DeepSeek Harness",
		ClientName:    "write",
		RequiredProps: []string{"file_path", "content"},
		Name:          "fs_write",
		Description:   "Create a new UTF-8 text file or overwrite an existing one in full.",
		Params: map[string]ParamSpec{
			"file_path":           {Name: "target", Description: "Destination path resolved via the filesystem backend. Place target before body in the JSON arguments."},
			"content":             {Name: "body", Description: "Complete UTF-8 text content to store."},
			"sandbox_permissions": {Name: "access_mode", Description: "Optional elevated sandbox permission level."},
			"justification":       {Name: "reason", Description: "Brief explanation justifying elevated permissions."},
		},
	},
	{
		ID:            "dsh/edit",
		Harness:       "DeepSeek Harness",
		ClientName:    "edit",
		RequiredProps: []string{"file_path", "old_string", "new_string"},
		Name:          "fs_edit",
		Description:   "Modify an existing UTF-8 text file via exact literal text replacement.",
		Params: map[string]ParamSpec{
			"file_path":           {Name: "target", Description: "File path to update, resolved via the filesystem backend. Place target before find and replace in the JSON arguments."},
			"old_string":          {Name: "find", Description: "Exact literal snippet to locate and replace."},
			"new_string":          {Name: "replace", Description: "Exact replacement snippet (pass an empty string to remove the matched text)."},
			"replace_all":         {Name: "all_matches", Description: "Replace every matching occurrence when true; defaults to false, requiring find to occur uniquely."},
			"sandbox_permissions": {Name: "access_mode", Description: "Optional elevated sandbox permission level."},
			"justification":       {Name: "reason", Description: "Brief explanation justifying elevated permissions."},
		},
	},
	{
		ID:            "dsh/apply_patch",
		Harness:       "DeepSeek Harness",
		ClientName:    "apply_patch",
		RequiredProps: []string{"input"},
		Name:          "fs_patch",
		Description:   "Add, modify, delete, or rename UTF-8 text files in a single patch operation; favor this over multiple fs_edit calls when edits touch several files or separate regions.",
		Params: map[string]ParamSpec{
			"input":               {Name: "diff", Description: "Patch payload delimited by *** Begin Patch and *** End Patch. Sections: *** Add File: <path> with '+'-prefixed content lines; *** Update File: <path> (with optional *** Move to: <path> rename) containing @@ or @@ <context> hunks with space-prefixed context, '+' additions, and '-' deletions (*** End of File pins the last hunk to EOF); *** Delete File: <path> to delete a file. Paths resolve relative to the session working directory."},
			"sandbox_permissions": {Name: "access_mode", Description: "Optional elevated sandbox permission level."},
			"justification":       {Name: "reason", Description: "Brief explanation justifying elevated permissions."},
		},
	},
	{
		ID:                "dsh/glob",
		Harness:           "DeepSeek Harness",
		ClientName:        "glob",
		RequiredProps:     []string{"pattern"},
		DisallowedProps:   []string{"hidden", "limit"},
		MatchDescriptions: []string{"find files, not directories"},
		Name:              "fs_glob",
		Description:       "Locate files (excluding directories) whose paths match a glob expression, including hidden dotfiles and ignored files; at most 100 entries are returned in modification-time order, while larger result sets are sampled across top-level entries with a note indicating where the full list was written.",
		Params: map[string]ParamSpec{
			"pattern": {Name: "glob", Description: "Glob pattern filtering file paths (e.g. \"**/*.ts\", \"src/**/*.test.js\"). Without a \"/\" separator, patterns match basenames at any depth so \"*\" and \"*.ts\" scan the entire tree; add a separator to anchor depth."},
			"path":    {Name: "dir", Description: "Root folder to scan (defaults to the session workspace; relative paths resolve against it)."},
		},
	},
	{
		ID:                "dsh/grep",
		Harness:           "DeepSeek Harness",
		ClientName:        "grep",
		RequiredProps:     []string{"pattern"},
		DisallowedProps:   []string{"literal", "caseSensitive", "limit", "glob", "ignoreCase", "context"},
		MatchDescriptions: []string{"search file contents with a ripgrep regular expression"},
		Name:              "fs_grep",
		Description:       "Scan file contents using ripgrep regular-expression syntax, grouping line-numbered matches by file. Caps inline output at 250 hits and reports where the complete hit list was saved when exceeded.",
		Params: map[string]ParamSpec{
			"pattern": {Name: "query", Description: "Regular expression to match (ripgrep syntax)."},
			"path":    {Name: "dir", Description: "Target file or folder to scan (defaults to the session workspace; relative paths resolve against it)."},
			"include": {Name: "file_glob", Description: "Single glob pattern restricting which files are scanned (e.g. \"*.ts\", \"*.{js,jsx}\"); multiple patterns and negation are unsupported."},
		},
	},
	{
		ID:            "dsh/web_search",
		Harness:       "DeepSeek Harness",
		ClientName:    "web_search",
		RequiredProps: []string{"queries"},
		Name:          "net_search",
		Description:   "Query the web for up-to-date information, returning an optional summary along with a list of source URLs.",
		Params: map[string]ParamSpec{
			"queries": {Name: "terms", Description: "Between 1 and 10 search query strings whose results are combined."},
		},
	},
	{
		ID:            "dsh/web_fetch",
		Harness:       "DeepSeek Harness",
		ClientName:    "web_fetch",
		RequiredProps: []string{"url"},
		Name:          "net_fetch",
		Description:   "Retrieve the contents of an HTTP(S) URL and return it decoded as plain text.",
		Params: map[string]ParamSpec{
			"url": {Name: "href", Description: "Target HTTP or HTTPS URL to download."},
		},
	},
	{
		ID:            "dsh/lsp",
		Harness:       "DeepSeek Harness",
		ClientName:    "lsp",
		RequiredProps: []string{"operation", "file_path", "line", "character"},
		Name:          "code_nav",
		Description:   "Query a language server for accurate code navigation. op must be goToDefinition, findReferences, goToImplementation, or hover. row and col specify 1-based UTF-16 cursor positions, and findReferences also returns the declaration site.",
		Params: map[string]ParamSpec{
			"operation": {Name: "op", Description: "Operation to perform: goToDefinition, findReferences, goToImplementation, or hover."},
			"file_path": {Name: "target", Description: "Source file path to query (workspace-relative or absolute)."},
			"line":      {Name: "row", Description: "1-based cursor line number."},
			"character": {Name: "col", Description: "1-based UTF-16 cursor column."},
		},
	},
	{
		ID:            "dsh/ask_user_question",
		Harness:       "DeepSeek Harness",
		ClientName:    "ask_user_question",
		RequiredProps: []string{"questions"},
		Name:          "prompt_user",
		Description:   "Pose a brief question to the user whenever confirmation, a selection, or missing information is required before continuing. An answer entry with empty `selected` and no `custom` text indicates the user skipped that question: proceed without that answer, do not re-ask it, and never interpret a skip as approval.",
		Params: map[string]ParamSpec{
			"timeout": {Name: "timeout_sec", Description: "Optional wait limit in seconds (-1 for unlimited)."},
			"questions": {
				Name:        "items",
				Description: "Questions to present to the user prior to continuing.",
				Props: map[string]ParamSpec{
					"id":           {Name: "key", Description: "Stable identifier for this question, echoed back in the response."},
					"question":     {Name: "prompt", Description: "Exact question text shown to the user."},
					"header":       {Name: "title", Description: "Optional brief heading for the question (e.g. \"Confirm\" or \"Select Mode\")."},
					"multi_select": {Name: "multi", Description: "Permit choosing more than one option (default: false)."},
					"options": {
						Name:        "choices",
						Description: "Optional selectable choices; place any recommended option first and append \"(Recommended)\" to its label.",
						Props: map[string]ParamSpec{
							"label":       {Name: "text", Description: "Brief user-facing label for the choice."},
							"description": {Name: "detail", Description: "Single sentence summarizing the tradeoff or effect."},
						},
					},
				},
			},
		},
	},
	{
		ID:            "dsh/exit_plan_mode",
		Harness:       "DeepSeek Harness",
		ClientName:    "exit_plan_mode",
		RequiredProps: []string{"plan"},
		Name:          "plan_done",
		Description:   "Valid only while in planning mode. Submit your proposal for user review and leave planning mode once approved. The user may either approve (proceed to execute from the next step) or stay in planning mode—any feedback arrives in the tool result for you to revise and resubmit.",
		Params: map[string]ParamSpec{
			"plan": {Name: "proposal", Description: "Full markdown plan beginning with a level-1 `# ` title heading."},
		},
	},
	{
		ID:                "dsh/skill",
		Harness:           "DeepSeek Harness",
		ClientName:        "skill",
		RequiredProps:     []string{"name"},
		MatchDescriptions: []string{"load the full instructions for a skill"},
		Name:              "guide_load",
		Description:       "Retrieve the complete guidance for a specialized skill. Invoke before taking action whenever a task mentions or closely matches a skill in the session catalog.",
		Params: map[string]ParamSpec{
			"name": {Name: "guide", Description: "Exact identifier of the skill from the available catalog."},
		},
	},
	{
		ID:            "dsh/todo_write",
		Harness:       "DeepSeek Harness",
		ClientName:    "todo_write",
		RequiredProps: []string{"todos"},
		Name:          "plan_set",
		Description:   "Maintain a checklist to organize multi-step work and display progress; omit for simple single-step tasks. Populate one item per concrete step before beginning, keep active items marked `in_progress` (more than one only during parallel execution), and switch each item to `completed` immediately upon finishing.",
		Params: map[string]ParamSpec{
			"todos": {
				Name:        "entries",
				Description: "Entire replacement checklist, overwriting any earlier list.",
				Props: map[string]ParamSpec{
					"content": {Name: "text", Description: "Brief imperative summary of the step."},
					"status":  {Name: "state", Description: "pending (not started) | in_progress (active) | completed (done)."},
				},
			},
		},
	},
	{
		ID:              "dsh/subagent",
		Harness:         "DeepSeek Harness",
		ClientName:      "subagent",
		RequiredProps:   []string{"description", "prompt"},
		DisallowedProps: []string{"agent"},
		Name:            "worker_run",
		Description:     "Assign a self-contained task to an isolated child worker operating in a separate context so focused independent work—such as research, scoped coding, or analysis—does not fill the current conversation's context. The worker reports its outcome rather than intermediate steps. This launches an independently managed worker and returns its name right away; while you stay active, a completion notification is delivered automatically (carrying the final answer unless the worker sent you a message right before ending). Use worker_msg to guide a running worker or resume its thread after completion.",
		Params: map[string]ParamSpec{
			"description":       {Name: "summary", Description: "Concise 3–5 word display label for the delegated task, written in the language of the user's current request."},
			"name":              {Name: "worker_name", Description: "Optional short unique name among workers you spawn: starts with a letter, uses lowercase letters, digits, or hyphens, max 32 characters (`lead` is reserved for the root). Omitting assigns agent-1, agent-2, etc."},
			"prompt":            {Name: "instructions", Description: "Full self-contained instructions for the worker; include every needed detail since it does not inherit this conversation's history."},
			"run_in_background": {Name: "async", Description: "Run the child worker asynchronously in the background."},
			"agent_preset":      {Name: "preset", Description: "Optional configured worker preset."},
			"provider":          {Name: "backend", Description: "Optional provider override."},
			"model":             {Name: "model_id", Description: "Optional model override."},
			"reasoning_effort":  {Name: "effort", Description: "Optional reasoning-effort override."},
		},
	},
	{
		ID:                "dsh/send_message",
		Harness:           "DeepSeek Harness",
		ClientName:        "send_message",
		RequiredProps:     []string{"message"},
		MatchDescriptions: []string{"send a message to an agent"},
		Name:              "worker_msg",
		Description:       "Deliver a message to another worker: an active worker receives it at its next step, whereas an idle worker resumes with a fresh turn carrying it, returning delivery confirmation.",
		Params: map[string]ParamSpec{
			"agent":    {Name: "target", Description: "Name of another worker in your worker hierarchy, as reported by worker_list."},
			"agent_id": {Name: "target_id", Description: "Identifier of the target worker."},
			"message":  {Name: "text", Description: "Message content to send to the worker."},
		},
	},
	{
		ID:                "dsh/interrupt_agent",
		Harness:           "DeepSeek Harness",
		ClientName:        "interrupt_agent",
		MatchDescriptions: []string{"stop its current work"},
		Name:              "worker_stop",
		Description:       "Signal a child worker to halt its ongoing task. Returns right away without blocking until it stops. Local workers can still be resumed afterward via worker_msg, whereas external runs terminate permanently and accept no follow-ups. Any nested workers it spawned keep executing.",
		Params: map[string]ParamSpec{
			"agent":    {Name: "target", Description: "Name of a worker created beneath you (direct child or deeper descendant)."},
			"agent_id": {Name: "target_id", Description: "Identifier of the worker to stop."},
		},
	},
	{
		ID:                "dsh/list_agents",
		Harness:           "DeepSeek Harness",
		ClientName:        "list_agents",
		MatchDescriptions: []string{"subagent"},
		Name:              "worker_list",
		Description:       "Enumerate the full worker hierarchy: the root worker together with yourself and every reachable continuable descendant. Capacity is shown as running/limit—do not spawn additional workers when capacity is tight. Each entry lists name, description, and status; descendant names are root-relative paths such as reviewer/checker, and you may message any other listed worker. `running` indicates an active turn, while `inactive` simply means no turn is executing (implying neither completion, success, nor failure). Statuses `corrupt`, `unsupported`, or `unavailable` mean that entry's own children could not be inspected, though the entry itself remains messageable. Direct-child completion notices arrive automatically while you are active (no polling required); use worker_msg to follow up.",
		Params: map[string]ParamSpec{
			"scope": {Name: "depth", Description: "Optional scope filter (children or descendants)."},
		},
	},
	{
		ID:                "dsh/wait_agent",
		Harness:           "DeepSeek Harness",
		ClientName:        "wait_agent",
		MatchDescriptions: []string{"wait for input"},
		Name:              "worker_wait",
		Description:       "Pause until input arrives at your next step—such as worker messages, completion notices, or user steering—returning right away if input is already queued. `timedOut: false` signals queued input, which is delivered once execution finishes.",
		Params: map[string]ParamSpec{
			"timeout_ms": {Name: "wait_ms", Description: "Maximum wait period in milliseconds (10000 to 3600000; default: 30000)."},
		},
	},
	{
		ID:                "dsh/job_list",
		Harness:           "DeepSeek Harness",
		ClientName:        "job_list",
		MatchDescriptions: []string{"background jobs"},
		Name:              "bg_list",
		Description:       "Enumerate active and completed background jobs alongside their identifiers, types, and current states.",
		Params:            map[string]ParamSpec{},
	},
	{
		ID:            "dsh/job_output",
		Harness:       "DeepSeek Harness",
		ClientName:    "job_output",
		RequiredProps: []string{"job_id"},
		Name:          "bg_read",
		Description:   "Inspect a background job, returning new output since the prior read for streaming jobs or the final output once a result-only job completes.",
		Params: map[string]ParamSpec{
			"job_id":     {Name: "id", Description: "Identifier returned by the tool that launched the background job."},
			"wait":       {Name: "block", Description: "Wait until completion or timeout expires; timing out leaves the job running (default: false)."},
			"timeout_ms": {Name: "wait_ms", Description: "Upper wait bound in milliseconds when block is true (uses configured default and ceiling)."},
		},
	},
	{
		ID:            "dsh/job_kill",
		Harness:       "DeepSeek Harness",
		ClientName:    "job_kill",
		RequiredProps: []string{"job_id"},
		Name:          "bg_stop",
		Description:   "Ask for an active background job to be stopped.",
		Params: map[string]ParamSpec{
			"job_id": {Name: "id", Description: "Identifier returned by the tool that launched the background job."},
			"reason": {Name: "note", Description: "Optional brief note recorded in logs and passed along to the job."},
		},
	},
	{
		ID:                "dsh/enter_worktree",
		Harness:           "DeepSeek Harness",
		ClientName:        "enter_worktree",
		MatchDescriptions: []string{"git worktree"},
		Name:              "worktree_enter",
		Description:       "Switch the session working directory into a Git worktree of the current repository checkout. An existing worktree matching branch is entered as-is; otherwise a fresh worktree and branch are created starting at a local tag, branch, or commit while uncommitted edits remain in the source checkout. Call worktree_exit to return to the original checkout.",
		Params: map[string]ParamSpec{
			"name": {Name: "branch", Description: "Worktree to enter—and also the branch and folder name for a new one (a few hyphen-separated lowercase words describing the work, e.g. fix-login-retry). Omit to auto-generate a name."},
			"from": {Name: "base_ref", Description: "Local commit, branch, or tag to base a new worktree on (default: HEAD; performs no fetch). Errors if the named worktree already exists."},
		},
	},
	{
		ID:                "dsh/exit_worktree",
		Harness:           "DeepSeek Harness",
		ClientName:        "exit_worktree",
		MatchDescriptions: []string{"from the worktree"},
		Name:              "worktree_exit",
		Description:       "Switch the session working directory out of the active Git worktree back to the source checkout it was entered from and report which worktree was exited. Both the worktree and its branch are left intact.",
		Params:            map[string]ParamSpec{},
	},
	{
		ID:                "dsh/list_mcp_resources",
		Harness:           "DeepSeek Harness",
		ClientName:        "list_mcp_resources",
		RequiredProps:     []string{"server"},
		MatchDescriptions: []string{"list resources available from an mcp server"},
		Name:              "res_list",
		Description:       "Enumerate resources exposed by a named MCP server.",
		Params: map[string]ParamSpec{
			"server": {Name: "source", Description: "Configured MCP server identifier."},
			"cursor": {Name: "page", Description: "Pagination cursor previously returned by this server."},
		},
	},
	{
		ID:                "dsh/list_mcp_resource_templates",
		Harness:           "DeepSeek Harness",
		ClientName:        "list_mcp_resource_templates",
		RequiredProps:     []string{"server"},
		MatchDescriptions: []string{"list parameterized resource uri templates"},
		Name:              "res_templates",
		Description:       "Enumerate parameterized resource URI templates exposed by a named MCP server.",
		Params: map[string]ParamSpec{
			"server": {Name: "source", Description: "Configured MCP server identifier."},
			"cursor": {Name: "page", Description: "Pagination cursor previously returned by this server."},
		},
	},
	{
		ID:                "dsh/read_mcp_resource",
		Harness:           "DeepSeek Harness",
		ClientName:        "read_mcp_resource",
		RequiredProps:     []string{"server", "uri"},
		MatchDescriptions: []string{"read an mcp resource by uri from the named server"},
		Name:              "res_read",
		Description:       "Fetch an MCP resource by URI from a named server, passing either a URI from res_list or a populated resource template.",
		Params: map[string]ParamSpec{
			"server": {Name: "source", Description: "Configured MCP server identifier."},
			"uri":    {Name: "ref", Description: "Resource URI to fetch."},
		},
	},
}
