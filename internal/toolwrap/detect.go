package toolwrap

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"agyrelay/internal/conv"
)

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
		if m, ok := matchBrandText(sig, indexed); ok {
			matches = append(matches, m)
			continue
		}
		if m, ok := matchClauses(sig, indexed); ok {
			matches = append(matches, m)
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

// FormatRefusal formats a concise, client-safe refusal message naming the
// matched harness(es) and offending tool(s).
func FormatRefusal(matches []Match) string {
	harnesses := Harnesses(matches)
	var lines []string
	for i, m := range matches {
		if i >= 5 {
			lines = append(lines, fmt.Sprintf("... and %d more", len(matches)-i))
			break
		}
		lines = append(lines, fmt.Sprintf("- tool %q (%s): %s", m.Tool, m.Harness, m.Detail))
	}
	return fmt.Sprintf(
		"request rejected: tool definitions matched '%s' and could not be safely wrapped\n\n%s",
		strings.Join(harnesses, "', '"), strings.Join(lines, "\n"),
	)
}

type indexedTool struct {
	name       string
	foldedDesc string
	// params maps each property name to ALL folded descriptions observed across
	// every occurrence in the schema (deterministic, never overwriting duplicates).
	params map[string][]string
	// fields holds every individual text field separately (name, description,
	// each property name, each description) so brand phrases never match across
	// unrelated concatenated fields.
	fields []string
}

func indexTools(tools []conv.ToolSpec) []indexedTool {
	out := make([]indexedTool, len(tools))
	for i, t := range tools {
		params := map[string][]string{}
		var fields []string
		if fn := foldText(t.Name); fn != "" {
			fields = append(fields, fn)
		}
		fd := foldText(t.Description)
		if fd != "" {
			fields = append(fields, fd)
		}

		if schema, absent, err := decodeSchema(t.Parameters); !absent && err == nil {
			collectSchemaTexts(schema, params, &fields)
		}
		out[i] = indexedTool{
			name:       t.Name,
			foldedDesc: fd,
			params:     params,
			fields:     fields,
		}
	}
	return out
}

// collectSchemaTexts recursively traverses a JSON Schema object, including
// properties, items, composed unions (anyOf/oneOf/allOf), $defs/definitions,
// patternProperties, and conditionals so no description can hide from Stage 2.
func collectSchemaTexts(node map[string]any, params map[string][]string, fields *[]string) {
	if node == nil {
		return
	}
	if desc, ok := node["description"].(string); ok {
		if f := foldText(desc); f != "" {
			*fields = append(*fields, f)
		}
	}

	if props, ok := node["properties"].(map[string]any); ok {
		keys := sortedMapKeys(props)
		for _, k := range keys {
			if fk := foldText(k); fk != "" {
				*fields = append(*fields, fk)
			}
			child, _ := props[k].(map[string]any)
			if child == nil {
				continue
			}
			if desc, ok := child["description"].(string); ok {
				if f := foldText(desc); f != "" {
					params[k] = append(params[k], f)
				}
			}
			collectSchemaTexts(child, params, fields)
		}
	}

	for _, mapKey := range []string{"patternProperties", "$defs", "definitions", "dependentSchemas"} {
		if m, ok := node[mapKey].(map[string]any); ok {
			for _, k := range sortedMapKeys(m) {
				if child, ok := m[k].(map[string]any); ok {
					collectSchemaTexts(child, params, fields)
				}
			}
		}
	}

	for _, listKey := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		if list, ok := node[listKey].([]any); ok {
			for _, elem := range list {
				if child, ok := elem.(map[string]any); ok {
					collectSchemaTexts(child, params, fields)
				}
			}
		}
	}

	for _, singleKey := range []string{"items", "additionalProperties", "not", "if", "then", "else", "contains"} {
		if child, ok := node[singleKey].(map[string]any); ok {
			collectSchemaTexts(child, params, fields)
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

func matchBrandText(sig compiledSignature, tools []indexedTool) (Match, bool) {
	if len(sig.phrases) == 0 && len(sig.words) == 0 {
		return Match{}, false
	}
	for _, t := range tools {
		for _, field := range t.fields {
			for _, phrase := range sig.phrases {
				if strings.Contains(field, phrase) {
					return Match{Harness: sig.name, Tool: t.name, Detail: fmt.Sprintf("matched phrase %q", phrase)}, true
				}
			}
			for _, word := range sig.words {
				if containsWord(field, word) {
					return Match{Harness: sig.name, Tool: t.name, Detail: fmt.Sprintf("matched word %q", word)}, true
				}
			}
		}
	}
	return Match{}, false
}

func matchClauses(sig compiledSignature, tools []indexedTool) (Match, bool) {
	if len(sig.clauses) == 0 {
		return Match{}, false
	}
	matchedTools := make([]string, 0, len(sig.clauses))
	for _, c := range sig.clauses {
		found := ""
		for _, t := range tools {
			if c.tool != "" && t.name != c.tool {
				continue
			}
			if c.param != "" {
				descs := t.params[c.param]
				matched := false
				for _, d := range descs {
					if strings.Contains(d, c.contains) {
						matched = true
						break
					}
				}
				if matched {
					found = t.name
					break
				}
				continue
			}
			if strings.Contains(t.foldedDesc, c.contains) {
				found = t.name
				break
			}
		}
		if found == "" {
			return Match{}, false
		}
		if !slices.Contains(matchedTools, found) {
			matchedTools = append(matchedTools, found)
		}
	}
	return Match{
		Harness: sig.name,
		Tool:    strings.Join(matchedTools, ", "),
		Detail:  "matched harness tool signature",
	}, true
}

// foldText normalizes case and collapses whitespace for substring matching.
func foldText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.TrimRight(b.String(), " ")
}

func containsWord(haystack, word string) bool {
	for start := 0; start <= len(haystack)-len(word); {
		idx := strings.Index(haystack[start:], word)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(word)
		leftOK := pos == 0 || !isWordChar(lastRune(haystack[:pos]))
		rightOK := end == len(haystack) || !isWordChar(firstRune(haystack[end:]))
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func isWordChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

func firstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

func lastRune(s string) rune {
	r, _ := utf8.DecodeLastRuneInString(s)
	return r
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
