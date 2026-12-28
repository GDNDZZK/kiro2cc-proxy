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
