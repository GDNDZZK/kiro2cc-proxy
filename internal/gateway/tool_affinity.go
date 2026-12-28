package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"agyrelay/internal/conv"
)

const (
	defaultToolAffinityMinSimilarity = 0.5
	minToolAffinitySimilarity        = 0.05
	maxRecentAffinityEntries         = 64
	maxToolSchemaDepth               = 16
)

// errAffinityIncompatible signals that an account's active or recent toolsets
// do not meet the configured tool-affinity similarity threshold.
var errAffinityIncompatible = errors.New("account tool affinity incompatible")

// ToolAffinityConfig controls whether sessions with dissimilar post-wrap tool
// definitions are kept off the same account.
type ToolAffinityConfig struct {
	Enabled       bool
	MinSimilarity float64
	Window        time.Duration
}

type toolFeatureSet map[string]struct{}

type recentToolEntry struct {
	key      string
	features toolFeatureSet
	lastUsed time.Time
}

type affinityReservation struct {
	accountID string
	features  toolFeatureSet
}

// SetToolAffinity updates the post-wrap tool-affinity routing policy.
func (g *Gateway) SetToolAffinity(cfg ToolAffinityConfig) {
	if !(cfg.MinSimilarity >= minToolAffinitySimilarity && cfg.MinSimilarity <= 1) {
		cfg.MinSimilarity = defaultToolAffinityMinSimilarity
	}
	if cfg.Window < 0 {
		cfg.Window = 0
	}
	cp := cfg
	g.toolAffinity.Store(&cp)
	g.mu.Lock()
	g.pruneAllRecentAffinityLocked(g.now())
	g.mu.Unlock()
}

func (g *Gateway) toolAffinityConfig() ToolAffinityConfig {
	if p := g.toolAffinity.Load(); p != nil {
		return *p
	}
	return ToolAffinityConfig{}
}

// extractToolFeatures builds the per-tool identity set used for tool-count
// Jaccard similarity from post-wrap upstream tool definitions normalized the
// same way as the bridge. Each element represents one tool identified by its
// name plus its sorted recursive parameter property paths: tools with different
// parameter sets count as distinct tools, and every tool carries equal weight.
func extractToolFeatures(tools []conv.ToolSpec) toolFeatureSet {
	fs := make(toolFeatureSet, len(tools))
	for _, t := range tools {
		if t.Name == "" {
			continue
		}
		fs[toolIdentity(t)] = struct{}{}
	}
	return fs
}

func toolIdentity(t conv.ToolSpec) string {
	norm := normalizeSchema(t.Parameters)
	dec := json.NewDecoder(bytes.NewReader(norm))
	dec.UseNumber()
	var schema map[string]any
	if err := dec.Decode(&schema); err != nil || schema == nil {
		return t.Name
	}
	seen := map[string]struct{}{}
	collectSchemaParamPaths(schema, "", schema, 0, map[string]bool{}, seen)
	if len(seen) == 0 {
		return t.Name
	}
	params := make([]string, 0, len(seen))
	for p := range seen {
		params = append(params, p)
	}
	slices.Sort(params)
	return t.Name + "\x1f" + strings.Join(params, "\x1e")
}

func encodePropSegment(prefix, seg string) string {
	part := "p" + strconv.Itoa(len(seg)) + ":" + seg
	if prefix == "" {
		return part
	}
	return prefix + "/" + part
}

func encodeArraySegment(prefix string) string {
	if prefix == "" {
		return "a"
	}
	return prefix + "/a"
}

func resolveLocalRef(root map[string]any, ref string) (map[string]any, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	var cur any = root
	for _, rawSeg := range strings.Split(ref[2:], "/") {
		seg := strings.ReplaceAll(strings.ReplaceAll(rawSeg, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[seg]
		if !ok {
			return nil, false
		}
	}
	target, ok := cur.(map[string]any)
	return target, ok
}

func schemaFallbackHash(schema map[string]any) string {
	raw, err := json.Marshal(schema)
	if err != nil {
		return "err"
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func collectSchemaParamPaths(root map[string]any, prefix string, schema map[string]any, depth int, visiting map[string]bool, out map[string]struct{}) {
	if schema == nil {
		return
	}
	if depth >= maxToolSchemaDepth {
		out[prefix+"/d:"+schemaFallbackHash(schema)] = struct{}{}
		return
	}
	if ref, ok := schema["$ref"].(string); ok && ref != "" {
		if target, ok := resolveLocalRef(root, ref); ok {
			if !visiting[ref] {
				visiting[ref] = true
				collectSchemaParamPaths(root, prefix, target, depth+1, visiting, out)
				delete(visiting, ref)
			}
		} else {
			out[prefix+"/r:"+ref] = struct{}{}
		}
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		for key, raw := range props {
			path := encodePropSegment(prefix, key)
			out[path] = struct{}{}
			if sub, ok := raw.(map[string]any); ok {
				collectSchemaParamPaths(root, path, sub, depth+1, visiting, out)
			}
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		collectSchemaParamPaths(root, encodeArraySegment(prefix), items, depth+1, visiting, out)
	}
	for _, branchKey := range []string{"anyOf", "oneOf", "allOf"} {
		branches, ok := schema[branchKey].([]any)
		if !ok {
			continue
		}
		for _, b := range branches {
			if sub, ok := b.(map[string]any); ok {
				collectSchemaParamPaths(root, prefix, sub, depth+1, visiting, out)
			}
		}
	}
}

// toolFeatureSimilarity returns the Jaccard similarity of a and b.
// Two empty toolsets are fully compatible (1.0); empty vs non-empty is 0.0.
func toolFeatureSimilarity(a, b toolFeatureSet) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(small) > len(large) {
		small, large = large, small
	}
	inter := 0
	for k := range small {
		if _, ok := large[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	return float64(inter) / float64(union)
}

func toolFeatureKey(fs toolFeatureSet) string {
	if len(fs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(fs))
	for k := range fs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// evaluateAccountAffinityLocked checks reqFS against all live sessions,
// in-flight reservations, and within-window recent toolsets on accountID.
// When skipSessionID is non-empty, that session on accountID is skipped
// (used when reclaiming the same session during warm reuse).
// compatible is false if any existing toolset falls below cfg.MinSimilarity.
// preferred is true when the account is compatible and already has at least one
// active or recent toolset (so similar toolsets cluster on the same account).
// Caller must hold g.mu.
func (g *Gateway) evaluateAccountAffinityLocked(accountID, skipSessionID string, reqFS toolFeatureSet, cfg ToolAffinityConfig, now time.Time) (compatible, preferred bool) {
	seen := false
	for _, sess := range g.sessions {
		if sess.account.ID() != accountID || !sess.hasToolFeatures {
			continue
		}
		if skipSessionID != "" && sess.id == skipSessionID {
			continue
		}
		if sess.turn == nil && (!sess.proc.Alive() || !sess.proc.HasSession(sess.id)) {
			continue
		}
		seen = true
		if toolFeatureSimilarity(reqFS, sess.toolFeatures) < cfg.MinSimilarity {
			return false, false
		}
	}
	for _, res := range g.pendingAffinity[accountID] {
		seen = true
		if toolFeatureSimilarity(reqFS, res.features) < cfg.MinSimilarity {
			return false, false
		}
	}
	if cfg.Window > 0 {
		entries := g.pruneAccountRecentLocked(accountID, cfg.Window, now)
		for _, e := range entries {
			seen = true
			if toolFeatureSimilarity(reqFS, e.features) < cfg.MinSimilarity {
				return false, false
			}
		}
	}
	return true, seen
}

func (g *Gateway) accountCompatibleWithTools(accountID string, reqFS toolFeatureSet) bool {
	cfg := g.toolAffinityConfig()
	if !cfg.Enabled {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	compat, _ := g.evaluateAccountAffinityLocked(accountID, "", reqFS, cfg, g.now())
	return compat
}

// liveSessionAffinityIncompatible reports whether a live session on accountID
// has recorded tool features incompatible with reqFS while affinity is enabled.
func (g *Gateway) liveSessionAffinityIncompatible(accountID, sessionID string, reqFS toolFeatureSet) bool {
	cfg := g.toolAffinityConfig()
	if !cfg.Enabled {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	sess := g.sessions[sessionRef(accountID, sessionID)]
	if sess == nil || !sess.hasToolFeatures {
		return false
	}
	return toolFeatureSimilarity(reqFS, sess.toolFeatures) < cfg.MinSimilarity
}

// hasCompatibleAvailableAccount reports whether any allowed account that offers
// r's model and is available for its quota group is compatible with r's tool
// features and has (or will have) capacity to accept the request.
func (g *Gateway) hasCompatibleAvailableAccount(r *run, releasingAccountID string) bool {
	capPerAccount := g.pool.TurnsPerAccount()
	for _, account := range g.accountsFor(r.accounts) {
		id := account.ID()
		if r.exclude[id] {
			continue
		}
		if _, _, ok := slugOn(account, r); !ok || account.Available(r.group) != nil {
			continue
		}
		if !g.accountCompatibleWithTools(id, r.toolFeatures) {
			continue
		}
		if id == releasingAccountID || account.Turns() < capPerAccount || (r.evictWaiting && g.hasParkedForUser(r.user, id)) {
			return true
		}
	}
	return false
}

func (g *Gateway) hasParkedForUser(user, accountID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, sess := range g.sessions {
		at := sess.turn
		if at != nil && at.parked != nil && at.turn != nil && !at.finished && sess.user == user && sess.account.ID() == accountID {
			return true
		}
	}
	return false
}

func (g *Gateway) recordToolAffinityLocked(accountID string, fs toolFeatureSet) {
	cfg := g.toolAffinityConfig()
	if !cfg.Enabled || cfg.Window <= 0 {
		return
	}
	now := g.now()
	entries := g.pruneAccountRecentLocked(accountID, cfg.Window, now)
	key := toolFeatureKey(fs)
	for i := range entries {
		if entries[i].key == key {
			entries[i].lastUsed = now
			g.recentAffinity[accountID] = entries
			return
		}
	}
	entries = append(entries, recentToolEntry{key: key, features: fs, lastUsed: now})
	if len(entries) > maxRecentAffinityEntries {
		// Drop the oldest entry when capped.
		oldest := 0
		for i := 1; i < len(entries); i++ {
			if entries[i].lastUsed.Before(entries[oldest].lastUsed) {
				oldest = i
			}
		}
		entries = slices.Delete(entries, oldest, oldest+1)
	}
	g.recentAffinity[accountID] = entries
}

func (g *Gateway) pruneAccountRecentLocked(accountID string, window time.Duration, now time.Time) []recentToolEntry {
	entries := g.recentAffinity[accountID]
	if len(entries) == 0 {
		return nil
	}
	if window <= 0 {
		delete(g.recentAffinity, accountID)
		return nil
	}
	kept := entries[:0]
	for _, e := range entries {
		if now.Sub(e.lastUsed) <= window {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		delete(g.recentAffinity, accountID)
		return nil
	}
	g.recentAffinity[accountID] = kept
	return kept
}

func (g *Gateway) pruneAllRecentAffinityLocked(now time.Time) {
	cfg := g.toolAffinityConfig()
	if !cfg.Enabled || cfg.Window <= 0 {
		clear(g.recentAffinity)
		return
	}
	for id := range g.recentAffinity {
		g.pruneAccountRecentLocked(id, cfg.Window, now)
	}
}

func (g *Gateway) releaseAffinityLocked(res *affinityReservation) {
	if res == nil {
		return
	}
	list := g.pendingAffinity[res.accountID]
	for i, item := range list {
		if item == res {
			list = slices.Delete(list, i, i+1)
			break
		}
	}
	if len(list) == 0 {
		delete(g.pendingAffinity, res.accountID)
	} else {
		g.pendingAffinity[res.accountID] = list
	}
}

func (g *Gateway) releaseAffinity(r *run) {
	if r.affinityRes == nil {
		return
	}
	g.mu.Lock()
	g.releaseAffinityLocked(r.affinityRes)
	r.affinityRes = nil
	g.mu.Unlock()
}
