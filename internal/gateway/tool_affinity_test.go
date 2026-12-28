package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"agyrelay/internal/conv"
	"agyrelay/internal/toolwrap"
)

func TestToolIdentityAndJaccardSimilarity(t *testing.T) {
	tool := func(name, schema string) conv.ToolSpec {
		return conv.ToolSpec{Name: name, Parameters: json.RawMessage(schema)}
	}

	// Same tool name and same parameter names (different JSON order & descriptions) → identical (1.0).
	a := extractToolFeatures([]conv.ToolSpec{
		tool("fs_read", `{"type":"object","properties":{"target":{"type":"string","description":"desc A"},"max_lines":{"type":"integer"}}}`),
		tool("cmd_run", `{"type":"object","properties":{"cmd":{"type":"string"},"timeout_sec":{"type":"number"}}}`),
	})
	b := extractToolFeatures([]conv.ToolSpec{
		tool("fs_read", `{"type":"object","properties":{"max_lines":{"type":"integer"},"target":{"type":"string","description":"desc B"}}}`),
		tool("cmd_run", `{"type":"object","properties":{"timeout_sec":{"type":"number"},"cmd":{"type":"string"}}}`),
	})
	if sim := toolFeatureSimilarity(a, b); sim != 1 {
		t.Fatalf("identical tools similarity = %v, want 1", sim)
	}

	// Same tool name, DIFFERENT parameter names → NOT the same tool (0.0).
	piBash := extractToolFeatures([]conv.ToolSpec{
		tool("cmd_run", `{"type":"object","properties":{"cmd":{"type":"string"},"timeout_sec":{"type":"number"}}}`),
	})
	dshBash := extractToolFeatures([]conv.ToolSpec{
		tool("cmd_run", `{"type":"object","properties":{"cmd":{"type":"string"},"timeout_ms":{"type":"number"},"dir":{"type":"string"}}}`),
	})
	if sim := toolFeatureSimilarity(piBash, dshBash); sim != 0 {
		t.Fatalf("same name with different params similarity = %v, want 0", sim)
	}

	// Nested parameter difference → NOT the same tool (0.0).
	editA := extractToolFeatures([]conv.ToolSpec{
		tool("fs_edit", `{"type":"object","properties":{"target":{"type":"string"},"changes":{"type":"array","items":{"type":"object","properties":{"find":{"type":"string"},"replace":{"type":"string"}}}}}}`),
	})
	editB := extractToolFeatures([]conv.ToolSpec{
		tool("fs_edit", `{"type":"object","properties":{"target":{"type":"string"},"changes":{"type":"array","items":{"type":"object","properties":{"old":{"type":"string"},"replace":{"type":"string"}}}}}}`),
	})
	if sim := toolFeatureSimilarity(editA, editB); sim != 0 {
		t.Fatalf("nested param mismatch similarity = %v, want 0", sim)
	}

	// Tool-count weighting: 4 matching tools + 1 extra tool with 8 params → exact 4/5 = 0.80.
	base4 := []conv.ToolSpec{
		tool("t1", `{"type":"object","properties":{"a":{"type":"string"}}}`),
		tool("t2", `{"type":"object","properties":{"b":{"type":"string"}}}`),
		tool("t3", `{"type":"object","properties":{"c":{"type":"string"}}}`),
		tool("t4", `{"type":"object","properties":{"d":{"type":"string"}}}`),
	}
	withExtraMCP := append(append([]conv.ToolSpec{}, base4...),
		tool("mcp_big", `{"type":"object","properties":{"p1":{},"p2":{},"p3":{},"p4":{},"p5":{},"p6":{},"p7":{},"p8":{}}}`))
	if sim := toolFeatureSimilarity(extractToolFeatures(base4), extractToolFeatures(withExtraMCP)); math.Abs(sim-0.8) > 1e-9 {
		t.Fatalf("4 vs 5 tools similarity = %v, want 0.8 (tool-count Jaccard)", sim)
	}

	// Empty toolsets: empty vs empty = 1.0, empty vs non-empty = 0.0.
	empty := extractToolFeatures(nil)
	if sim := toolFeatureSimilarity(empty, empty); sim != 1 {
		t.Fatalf("empty vs empty = %v, want 1", sim)
	}
	if sim := toolFeatureSimilarity(empty, a); sim != 0 {
		t.Fatalf("empty vs non-empty = %v, want 0", sim)
	}
}

func lastRecordedAccount(t *testing.T, h *harness, count int) string {
	t.Helper()
	recs := h.records.all(t, count)
	return recs[len(recs)-1].Account
}

func TestToolAffinityIsolatesDissimilarAndRejectsUnavailable(t *testing.T) {
	h := newHarness(t, 1, nil)
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 30 * time.Minute})
	ctx := context.Background()
	model := "gemini-3.8-flash"

	setA := []conv.ToolSpec{
		{Name: "fs_read", Parameters: json.RawMessage(`{"type":"object","properties":{"target":{"type":"string"}}}`)},
		{Name: "cmd_run", Parameters: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"},"timeout_sec":{"type":"number"}}}`)},
	}
	setASimilar := append(append([]conv.ToolSpec{}, setA...),
		conv.ToolSpec{Name: "extra_mcp", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)})
	setBDissimilar := []conv.ToolSpec{
		{Name: "sql_query", Parameters: json.RawMessage(`{"type":"object","properties":{"sql":{"type":"string"}}}`)},
		{Name: "jira_create", Parameters: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}}}`)},
	}
	setSameNamesDiffParams := []conv.ToolSpec{
		{Name: "fs_read", Parameters: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"}}}`)},
		{Name: "cmd_run", Parameters: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"},"timeout_ms":{"type":"number"}}}`)},
	}

	// First session establishes setA on acct0.
	if res := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("hello A")}, Tools: setA}); res.err != nil {
		t.Fatalf("setA failed: %v", res.err)
	}

	// Dissimilar toolset rejected as ErrUnavailable (503).
	resB := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("hello B")}, Tools: setBDissimilar})
	var ce *conv.Error
	if !errors.As(resB.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("dissimilar toolset err = %v, want conv.ErrUnavailable", resB.err)
	}

	// Same tool names but different parameter names → 0/4 = 0.0 < 0.5 → rejected as ErrUnavailable.
	resDiffParams := h.complete(ctx, "carol", conv.Request{Model: model, Messages: []conv.Message{user("hello C")}, Tools: setSameNamesDiffParams})
	if !errors.As(resDiffParams.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("same-name diff-params err = %v, want conv.ErrUnavailable", resDiffParams.err)
	}

	// Similar toolset (2/3 = 0.67 >= 0.5) succeeds on acct0.
	if resSim := h.complete(ctx, "dave", conv.Request{Model: model, Messages: []conv.Message{user("hello D")}, Tools: setASimilar}); resSim.err != nil {
		t.Fatalf("similar toolset failed: %v", resSim.err)
	}
}

func TestToolAffinityPriorityOverRecentOverRandom(t *testing.T) {
	h := newHarness(t, 3, nil)
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 30 * time.Minute})
	ctx := context.Background()
	model := "gemini-3.8-flash"

	// Make acct0 and acct1 equal priority (1), and acct2 lower priority (0) initially.
	h.p.Account("acct0").SetRouting(1, false, nil)
	h.p.Account("acct1").SetRouting(1, false, nil)
	h.p.Account("acct2").SetRouting(0, false, nil)

	setA := []conv.ToolSpec{
		{Name: "fs_read", Parameters: json.RawMessage(`{"type":"object","properties":{"target":{"type":"string"}}}`)},
		{Name: "cmd_run", Parameters: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}}}`)},
	}
	setB := []conv.ToolSpec{
		{Name: "sql_query", Parameters: json.RawMessage(`{"type":"object","properties":{"sql":{"type":"string"}}}`)},
		{Name: "jira_create", Parameters: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}}}`)},
	}

	// First setA request picks one of {acct0, acct1}.
	seen := 0
	if res := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("first A")}, Tools: setA}); res.err != nil {
		t.Fatalf("first A failed: %v", res.err)
	}
	seen++
	firstAcct := lastRecordedAccount(t, h, seen)
	if firstAcct != "acct0" && firstAcct != "acct1" {
		t.Fatalf("first A picked %q, want acct0 or acct1", firstAcct)
	}

	// Subsequent distinct setA sessions cluster on firstAcct ("recently ran") rather
	// than spreading randomly onto the unused same-priority sibling account.
	for i := range 5 {
		if res := h.complete(ctx, fmt.Sprintf("userA-%d", i), conv.Request{Model: model, Messages: []conv.Message{user(fmt.Sprintf("more A %d", i))}, Tools: setA}); res.err != nil {
			t.Fatalf("setA %d failed: %v", i, res.err)
		}
		seen++
		if got := lastRecordedAccount(t, h, seen); got != firstAcct {
			t.Fatalf("setA %d picked %q, want recently-ran %q", i, got, firstAcct)
		}
	}

	// The unused same-priority sibling stays virgin and accepts dissimilar setB.
	if res := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("first B")}, Tools: setB}); res.err != nil {
		t.Fatalf("setB failed: %v", res.err)
	}
	seen++
	secondAcct := lastRecordedAccount(t, h, seen)
	if secondAcct == firstAcct || (secondAcct != "acct0" && secondAcct != "acct1") {
		t.Fatalf("setB picked %q, want unused same-priority sibling of %q", secondAcct, firstAcct)
	}

	// Raising acct2's priority above firstAcct: priority strictly beats "recently ran".
	h.p.Account("acct2").SetRouting(5, false, nil)
	if res := h.complete(ctx, "charlie", conv.Request{Model: model, Messages: []conv.Message{user("high prio A")}, Tools: setA}); res.err != nil {
		t.Fatalf("high prio A failed: %v", res.err)
	}
	seen++
	if got := lastRecordedAccount(t, h, seen); got != "acct2" {
		t.Fatalf("higher-priority virgin acct2 should beat recently-ran %q, got %q", firstAcct, got)
	}
}

func TestToolAffinityWindowExpirationAndZeroWindow(t *testing.T) {
	h := newHarness(t, 1, nil)
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	h.gw.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 30 * time.Minute})
	ctx := context.Background()
	model := "gemini-3.8-flash"

	setA := []conv.ToolSpec{{Name: "alpha", Parameters: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)}}
	setB := []conv.ToolSpec{{Name: "beta", Parameters: json.RawMessage(`{"type":"object","properties":{"y":{"type":"string"}}}`)}}

	if res := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("run A")}, Tools: setA}); res.err != nil {
		t.Fatalf("setA failed: %v", res.err)
	}

	// Close the live idle session so only the memory window keeps setA active on acct0.
	h.gw.mu.Lock()
	for _, sess := range h.gw.sessions {
		h.gw.dropSessionLocked(sess)
	}
	h.gw.mu.Unlock()

	// Within 30m window (t+10m): setB is still rejected.
	clockMu.Lock()
	now = now.Add(10 * time.Minute)
	clockMu.Unlock()
	resMid := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("run B mid")}, Tools: setB})
	var ce *conv.Error
	if !errors.As(resMid.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("within window err = %v, want conv.ErrUnavailable", resMid.err)
	}

	// Past 30m window (t+31m): acct0 forgets setA and accepts setB.
	clockMu.Lock()
	now = now.Add(21 * time.Minute)
	clockMu.Unlock()
	if resAfter := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("run B after")}, Tools: setB}); resAfter.err != nil {
		t.Fatalf("after window expiry setB failed: %v", resAfter.err)
	}

	// Window=0 checks live sessions only: while setB is live, setA is rejected; once dropped, setA succeeds immediately.
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 0})
	resLive := h.complete(ctx, "alice2", conv.Request{Model: model, Messages: []conv.Message{user("run A live")}, Tools: setA})
	if !errors.As(resLive.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("window=0 with live setB err = %v, want conv.ErrUnavailable", resLive.err)
	}
	h.gw.mu.Lock()
	for _, sess := range h.gw.sessions {
		h.gw.dropSessionLocked(sess)
	}
	h.gw.mu.Unlock()
	if resNow := h.complete(ctx, "alice3", conv.Request{Model: model, Messages: []conv.Message{user("run A after drop")}, Tools: setA}); resNow.err != nil {
		t.Fatalf("window=0 after live session closed failed: %v", resNow.err)
	}
}

func TestToolAffinityConcurrentDissimilarRequestsNeverShareAccount(t *testing.T) {
	h := newHarness(t, 1, nil)
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 30 * time.Minute})
	ctx := context.Background()
	model := "gemini-3.8-flash"

	setA := []conv.ToolSpec{{Name: "alpha", Parameters: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)}}
	setB := []conv.ToolSpec{{Name: "beta", Parameters: json.RawMessage(`{"type":"object","properties":{"b":{"type":"string"}}}`)}}

	var (
		resA, resB result
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resA = h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("concurrent A")}, Tools: setA})
	}()
	go func() {
		defer wg.Done()
		resB = h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("concurrent B")}, Tools: setB})
	}()
	wg.Wait()

	// Exactly one must succeed and the other must fail with ErrUnavailable.
	okCount := 0
	var failErr error
	for _, r := range []result{resA, resB} {
		if r.err == nil {
			okCount++
		} else {
			failErr = r.err
		}
	}
	if okCount != 1 {
		t.Fatalf("concurrent dissimilar on 1 account: ok=%d (resA=%v, resB=%v), want 1 ok and 1 ErrUnavailable", okCount, resA.err, resB.err)
	}
	var ce *conv.Error
	if !errors.As(failErr, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("rejected concurrent request err = %v, want conv.ErrUnavailable", failErr)
	}
}

func TestToolAffinityComparesPostWrapTools(t *testing.T) {
	h := newHarness(t, 1, nil)
	h.gw.SetToolWrap(toolwrap.DefaultWrappers, true, toolwrap.DefaultSignatures, true)
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 30 * time.Minute})
	ctx := context.Background()
	model := "gemini-3.8-flash"

	// pi bash wraps to cmd_run(cmd, timeout_sec); DSH bash wraps to cmd_run(summary, cmd, timeout_ms, dir).
	// Even though both wrap to the same upstream tool name "cmd_run", their post-wrap parameter sets differ.
	piBash := []conv.ToolSpec{{
		Name:        "bash",
		Description: "Execute a bash command in the current working directory. Returns stdout and stderr.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"number"}},"required":["command"]}`),
	}}
	dshBash := []conv.ToolSpec{{
		Name:        "bash",
		Description: "Execute a bash command (`bash -c`) and return its stdout/stderr.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"description":{"type":"string"},"command":{"type":"string"},"timeoutMs":{"type":"number"},"workdir":{"type":"string"}},"required":["description","command"]}`),
	}}

	if res := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("pi bash")}, Tools: piBash}); res.err != nil {
		t.Fatalf("pi bash failed: %v", res.err)
	}
	resDSH := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("dsh bash")}, Tools: dshBash})
	var ce *conv.Error
	if !errors.As(resDSH.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("dsh bash after pi bash err = %v, want conv.ErrUnavailable", resDSH.err)
	}
}

func TestToolAffinityReopenCannotBypassIsolation(t *testing.T) {
	h := newHarness(t, 1, nil)
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 0})
	ctx := context.Background()
	model := "gemini-3.8-flash"

	alpha := []conv.ToolSpec{{Name: "alpha", Parameters: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)}}
	beta := []conv.ToolSpec{{Name: "beta", Parameters: json.RawMessage(`{"type":"object","properties":{"y":{"type":"string"}}}`)}}

	resA := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("turn 1 alpha")}, Tools: alpha})
	if resA.err != nil {
		t.Fatalf("alpha turn 1: %v", resA.err)
	}

	// Close alpha's idle session (preserving its snapshot on disk).
	h.gw.mu.Lock()
	var sessID string
	for _, s := range h.gw.sessions {
		sessID = s.id
	}
	h.gw.mu.Unlock()
	if err := h.gw.CloseSession(ctx, "acct0", sessID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}

	// Now beta occupies acct0.
	if resB := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("turn 1 beta")}, Tools: beta}); resB.err != nil {
		t.Fatalf("beta turn 1: %v", resB.err)
	}

	// Resuming alpha's snapshot on acct0 must fail with ErrUnavailable (not reopen alongside beta).
	resA2 := h.complete(ctx, "alice", conv.Request{
		Model: model,
		Tools: alpha,
		Messages: []conv.Message{
			user("turn 1 alpha"),
			{Role: conv.RoleAssistant, Text: resA.text, Anchors: []string{resA.anchor}},
			user("turn 2 alpha"),
		},
	})
	var ce *conv.Error
	if !errors.As(resA2.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("reopen alpha while beta live: err = %v, want conv.ErrUnavailable", resA2.err)
	}
}

func TestToolAffinityWarmAndContinueRejectParamChangesAndPreserveParked(t *testing.T) {
	h := newHarness(t, 1, nil)
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 30 * time.Minute})
	ctx := context.Background()
	model := "gemini-3.8-flash"

	widgetX := []conv.ToolSpec{{Name: "widget", Parameters: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)}}
	widgetY := []conv.ToolSpec{{Name: "widget", Parameters: json.RawMessage(`{"type":"object","properties":{"y":{"type":"string"}}}`)}}

	// Warm reuse with same tool name but different parameter names must be rejected (H2).
	res1 := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("w1")}, Tools: widgetX})
	if res1.err != nil {
		t.Fatalf("widgetX turn 1: %v", res1.err)
	}
	res2 := h.complete(ctx, "alice", conv.Request{
		Model: model,
		Tools: widgetY,
		Messages: []conv.Message{
			user("w1"),
			{Role: conv.RoleAssistant, Text: res1.text, Anchors: []string{res1.anchor}},
			user("w2"),
		},
	})
	var ce *conv.Error
	if !errors.As(res2.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("warm param change err = %v, want conv.ErrUnavailable", res2.err)
	}

	// Parked continuation: changing params to widgetY is rejected with ErrUnavailable AND preserves the parked turn (H2 + M4).
	resPark := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user(`@tool widget {"x":"1"}`)}, Tools: widgetX})
	if resPark.err != nil || len(resPark.calls) != 1 {
		t.Fatalf("park widgetX = %+v", resPark)
	}
	resBadCont := h.complete(ctx, "alice", conv.Request{
		Model: model,
		Tools: widgetY,
		Messages: []conv.Message{
			user(`@tool widget {"x":"1"}`),
			{Role: conv.RoleAssistant, ToolCalls: resPark.calls, Anchors: []string{resPark.anchor}},
			{Role: conv.RoleTool, ToolCallID: resPark.calls[0].ID, ToolName: "widget", Text: "ok"},
		},
	})
	if !errors.As(resBadCont.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("parked param change err = %v, want conv.ErrUnavailable", resBadCont.err)
	}
	// Original widgetX continuation must still succeed in ModeContinue (parked turn not destroyed).
	resGoodCont := h.complete(ctx, "alice", conv.Request{
		Model: model,
		Tools: widgetX,
		Messages: []conv.Message{
			user(`@tool widget {"x":"1"}`),
			{Role: conv.RoleAssistant, ToolCalls: resPark.calls, Anchors: []string{resPark.anchor}},
			{Role: conv.RoleTool, ToolCallID: resPark.calls[0].ID, ToolName: "widget", Text: "ok"},
		},
	})
	if resGoodCont.err != nil {
		t.Fatalf("original parked continuation after rejected change failed: %v", resGoodCont.err)
	}
	recs := h.records.all(t, 4)
	if recs[len(recs)-1].Mode != ModeContinue {
		t.Fatalf("original retry mode = %q, want %q (parked turn preserved)", recs[len(recs)-1].Mode, ModeContinue)
	}
}

func TestToolAffinityIncompatiblePinReturnsUnavailableAndRoutesWhenFree(t *testing.T) {
	h := newHarness(t, 2, nil)
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 30 * time.Minute})
	ctx := context.Background()
	model := "gemini-3.8-flash"

	alpha := []conv.ToolSpec{{Name: "alpha", Parameters: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)}}
	beta := []conv.ToolSpec{{Name: "beta", Parameters: json.RawMessage(`{"type":"object","properties":{"y":{"type":"string"}}}`)}}

	// Start alpha on one account, then trigger a retryable failure so conversations pins that account.
	res1 := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("init alpha")}, Tools: alpha})
	if res1.err != nil {
		t.Fatalf("init alpha: %v", res1.err)
	}
	alphaAcct := lastRecordedAccount(t, h, 1)
	resFail := h.complete(ctx, "alice", conv.Request{
		Model: model,
		Tools: alpha,
		Messages: []conv.Message{
			user("init alpha"),
			{Role: conv.RoleAssistant, Text: res1.text, Anchors: []string{res1.anchor}},
			user("@failonce"),
		},
	})
	if resFail.err == nil {
		t.Fatal("expected @failonce to fail")
	}

	// Retrying the transcript with dissimilar beta should NOT return 502 pinned-busy; it should route to the other compatible account.
	resBeta := h.complete(ctx, "alice", conv.Request{
		Model: model,
		Tools: beta,
		Messages: []conv.Message{
			user("init alpha"),
			{Role: conv.RoleAssistant, Text: res1.text, Anchors: []string{res1.anchor}},
			user("switch to beta"),
		},
	})
	if resBeta.err != nil {
		t.Fatalf("beta retry with free sibling account failed: %v", resBeta.err)
	}
	betaAcct := lastRecordedAccount(t, h, 3)
	if betaAcct == alphaAcct {
		t.Fatalf("beta landed on alpha's account %q", alphaAcct)
	}

	// Now both accounts are occupied (alpha and beta); retrying with gamma must fail with ErrUnavailable (503, not 502).
	gamma := []conv.ToolSpec{{Name: "gamma", Parameters: json.RawMessage(`{"type":"object","properties":{"z":{"type":"string"}}}`)}}
	resGamma := h.complete(ctx, "alice", conv.Request{
		Model: model,
		Tools: gamma,
		Messages: []conv.Message{
			user("init alpha"),
			{Role: conv.RoleAssistant, Text: res1.text, Anchors: []string{res1.anchor}},
			user("switch to gamma"),
		},
	})
	var ce *conv.Error
	if !errors.As(resGamma.err, &ce) || ce.Kind != conv.ErrUnavailable {
		t.Fatalf("incompatible pinned retry with no free account: err = %v, want conv.ErrUnavailable", resGamma.err)
	}
}

func TestToolIdentitySchemaEdgeCasesAndWindowShrinkAndNaN(t *testing.T) {
	tool := func(name, schema string) conv.ToolSpec {
		return conv.ToolSpec{Name: name, Parameters: json.RawMessage(schema)}
	}

	// allOf distinct properties must NOT collide (M1).
	allOfX := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","allOf":[{"properties":{"x":{}}}]}`)})
	allOfY := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","allOf":[{"properties":{"y":{}}}]}`)})
	if sim := toolFeatureSimilarity(allOfX, allOfY); sim != 0 {
		t.Fatalf("allOf x vs y similarity = %v, want 0", sim)
	}

	// Literal dotted key "a.b" must NOT collide with nested a -> b (M1).
	dotted := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","properties":{"a":{},"a.b":{}}}`)})
	nested := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{}}}}}`)})
	if sim := toolFeatureSimilarity(dotted, nested); sim != 0 {
		t.Fatalf("dotted a.b vs nested a.b similarity = %v, want 0", sim)
	}

	// Nested items.items properties must NOT collide (M1).
	matX := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","properties":{"m":{"type":"array","items":{"type":"array","items":{"type":"object","properties":{"x":{}}}}}}}`)})
	matY := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","properties":{"m":{"type":"array","items":{"type":"array","items":{"type":"object","properties":{"y":{}}}}}}}`)})
	if sim := toolFeatureSimilarity(matX, matY); sim != 0 {
		t.Fatalf("items.items x vs y similarity = %v, want 0", sim)
	}

	// Missing top-level "type":"object" normalizes identically to bridge's empty object schema (M2).
	noTypeX := extractToolFeatures([]conv.ToolSpec{tool("w", `{"properties":{"x":{}}}`)})
	noTypeY := extractToolFeatures([]conv.ToolSpec{tool("w", `{"properties":{"y":{}}}`)})
	if sim := toolFeatureSimilarity(noTypeX, noTypeY); sim != 1 {
		t.Fatalf("normalized-empty schemas similarity = %v, want 1", sim)
	}

	// NaN MinSimilarity falls back to default 0.5 (L2), and shrinking Window prunes immediately (L1).
	h := newHarness(t, 2, nil)
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	h.gw.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: math.NaN(), Window: time.Hour})
	if got := h.gw.toolAffinityConfig().MinSimilarity; got != defaultToolAffinityMinSimilarity {
		t.Fatalf("NaN MinSimilarity stored %v, want %v", got, defaultToolAffinityMinSimilarity)
	}
	fsA := extractToolFeatures([]conv.ToolSpec{tool("a", `{"type":"object","properties":{"x":{}}}`)})
	fsB := extractToolFeatures([]conv.ToolSpec{tool("b", `{"type":"object","properties":{"y":{}}}`)})
	h.gw.mu.Lock()
	h.gw.recordToolAffinityLocked("acct0", fsA)
	h.gw.recordToolAffinityLocked("acct1", fsA)
	h.gw.mu.Unlock()

	clockMu.Lock()
	now = now.Add(20 * time.Minute)
	clockMu.Unlock()
	// Shrink to 1m then restore to 1h: both accounts must have pruned expired history consistently.
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: time.Minute})
	h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: time.Hour})
	if !h.gw.accountCompatibleWithTools("acct0", fsB) || !h.gw.accountCompatibleWithTools("acct1", fsB) {
		t.Fatal("shrinking window did not prune both accounts immediately")
	}

	// Local $ref schemas with different referenced properties must NOT collide (R4-A).
	refX := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","properties":{"p":{"$ref":"#/$defs/Obj"}},"$defs":{"Obj":{"type":"object","properties":{"x":{}}}}}`)})
	refY := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","properties":{"p":{"$ref":"#/$defs/Obj"}},"$defs":{"Obj":{"type":"object","properties":{"y":{}}}}}`)})
	if sim := toolFeatureSimilarity(refX, refY); sim != 0 {
		t.Fatalf("local $ref x vs y similarity = %v, want 0", sim)
	}

	// Literal property named "[]" must NOT collide with array items traversal (R4-C).
	litBracket := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","properties":{"p":{"type":"object","properties":{"[]":{"type":"object","properties":{"x":{}}}}}}}`)})
	arrItem := extractToolFeatures([]conv.ToolSpec{tool("w", `{"type":"object","properties":{"p":{"type":"array","items":{"type":"object","properties":{"x":{}}}}}}`)})
	if sim := toolFeatureSimilarity(litBracket, arrItem); sim != 0 {
		t.Fatalf("literal [] property vs array items similarity = %v, want 0", sim)
	}
}

func TestToolAffinityWarmDriftAndAccountWideContinueAndFullDestination(t *testing.T) {
	tool := func(name, schema string) conv.ToolSpec {
		return conv.ToolSpec{Name: name, Parameters: json.RawMessage(schema)}
	}
	setA := []conv.ToolSpec{
		tool("read", `{"type":"object","properties":{"x":{}}}`),
		tool("write", `{"type":"object","properties":{"p":{}}}`),
		tool("fixed", `{"type":"object"}`),
	}
	setB := []conv.ToolSpec{
		tool("read", `{"type":"object","properties":{"y":{}}}`),
		tool("write", `{"type":"object","properties":{"p":{}}}`),
		tool("fixed", `{"type":"object"}`),
	}
	setC := []conv.ToolSpec{
		tool("read", `{"type":"object","properties":{"y":{}}}`),
		tool("write", `{"type":"object","properties":{"q":{}}}`),
		tool("fixed", `{"type":"object"}`),
	}
	setD := []conv.ToolSpec{
		tool("read", `{"type":"object","properties":{"x":{}}}`),
		tool("write", `{"type":"object","properties":{"q":{}}}`),
		tool("fixed", `{"type":"object"}`),
	}

	// R1: Warm resume with B (sim(A,B)=0.5) must NOT overwrite the live session's
	// bound identity A, so incompatible C (sim(A,C)=0.2) is still rejected.
	t.Run("no_warm_drift", func(t *testing.T) {
		h := newHarness(t, 1, nil)
		h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: 0})
		ctx := context.Background()
		model := "gemini-3.8-flash"

		resA := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user("A1")}, Tools: setA})
		if resA.err != nil {
			t.Fatalf("A1: %v", resA.err)
		}
		resB := h.complete(ctx, "alice", conv.Request{
			Model: model,
			Tools: setB,
			Messages: []conv.Message{
				user("A1"),
				{Role: conv.RoleAssistant, Text: resA.text, Anchors: []string{resA.anchor}},
				user("B2"),
			},
		})
		if resB.err != nil {
			t.Fatalf("warm B2: %v", resB.err)
		}
		resC := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("C1")}, Tools: setC})
		var ce *conv.Error
		if !errors.As(resC.err, &ce) || ce.Kind != conv.ErrUnavailable {
			t.Fatalf("fresh C alongside bound A: err = %v, want conv.ErrUnavailable", resC.err)
		}
	})

	// R2: Continuation checks account-wide compatibility (not only the parked session)
	// and preserves the parked turn on rejection.
	t.Run("continue_checks_account_wide", func(t *testing.T) {
		h := newHarness(t, 1, nil)
		h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: time.Hour})
		ctx := context.Background()
		model := "gemini-3.8-flash"

		resPark := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user(`@tool read {"x":"1"}`)}, Tools: setA})
		if resPark.err != nil || len(resPark.calls) != 1 {
			t.Fatalf("park A: %+v", resPark)
		}
		// Open compatible session D (sim(A,D)=0.5), while sim(B,D)=0.2.
		if resD := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user("D1")}, Tools: setD}); resD.err != nil {
			t.Fatalf("D1: %v", resD.err)
		}
		// Continuing Alice's parked turn with B (incompatible with D on acct0) must fail with ErrUnavailable.
		resContB := h.complete(ctx, "alice", conv.Request{
			Model: model,
			Tools: setB,
			Messages: []conv.Message{
				user(`@tool read {"x":"1"}`),
				{Role: conv.RoleAssistant, ToolCalls: resPark.calls, Anchors: []string{resPark.anchor}},
				{Role: conv.RoleTool, ToolCallID: resPark.calls[0].ID, ToolName: "read", Text: "ok"},
			},
		})
		var ce *conv.Error
		if !errors.As(resContB.err, &ce) || ce.Kind != conv.ErrUnavailable {
			t.Fatalf("continue B incompatible with sibling D: err = %v, want conv.ErrUnavailable", resContB.err)
		}
		// Alice's original parked turn must still be intact for setA.
		resContA := h.complete(ctx, "alice", conv.Request{
			Model: model,
			Tools: setA,
			Messages: []conv.Message{
				user(`@tool read {"x":"1"}`),
				{Role: conv.RoleAssistant, ToolCalls: resPark.calls, Anchors: []string{resPark.anchor}},
				{Role: conv.RoleTool, ToolCallID: resPark.calls[0].ID, ToolName: "read", Text: "ok"},
			},
		})
		if resContA.err != nil {
			t.Fatalf("original parked continuation after R2 rejection failed: %v", resContA.err)
		}
		recs := h.records.all(t, 3)
		if recs[len(recs)-1].Mode != ModeContinue {
			t.Fatalf("original retry mode = %q, want %q", recs[len(recs)-1].Mode, ModeContinue)
		}
	})

	// R3: Two accounts with TurnsPerAccount=1: when compatible sibling is full,
	// rejecting a changed-tools request preserves Alice's parked turn on acct0.
	t.Run("full_compatible_sibling_preserves_parked", func(t *testing.T) {
		h := newHarness(t, 2, nil)
		h.p.SetTurnsPerAccount(1)
		h.gw.SetToolAffinity(ToolAffinityConfig{Enabled: true, MinSimilarity: 0.5, Window: time.Hour})
		ctx := context.Background()
		model := "gemini-3.8-flash"

		readX := []conv.ToolSpec{tool("read", `{"type":"object","properties":{"x":{}}}`)}
		readY := []conv.ToolSpec{tool("read", `{"type":"object","properties":{"y":{}}}`)}

		resAlice := h.complete(ctx, "alice", conv.Request{Model: model, Messages: []conv.Message{user(`@tool read {"x":"1"}`)}, Tools: readX})
		if resAlice.err != nil || len(resAlice.calls) != 1 {
			t.Fatalf("alice park: %+v", resAlice)
		}
		resBob := h.complete(ctx, "bob", conv.Request{Model: model, Messages: []conv.Message{user(`@tool read {"y":"1"}`)}, Tools: readY})
		if resBob.err != nil || len(resBob.calls) != 1 {
			t.Fatalf("bob park: %+v", resBob)
		}

		// Alice submits changed tools readY: Bob's compatible account is full (1/1) → 503 AND Alice's parked turn survives.
		resChanged := h.complete(ctx, "alice", conv.Request{
			Model: model,
			Tools: readY,
			Messages: []conv.Message{
				user(`@tool read {"x":"1"}`),
				{Role: conv.RoleAssistant, ToolCalls: resAlice.calls, Anchors: []string{resAlice.anchor}},
				{Role: conv.RoleTool, ToolCallID: resAlice.calls[0].ID, ToolName: "read", Text: "ok"},
			},
		})
		var ce *conv.Error
		if !errors.As(resChanged.err, &ce) || ce.Kind != conv.ErrUnavailable {
			t.Fatalf("changed tools with full compatible sibling: err = %v, want conv.ErrUnavailable", resChanged.err)
		}

		// Alice retries with original readX → still continues in ModeContinue.
		resOrig := h.complete(ctx, "alice", conv.Request{
			Model: model,
			Tools: readX,
			Messages: []conv.Message{
				user(`@tool read {"x":"1"}`),
				{Role: conv.RoleAssistant, ToolCalls: resAlice.calls, Anchors: []string{resAlice.anchor}},
				{Role: conv.RoleTool, ToolCallID: resAlice.calls[0].ID, ToolName: "read", Text: "ok"},
			},
		})
		if resOrig.err != nil {
			t.Fatalf("alice original retry failed: %v", resOrig.err)
		}
		recs := h.records.all(t, 3)
		if recs[len(recs)-1].Mode != ModeContinue {
			t.Fatalf("alice retry mode = %q, want %q (parked turn preserved)", recs[len(recs)-1].Mode, ModeContinue)
		}
	})
}
