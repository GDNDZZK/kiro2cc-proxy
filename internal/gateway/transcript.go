package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"agyrelay/internal/agy"
	"agyrelay/internal/conv"
	"agyrelay/internal/toolwrap"
)

// A transcript is the client's request split into what the planner needs:
// the leading system messages, which become agy's system prompt, and the
// body, with one key per message and chained prefix hashes. System messages
// after the first other message stay in the body at their position.
//
//	body:    m1   m2   m3   m4
//	keys:    k1   k2   k3   k4
//	hashes:  h0   h1   h2   h3   h4      h0 = sha256(system)
//	                                     h[i] = sha256(h[i-1] ‖ 0 ‖ k[i])
//
// A session snapshot with count n and hash h[n] matches every later request
// with the same system prompt and the same first n body messages.
type transcript struct {
	system string
	body   []conv.Message
	keys   []string
	hashes []string
}

func newTranscript(messages []conv.Message) *transcript {
	t := &transcript{}
	leading := 0
	var system []string
	for leading < len(messages) && messages[leading].Role == conv.RoleSystem {
		if text := strings.TrimSpace(messages[leading].Text); text != "" {
			system = append(system, text)
		}
		leading++
	}
	t.system = strings.Join(system, "\n\n")
	t.body = messages[leading:]
	t.keys = make([]string, len(t.body))
	for i, m := range t.body {
		t.keys[i] = messageKey(m)
	}
	t.hashes = chainHashes(hashString(t.system), t.keys)
	return t
}

// chainHashes extends base by keys. The result has len(keys)+1 entries;
// entry 0 is base.
func chainHashes(base string, keys []string) []string {
	hashes := make([]string, 0, len(keys)+1)
	hashes = append(hashes, base)
	for _, key := range keys {
		base = hashString(base + "\x00" + key)
		hashes = append(hashes, base)
	}
	return hashes
}

// messageKey fingerprints what a message contributes to the session: role,
// visible text, media, and tool identities. Reasoning is excluded; clients
// drop or rewrite it.
func messageKey(m conv.Message) string {
	parts := []any{string(m.Role), strings.TrimSpace(m.Text)}
	for _, media := range m.Media {
		parts = append(parts, hashString(media.MimeType+":"+media.Data))
	}
	for _, call := range m.ToolCalls {
		parts = append(parts, []string{call.ID, call.Name, canonicalJSON(call.Arguments)})
	}
	if m.Role == conv.RoleTool {
		parts = append(parts, m.ToolCallID)
	}
	raw, _ := json.Marshal(parts)
	return hashString(string(raw))
}

// canonicalJSON re-encodes a JSON value with sorted keys and no whitespace
// while preserving exact numeric literals, so clients that re-serialize
// arguments still match without rounding 64-bit integers.
func canonicalJSON(raw json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return string(raw)
	}
	out, _ := json.Marshal(value)
	return string(out)
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// toolsKey identifies the tool set and profile contract; descriptions and
// schemas may drift without invalidating an existing session. Length-prefixing
// keeps the encoding unambiguous even for tool names containing NUL or punctuation.
func toolsKey(tools []conv.ToolSpec) string {
	return toolsKeyForPlan(toolwrap.Passthrough(tools))
}

func toolsKeyForPlan(plan *toolwrap.Plan) string {
	var tools []conv.ToolSpec
	if plan != nil {
		tools = plan.Upstream
	}
	names := allowedToolNames(tools)
	slices.Sort(names)
	names = slices.Compact(names)
	profile := profileFor(tools).Content
	var b strings.Builder
	writeLenPrefixed(&b, profile)
	for _, name := range names {
		writeLenPrefixed(&b, name)
	}
	if plan != nil && plan.Key != "" {
		writeLenPrefixed(&b, plan.Key)
	}
	return hashString(b.String())
}

// sessionContractKey extends toolsKeyForPlan with the active system-prompt
// split tag (empty when splitting is off) so toggling splitting or changing the
// tag invalidates snapshots built under the prior prompt layout.
func sessionContractKey(plan *toolwrap.Plan, splitTag string) string {
	base := toolsKeyForPlan(plan)
	if splitTag == "" {
		return base
	}
	var b strings.Builder
	writeLenPrefixed(&b, base)
	writeLenPrefixed(&b, "split:"+splitTag)
	return hashString(b.String())
}

func writeLenPrefixed(b *strings.Builder, s string) {
	b.WriteString(strconv.Itoa(len(s)))
	b.WriteByte(':')
	b.WriteString(s)
	b.WriteByte(';')
}

// --- prompt rendering ---------------------------------------------------------

const (
	continuationPrompt = "Continue the task from the latest tool results above."
	mediaOnlyPrompt    = "See the attached media."
	deltaPrompt        = "The messages above were added after your last reply (tool results, user messages, earlier assistant replies, and system notes). Attached media are numbered in order. Continue the conversation from there."
	deltaURI           = "transcript://delta"
	historyPlaceholder = "[Media in original transcript]"
	introOpen          = "<intro>"
	introClose         = "</intro>"
	steeringOpen       = "<additional-context>"
	steeringClose      = "</additional-context>"
)

// renderMessage writes one message as transcript text. Media attachments are
// numbered from mediaBase+1, or replaced by a placeholder when mediaBase < 0.
func renderMessage(m conv.Message, mediaBase int, plan *toolwrap.Plan) string {
	var refs []string
	for i, media := range m.Media {
		if mediaBase < 0 {
			refs = append(refs, historyPlaceholder)
			continue
		}
		refs = append(refs, fmt.Sprintf("[Attached media %d (%s)]", mediaBase+i+1, media.MimeType))
	}
	content := strings.Join(nonEmpty(append([]string{m.Text}, refs...)), "\n")
	switch m.Role {
	case conv.RoleUser:
		if content == "" {
			return ""
		}
		return "<user>\n" + content + "\n</user>"
	case conv.RoleSystem:
		if content == "" {
			return ""
		}
		return "<system>\n" + content + "\n</system>"
	case conv.RoleTool:
		return fmt.Sprintf("<tool-result name=%q id=%q>\n%s\n</tool-result>", modelToolName(plan.ToUpstreamName(m.ToolName)), m.ToolCallID, content)
	case conv.RoleAssistant:
		var parts []string
		if text := strings.TrimSpace(m.Text); text != "" {
			parts = append(parts, "<assistant>\n"+text+"\n</assistant>")
		}
		for _, call := range m.ToolCalls {
			upName, upArgs, err := plan.ToUpstream(call.Name, call.Arguments)
			if err != nil {
				upName, upArgs = plan.ToUpstreamName(call.Name), call.Arguments
			}
			parts = append(parts, fmt.Sprintf("<assistant-tool-call name=%q id=%q>\n%s\n</assistant-tool-call>", modelToolName(upName), call.ID, canonicalJSON(withToolSummary(upArgs))))
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

// modelToolName names a client tool as the model calls it, so history
// matches the live tool list. A result whose call the client dropped has
// no name.
func modelToolName(name string) string {
	if name == "" {
		return ""
	}
	return agy.ModelToolName(name)
}

// toolSummaryParam is the argument agy adds as required to every client
// tool and strips from a call before it reaches the bridge; "" passes its
// check (verified on 1.5.3). Models also put it in the calls of a parallel
// batch, which agy leaves alone, so parseParallel strips it there.
const toolSummaryParam = "toolSummary"

// withToolSummary adds an empty toolSummary to a past call's arguments, so
// history shows calls as the model must make them. The value is fixed to
// keep replays byte-identical for prompt caching; json.RawMessage keeps
// every other argument's exact numeric representation intact.
func withToolSummary(args json.RawMessage) json.RawMessage {
	var object map[string]json.RawMessage
	if json.Unmarshal(args, &object) != nil || object == nil {
		return args
	}
	if _, ok := object[toolSummaryParam]; ok {
		return args
	}
	object[toolSummaryParam] = json.RawMessage(`""`)
	out, _ := json.Marshal(object) // decoded JSON always re-encodes
	return out
}

func nonEmpty(values []string) []string {
	out := values[:0:0]
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// renderHistory renders every message and returns the media they carry,
// numbered in the text from 1 in the order returned. Nothing is dropped:
// the patched agy keeps a whole USER_INPUT (6 MB arrived intact), and a
// conversation over the model's window fails with context_length_exceeded,
// on which clients compact, instead of silently losing its oldest part.
func renderHistory(messages []conv.Message, plan *toolwrap.Plan) (string, []conv.Media) {
	rendered := make([]string, 0, len(messages))
	var media []conv.Media
	for _, m := range messages {
		if text := renderMessage(m, len(media), plan); text != "" {
			rendered = append(rendered, text)
		}
		media = append(media, m.Media...)
	}
	if len(rendered) == 0 {
		return "", nil
	}
	return "<history>\n" + strings.Join(rendered, "\n\n") + "\n</history>", media
}

// newestInput is where the newest user input begins in body: its last
// message when that is a user message, else len(body) (no new input, e.g.
// after tool results). The messages before it are history.
func newestInput(body []conv.Message) int {
	if len(body) > 0 && body[len(body)-1].Role == conv.RoleUser {
		return len(body) - 1
	}
	return len(body)
}

// freshPrompt is the whole input for a new session: optional leading intro
// (surrounding system-prompt sections moved out of SystemAppend), history,
// then the newest user input verbatim. Media attachments come with it, the
// history's first and then the newest input's.
func freshPrompt(t *transcript, plan *toolwrap.Plan, intro string) []agy.ContentBlock {
	body := t.body
	inputStart := newestInput(body)
	history, media := renderHistory(body[:inputStart], plan)
	live := continuationPrompt
	if inputStart < len(body) {
		input := body[inputStart]
		media = append(media, input.Media...)
		live = input.Text
		if strings.TrimSpace(live) == "" {
			live = mediaOnlyPrompt
		}
	}
	var sections []string
	if intro != "" {
		sections = append(sections, introOpen+"\n"+intro+"\n"+introClose)
	}
	if history != "" {
		sections = append(sections, history)
	}
	sections = append(sections, live)
	return withMedia(strings.Join(sections, "\n\n"), media)
}

// deltaPromptBlocks is the input for a warm session: plain user text when
// only user messages were added, else a transcript delta resource.
func deltaPromptBlocks(delta []conv.Message, plan *toolwrap.Plan) []agy.ContentBlock {
	onlyUsers := true
	for _, m := range delta {
		if m.Role != conv.RoleUser {
			onlyUsers = false
		}
	}
	if onlyUsers {
		var texts []string
		var media []conv.Media
		for _, m := range delta {
			if text := strings.TrimSpace(m.Text); text != "" {
				texts = append(texts, m.Text)
			}
			media = append(media, m.Media...)
		}
		text := strings.Join(texts, "\n\n")
		if text == "" {
			text = mediaOnlyPrompt
		}
		return withMedia(text, media)
	}

	var parts []string
	var media []conv.Media
	for _, m := range delta {
		if text := renderMessage(m, len(media), plan); text != "" {
			parts = append(parts, text)
		}
		media = append(media, m.Media...)
	}
	// agy joins the resource and the next block without a separator.
	blocks := []agy.ContentBlock{{
		Type:     "resource",
		Resource: &agy.Resource{URI: deltaURI, MimeType: "text/markdown", Text: strings.Join(parts, "\n\n") + "\n\n"},
	}}
	for _, item := range media {
		blocks = append(blocks, agy.MediaBlock(item.Data, item.MimeType))
	}
	return append(blocks, agy.TextBlock(deltaPrompt))
}

func withMedia(text string, media []conv.Media) []agy.ContentBlock {
	blocks := make([]agy.ContentBlock, 0, len(media)+1)
	for _, item := range media {
		blocks = append(blocks, agy.MediaBlock(item.Data, item.MimeType))
	}
	return append(blocks, agy.TextBlock(text))
}

// toolResultText formats the client's tool result for the parked MCP call,
// carrying any client system messages added right after it.
func toolResultText(result conv.Message, sysNotes []conv.Message) string {
	text := result.Text
	var notes []string
	for _, m := range sysNotes {
		if rendered := renderMessage(m, -1, nil); rendered != "" {
			notes = append(notes, rendered)
		}
	}
	if len(notes) == 0 {
		return text
	}
	if text == "" {
		text = "(no output)"
	}
	return text + "\n\n" + steeringOpen + "\nAdditional messages arrived while this tool was running:\n" + strings.Join(notes, "\n\n") + "\n" + steeringClose
}
