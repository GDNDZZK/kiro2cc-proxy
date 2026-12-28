package toolwrap

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"agyrelay/internal/conv"
)

const maxRenderedDescBytes = 16 * 1024

// unsupportedSchemaKeywords cannot be rewritten losslessly without full JSON
// Schema resolution; when present inside a matched tool (or containing nested
// object/required/description fields), strict wrapping marks the tool Incomplete.
var unsupportedDirectKeywords = []string{
	"$ref", "$defs", "definitions", "patternProperties",
	"dependentRequired", "dependentSchemas", "prefixItems",
	"not", "if", "then", "else", "contains",
}

var composedKeywords = []string{"anyOf", "oneOf", "allOf"}

// Engine compiles a set of Wrapper rules and Signature rules for reuse across
// requests. All owned data is deep-copied on construction so Engine is
// immutable and safe for concurrent use.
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

// New compiles immutable deep copies of wrappers and signatures into an Engine.
func New(wrappers []Wrapper, wrapEnabled bool, signatures []Signature, refuseEnabled bool) *Engine {
	e := &Engine{
		wrapEnabled:   wrapEnabled,
		refuseEnabled: refuseEnabled,
	}
	if wrapEnabled {
		owned := CloneWrappers(wrappers)
		e.wrappers = make([]compiledWrapper, 0, len(owned))
		for _, w := range owned {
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
		e.signatures = compileSignatures(CloneSignatures(signatures))
	}
	return e
}

// Plan holds the rewritten upstream tool list and bidirectional call maps for
// one request/session.
type Plan struct {
	Upstream   []conv.ToolSpec
	Statuses   []ToolStatus
	Incomplete []Incomplete
	Key        string // canonical, order-independent fingerprint of effective wrapper contracts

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

	// Pass 1: decode schemas, match rules, and run strict schema rewrites
	// BEFORE allocating aliases, so every final passthrough AND incomplete
	// tool name is reserved up front and cannot collide with an alias.
	type prepared struct {
		tool       conv.ToolSpec
		matched    *compiledWrapper
		rewritten  json.RawMessage
		fwdParams  map[string]*paramMapping
		revParams  map[string]*paramMapping
		incomplete error
	}
	items := make([]prepared, len(tools))
	usedNames := map[string]bool{}
	for name := range reservedTargetNames {
		usedNames[name] = true
	}

	for i, tool := range tools {
		schema, absent, decodeErr := decodeSchema(tool.Parameters)
		matched := e.matchWrapper(tool, schema, absent, decodeErr)
		item := prepared{tool: tool, matched: matched}
		if matched == nil {
			usedNames[tool.Name] = true
			items[i] = item
			continue
		}
		if decodeErr != nil {
			item.incomplete = decodeErr
			usedNames[tool.Name] = true
			items[i] = item
			continue
		}
		rewrittenSchema, fwdParams, revParams, err := rewriteSchema(schema, absent, matched.raw.Params)
		if err != nil {
			item.incomplete = err
			usedNames[tool.Name] = true
			items[i] = item
			continue
		}
		item.rewritten = rewrittenSchema
		item.fwdParams = fwdParams
		item.revParams = revParams
		items[i] = item
	}

	// Pass 2: allocate collision-free upstream names in deterministic client-name
	// order so reordering tools[] produces identical aliases and fingerprints.
	order := make([]int, len(items))
	for i := range items {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return strings.Compare(items[a].tool.Name, items[b].tool.Name)
	})

	p := &Plan{
		Upstream:   make([]conv.ToolSpec, len(tools)),
		Statuses:   make([]ToolStatus, len(tools)),
		toUpstream: map[string]*toolMapping{},
		toClient:   map[string]*toolMapping{},
	}
	allocatedByDesired := map[string][]string{}

	for _, i := range order {
		it := items[i]
		if it.matched == nil {
			p.Upstream[i] = it.tool
			p.Statuses[i] = ToolStatus{ClientName: it.tool.Name, UpstreamName: it.tool.Name, Status: "passthrough"}
			continue
		}
		if it.incomplete != nil {
			p.Upstream[i] = it.tool
			p.Incomplete = append(p.Incomplete, Incomplete{
				Tool:    it.tool.Name,
				RuleID:  it.matched.raw.ID,
				Harness: it.matched.raw.Harness,
				Reason:  it.incomplete.Error(),
			})
			p.Statuses[i] = ToolStatus{
				ClientName:   it.tool.Name,
				UpstreamName: it.tool.Name,
				RuleID:       it.matched.raw.ID,
				Harness:      it.matched.raw.Harness,
				Status:       "incomplete",
				Reason:       it.incomplete.Error(),
			}
			continue
		}

		upName := allocateName(it.matched.raw.Name, usedNames)
		allocatedByDesired[it.matched.raw.Name] = append(allocatedByDesired[it.matched.raw.Name], upName)
		desc := renderDescription(it.matched.raw.Description, it.tool.Description, it.matched.extracts)
		p.Upstream[i] = conv.ToolSpec{
			Name:        upName,
			Description: desc,
			Parameters:  it.rewritten,
		}
		m := &toolMapping{
			clientName:   it.tool.Name,
			upstreamName: upName,
			fwdParams:    it.fwdParams,
			revParams:    it.revParams,
		}
		p.toUpstream[it.tool.Name] = m
		p.toClient[upName] = m
		p.Statuses[i] = ToolStatus{
			ClientName:   it.tool.Name,
			UpstreamName: upName,
			RuleID:       it.matched.raw.ID,
			Harness:      it.matched.raw.Harness,
			Status:       "wrapped",
		}
	}

	// Pass 3: if any wrapped tool's desired alias collided (e.g. fs_read ->
	// fs_read_2 because of a passthrough tool named fs_read), update cross-tool
	// references inside wrapped descriptions and parameter descriptions so
	// instructions never point the model at an unrelated tool.
	aliasRemaps := map[string]string{}
	for desired, names := range allocatedByDesired {
		if len(names) == 1 && names[0] != desired {
			aliasRemaps[desired] = names[0]
		}
	}
	if len(aliasRemaps) > 0 {
		for i, st := range p.Statuses {
			if st.Status != "wrapped" {
				continue
			}
			p.Upstream[i].Description = truncateUTF8(replaceIdentifiers(p.Upstream[i].Description, aliasRemaps), maxRenderedDescBytes)
			p.Upstream[i].Parameters = remapSchemaDescriptions(p.Upstream[i].Parameters, aliasRemaps)
		}
	}

	p.Key = planFingerprint(p)
	return p
}

// ToUpstream translates a client tool call (name + JSON args) into its
// upstream wrapper form for history/delta rendering.
func (p *Plan) ToUpstream(name string, args json.RawMessage) (string, json.RawMessage, error) {
	if p == nil || len(p.toUpstream) == 0 {
		return name, args, nil
	}
	m, ok := p.toUpstream[name]
	if !ok {
		return name, args, nil
	}
	translated, err := translateArgs(args, m.fwdParams, true)
	if err != nil {
		return "", nil, err
	}
	return m.upstreamName, translated, nil
}

// ToClient translates an upstream wrapper tool call back into the client's
// exact original tool name and JSON parameter keys. Returns an error if two
// input keys map to the same destination key (e.g. mixed wrapper + original key).
func (p *Plan) ToClient(name string, args json.RawMessage) (string, json.RawMessage, error) {
	if p == nil || len(p.toClient) == 0 {
		return name, args, nil
	}
	m, ok := p.toClient[name]
	if !ok {
		return name, args, nil
	}
	translated, err := translateArgs(args, m.revParams, false)
	if err != nil {
		return "", nil, err
	}
	return m.clientName, translated, nil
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

func (e *Engine) matchWrapper(tool conv.ToolSpec, schema map[string]any, absent bool, decodeErr error) *compiledWrapper {
	hasObj := !absent && decodeErr == nil
	props := schemaProps(schema, hasObj)
	foldedDesc := foldText(tool.Description)

	// When a tool's schema is malformed or has no properties map at all, a rule
	// with explicit description fingerprints can still identify the harness tool
	// so Stage 1 marks it Incomplete instead of letting a broken schema pass.
	brokenSchema := decodeErr != nil || (hasObj && props == nil)

	var best *compiledWrapper
	bestScore := -1
	for i := range e.wrappers {
		cw := &e.wrappers[i]
		if cw.raw.ClientName != tool.Name {
			continue
		}
		if !containsAll(foldedDesc, cw.matchDescs) {
			continue
		}
		if !brokenSchema || len(cw.matchDescs) == 0 {
			if !hasAllProps(props, cw.raw.RequiredProps) {
				continue
			}
			if hasAnyProp(props, cw.raw.DisallowedProps) {
				continue
			}
		}
		score := len(cw.matchDescs)*100 + len(cw.raw.RequiredProps)*10 + len(cw.raw.DisallowedProps)
		if score > bestScore {
			bestScore = score
			best = cw
		}
	}
	return best
}

// decodeSchema parses a JSON Schema object while preserving exact numeric literals.
// absent is true only when raw is empty; malformed or non-object schemas return an error.
func decodeSchema(raw json.RawMessage) (obj map[string]any, absent bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, true, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, false, fmt.Errorf("invalid schema JSON: %w", err)
	}
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return nil, false, fmt.Errorf("%w: schema must be a JSON object", errUnsupportedNode)
	}
	return m, false, nil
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

// renderDescription performs a single-pass template substitution so extracted
// runtime values are treated as literal data and never re-expanded by later
// extracts. Output length is bounded to prevent amplification.
func renderDescription(tmpl, origDesc string, extracts []compiledExtract) string {
	if len(extracts) == 0 {
		return strings.TrimSpace(tmpl)
	}
	replArgs := make([]string, 0, len(extracts)*2)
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
		replArgs = append(replArgs, "{{"+ext.spec.Placeholder+"}}", val)
	}
	out := strings.TrimSpace(strings.NewReplacer(replArgs...).Replace(tmpl))
	return truncateUTF8(out, maxRenderedDescBytes)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// replaceIdentifiers performs a single-pass identifier-boundary replacement
// for ASCII identifiers ([A-Za-z0-9_]+) present in remaps.
func replaceIdentifiers(s string, remaps map[string]string) string {
	var b strings.Builder
	changed := false
	i := 0
	for i < len(s) {
		if !isASCIIIdent(s[i]) {
			if changed {
				b.WriteByte(s[i])
			}
			i++
			continue
		}
		start := i
		for i < len(s) && isASCIIIdent(s[i]) {
			i++
		}
		tok := s[start:i]
		if repl, ok := remaps[tok]; ok {
			if !changed {
				b.Grow(len(s) + 16)
				b.WriteString(s[:start])
				changed = true
			}
			b.WriteString(repl)
			continue
		}
		if changed {
			b.WriteString(tok)
		}
	}
	if !changed {
		return s
	}
	return b.String()
}

func isASCIIIdent(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func remapSchemaDescriptions(raw json.RawMessage, remaps map[string]string) json.RawMessage {
	if len(raw) == 0 || len(remaps) == 0 {
		return raw
	}
	mightMatch := false
	for k := range remaps {
		if bytes.Contains(raw, []byte(k)) {
			mightMatch = true
			break
		}
	}
	if !mightMatch {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return raw
	}
	if !remapDescriptionsNode(root, remaps) {
		return raw
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return encoded
}

func remapDescriptionsNode(node any, remaps map[string]string) bool {
	changed := false
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			if k == "description" {
				if s, ok := child.(string); ok {
					if ns := replaceIdentifiers(s, remaps); ns != s {
						v[k] = ns
						changed = true
					}
				}
				continue
			}
			if remapDescriptionsNode(child, remaps) {
				changed = true
			}
		}
	case []any:
		for _, elem := range v {
			if remapDescriptionsNode(elem, remaps) {
				changed = true
			}
		}
	}
	return changed
}

func rewriteSchema(schema map[string]any, absent bool, specs map[string]ParamSpec) (json.RawMessage, map[string]*paramMapping, map[string]*paramMapping, error) {
	if absent {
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

func checkUnsupportedKeywords(node map[string]any, pathPrefix string) error {
	for _, kw := range unsupportedDirectKeywords {
		if _, exists := node[kw]; exists {
			return fmt.Errorf("%w %q at %q", errUnsupportedNode, kw, strings.TrimSuffix(pathPrefix, "."))
		}
	}
	if ap, exists := node["additionalProperties"]; exists {
		if _, isBool := ap.(bool); !isBool {
			return fmt.Errorf("%w non-boolean additionalProperties at %q", errUnsupportedNode, strings.TrimSuffix(pathPrefix, "."))
		}
	}
	for _, kw := range composedKeywords {
		raw, exists := node[kw]
		if !exists {
			continue
		}
		list, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("%w %q at %q", errUnsupportedNode, kw, strings.TrimSuffix(pathPrefix, "."))
		}
		if err := validateSimpleUnionBranches(list, kw, pathPrefix); err != nil {
			return err
		}
	}
	return nil
}

// validateSimpleUnionBranches allows simple scalar/literal unions (such as
// `anyOf: [{type:"string"}, {type:"null"}]`), while rejecting branches that
// carry object properties, required lists, descriptions, or nested references
// that strict rewriting cannot translate losslessly.
func validateSimpleUnionBranches(branches []any, kw, pathPrefix string) error {
	for _, b := range branches {
		m, ok := b.(map[string]any)
		if !ok {
			return fmt.Errorf("%w %q non-object branch at %q", errUnsupportedNode, kw, strings.TrimSuffix(pathPrefix, "."))
		}
		for _, forbidden := range []string{"properties", "required", "description", "items", "$ref", "$defs", "definitions", "anyOf", "oneOf", "allOf"} {
			if _, exists := m[forbidden]; exists {
				return fmt.Errorf("%w %q.%s at %q", errUnsupportedNode, kw, forbidden, strings.TrimSuffix(pathPrefix, "."))
			}
		}
	}
	return nil
}

func rewriteObjectNode(node map[string]any, specs map[string]ParamSpec, pathPrefix string) (map[string]any, map[string]*paramMapping, map[string]*paramMapping, error) {
	if typ, exists := node["type"]; exists && typ != "object" {
		return nil, nil, nil, fmt.Errorf("%w: expected object type at %q, got %v", errUnsupportedNode, strings.TrimSuffix(pathPrefix, "."), typ)
	}
	if err := checkUnsupportedKeywords(node, pathPrefix); err != nil {
		return nil, nil, nil, err
	}

	out := cloneMap(node)
	rawPropsVal, propsExist := node["properties"]
	var rawProps map[string]any
	if propsExist {
		var ok bool
		rawProps, ok = rawPropsVal.(map[string]any)
		if !ok {
			return nil, nil, nil, fmt.Errorf("%w: properties must be an object at %q", errUnsupportedNode, strings.TrimSuffix(pathPrefix, "."))
		}
	}

	keyRename := map[string]string{}
	var fwd, rev map[string]*paramMapping
	if len(rawProps) > 0 {
		keys := make([]string, 0, len(rawProps))
		for k := range rawProps {
			keys = append(keys, k)
		}
		slices.Sort(keys)

		newProps := make(map[string]any, len(rawProps))
		fwd = make(map[string]*paramMapping, len(rawProps))
		rev = make(map[string]*paramMapping, len(rawProps))

		for _, clientKey := range keys {
			spec, ok := specs[clientKey]
			if !ok {
				return nil, nil, nil, fmt.Errorf("%w %q", errUnknownParam, pathPrefix+clientKey)
			}
			child, ok := rawProps[clientKey].(map[string]any)
			if !ok || child == nil {
				return nil, nil, nil, fmt.Errorf("%w: property %q must be a schema object", errUnsupportedNode, pathPrefix+clientKey)
			}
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
	}

	if reqVal, reqExists := node["required"]; reqExists {
		reqList, ok := reqVal.([]any)
		if !ok {
			return nil, nil, nil, fmt.Errorf("%w: required must be an array at %q", errUnsupportedNode, strings.TrimSuffix(pathPrefix, "."))
		}
		newReq := make([]any, 0, len(reqList))
		for _, item := range reqList {
			name, ok := item.(string)
			if !ok {
				return nil, nil, nil, fmt.Errorf("%w: non-string entry in required at %q", errUnsupportedNode, strings.TrimSuffix(pathPrefix, "."))
			}
			renamed, exists := keyRename[name]
			if !exists {
				return nil, nil, nil, fmt.Errorf("%w %q in required", errUnknownParam, pathPrefix+name)
			}
			newReq = append(newReq, renamed)
		}
		out["required"] = newReq
	}
	return out, fwd, rev, nil
}

func rewritePropertyNode(prop map[string]any, spec ParamSpec, pathPrefix string) (map[string]any, map[string]*paramMapping, map[string]*paramMapping, error) {
	if err := checkUnsupportedKeywords(prop, pathPrefix); err != nil {
		return nil, nil, nil, err
	}
	out := cloneMap(prop)
	if spec.Description != "" {
		out["description"] = spec.Description
	} else {
		delete(out, "description")
	}

	// Direct nested object properties.
	if _, hasNested := prop["properties"]; hasNested {
		if len(spec.Props) == 0 {
			return nil, nil, nil, fmt.Errorf("unmapped nested object at %q", strings.TrimSuffix(pathPrefix, "."))
		}
		rewritten, fwd, rev, err := rewriteObjectNode(out, spec.Props, pathPrefix)
		if err != nil {
			return nil, nil, nil, err
		}
		return rewritten, fwd, rev, nil
	}

	// Array items: verify recursively that no unmapped nested properties/keywords hide inside items.
	if itemsVal, hasItems := prop["items"]; hasItems {
		items, ok := itemsVal.(map[string]any)
		if !ok || items == nil {
			return nil, nil, nil, fmt.Errorf("%w: items must be a schema object at %q", errUnsupportedNode, strings.TrimSuffix(pathPrefix, "."))
		}
		if _, hasItemProps := items["properties"]; hasItemProps {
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
		// Reject nested arrays-of-objects (`items.items`) or unsupported item constructs.
		if err := validateScalarItems(items, pathPrefix+"[]."); err != nil {
			return nil, nil, nil, err
		}
		cleanItems := cloneMap(items)
		delete(cleanItems, "description")
		out["items"] = cleanItems
	}

	return out, nil, nil, nil
}

func validateScalarItems(items map[string]any, pathPrefix string) error {
	if err := checkUnsupportedKeywords(items, pathPrefix); err != nil {
		return err
	}
	if _, hasNestedItems := items["items"]; hasNestedItems {
		return fmt.Errorf("%w nested array items at %q", errUnsupportedNode, strings.TrimSuffix(pathPrefix, "."))
	}
	if _, hasReq := items["required"]; hasReq {
		return fmt.Errorf("%w required on scalar items at %q", errUnsupportedNode, strings.TrimSuffix(pathPrefix, "."))
	}
	return nil
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func translateArgs(raw json.RawMessage, mapping map[string]*paramMapping, forward bool) (json.RawMessage, error) {
	if len(raw) == 0 || len(mapping) == 0 {
		return raw, nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return raw, nil
	}
	out, err := translateObject(obj, mapping, forward)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return raw, nil
	}
	return encoded, nil
}

func translateObject(obj map[string]json.RawMessage, mapping map[string]*paramMapping, forward bool) (map[string]json.RawMessage, error) {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	out := make(map[string]json.RawMessage, len(obj))
	srcFor := make(map[string]string, len(obj))
	for _, k := range keys {
		v := obj[k]
		pm, ok := mapping[k]
		targetKey := k
		var childMap map[string]*paramMapping
		if ok {
			if forward {
				targetKey = pm.upstreamKey
				childMap = pm.fwdProps
			} else {
				targetKey = pm.clientKey
				childMap = pm.revProps
			}
		}
		if prev, exists := srcFor[targetKey]; exists {
			return nil, fmt.Errorf("%w: both %q and %q map to %q", errKeyConflict, prev, k, targetKey)
		}
		srcFor[targetKey] = k
		val, err := translateValue(v, childMap, forward)
		if err != nil {
			return nil, err
		}
		out[targetKey] = val
	}
	return out, nil
}

func translateValue(raw json.RawMessage, childMap map[string]*paramMapping, forward bool) (json.RawMessage, error) {
	if len(childMap) == 0 || len(raw) == 0 {
		return raw, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil && obj != nil {
			translated, err := translateObject(obj, childMap, forward)
			if err != nil {
				return nil, err
			}
			if encoded, err := json.Marshal(translated); err == nil {
				return encoded, nil
			}
		}
		return raw, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) == nil {
			changed := false
			for i, elem := range arr {
				var obj map[string]json.RawMessage
				if json.Unmarshal(elem, &obj) == nil && obj != nil {
					translated, err := translateObject(obj, childMap, forward)
					if err != nil {
						return nil, err
					}
					if encoded, err := json.Marshal(translated); err == nil {
						arr[i] = encoded
						changed = true
					}
				}
			}
			if changed {
				if encoded, err := json.Marshal(arr); err == nil {
					return encoded, nil
				}
			}
		}
	}
	return raw, nil
}

// planFingerprint builds a canonical, order-independent digest of the effective
// wrapper contract (upstream names, wrapper descriptions, and recursive
// parameter mappings) so reordering tools[] keeps the same session key while
// editing any wrapper description or parameter mapping invalidates stale sessions.
func planFingerprint(p *Plan) string {
	order := make([]int, len(p.Statuses))
	for i := range p.Statuses {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return strings.Compare(p.Statuses[a].ClientName, p.Statuses[b].ClientName)
	})

	var b strings.Builder
	for _, i := range order {
		s := p.Statuses[i]
		writeLP(&b, s.ClientName)
		writeLP(&b, s.UpstreamName)
		writeLP(&b, s.RuleID)
		writeLP(&b, s.Status)
		if s.Status == "wrapped" {
			writeLP(&b, p.Upstream[i].Description)
			if m := p.toUpstream[s.ClientName]; m != nil {
				writeParamMapFP(&b, m.fwdParams)
			}
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:16])
}

func writeParamMapFP(b *strings.Builder, m map[string]*paramMapping) {
	if len(m) == 0 {
		writeLP(b, "")
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	b.WriteByte('{')
	for _, k := range keys {
		pm := m[k]
		writeLP(b, pm.clientKey)
		writeLP(b, pm.upstreamKey)
		writeParamMapFP(b, pm.fwdProps)
	}
	b.WriteByte('}')
}

func writeLP(b *strings.Builder, s string) {
	b.WriteString(strconv.Itoa(len(s)))
	b.WriteByte(':')
	b.WriteString(s)
	b.WriteByte(';')
}
