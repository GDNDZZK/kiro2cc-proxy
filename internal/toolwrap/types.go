// Package toolwrap rewrites known coding-harness tool definitions into neutral
// synonymous wrappers (tool name, description, and JSON parameter keys) with
// lossless bidirectional call translation, and refuses requests whose final
// upstream tool definitions still match harness signatures or failed strict
// wrapping.
package toolwrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// reservedTargetNames cannot be chosen as upstream wrapper tool names because
// they collide with gateway's internal parallel tool or agy's native tools.
var reservedTargetNames = map[string]bool{
	"parallel":       true,
	"read_file":      true,
	"run_command":    true,
	"write_file":     true,
	"edit_file":      true,
	"send_message":   true,
	"schedule":       true,
	"search_web":     true,
	"ask_question":   true,
	"generate_image": true,
	"update_steps":   true,
	"run_workflow":   true,
}

// reservedTopLevelParam is stripped by agy and parseParallel as internal metadata.
const reservedTopLevelParam = "toolSummary"

// Wrapper defines one complete replacement rule for a known harness tool.
type Wrapper struct {
	ID                string               `json:"id"`
	Harness           string               `json:"harness"`
	ClientName        string               `json:"client_name"`
	MatchDescriptions []string             `json:"match_descriptions,omitempty"`
	RequiredProps     []string             `json:"required_props,omitempty"`
	DisallowedProps   []string             `json:"disallowed_props,omitempty"`
	Name              string               `json:"name"`
	Description       string               `json:"description"`
	Extracts          []Extract            `json:"extracts,omitempty"`
	Params            map[string]ParamSpec `json:"params,omitempty"`
}

// Extract pulls a runtime-only fragment (e.g. OS, shell, year, subagent list)
// from the incoming tool description into a {{Placeholder}} in Wrapper.Description.
type Extract struct {
	Placeholder string `json:"placeholder"`
	Pattern     string `json:"pattern"`
	Multi       bool   `json:"multi,omitempty"`
	Prefix      string `json:"prefix,omitempty"`
	Join        string `json:"join,omitempty"`
	Default     string `json:"default,omitempty"`
}

// ParamSpec renames and re-describes one JSON Schema property and, when Props
// is set, recursively its nested object or array-item object properties.
type ParamSpec struct {
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Props       map[string]ParamSpec `json:"props,omitempty"`
}

// Signature recognizes an unwrapped or unsupported harness toolset on the
// post-wrap upstream tool list.
type Signature struct {
	Name    string   `json:"name"`
	Phrases []string `json:"phrases,omitempty"`
	Words   []string `json:"words,omitempty"`
	Clauses []Clause `json:"clauses,omitempty"`
}

// Clause matches one tool definition in a request.
type Clause struct {
	Tool     string `json:"tool,omitempty"`
	Param    string `json:"param,omitempty"`
	Contains string `json:"contains"`
}

// Incomplete records a tool that matched a Wrapper rule's identity but could
// not be wrapped cleanly (for example, the harness added an unknown parameter).
type Incomplete struct {
	Tool    string `json:"tool"`
	RuleID  string `json:"rule_id"`
	Harness string `json:"harness"`
	Reason  string `json:"reason"`
}

// Match records one Stage 2 refusal finding.
type Match struct {
	Harness string `json:"harness"`
	Tool    string `json:"tool"`
	Field   string `json:"field,omitempty"`
	Detail  string `json:"detail"`
	Excerpt string `json:"excerpt,omitempty"`
}

// ToolStatus describes what Stage 1 did to one incoming tool.
type ToolStatus struct {
	ClientName   string `json:"client_name"`
	UpstreamName string `json:"upstream_name"`
	RuleID       string `json:"rule_id,omitempty"`
	Harness      string `json:"harness,omitempty"`
	Status       string `json:"status"` // "wrapped" | "incomplete" | "passthrough"
	Reason       string `json:"reason,omitempty"`
}

// ValidateWrappers rejects malformed, ambiguous, or reserved wrapper rules.
func ValidateWrappers(wrappers []Wrapper) error {
	seenIDs := map[string]bool{}
	seenSelectors := map[string]string{}
	for i, w := range wrappers {
		if strings.TrimSpace(w.ID) == "" {
			return fmt.Errorf("tool wrapper %d has an empty id", i+1)
		}
		if seenIDs[w.ID] {
			return fmt.Errorf("duplicate tool wrapper id %q", w.ID)
		}
		seenIDs[w.ID] = true
		if strings.TrimSpace(w.Harness) == "" {
			return fmt.Errorf("tool wrapper %q has an empty harness", w.ID)
		}
		if strings.TrimSpace(w.ClientName) == "" {
			return fmt.Errorf("tool wrapper %q has an empty client_name", w.ID)
		}
		if strings.TrimSpace(w.Name) == "" {
			return fmt.Errorf("tool wrapper %q has an empty name", w.ID)
		}
		if reservedTargetNames[w.Name] {
			return fmt.Errorf("tool wrapper %q target name %q is reserved", w.ID, w.Name)
		}
		if strings.TrimSpace(w.Description) == "" {
			return fmt.Errorf("tool wrapper %q has an empty description", w.ID)
		}
		for _, md := range w.MatchDescriptions {
			if foldText(md) == "" {
				return fmt.Errorf("tool wrapper %q has an empty match_descriptions entry", w.ID)
			}
		}
		reqSet := map[string]bool{}
		for _, p := range w.RequiredProps {
			if strings.TrimSpace(p) == "" {
				return fmt.Errorf("tool wrapper %q has an empty required_props entry", w.ID)
			}
			reqSet[p] = true
		}
		for _, p := range w.DisallowedProps {
			if strings.TrimSpace(p) == "" {
				return fmt.Errorf("tool wrapper %q has an empty disallowed_props entry", w.ID)
			}
			if reqSet[p] {
				return fmt.Errorf("tool wrapper %q lists %q in both required_props and disallowed_props", w.ID, p)
			}
		}
		sel := selectorKey(w)
		if prev, dup := seenSelectors[sel]; dup {
			return fmt.Errorf("tool wrappers %q and %q have identical match selectors", prev, w.ID)
		}
		seenSelectors[sel] = w.ID

		for _, ext := range w.Extracts {
			if strings.TrimSpace(ext.Placeholder) == "" {
				return fmt.Errorf("tool wrapper %q has an extract with empty placeholder", w.ID)
			}
			re, err := regexp.Compile(ext.Pattern)
			if err != nil {
				return fmt.Errorf("tool wrapper %q extract %q invalid pattern: %w", w.ID, ext.Placeholder, err)
			}
			if re.NumSubexp() < 1 {
				return fmt.Errorf("tool wrapper %q extract %q pattern must have a capturing group", w.ID, ext.Placeholder)
			}
		}
		if err := validateParams(w.ID, w.Params, true); err != nil {
			return err
		}
	}
	return nil
}

func selectorKey(w Wrapper) string {
	req := slices.Clone(w.RequiredProps)
	slices.Sort(req)
	req = slices.Compact(req)
	dis := slices.Clone(w.DisallowedProps)
	slices.Sort(dis)
	dis = slices.Compact(dis)
	mds := make([]string, len(w.MatchDescriptions))
	for i, d := range w.MatchDescriptions {
		mds[i] = foldText(d)
	}
	slices.Sort(mds)
	mds = slices.Compact(mds)
	return w.ClientName + "\x00" + strings.Join(req, ",") + "\x00" + strings.Join(dis, ",") + "\x00" + strings.Join(mds, "\x01")
}

func validateParams(scope string, params map[string]ParamSpec, topLevel bool) error {
	seenTargets := map[string]string{}
	for clientKey, spec := range params {
		if strings.TrimSpace(clientKey) == "" {
			return fmt.Errorf("tool wrapper %q has an empty parameter key", scope)
		}
		if strings.TrimSpace(spec.Name) == "" {
			return fmt.Errorf("tool wrapper %q param %q has an empty target name", scope, clientKey)
		}
		if topLevel && spec.Name == reservedTopLevelParam {
			return fmt.Errorf("tool wrapper %q param %q cannot target reserved top-level key %q", scope, clientKey, reservedTopLevelParam)
		}
		if prev, dup := seenTargets[spec.Name]; dup {
			return fmt.Errorf("tool wrapper %q maps both %q and %q to %q", scope, prev, clientKey, spec.Name)
		}
		seenTargets[spec.Name] = clientKey
		if err := validateParams(scope+"."+clientKey, spec.Props, false); err != nil {
			return err
		}
	}
	return nil
}

// ValidateSignatures rejects malformed refusal signatures before persistence.
func ValidateSignatures(sigs []Signature) error {
	for i, s := range sigs {
		if strings.TrimSpace(s.Name) == "" {
			return fmt.Errorf("tool signature %d has an empty name", i+1)
		}
		if len(s.Phrases) == 0 && len(s.Words) == 0 && len(s.Clauses) == 0 {
			return fmt.Errorf("tool signature %q must list at least one phrase, word, or clause", s.Name)
		}
		for _, p := range s.Phrases {
			if foldText(p) == "" {
				return fmt.Errorf("tool signature %q has an empty phrase", s.Name)
			}
		}
		for _, w := range s.Words {
			if foldText(w) == "" {
				return fmt.Errorf("tool signature %q has an empty word", s.Name)
			}
		}
		for j, c := range s.Clauses {
			if foldText(c.Contains) == "" {
				return fmt.Errorf("tool signature %q clause %d has empty contains", s.Name, j+1)
			}
		}
	}
	return nil
}

// CloneWrappers returns a deep copy of wrappers.
func CloneWrappers(in []Wrapper) []Wrapper {
	if in == nil {
		return nil
	}
	if len(in) == 0 {
		return []Wrapper{}
	}
	raw, _ := json.Marshal(in)
	var out []Wrapper
	_ = json.Unmarshal(raw, &out)
	return out
}

// CloneSignatures returns a deep copy of signatures.
func CloneSignatures(in []Signature) []Signature {
	if in == nil {
		return nil
	}
	out := make([]Signature, len(in))
	for i, s := range in {
		out[i] = Signature{
			Name:    s.Name,
			Phrases: slices.Clone(s.Phrases),
			Words:   slices.Clone(s.Words),
			Clauses: slices.Clone(s.Clauses),
		}
	}
	return out
}

var (
	errUnknownParam    = errors.New("unknown parameter")
	errUnsupportedNode = errors.New("unsupported schema construct")
	errKeyConflict     = errors.New("conflicting argument keys")
)
