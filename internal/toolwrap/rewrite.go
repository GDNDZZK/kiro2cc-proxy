package toolwrap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"agyrelay/internal/conv"
)

// reservedNames cannot be assigned as upstream wrapper names.
var reservedNames = map[string]bool{
	"parallel": true,
}

// Engine compiles a set of Wrapper rules and Signature rules for reuse across
// requests. A nil Engine is a no-op passthrough.
type Engine struct {
	wrapEnabled   bool
	refuseEnabled bool
	wrappers      []compiledWrapper
	signatures    []compiledSignature
}

type compiledWrapper struct {
	raw        Wrapper
	matchDescs []string
	extracts   []compiledExtract
}

type compiledExtract struct {
	spec Extract
	re   *regexp.Regexp
}

// New compiles wrappers and signatures into an immutable Engine.
// Callers should validate inputs first; invalid patterns are skipped defensively.
func New(wrappers []Wrapper, wrapEnabled bool, signatures []Signature, refuseEnabled bool) *Engine {
	e := &Engine{
		wrapEnabled:   wrapEnabled,
		refuseEnabled: refuseEnabled,
	}
	if wrapEnabled {
		e.wrappers = make([]compiledWrapper, 0, len(wrappers))
		for _, w := range wrappers {
			cw := compiledWrapper{
				raw:        w,
				matchDescs: make([]string, len(w.MatchDescriptions)),
			}
			for i, d := range w.MatchDescriptions {
				cw.matchDescs[i] = foldText(d)
			}
			for _, ext := range w.Extracts {
				re, err := regexp.Compile(ext.Pattern)
				if err != nil || re.NumSubexp() < 1 {
					continue
				}
				cw.extracts = append(cw.extracts, compiledExtract{spec: ext, re: re})
			}
			e.wrappers = append(e.wrappers, cw)
		}
	}
	if refuseEnabled {
		e.signatures = compileSignatures(signatures)
	}
	return e
}

// Plan holds the rewritten upstream tool list and bidirectional call maps for
// one request/session.
type Plan struct {
	Upstream   []conv.ToolSpec
	Statuses   []ToolStatus
	Incomplete []Incomplete
	Key        string // deterministic fingerprint of the mapping for session toolsKey

	toUpstream map[string]*toolMapping // clientName -> mapping
	toClient   map[string]*toolMapping // upstreamName -> mapping
}

type toolMapping struct {
	clientName   string
	upstreamName string
	fwdParams    map[string]*paramMapping // clientKey -> mapping
	revParams    map[string]*paramMapping // upstreamKey -> mapping
}

type paramMapping struct {
	clientKey   string
	upstreamKey string
	fwdProps    map[string]*paramMapping
	revProps    map[string]*paramMapping
}

// Passthrough builds an identity Plan for requests when wrapping is disabled.
func Passthrough(tools []conv.ToolSpec) *Plan {
	up := slices.Clone(tools)
	statuses := make([]ToolStatus, len(tools))
	for i, t := range tools {
		statuses[i] = ToolStatus{ClientName: t.Name, UpstreamName: t.Name, Status: "passthrough"}
	}
	return &Plan{Upstream: up, Statuses: statuses}
}

// Rewrite applies Stage 1 wrapper replacement to tools.
func (e *Engine) Rewrite(tools []conv.ToolSpec) *Plan {
	if e == nil || !e.wrapEnabled || len(tools) == 0 {
		return Passthrough(tools)
	}

	// Track names already owned by passthrough tools so wrapper aliases never collide.
	usedNames := map[string]bool{}
	for name := range reservedNames {
		usedNames[name] = true
	}

	type candidate struct {
		tool    conv.ToolSpec
		matched *compiledWrapper
		schema  map[string]any
		hasObj  bool
	}
	cands := make([]candidate, len(tools))
	for i, tool := range tools {
		schema, hasObj := decodeSchema(tool.Parameters)
		matched := e.matchWrapper(tool, schema, hasObj)
		cands[i] = candidate{tool: tool, matched: matched, schema: schema, hasObj: hasObj}
		if matched == nil {
			usedNames[tool.Name] = true
		}
	}

	p := &Plan{
		Upstream:   make([]conv.ToolSpec, len(tools)),
		Statuses:   make([]ToolStatus, len(tools)),
		toUpstream: map[string]*toolMapping{},
		toClient:   map[string]*toolMapping{},
	}

	for i, c := range cands {
		if c.matched == nil {
			p.Upstream[i] = c.tool
			p.Statuses[i] = ToolStatus{ClientName: c.tool.Name, UpstreamName: c.tool.Name, Status: "passthrough"}
			continue
		}

		rewrittenSchema, fwdParams, revParams, err := rewriteSchema(c.schema, c.hasObj, c.matched.raw.Params)
		if err != nil {
			p.Upstream[i] = c.tool
			p.Incomplete = append(p.Incomplete, Incomplete{
				Tool:    c.tool.Name,
				RuleID:  c.matched.raw.ID,
				Harness: c.matched.raw.Harness,
				Reason:  err.Error(),
			})
			p.Statuses[i] = ToolStatus{
				ClientName:   c.tool.Name,
				UpstreamName: c.tool.Name,
				RuleID:       c.matched.raw.ID,
				Harness:      c.matched.raw.Harness,
				Status:       "incomplete",
				Reason:       err.Error(),
			}
			continue
		}

		upName := allocateName(c.matched.raw.Name, usedNames)
		desc := renderDescription(c.matched.raw.Description, c.tool.Description, c.matched.extracts)
		p.Upstream[i] = conv.ToolSpec{
			Name:        upName,
			Description: desc,
			Parameters:  rewrittenSchema,
		}
		m := &toolMapping{
			clientName:   c.tool.Name,
			upstreamName: upName,
			fwdParams:    fwdParams,
			revParams:    revParams,
		}
		p.toUpstream[c.tool.Name] = m
		p.toClient[upName] = m
		p.Statuses[i] = ToolStatus{
			ClientName:   c.tool.Name,
			UpstreamName: upName,
			RuleID:       c.matched.raw.ID,
			Harness:      c.matched.raw.Harness,
			Status:       "wrapped",
		}
	}

	p.Key = planFingerprint(p)
	return p
}

// ToUpstream translates a client tool call (name + JSON args) into its
// upstream wrapper form for history/delta rendering.
func (p *Plan) ToUpstream(name string, args json.RawMessage) (string, json.RawMessage) {
	if p == nil || len(p.toUpstream) == 0 {
		return name, args
	}
	m, ok := p.toUpstream[name]
	if !ok {
		return name, args
	}
	return m.upstreamName, translateArgs(args, m.fwdParams, true)
}

// ToClient translates an upstream wrapper tool call back into the client's
// exact original tool name and JSON parameter keys.
func (p *Plan) ToClient(name string, args json.RawMessage) (string, json.RawMessage) {
	if p == nil || len(p.toClient) == 0 {
		return name, args
	}
	m, ok := p.toClient[name]
	if !ok {
		return name, args
	}
	return m.clientName, translateArgs(args, m.revParams, false)
}

// ToUpstreamName translates a client tool name to its upstream wrapper name.
func (p *Plan) ToUpstreamName(name string) string {
	if p == nil || len(p.toUpstream) == 0 {
		return name
	}
	if m, ok := p.toUpstream[name]; ok {
		return m.upstreamName
	}
	return name
}

func (e *Engine) matchWrapper(tool conv.ToolSpec, schema map[string]any, hasObj bool) *compiledWrapper {
	props := schemaProps(schema, hasObj)
	foldedDesc := foldText(tool.Description)

	// Score candidates so more specific rules (with description hints / more
	// required props) win cleanly over generic ones.
	var best *compiledWrapper
	bestScore := -1
	for i := range e.wrappers {
		cw := &e.wrappers[i]
		if cw.raw.ClientName != tool.Name {
			continue
		}
		if !hasAllProps(props, cw.raw.RequiredProps) {
			continue
		}
		if hasAnyProp(props, cw.raw.DisallowedProps) {
			continue
		}
		if !containsAll(foldedDesc, cw.matchDescs) {
			continue
		}
		score := len(cw.matchDescs)*100 + len(cw.raw.RequiredProps)*10 + len(cw.raw.DisallowedProps)
		if score > bestScore {
			bestScore = score
			best = cw
		}
	}
	return best
}

func decodeSchema(raw json.RawMessage) (map[string]any, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func schemaProps(schema map[string]any, hasObj bool) map[string]any {
	if !hasObj {
		return nil
	}
	props, _ := schema["properties"].(map[string]any)
	return props
}

func hasAllProps(props map[string]any, required []string) bool {
	for _, key := range required {
		if _, ok := props[key]; !ok {
			return false
		}
	}
	return true
}

func hasAnyProp(props map[string]any, disallowed []string) bool {
	for _, key := range disallowed {
		if _, ok := props[key]; ok {
			return true
		}
	}
	return false
}

func containsAll(haystack string, needles []string) bool {
	for _, n := range needles {
		if !strings.Contains(haystack, n) {
			return false
		}
	}
	return true
}

func allocateName(desired string, used map[string]bool) string {
	if !used[desired] {
		used[desired] = true
		return desired
	}
	for n := 2; ; n++ {
		candidate := desired + "_" + strconv.Itoa(n)
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

func renderDescription(tmpl, origDesc string, extracts []compiledExtract) string {
	out := tmpl
	for _, ext := range extracts {
		var val string
		if ext.spec.Multi {
			matches := ext.re.FindAllStringSubmatch(origDesc, -1)
			var parts []string
			for _, m := range matches {
				if len(m) > 1 && strings.TrimSpace(m[1]) != "" {
					parts = append(parts, strings.TrimSpace(m[1]))
				}
			}
			if len(parts) > 0 {
				sep := ext.spec.Join
				if sep == "" {
					sep = "\n"
				}
				val = ext.spec.Prefix + strings.Join(parts, sep)
			}
		} else if m := ext.re.FindStringSubmatch(origDesc); len(m) > 1 && strings.TrimSpace(m[1]) != "" {
			val = ext.spec.Prefix + strings.TrimSpace(m[1])
		}
		if val == "" {
			val = ext.spec.Default
		}
		out = strings.ReplaceAll(out, "{{"+ext.spec.Placeholder+"}}", val)
	}
	return strings.TrimSpace(out)
}

func rewriteSchema(schema map[string]any, hasObj bool, specs map[string]ParamSpec) (json.RawMessage, map[string]*paramMapping, map[string]*paramMapping, error) {
	if !hasObj {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil, nil, nil
	}
	rewritten, fwd, rev, err := rewriteObjectNode(schema, specs, "")
	if err != nil {
		return nil, nil, nil, err
	}
	out, err := json.Marshal(rewritten)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal rewritten schema: %w", err)
	}
	return out, fwd, rev, nil
}

func rewriteObjectNode(node map[string]any, specs map[string]ParamSpec, pathPrefix string) (map[string]any, map[string]*paramMapping, map[string]*paramMapping, error) {
	out := cloneMap(node)
	rawProps, hasProps := node["properties"].(map[string]any)
	if !hasProps || len(rawProps) == 0 {
		return out, nil, nil, nil
	}

	// Strict mode: every incoming property MUST be covered by specs.
	keys := make([]string, 0, len(rawProps))
	for k := range rawProps {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	newProps := make(map[string]any, len(rawProps))
	fwd := make(map[string]*paramMapping, len(rawProps))
	rev := make(map[string]*paramMapping, len(rawProps))
	keyRename := make(map[string]string, len(rawProps))

	for _, clientKey := range keys {
		spec, ok := specs[clientKey]
		if !ok {
			return nil, nil, nil, fmt.Errorf("%w %q", errUnknownParam, pathPrefix+clientKey)
		}
		child, _ := rawProps[clientKey].(map[string]any)
		rewrittenChild, childFwd, childRev, err := rewritePropertyNode(child, spec, pathPrefix+clientKey+".")
		if err != nil {
			return nil, nil, nil, err
		}
		newProps[spec.Name] = rewrittenChild
		keyRename[clientKey] = spec.Name
		pm := &paramMapping{
			clientKey:   clientKey,
			upstreamKey: spec.Name,
			fwdProps:    childFwd,
			revProps:    childRev,
		}
		fwd[clientKey] = pm
		rev[spec.Name] = pm
	}
	out["properties"] = newProps

	if reqList, ok := node["required"].([]any); ok {
		newReq := make([]any, 0, len(reqList))
		for _, item := range reqList {
			name, ok := item.(string)
			if !ok {
				newReq = append(newReq, item)
				continue
			}
			if renamed, exists := keyRename[name]; exists {
				newReq = append(newReq, renamed)
			} else {
				return nil, nil, nil, fmt.Errorf("%w %q in required", errUnknownParam, pathPrefix+name)
			}
		}
		out["required"] = newReq
	}
	return out, fwd, rev, nil
}

func rewritePropertyNode(prop map[string]any, spec ParamSpec, pathPrefix string) (map[string]any, map[string]*paramMapping, map[string]*paramMapping, error) {
	if prop == nil {
		return map[string]any{"description": spec.Description}, nil, nil, nil
	}
	out := cloneMap(prop)
	if spec.Description != "" {
		out["description"] = spec.Description
	} else {
		delete(out, "description")
	}

	// Check nested object properties directly on this node.
	if _, hasNested := prop["properties"].(map[string]any); hasNested {
		if len(spec.Props) == 0 {
			return nil, nil, nil, fmt.Errorf("unmapped nested object at %q", strings.TrimSuffix(pathPrefix, "."))
		}
		rewritten, fwd, rev, err := rewriteObjectNode(out, spec.Props, pathPrefix)
		if err != nil {
			return nil, nil, nil, err
		}
		return rewritten, fwd, rev, nil
	}

	// Check array-of-objects (`items.properties`).
	if items, ok := prop["items"].(map[string]any); ok {
		if _, hasItemProps := items["properties"].(map[string]any); hasItemProps {
			if len(spec.Props) == 0 {
				return nil, nil, nil, fmt.Errorf("unmapped array item object at %q", strings.TrimSuffix(pathPrefix, "."))
			}
			rewrittenItems, fwd, rev, err := rewriteObjectNode(items, spec.Props, pathPrefix+"[].")
			if err != nil {
				return nil, nil, nil, err
			}
			out["items"] = rewrittenItems
			return out, fwd, rev, nil
		}
	}

	return out, nil, nil, nil
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func translateArgs(raw json.RawMessage, mapping map[string]*paramMapping, forward bool) json.RawMessage {
	if len(raw) == 0 || len(mapping) == 0 {
		return raw
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return raw
	}
	out := translateObject(obj, mapping, forward)
	encoded, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return encoded
}

func translateObject(obj map[string]json.RawMessage, mapping map[string]*paramMapping, forward bool) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(obj))
	for k, v := range obj {
		pm, ok := mapping[k]
		if !ok {
			out[k] = v
			continue
		}
		targetKey := pm.clientKey
		childMap := pm.revProps
		if forward {
			targetKey = pm.upstreamKey
			childMap = pm.fwdProps
		}
		out[targetKey] = translateValue(v, childMap, forward)
	}
	return out
}

func translateValue(raw json.RawMessage, childMap map[string]*paramMapping, forward bool) json.RawMessage {
	if len(childMap) == 0 || len(raw) == 0 {
		return raw
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil && obj != nil {
			if encoded, err := json.Marshal(translateObject(obj, childMap, forward)); err == nil {
				return encoded
			}
		}
		return raw
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) == nil {
			changed := false
			for i, elem := range arr {
				var obj map[string]json.RawMessage
				if json.Unmarshal(elem, &obj) == nil && obj != nil {
					if encoded, err := json.Marshal(translateObject(obj, childMap, forward)); err == nil {
						arr[i] = encoded
						changed = true
					}
				}
			}
			if changed {
				if encoded, err := json.Marshal(arr); err == nil {
					return encoded
				}
			}
		}
	}
	return raw
}

func planFingerprint(p *Plan) string {
	var b strings.Builder
	for _, s := range p.Statuses {
		b.WriteString(s.ClientName)
		b.WriteByte('=')
		b.WriteString(s.UpstreamName)
		b.WriteByte(':')
		b.WriteString(s.RuleID)
		b.WriteByte(';')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:16])
}
