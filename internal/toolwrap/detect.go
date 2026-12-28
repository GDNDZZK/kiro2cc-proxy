package toolwrap

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"agyrelay/internal/conv"
	"agyrelay/internal/sysprompt"
)

const maxRefusalEntries = 5

type compiledSignature struct {
	name    string
	phrases []string
	words   []string
	clauses []compiledClause
}

type compiledClause struct {
	tool     string
	param    string
	contains string
}

func compileSignatures(sigs []Signature) []compiledSignature {
	out := make([]compiledSignature, 0, len(sigs))
	for _, s := range sigs {
		cs := compiledSignature{name: s.Name}
		for _, p := range s.Phrases {
			if f := foldText(p); f != "" {
				cs.phrases = append(cs.phrases, f)
			}
		}
		for _, w := range s.Words {
			if f := foldText(w); f != "" {
				cs.words = append(cs.words, f)
			}
		}
		for _, c := range s.Clauses {
			if f := foldText(c.Contains); f != "" {
				cs.clauses = append(cs.clauses, compiledClause{
					tool:     c.Tool,
					param:    c.Param,
					contains: f,
				})
			}
		}
		out = append(out, cs)
	}
	return out
}

// Check runs Stage 2 fail-closed verification against a Plan:
//  1. Any tool marked Incomplete during Stage 1 is reported immediately.
//  2. Every post-wrap Upstream tool (name, description, and every nested
//     schema property name/description across composed/referenced nodes) is
//     checked deterministically per field against compiled refusal signatures.
func (e *Engine) Check(plan *Plan) []Match {
	if e == nil || !e.refuseEnabled || plan == nil {
		return nil
	}
	var matches []Match
	for _, inc := range plan.Incomplete {
		matches = append(matches, Match{
			Harness: inc.Harness,
			Tool:    inc.Tool,
			Detail:  fmt.Sprintf("wrapper %s incomplete: %s", inc.RuleID, inc.Reason),
		})
	}

	if len(plan.Upstream) == 0 || len(e.signatures) == 0 {
		return matches
	}

	indexed := indexTools(plan.Upstream)
	for _, sig := range e.signatures {
		if ms := matchBrandText(sig, indexed); len(ms) > 0 {
			matches = append(matches, ms...)
			continue
		}
		if ms := matchClauses(sig, indexed); len(ms) > 0 {
			matches = append(matches, ms...)
		}
	}
	return matches
}

// Harnesses returns the deduplicated harness names from matches in order.
func Harnesses(matches []Match) []string {
	var out []string
	for _, m := range matches {
		if m.Harness != "" && !slices.Contains(out, m.Harness) {
			out = append(out, m.Harness)
		}
	}
	return out
}

// FormatRefusal formats a client-safe refusal message using the same >> <<
// excerpt convention as sysprompt.Excerpts so callers can see the exact text
// that matched inside their tool definitions.
func FormatRefusal(matches []Match) string {
	if len(matches) == 0 {
		return ""
	}
	harnesses := Harnesses(matches)
	var plain []string
	var excerpts []string
	omitted := 0
	shown := 0

	for _, m := range matches {
		if shown >= maxRefusalEntries {
			omitted++
			continue
		}
		shown++
		if m.Excerpt != "" {
			loc := fmt.Sprintf("tool %q", m.Tool)
			if m.Field != "" {
				loc += " " + m.Field
			}
			excerpts = append(excerpts, fmt.Sprintf("%s (%s):\n%s", loc, m.Harness, m.Excerpt))
			continue
		}
		plain = append(plain, fmt.Sprintf("- tool %q (%s): %s", m.Tool, m.Harness, m.Detail))
	}

	var sections []string
	if len(plain) > 0 {
		sections = append(sections, strings.Join(plain, "\n"))
	}
	if len(excerpts) > 0 {
		sections = append(sections, "matched text (marked with >> <<):\n\n"+strings.Join(excerpts, "\n\n"))
	}
	if omitted > 0 {
		sections = append(sections, fmt.Sprintf("and %d more", omitted))
	}
	return fmt.Sprintf(
		"request rejected: tool definitions matched '%s' and could not be safely wrapped\n\n%s",
		strings.Join(harnesses, "', '"), strings.Join(sections, "\n\n"),
	)
}

type foldedSpan struct {
	text string
	// from[i] and to[i] delimit the original bytes that produced text[i].
	from, to []int
}

type indexedField struct {
	label    string
	original string
	folded   foldedSpan
}

type indexedTool struct {
	name string
	desc indexedField
	// params maps each property name to ALL description fields observed across
	// every occurrence in the schema (deterministic, never overwriting duplicates).
	params map[string][]indexedField
	// fields holds every individual text field separately (name, description,
	// each property name, each description) so brand phrases never match across
	// unrelated concatenated fields.
	fields []indexedField
}

func makeIndexedField(label, original string) (indexedField, bool) {
	f := foldWithSpans(original)
	if f.text == "" {
		return indexedField{}, false
	}
	return indexedField{label: label, original: original, folded: f}, true
}

func indexTools(tools []conv.ToolSpec) []indexedTool {
	out := make([]indexedTool, len(tools))
	for i, t := range tools {
		params := map[string][]indexedField{}
		var fields []indexedField
		if f, ok := makeIndexedField("name", t.Name); ok {
			fields = append(fields, f)
		}
		descField, hasDesc := makeIndexedField("description", t.Description)
		if hasDesc {
			fields = append(fields, descField)
		}

		if schema, absent, err := decodeSchema(t.Parameters); !absent && err == nil {
			collectSchemaTexts(schema, "", "", params, &fields)
		}
		out[i] = indexedTool{
			name:   t.Name,
			desc:   descField,
			params: params,
			fields: fields,
		}
	}
	return out
}

// collectSchemaTexts recursively traverses a JSON Schema object, including
// properties, items, composed unions (anyOf/oneOf/allOf), $defs/definitions,
// patternProperties, and conditionals so no description can hide from Stage 2.
func collectSchemaTexts(node map[string]any, path, propKey string, params map[string][]indexedField, fields *[]indexedField) {
	if node == nil {
		return
	}
	if desc, ok := node["description"].(string); ok {
		label := "schema description"
		if path != "" {
			label = fmt.Sprintf("param %q", path)
		}
		if f, ok := makeIndexedField(label, desc); ok {
			*fields = append(*fields, f)
			if propKey != "" {
				params[propKey] = append(params[propKey], f)
			}
		}
	}

	if props, ok := node["properties"].(map[string]any); ok {
		for _, k := range sortedMapKeys(props) {
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			if f, ok := makeIndexedField(fmt.Sprintf("param %q name", childPath), k); ok {
				*fields = append(*fields, f)
			}
			if child, ok := props[k].(map[string]any); ok {
				collectSchemaTexts(child, childPath, k, params, fields)
			}
		}
	}

	for _, mapKey := range []string{"patternProperties", "$defs", "definitions", "dependentSchemas"} {
		if m, ok := node[mapKey].(map[string]any); ok {
			for _, k := range sortedMapKeys(m) {
				if child, ok := m[k].(map[string]any); ok {
					collectSchemaTexts(child, path, "", params, fields)
				}
			}
		}
	}

	for _, listKey := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		if list, ok := node[listKey].([]any); ok {
			for _, elem := range list {
				if child, ok := elem.(map[string]any); ok {
					collectSchemaTexts(child, path, "", params, fields)
				}
			}
		}
	}

	for _, singleKey := range []string{"items", "additionalProperties", "not", "if", "then", "else", "contains"} {
		if child, ok := node[singleKey].(map[string]any); ok {
			collectSchemaTexts(child, path, "", params, fields)
		}
	}
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

type matchedSpan struct {
	start  int
	end    int
	detail string
}

func matchBrandText(sig compiledSignature, tools []indexedTool) []Match {
	if len(sig.phrases) == 0 && len(sig.words) == 0 {
		return nil
	}
	var out []Match
	for _, t := range tools {
		for _, field := range t.fields {
			spans := findFieldBrandSpans(sig, field)
			if len(spans) == 0 {
				continue
			}
			sysMatches := make([]sysprompt.Match, len(spans))
			for i, sp := range spans {
				sysMatches[i] = sysprompt.Match{Start: sp.start, End: sp.end}
			}
			for _, excerpt := range sysprompt.QuoteExcerpts(field.original, sysMatches) {
				out = append(out, Match{
					Harness: sig.name,
					Tool:    t.name,
					Field:   field.label,
					Detail:  spans[0].detail,
					Excerpt: excerpt,
				})
			}
		}
	}
	return out
}

func findFieldBrandSpans(sig compiledSignature, field indexedField) []matchedSpan {
	var raw []matchedSpan
	for _, phrase := range sig.phrases {
		for _, sp := range findAllSpans(field.folded, phrase, false) {
			raw = append(raw, matchedSpan{
				start:  sp[0],
				end:    sp[1],
				detail: fmt.Sprintf("matched phrase %q", phrase),
			})
		}
	}
	for _, word := range sig.words {
		for _, sp := range findAllSpans(field.folded, word, true) {
			raw = append(raw, matchedSpan{
				start:  sp[0],
				end:    sp[1],
				detail: fmt.Sprintf("matched word %q", word),
			})
		}
	}
	if len(raw) == 0 {
		return nil
	}
	slices.SortStableFunc(raw, func(a, b matchedSpan) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(b.end, a.end))
	})
	kept := raw[:0]
	for _, m := range raw {
		if len(kept) > 0 && m.start < kept[len(kept)-1].end {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

func matchClauses(sig compiledSignature, tools []indexedTool) []Match {
	if len(sig.clauses) == 0 {
		return nil
	}
	out := make([]Match, 0, len(sig.clauses))
	for _, c := range sig.clauses {
		m, ok := matchClause(sig.name, c, tools)
		if !ok {
			return nil
		}
		out = append(out, m)
	}
	return out
}

func matchClause(sigName string, c compiledClause, tools []indexedTool) (Match, bool) {
	for _, t := range tools {
		if c.tool != "" && t.name != c.tool {
			continue
		}
		candidates := []indexedField{t.desc}
		if c.param != "" {
			candidates = t.params[c.param]
		}
		for _, field := range candidates {
			if spans := findAllSpans(field.folded, c.contains, false); len(spans) > 0 {
				return Match{
					Harness: sigName,
					Tool:    t.name,
					Field:   field.label,
					Detail:  "matched harness tool signature",
					Excerpt: quoteFirstExcerpt(field.original, spans),
				}, true
			}
		}
	}
	return Match{}, false
}

func findAllSpans(f foldedSpan, needle string, wholeWord bool) [][2]int {
	if needle == "" || len(f.text) < len(needle) {
		return nil
	}
	var spans [][2]int
	for from := 0; from <= len(f.text)-len(needle); {
		idx := strings.Index(f.text[from:], needle)
		if idx < 0 {
			break
		}
		pos := from + idx
		posEnd := pos + len(needle)
		if wholeWord && !sysprompt.StandsAlone(f.text, pos, posEnd) {
			from = pos + 1
			continue
		}
		spans = append(spans, [2]int{f.from[pos], f.to[posEnd-1]})
		from = posEnd
	}
	return spans
}

func quoteFirstExcerpt(original string, spans [][2]int) string {
	sysMatches := make([]sysprompt.Match, len(spans))
	for i, sp := range spans {
		sysMatches[i] = sysprompt.Match{Start: sp[0], End: sp[1]}
	}
	quoted := sysprompt.QuoteExcerpts(original, sysMatches)
	if len(quoted) == 0 {
		return ""
	}
	return quoted[0]
}

// foldText normalizes case and collapses whitespace for substring matching
// without allocating byte-span maps. Must produce the exact same text as
// foldWithSpans(s).text.
func foldText(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	pendingSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if out.Len() > 0 {
				pendingSpace = true
			}
			continue
		}
		if pendingSpace {
			out.WriteByte(' ')
			pendingSpace = false
		}
		out.WriteRune(unicode.ToLower(r))
	}
	return out.String()
}

// foldWithSpans lowercases text and collapses whitespace runs to one space while
// remembering the exact byte span in original that produced each folded byte.
// Unlike sysprompt.fold, underscores are preserved so tool/env identifiers such
// as "opencode_" and "$DSH_" remain distinct from bare words.
func foldWithSpans(original string) foldedSpan {
	var out strings.Builder
	out.Grow(len(original))
	f := foldedSpan{
		from: make([]int, 0, len(original)),
		to:   make([]int, 0, len(original)),
	}
	emit := func(r rune, from, to int) {
		before := out.Len()
		out.WriteRune(r)
		for ; before < out.Len(); before++ {
			f.from = append(f.from, from)
			f.to = append(f.to, to)
		}
	}

	spaceFrom, spaceTo := -1, -1
	for i := 0; i < len(original); {
		r, size := utf8.DecodeRuneInString(original[i:])
		if unicode.IsSpace(r) {
			if out.Len() > 0 && spaceFrom < 0 {
				spaceFrom, spaceTo = i, i+size
			}
			i += size
			continue
		}
		if spaceFrom >= 0 {
			emit(' ', spaceFrom, spaceTo)
			spaceFrom = -1
		}
		emit(unicode.ToLower(r), i, i+size)
		i += size
	}
	f.text = out.String()
	return f
}

// PreviewResult summarizes how tools would be rewritten and checked by Engine.
type PreviewResult struct {
	Upstream   []conv.ToolSpec `json:"upstream"`
	Statuses   []ToolStatus    `json:"statuses"`
	Incomplete []Incomplete    `json:"incomplete,omitempty"`
	Matches    []Match         `json:"matches,omitempty"`
	Refused    bool            `json:"refused"`
	RefusalMsg string          `json:"refusal_msg,omitempty"`
}

// Preview runs Stage 1 + Stage 2 on tools without side effects (for admin UI live diff).
func (e *Engine) Preview(tools []conv.ToolSpec) PreviewResult {
	plan := e.Rewrite(tools)
	matches := e.Check(plan)
	res := PreviewResult{
		Upstream:   plan.Upstream,
		Statuses:   plan.Statuses,
		Incomplete: plan.Incomplete,
		Matches:    matches,
		Refused:    len(matches) > 0,
	}
	if res.Refused {
		res.RefusalMsg = FormatRefusal(matches)
	}
	return res
}
