package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"agyrelay/internal/conv"
)

const (
	defaultToolAffinityMinSimilarity = 0.5
	maxRecentAffinityEntries         = 64
	maxToolSchemaDepth               = 8
)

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
	if cfg.MinSimilarity <= 0 || cfg.MinSimilarity > 1 {
		cfg.MinSimilarity = defaultToolAffinityMinSimilarity
	}
	if cfg.Window < 0 {
		cfg.Window = 0
	}
	cp := cfg
	g.toolAffinity.Store(&cp)
	if !cfg.Enabled || cfg.Window == 0 {
		g.mu.Lock()
		clear(g.recentAffinity)
		g.mu.Unlock()
	}
}

func (g *Gateway) toolAffinityConfig() ToolAffinityConfig {
	if p := g.toolAffinity.Load(); p != nil {
		return *p
	}
	return ToolAffinityConfig{}
}

// extractToolFeatures builds the per-tool identity set used for tool-count
// Jaccard similarity from post-wrap upstream tool definitions. Each element
// represents one tool identified by its name plus its sorted recursive
// parameter property paths: tools with different parameter sets count as
// distinct tools, and every tool carries equal weight (1) in the similarity.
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
	if len(t.Parameters) == 0 {
		return t.Name
	}
	var schema map[string]any
	if json.Unmarshal(t.Parameters, &schema) != nil {
		return t.Name
	}
	seen := map[string]struct{}{}
	collectSchemaParamPaths("", schema, 0, seen)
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

func collectSchemaParamPaths(prefix string, schema map[string]any, depth int, out map[string]struct{}) {
	if schema == nil || depth >= maxToolSchemaDepth {
		return
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		for key, raw := range props {
			path := key
			if prefix != "" {
				path = prefix + "." + key
			}
			out[path] = struct{}{}
			if sub, ok := raw.(map[string]any); ok {
				collectNestedSchemaPaths(path, sub, depth+1, out)
			}
		}
	}
	for _, branchKey := range []string{"anyOf", "oneOf"} {
		branches, ok := schema[branchKey].([]any)
		if !ok {
			continue
		}
		for _, b := range branches {
			if sub, ok := b.(map[string]any); ok {
				collectSchemaParamPaths(prefix, sub, depth+1, out)
			}
		}
	}
}

func collectNestedSchemaPaths(path string, prop map[string]any, depth int, out map[string]struct{}) {
	if depth >= maxToolSchemaDepth {
		return
	}
	if _, hasProps := prop["properties"].(map[string]any); hasProps {
		collectSchemaParamPaths(path, prop, depth, out)
	}
	if items, ok := prop["items"].(map[string]any); ok {
		collectSchemaParamPaths(path, items, depth, out)
	}
	for _, branchKey := range []string{"anyOf", "oneOf"} {
		branches, ok := prop[branchKey].([]any)
		if !ok {
			continue
		}
		for _, b := range branches {
			if sub, ok := b.(map[string]any); ok {
				collectNestedSchemaPaths(path, sub, depth+1, out)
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
// compatible is false if any existing toolset falls below cfg.MinSimilarity.
// preferred is true when the account is compatible and already has at least one
// active or recent toolset (so similar toolsets cluster on the same account).
// Caller must hold g.mu.
func (g *Gateway) evaluateAccountAffinityLocked(accountID string, reqFS toolFeatureSet, cfg ToolAffinityConfig, now time.Time) (compatible, preferred bool) {
	seen := false
	for _, sess := range g.sessions {
		if sess.account.ID() != accountID || !sess.hasToolFeatures {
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
	compat, _ := g.evaluateAccountAffinityLocked(accountID, reqFS, cfg, g.now())
	return compat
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
