package admin

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"agyrelay/internal/control"
	"agyrelay/internal/conv"
	"agyrelay/internal/store"
	"agyrelay/internal/toolwrap"
	"agyrelay/internal/usage"
)

// settingsView is the settings with their defaults, for the UI's resets.
type settingsView struct {
	control.Settings
	Defaults control.Settings `json:"defaults"`
}

func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, settingsView{Settings: h.control.Settings(), Defaults: control.DefaultSettings()})
}

func (h *Handler) putSettings(w http.ResponseWriter, r *http.Request) {
	raw, ok := readBodyLimit(w, r, maxSettingsBodyBytes)
	if !ok {
		return
	}
	var nullCheck struct {
		SplitSystemPrompt json.RawMessage `json:"split_system_prompt"`
		SystemPromptTag   json.RawMessage `json:"system_prompt_tag"`
		ToolWrappers      json.RawMessage `json:"tool_wrappers"`
		ToolSignatures    json.RawMessage `json:"tool_signatures"`
	}
	if err := json.Unmarshal(raw, &nullCheck); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if isExplicitNull(nullCheck.SplitSystemPrompt) {
		writeError(w, http.StatusBadRequest, "split_system_prompt cannot be null")
		return
	}
	if isExplicitNull(nullCheck.SystemPromptTag) {
		writeError(w, http.StatusBadRequest, "system_prompt_tag cannot be null")
		return
	}
	if isExplicitNull(nullCheck.ToolWrappers) {
		writeError(w, http.StatusBadRequest, "tool_wrappers cannot be null")
		return
	}
	if isExplicitNull(nullCheck.ToolSignatures) {
		writeError(w, http.StatusBadRequest, "tool_signatures cannot be null")
		return
	}

	cur := h.control.Settings()
	// Pre-populate only scalar defaults for omitted fields; slice fields MUST
	// stay nil so json.Decode never mutates live slices or inherits old rows.
	s := control.Settings{
		SplitSystemPrompt:         cur.SplitSystemPrompt,
		SystemPromptTag:           cur.SystemPromptTag,
		WrapHarnessTools:          cur.WrapHarnessTools,
		RefuseHarnessTools:        cur.RefuseHarnessTools,
		ToolAffinityRouting:       cur.ToolAffinityRouting,
		ToolAffinityMinSimilarity: cur.ToolAffinityMinSimilarity,
		ToolAffinityWindow:        cur.ToolAffinityWindow,
		ResetRouting:              cur.ResetRouting,
		ResetRoutingStartHours:    cur.ResetRoutingStartHours,
		ResetRoutingMaxWeight:     cur.ResetRoutingMaxWeight,
		ResetRoutingStopPercent:   cur.ResetRoutingStopPercent,
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if err := h.control.UpdateSettings(r.Context(), s); err != nil {
		h.fail(w, "update settings", err)
		return
	}
	h.audit(r, "settings_changed", "")
	h.getSettings(w, r)
}

type putToolWrappersRequest struct {
	Expected     json.RawMessage `json:"expected"`
	ToolWrappers json.RawMessage `json:"tool_wrappers"`
}

func (h *Handler) putToolWrappers(w http.ResponseWriter, r *http.Request) {
	var req putToolWrappersRequest
	if !decodeJSONLimit(w, r, &req, 2*maxSettingsBodyBytes) {
		return
	}
	if len(req.ToolWrappers) > maxSettingsBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	if len(bytes.TrimSpace(req.ToolWrappers)) == 0 || isExplicitNull(req.ToolWrappers) {
		writeError(w, http.StatusBadRequest, "tool_wrappers is required")
		return
	}
	next := []toolwrap.Wrapper{}
	if err := json.Unmarshal(req.ToolWrappers, &next); err != nil {
		writeError(w, http.StatusBadRequest, "invalid tool_wrappers: "+err.Error())
		return
	}
	var expected []toolwrap.Wrapper
	if len(bytes.TrimSpace(req.Expected)) > 0 {
		if isExplicitNull(req.Expected) {
			writeError(w, http.StatusBadRequest, "expected cannot be null")
			return
		}
		expected = []toolwrap.Wrapper{}
		if err := json.Unmarshal(req.Expected, &expected); err != nil {
			writeError(w, http.StatusBadRequest, "invalid expected: "+err.Error())
			return
		}
	}
	if err := h.control.UpdateToolWrappers(r.Context(), expected, next); err != nil {
		h.fail(w, "update tool wrappers", err)
		return
	}
	h.audit(r, "settings_changed", "")
	h.getSettings(w, r)
}

func (h *Handler) getToolReferences(w http.ResponseWriter, r *http.Request) {
	refs, err := h.control.ToolReferences(r.Context())
	if err != nil {
		h.fail(w, "get tool references", err)
		return
	}
	writeJSON(w, http.StatusOK, refs)
}

type putToolReferencesRequest struct {
	Upsert map[string]json.RawMessage `json:"upsert"`
	Delete []string                   `json:"delete"`
}

func (h *Handler) putToolReferences(w http.ResponseWriter, r *http.Request) {
	var req putToolReferencesRequest
	if !decodeJSONLimit(w, r, &req, maxSettingsBodyBytes) {
		return
	}
	upsert := make(map[string]conv.ToolSpec, len(req.Upsert))
	for id, raw := range req.Upsert {
		if isExplicitNull(raw) {
			writeError(w, http.StatusBadRequest, "tool reference "+id+" cannot be null")
			return
		}
		spec, err := decodeToolSpec(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid tool reference "+id+": "+err.Error())
			return
		}
		upsert[id] = spec
	}
	refs, err := h.control.PatchToolReferences(r.Context(), upsert, req.Delete)
	if err != nil {
		h.fail(w, "update tool references", err)
		return
	}
	writeJSON(w, http.StatusOK, refs)
}

type toolPreviewRequest struct {
	WrapHarnessTools   *bool             `json:"wrap_harness_tools"`
	RefuseHarnessTools *bool             `json:"refuse_harness_tools"`
	ToolWrappers       json.RawMessage   `json:"tool_wrappers"`
	ToolSignatures     json.RawMessage   `json:"tool_signatures"`
	Tools              []json.RawMessage `json:"tools"`
}

type toolPreviewResponse struct {
	Input []conv.ToolSpec `json:"input"`
	toolwrap.PreviewResult
}

func (h *Handler) previewTools(w http.ResponseWriter, r *http.Request) {
	var req toolPreviewRequest
	if !decodeJSONLimit(w, r, &req, maxSettingsBodyBytes) {
		return
	}
	cur := h.control.Settings()
	wrap := cur.WrapHarnessTools
	if req.WrapHarnessTools != nil {
		wrap = *req.WrapHarnessTools
	}
	refuse := cur.RefuseHarnessTools
	if req.RefuseHarnessTools != nil {
		refuse = *req.RefuseHarnessTools
	}

	wrappers := cur.ToolWrappers
	if len(bytes.TrimSpace(req.ToolWrappers)) > 0 {
		if isExplicitNull(req.ToolWrappers) {
			writeError(w, http.StatusBadRequest, "tool_wrappers cannot be null")
			return
		}
		wrappers = []toolwrap.Wrapper{}
		if err := json.Unmarshal(req.ToolWrappers, &wrappers); err != nil {
			writeError(w, http.StatusBadRequest, "invalid tool_wrappers: "+err.Error())
			return
		}
	}

	signatures := cur.ToolSignatures
	if len(bytes.TrimSpace(req.ToolSignatures)) > 0 {
		if isExplicitNull(req.ToolSignatures) {
			writeError(w, http.StatusBadRequest, "tool_signatures cannot be null")
			return
		}
		signatures = []toolwrap.Signature{}
		if err := json.Unmarshal(req.ToolSignatures, &signatures); err != nil {
			writeError(w, http.StatusBadRequest, "invalid tool_signatures: "+err.Error())
			return
		}
	}

	tools, err := decodePreviewTools(req.Tools)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := h.control.PreviewTools(wrappers, wrap, signatures, refuse, tools)
	if err != nil {
		h.fail(w, "preview tools", err)
		return
	}
	writeJSON(w, http.StatusOK, toolPreviewResponse{Input: tools, PreviewResult: res})
}

func decodeToolSpec(raw json.RawMessage) (conv.ToolSpec, error) {
	var envelope struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Function    *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return conv.ToolSpec{}, err
	}
	if envelope.Function != nil {
		return conv.ToolSpec{
			Name:        envelope.Function.Name,
			Description: envelope.Function.Description,
			Parameters:  envelope.Function.Parameters,
		}, nil
	}
	return conv.ToolSpec{
		Name:        envelope.Name,
		Description: envelope.Description,
		Parameters:  envelope.Parameters,
	}, nil
}

// decodePreviewTools accepts flattened conv.ToolSpec objects as well as
// OpenAI Chat Completions ({type:"function", function:{...}}) and Responses
// ({type:"function", name, description, parameters}) tool definitions.
func decodePreviewTools(raws []json.RawMessage) ([]conv.ToolSpec, error) {
	out := make([]conv.ToolSpec, 0, len(raws))
	for i, raw := range raws {
		spec, err := decodeToolSpec(raw)
		if err != nil {
			return nil, errors.New("invalid tools[" + strconv.Itoa(i) + "]: " + err.Error())
		}
		out = append(out, spec)
	}
	return out, nil
}

func readBodyLimit(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return nil, false
		}
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return nil, false
	}
	return raw, true
}

func isExplicitNull(raw json.RawMessage) bool {
	return len(raw) > 0 && bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

type modelView struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Efforts []string `json:"efforts"`
	// Upstream is the model's record in the upstream catalog, on account
	// views; nil when the catalog has none.
	Upstream map[string]any `json:"upstream,omitempty"`
}

func (h *Handler) listModels(w http.ResponseWriter, r *http.Request) {
	out := []modelView{}
	for _, m := range h.control.Models() {
		out = append(out, modelView{ID: m.ID, Name: m.Name, Efforts: m.Efforts})
	}
	writeJSON(w, http.StatusOK, out)
}

type keyView struct {
	Hash         string   `json:"hash"`
	Name         string   `json:"name"`
	Note         string   `json:"note"`
	Models       []string `json:"models"`
	Accounts     []string `json:"accounts"`
	AccountNames []string `json:"account_names"`
	MaxWorkers   *int     `json:"max_workers"`
	EvictWaiting bool     `json:"evict_waiting"`
	AutoRetry    bool     `json:"auto_retry"`
	// LimitTotal, Limits, and Spent are list-price USD; Limits and Spent
	// are by quota group.
	LimitTotal  *float64                `json:"limit_total"`
	Limits      map[string]float64      `json:"limits"`
	Spent       map[string]float64      `json:"spent"`
	Quota       map[string]keyQuotaView `json:"quota"`
	Totals      keyTotalsView           `json:"totals"`
	RiskHits    int                     `json:"risk_hits"`
	BannedAt    *time.Time              `json:"banned_at"`
	BannedUntil *time.Time              `json:"banned_until"`
	CreatedAt   time.Time               `json:"created_at"`
	RevokedAt   *time.Time              `json:"revoked_at"`
}

// keyQuotaView totals a key's attributed weekly-quota shares in one quota
// group since the key was created, in all and by account.
type keyQuotaView struct {
	Used     float64            `json:"used"`
	Accounts []accountQuotaView `json:"accounts"`
}

type accountQuotaView struct {
	Account string  `json:"account"`
	Used    float64 `json:"used"`
}

// keyQuotasByHash groups attributed quota by key hash and quota group,
// keeping the query order (largest account share first).
func keyQuotasByHash(quotas []store.KeyQuota) map[string]map[string]keyQuotaView {
	out := map[string]map[string]keyQuotaView{}
	for _, q := range quotas {
		byGroup := out[q.KeyHash]
		if byGroup == nil {
			byGroup = map[string]keyQuotaView{}
			out[q.KeyHash] = byGroup
		}
		v := byGroup[q.Group]
		v.Used += q.Used
		v.Accounts = append(v.Accounts, accountQuotaView{Account: cmp.Or(q.AccountName, q.Account), Used: q.Used})
		byGroup[q.Group] = v
	}
	return out
}

// keyTotalsView counts a key's successful requests and their tokens since
// the key was created, in all and by model.
type keyTotalsView struct {
	Requests int64            `json:"requests"`
	Input    int64            `json:"input"`
	Output   int64            `json:"output"`
	Models   []modelTotalView `json:"models"`
}

type modelTotalView struct {
	Model    string `json:"model"`
	Requests int64  `json:"requests"`
	Input    int64  `json:"input"`
	Output   int64  `json:"output"`
}

// keyTotalsByHash groups the totals by key hash, keeping their order.
func keyTotalsByHash(totals []store.KeyTotal) map[string]keyTotalsView {
	out := map[string]keyTotalsView{}
	for _, m := range totals {
		v := out[m.KeyHash]
		v.Requests += m.Requests
		v.Input += m.Input
		v.Output += m.Output
		v.Models = append(v.Models, modelTotalView{Model: m.Model, Requests: m.Requests, Input: m.Input, Output: m.Output})
		out[m.KeyHash] = v
	}
	return out
}

type keyAccountView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Dedicated bool   `json:"dedicated"`
}

type keysView struct {
	Keys []keyView `json:"keys"`
	// Groups lists the quota groups a limit can name.
	Groups []string `json:"groups"`
	// Accounts lists the configured accounts a key can be restricted to.
	Accounts []keyAccountView `json:"accounts"`
}

const shortRemovedAccountID = 8

func (h *Handler) keyAccountName(id string) string {
	if account := h.pool.Account(id); account != nil {
		return account.Name()
	}
	short := id
	if len(short) > shortRemovedAccountID {
		short = short[:shortRemovedAccountID]
	}
	return short + " (removed)"
}

func (h *Handler) buildKeyView(k store.Key, spent map[string]float64, totals keyTotalsView, quota map[string]keyQuotaView) keyView {
	accountNames := make([]string, 0, len(k.Accounts))
	for _, id := range k.Accounts {
		accountNames = append(accountNames, h.keyAccountName(id))
	}
	v := keyView{
		Hash: k.Hash, Name: k.Name, Note: k.Note, Models: k.Models, Accounts: k.Accounts, AccountNames: accountNames,
		MaxWorkers: k.MaxWorkers, EvictWaiting: k.EvictWaiting, AutoRetry: k.AutoRetry,
		LimitTotal: k.LimitTotal, Limits: k.Limits, Spent: spent, Quota: quota, Totals: totals, CreatedAt: k.CreatedAt,
	}
	if v.Models == nil {
		v.Models = []string{}
	}
	if v.Accounts == nil {
		v.Accounts = []string{}
	}
	if v.Limits == nil {
		v.Limits = map[string]float64{}
	}
	if v.Spent == nil {
		v.Spent = map[string]float64{}
	}
	if v.Quota == nil {
		v.Quota = map[string]keyQuotaView{}
	}
	if v.Totals.Models == nil {
		v.Totals.Models = []modelTotalView{}
	}
	now := time.Now()
	if k.Banned(now) {
		bannedAt := k.BannedAt
		v.BannedAt = &bannedAt
		if !k.BannedUntil.IsZero() {
			bannedUntil := k.BannedUntil
			v.BannedUntil = &bannedUntil
		}
	} else if k.BannedAt.IsZero() {
		v.RiskHits = k.RiskHits
	}
	if !k.RevokedAt.IsZero() {
		revoked := k.RevokedAt
		v.RevokedAt = &revoked
	}
	return v
}

func (h *Handler) listKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := h.control.Keys(r.Context())
	if err != nil {
		h.internalError(w, "list keys", err)
		return
	}
	spends, err := h.control.KeySpends(r.Context())
	if err != nil {
		h.internalError(w, "key spend", err)
		return
	}
	totals, err := h.control.KeyTotals(r.Context())
	if err != nil {
		h.internalError(w, "key totals", err)
		return
	}
	quotas, err := h.control.KeyQuotas(r.Context())
	if err != nil {
		h.internalError(w, "key quota", err)
		return
	}
	byHash := keyTotalsByHash(totals)
	quotaByHash := keyQuotasByHash(quotas)
	accounts := []keyAccountView{}
	for _, a := range h.pool.Accounts() {
		accounts = append(accounts, keyAccountView{ID: a.ID(), Name: a.Name(), Dedicated: a.Dedicated()})
	}
	slices.SortFunc(accounts, func(a, b keyAccountView) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	out := keysView{Keys: []keyView{}, Groups: usage.Groups, Accounts: accounts}
	for _, k := range keys {
		out.Keys = append(out.Keys, h.buildKeyView(k, spends[k.Hash], byHash[k.Hash], quotaByHash[k.Hash]))
	}
	writeJSON(w, http.StatusOK, out)
}

type userKeyView struct {
	Key    keyView  `json:"key"`
	Groups []string `json:"groups"`
}

// userKey serves the authenticated key's metadata on /user/api/key, omitting
// the admin note and internal account IDs.
func (h *Handler) userKey(w http.ResponseWriter, r *http.Request) {
	k, _ := currentUserKey(r)
	spent, err := h.control.KeySpend(r.Context(), k.Hash)
	if err != nil {
		h.internalError(w, "key spend", err)
		return
	}
	totals, err := h.control.KeyTotalsFor(r.Context(), k.Hash)
	if err != nil {
		h.internalError(w, "key totals", err)
		return
	}
	quotas, err := h.control.KeyQuotaFor(r.Context(), k.Hash)
	if err != nil {
		h.internalError(w, "key quota", err)
		return
	}
	byHash := keyTotalsByHash(totals)
	quotaByHash := keyQuotasByHash(quotas)
	v := h.buildKeyView(k, spent, byHash[k.Hash], quotaByHash[k.Hash])
	v.Note = ""
	v.Accounts = []string{}
	writeJSON(w, http.StatusOK, userKeyView{Key: v, Groups: usage.Groups})
}

type keyRequest struct {
	Name         string             `json:"name"`
	Note         string             `json:"note"`
	Models       []string           `json:"models"`
	Accounts     []string           `json:"accounts"`
	MaxWorkers   *int               `json:"max_workers"`
	EvictWaiting bool               `json:"evict_waiting"`
	AutoRetry    bool               `json:"auto_retry"`
	LimitTotal   *float64           `json:"limit_total"`
	Limits       map[string]float64 `json:"limits"`
}

func (k keyRequest) update() store.KeyUpdate {
	return store.KeyUpdate{
		Name: k.Name, Note: k.Note, Models: k.Models, Accounts: k.Accounts, MaxWorkers: k.MaxWorkers, EvictWaiting: k.EvictWaiting, AutoRetry: k.AutoRetry, LimitTotal: k.LimitTotal, Limits: k.Limits,
	}
}

func (h *Handler) createKey(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	token, hash, err := h.control.CreateKey(r.Context(), req.update())
	if err != nil {
		h.fail(w, "create key", err)
		return
	}
	h.audit(r, "key_created", name+" "+hash)
	writeJSON(w, http.StatusOK, map[string]string{"key": token})
}

// updateKey and the other key routes name the key by its hash; an unknown
// hash is not found.
func (h *Handler) updateKey(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	var req keyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	next := strings.TrimSpace(req.Name)
	oldName, err := h.control.UpdateKey(r.Context(), hash, req.update())
	if err != nil {
		h.fail(w, "update key", err)
		return
	}
	detail := hash
	if oldName != next {
		detail = oldName + " → " + next + " " + hash
	}
	h.audit(r, "key_updated", detail)
	writeJSON(w, http.StatusOK, map[string]any{})
}

type resetKeyUsageRequest struct {
	Group        string `json:"group"`
	IncludeStats bool   `json:"include_stats"`
}

func (h *Handler) resetKeyUsage(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	var req resetKeyUsageRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := h.control.ResetKeyUsage(r.Context(), hash, req.Group, req.IncludeStats); err != nil {
		h.fail(w, "reset key usage", err)
		return
	}
	scope := cmp.Or(req.Group, "all")
	detail := hash + " " + scope
	if req.IncludeStats {
		detail += " +stats"
	}
	h.audit(r, "key_usage_reset", detail)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (h *Handler) revokeKey(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if err := h.control.RevokeKey(r.Context(), hash); err != nil {
		h.fail(w, "revoke key", err)
		return
	}
	h.audit(r, "key_revoked", hash)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (h *Handler) restoreKey(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if err := h.control.RestoreKey(r.Context(), hash); err != nil {
		h.fail(w, "restore key", err)
		return
	}
	h.audit(r, "key_restored", hash)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (h *Handler) enableKey(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if err := h.control.EnableKey(r.Context(), hash); err != nil {
		h.fail(w, "enable key", err)
		return
	}
	h.audit(r, "key_enabled", hash)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (h *Handler) deleteKey(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	name, err := h.control.DeleteKey(r.Context(), hash)
	if err != nil {
		h.fail(w, "delete key", err)
		return
	}
	h.audit(r, "key_deleted", name+" "+hash)
	writeJSON(w, http.StatusOK, map[string]any{})
}

type adminSessionView struct {
	ID        string    `json:"id"`
	Current   bool      `json:"current"`
	CreatedAt time.Time `json:"created_at"`
	SeenAt    time.Time `json:"seen_at"`
	ExpiresAt time.Time `json:"expires_at"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"user_agent"`
}

func (h *Handler) listSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := h.store.AdminSessions(r.Context())
	if err != nil {
		h.internalError(w, "list sessions", err)
		return
	}
	current := currentSession(r).PublicID
	out := []adminSessionView{}
	for _, s := range sessions {
		out = append(out, adminSessionView{ID: s.PublicID, Current: s.PublicID == current, CreatedAt: s.CreatedAt, SeenAt: s.SeenAt, ExpiresAt: s.ExpiresAt, IP: s.IP, UserAgent: s.UserAgent})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) revokeSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.store.DeleteAdminSessionByPublicID(r.Context(), id); err != nil {
		h.fail(w, "revoke session", err)
		return
	}
	h.audit(r, "session_revoked", id)
	writeJSON(w, http.StatusOK, map[string]any{})
}

type auditView struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	IP     string    `json:"ip"`
	Action string    `json:"action"`
	Detail string    `json:"detail"`
}

func (h *Handler) auditLog(w http.ResponseWriter, r *http.Request) {
	var before int64
	if raw := r.URL.Query().Get("before"); raw != "" {
		var err error
		if before, err = strconv.ParseInt(raw, 10, 64); err != nil {
			writeError(w, http.StatusBadRequest, "before must be an entry id")
			return
		}
	}
	entries, err := h.store.AuditLog(r.Context(), before, 100)
	if err != nil {
		h.internalError(w, "read audit log", err)
		return
	}
	out := []auditView{}
	for _, e := range entries {
		out = append(out, auditView(e))
	}
	writeJSON(w, http.StatusOK, out)
}
