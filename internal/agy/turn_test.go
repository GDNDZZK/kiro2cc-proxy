package agy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agyrelay/internal/agy/agytest"
)

const (
	envFrontIsolationStub    = "TEST_AGY_FRONT_STUB"
	envFrontHangOnWorkerExit = "TEST_AGY_FRONT_HANG"
	envWorkerSleepStub       = "TEST_AGY_WORKER_SLEEP"
)

func TestMain(m *testing.M) {
	switch {
	case os.Getenv(agytest.EnvRun) == "1":
		agytest.Main()
		os.Exit(0)
	case os.Getenv(envWorkerSleepStub) == "1":
		select {}
	case os.Getenv(envFrontIsolationStub) == "1":
		runIsolatedFrontStub()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runIsolatedFrontStub mimics `agy acp --process-per-session` with two real
// child worker processes in the front's process group. Session s1 ignores
// session/cancel and fails its prompt once worker 1 exits (unless
// envFrontHangOnWorkerExit is set); session s2 answers prompts normally.
func runIsolatedFrontStub() {
	var geminiDir string
	for i, arg := range os.Args {
		if arg == "--gemini-dir" && i+1 < len(os.Args) {
			geminiDir = os.Args[i+1]
		}
	}
	exe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	spawnWorker := func() (*exec.Cmd, chan struct{}) {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), envWorkerSleepStub+"=1")
		if err := cmd.Start(); err != nil {
			os.Exit(2)
		}
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		return cmd, done
	}
	w1, w1Done := spawnWorker()
	w2, _ := spawnWorker()
	defer func() {
		_ = w1.Process.Kill()
		_ = w2.Process.Kill()
	}()

	logPath := filepath.Join(geminiDir, "antigravity-cli", "log", fmt.Sprintf("acp-front-20260101_000000-%d.log", os.Getpid()))
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		os.Exit(2)
	}
	frontLog := fmt.Sprintf(
		"I0101 00:00:00.000000 1 front.go:1] front: started worker 1 (pid %d)\n"+
			"I0101 00:00:00.000001 1 front.go:1] front: started worker 2 (pid %d)\n"+
			"I0101 00:00:00.000002 1 front.go:1] front: session s1 served by worker 1\n"+
			"I0101 00:00:00.000003 1 front.go:1] front: session s2 served by worker 2\n",
		w1.Process.Pid, w2.Process.Pid,
	)
	if err := os.WriteFile(logPath, []byte(frontLog), 0o600); err != nil {
		os.Exit(2)
	}

	var outMu sync.Mutex
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		raw, _ := json.Marshal(v)
		outMu.Lock()
		defer outMu.Unlock()
		_, _ = out.Write(raw)
		_ = out.WriteByte('\n')
		_ = out.Flush()
	}

	hangOnExit := os.Getenv(envFrontHangOnWorkerExit) == "1"
	nextSession := 0
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.Method == "" {
			continue
		}
		switch msg.Method {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocolVersion":   1,
					"agentInfo":         map[string]string{"name": "stub-front", "version": "1.5.3"},
					"agentCapabilities": map[string]any{"sessionCapabilities": map[string]any{"resume": map[string]any{}}},
				},
			})
		case "session/new":
			nextSession++
			id := fmt.Sprintf("s%d", nextSession)
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]any{"sessionId": id, "models": map[string]any{"availableModels": agytest.Models}},
			})
		case "session/set_config_option":
			send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			id := msg.ID
			if p.SessionID == "s1" {
				go func() {
					if hangOnExit {
						return
					}
					<-w1Done
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"error":   map[string]any{"code": -32603, "message": "worker 1 exited"},
					})
				}()
			} else {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result":  map[string]any{"stopReason": StopEndTurn},
				})
			}
		case "session/cancel":
			// Intentionally ignored so cancelGrace exercises forceStop.
		}
	}
}

type loggedRPC struct {
	Method string `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
	} `json:"params"`
}

func readRPCLog(t *testing.T, path string) []loggedRPC {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []loggedRPC
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry loggedRPC
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		out = append(out, entry)
	}
	return out
}

func startFakeProc(t *testing.T, extraEnv ...string) (*Proc, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "rpc.jsonl")
	env := append([]string{agytest.EnvRun + "=1", "FAKE_AGY_LOG=" + logPath}, extraEnv...)
	proc, err := StartProc(context.Background(), ProcConfig{
		Bin:       exe,
		Home:      dir,
		GeminiDir: filepath.Join(dir, "gemini"),
		Workdir:   dir,
		Env:       env,
		Log:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		proc.Kill()
		<-proc.Done()
	})
	return proc, logPath
}

func TestCancelDuringSetConfigOptionSkipsPrompt(t *testing.T) {
	proc, logPath := startFakeProc(t, "FAKE_AGY_CONFIG_DELAY=150ms")
	sessID, _, err := proc.NewSession(context.Background(), SessionSpec{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	turn := proc.RunTurn(TurnSpec{
		SessionID: sessID,
		Model:     "gemini-3.8-flash-low",
		Prompt:    []ContentBlock{TextBlock("hello")},
	})
	time.Sleep(25 * time.Millisecond)
	turn.Cancel()

	select {
	case <-turn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not settle after cancel during SetConfigOption")
	}
	if elapsed := time.Since(start); elapsed > 120*time.Millisecond {
		t.Fatalf("cancel waited %v for SetConfigOption to finish", elapsed)
	}
	if out := turn.Outcome(); out.Err != nil || out.StopReason != StopCancelled {
		t.Fatalf("outcome = %+v, want StopCancelled", out)
	}
	if !proc.Alive() {
		t.Fatal("proc was killed by early cancel")
	}

	// Wait past the fake's config delay to confirm no late prompt was written.
	time.Sleep(180 * time.Millisecond)
	for _, entry := range readRPCLog(t, logPath) {
		if entry.Method == "session/prompt" || entry.Method == "session/cancel" {
			t.Fatalf("unexpected RPC %q sent after early cancel", entry.Method)
		}
	}

	// Session stays healthy for a subsequent turn.
	next := proc.RunTurn(TurnSpec{
		SessionID: sessID,
		Model:     "gemini-3.8-flash-low",
		Prompt:    []ContentBlock{TextBlock("after cancel")},
	})
	select {
	case <-next.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("subsequent turn did not finish")
	}
	if out := next.Outcome(); out.Err != nil || out.StopReason != StopEndTurn {
		t.Fatalf("subsequent outcome = %+v, want StopEndTurn", out)
	}
}

func TestCancelRaceNeverPrecedesPrompt(t *testing.T) {
	proc, logPath := startFakeProc(t)
	sessID, _, err := proc.NewSession(context.Background(), SessionSpec{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	for i := range 20 {
		turn := proc.RunTurn(TurnSpec{
			SessionID: sessID,
			Model:     "gemini-3.8-flash-low",
			Prompt:    []ContentBlock{TextBlock("@hang")},
		})
		if i%2 == 0 {
			time.Sleep(time.Duration(i%5) * time.Millisecond)
		}
		turn.Cancel()
		select {
		case <-turn.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: turn did not settle", i)
		}
		if out := turn.Outcome(); out.Err != nil || out.StopReason != StopCancelled {
			t.Fatalf("iteration %d: outcome = %+v, want StopCancelled", i, out)
		}
	}
	if !proc.Alive() {
		t.Fatal("proc died during rapid RunTurn/Cancel cycles")
	}

	promptsSeen := 0
	for _, entry := range readRPCLog(t, logPath) {
		if entry.Method == "session/prompt" {
			promptsSeen++
		}
		if entry.Method == "session/cancel" && promptsSeen == 0 {
			t.Fatal("session/cancel was written before any session/prompt")
		}
	}
}

func TestCancelledContextDoesNotSendRPC(t *testing.T) {
	proc, logPath := startFakeProc(t)
	sessID, _, err := proc.NewSession(context.Background(), SessionSpec{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	before := len(readRPCLog(t, logPath))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, _, err := proc.NewSession(ctx, SessionSpec{Cwd: t.TempDir()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewSession(cancelled) err = %v, want context.Canceled", err)
	}
	if err := proc.ReopenSession(ctx, sessID, SessionSpec{Cwd: t.TempDir()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReopenSession(cancelled) err = %v, want context.Canceled", err)
	}
	if err := proc.SetConfigOption(ctx, sessID, "model", "gemini-3.8-flash-low"); !errors.Is(err, context.Canceled) {
		t.Fatalf("SetConfigOption(cancelled) err = %v, want context.Canceled", err)
	}

	if after := readRPCLog(t, logPath); len(after) != before {
		t.Fatalf("cancelled RPCs were sent to agy: %+v", after[before:])
	}
}

func TestTurnNextStopsImmediatelyOnCancelledContext(t *testing.T) {
	turn := &Turn{
		events: []Event{{Kind: EventText, Text: "buffered"}},
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ev, ok := turn.Next(ctx); ok {
		t.Fatalf("Next(cancelled) returned event %+v, want false", ev)
	}
}

func TestForceStopKillsOnlyStuckWorkerWhenIsolated(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	proc, err := StartProc(context.Background(), ProcConfig{
		Bin:       exe,
		Home:      dir,
		GeminiDir: filepath.Join(dir, "gemini"),
		Workdir:   dir,
		Env:       []string{envFrontIsolationStub + "=1"},
		Log:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		proc.Kill()
		<-proc.Done()
	})

	s1, _, err := proc.NewSession(context.Background(), SessionSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	s2, _, err := proc.NewSession(context.Background(), SessionSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	w2PID, err := proc.workerPID(s2)
	if err != nil {
		t.Fatal(err)
	}

	turn1 := proc.runTurn(TurnSpec{SessionID: s1, Model: "gemini-3.8-flash-low", Prompt: []ContentBlock{TextBlock("hang")}}, 50*time.Millisecond, 500*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	turn1.Cancel()

	select {
	case <-turn1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("stuck turn did not settle after worker kill")
	}
	if out := turn1.Outcome(); out.Err != nil || out.StopReason != StopCancelled {
		t.Fatalf("turn1 outcome = %+v, want StopCancelled", out)
	}
	if !proc.Alive() {
		t.Fatal("front process was killed when only worker 1 should have been killed")
	}
	if proc.HasSession(s1) {
		t.Fatal("killed session s1 is still marked live")
	}
	if err := syscall.Kill(w2PID, 0); err != nil {
		t.Fatalf("healthy worker 2 (pid %d) died: %v", w2PID, err)
	}

	turn2 := proc.RunTurn(TurnSpec{SessionID: s2, Model: "gemini-3.8-flash-low", Prompt: []ContentBlock{TextBlock("ok")}})
	select {
	case <-turn2.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("healthy session s2 did not finish")
	}
	if out := turn2.Outcome(); out.Err != nil || out.StopReason != StopEndTurn {
		t.Fatalf("turn2 outcome = %+v, want StopEndTurn", out)
	}
}

func TestForceStopFallsBackToKillingProcessWhenFrontHangs(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	proc, err := StartProc(context.Background(), ProcConfig{
		Bin:       exe,
		Home:      dir,
		GeminiDir: filepath.Join(dir, "gemini"),
		Workdir:   dir,
		Env:       []string{envFrontIsolationStub + "=1", envFrontHangOnWorkerExit + "=1"},
		Log:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		proc.Kill()
		<-proc.Done()
	})

	s1, _, err := proc.NewSession(context.Background(), SessionSpec{Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	turn1 := proc.runTurn(TurnSpec{SessionID: s1, Model: "gemini-3.8-flash-low", Prompt: []ContentBlock{TextBlock("hang")}}, 40*time.Millisecond, 80*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	turn1.Cancel()

	select {
	case <-turn1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not settle after fallback process kill")
	}
	select {
	case <-proc.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("hung front process was not killed after workerKillGrace")
	}
	if out := turn1.Outcome(); out.Err != nil || out.StopReason != StopCancelled {
		t.Fatalf("turn1 outcome = %+v, want StopCancelled", out)
	}
}

func TestStartProcAndLoginDisableAutoUpdateAndTelemetry(t *testing.T) {
	proc, _ := startFakeProc(t)
	if !slices.Contains(proc.cmd.Args, "--disable-telemetry") {
		t.Fatalf("StartProc args = %v, missing --disable-telemetry", proc.cmd.Args)
	}
	if !slices.Contains(proc.cmd.Env, "AGY_CLI_DISABLE_AUTO_UPDATE=true") {
		t.Fatalf("StartProc env = %v, missing AGY_CLI_DISABLE_AUTO_UPDATE=true", proc.cmd.Env)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	login, err := StartLogin(context.Background(), LoginConfig{
		Bin:       exe,
		Home:      dir,
		GeminiDir: filepath.Join(dir, "gemini"),
		Workdir:   dir,
		Env:       []string{agytest.EnvRun + "=1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(login.Close)

	if !slices.Contains(login.cmd.Args, "--disable-telemetry") {
		t.Fatalf("StartLogin args = %v, missing --disable-telemetry", login.cmd.Args)
	}
	if !slices.Contains(login.cmd.Env, "AGY_CLI_DISABLE_AUTO_UPDATE=true") {
		t.Fatalf("StartLogin env = %v, missing AGY_CLI_DISABLE_AUTO_UPDATE=true", login.cmd.Env)
	}
}

func TestOnServerRequestPermission(t *testing.T) {
	p := &Proc{
		log: slog.New(slog.DiscardHandler),
		allowedTools: map[string]map[string]bool{
			"sess-a": {ModelToolName("echo"): true},
		},
	}

	cases := []struct {
		name       string
		sessionID  string
		tool       string
		options    []permissionOption
		wantOption string
		wantStatus string
	}{
		{
			name:      "registered_bridge_tool_gets_allow_once",
			sessionID: "sess-a",
			tool:      "mcp_local_echo",
			options: []permissionOption{
				{OptionID: "allow-conv", Kind: "allow_conversation"},
				{OptionID: "allow-1", Kind: "allow_once"},
				{OptionID: "deny-1", Kind: "reject_once"},
			},
			wantOption: "allow-1",
			wantStatus: "selected",
		},
		{
			name:      "other_session_cannot_use_sess_a_tool",
			sessionID: "sess-b",
			tool:      "mcp_local_echo",
			options: []permissionOption{
				{OptionID: "allow-1", Kind: "allow_once"},
				{OptionID: "deny-1", Kind: "reject_once"},
			},
			wantOption: "deny-1",
			wantStatus: "selected",
		},
		{
			name:      "missing_session_id_denied",
			sessionID: "",
			tool:      "mcp_local_echo",
			options: []permissionOption{
				{OptionID: "allow-1", Kind: "allow_once"},
				{OptionID: "deny-1", Kind: "reject_once"},
			},
			wantOption: "deny-1",
			wantStatus: "selected",
		},
		{
			name:      "registered_bridge_tool_refuses_persistent_only_allow",
			sessionID: "sess-a",
			tool:      "mcp_local_echo",
			options: []permissionOption{
				{OptionID: "allow-conv", Kind: "allow_conversation"},
				{OptionID: "deny-1", Kind: "reject_once"},
			},
			wantOption: "deny-1",
			wantStatus: "selected",
		},
		{
			name:      "unregistered_mcp_local_tool_denied",
			sessionID: "sess-a",
			tool:      "mcp_local_other",
			options: []permissionOption{
				{OptionID: "allow-1", Kind: "allow_once"},
				{OptionID: "deny-1", Kind: "reject_once"},
			},
			wantOption: "deny-1",
			wantStatus: "selected",
		},
		{
			name:      "native_tool_denied",
			sessionID: "sess-a",
			tool:      "run_command",
			options: []permissionOption{
				{OptionID: "allow-1", Kind: "allow_once"},
				{OptionID: "deny-1", Kind: "reject_once"},
			},
			wantOption: "deny-1",
			wantStatus: "selected",
		},
		{
			name:      "builtin_manage_task_denied",
			sessionID: "sess-a",
			tool:      "manage_task",
			options: []permissionOption{
				{OptionID: "allow-1", Kind: "allow_once"},
				{OptionID: "deny-1", Kind: "reject_once"},
			},
			wantOption: "deny-1",
			wantStatus: "selected",
		},
		{
			name:      "no_reject_option_cancels",
			sessionID: "sess-a",
			tool:      "read_file",
			options: []permissionOption{
				{OptionID: "allow-1", Kind: "allow_once"},
			},
			wantStatus: "cancelled",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{
				"sessionId": tc.sessionID,
				"toolCall":  map[string]any{"name": tc.tool},
				"options":   tc.options,
			})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := p.onServerRequest("session/request_permission", params)
			if err != nil {
				t.Fatalf("onServerRequest error: %v", err)
			}
			raw, _ := json.Marshal(resp)
			var parsed struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatal(err)
			}
			if parsed.Outcome.Outcome != tc.wantStatus || parsed.Outcome.OptionID != tc.wantOption {
				t.Fatalf("outcome = %+v, want status=%q optionId=%q", parsed.Outcome, tc.wantStatus, tc.wantOption)
			}
		})
	}

	if _, err := p.onServerRequest("fs/read_text_file", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error for unsupported server request")
	}

	malformed, err := p.onServerRequest("session/request_permission", json.RawMessage(`{bad json`))
	if err != nil {
		t.Fatalf("malformed permission request returned error: %v", err)
	}
	raw, _ := json.Marshal(malformed)
	if !strings.Contains(string(raw), `"cancelled"`) {
		t.Fatalf("malformed permission request outcome = %s, want cancelled", raw)
	}
}

func TestAbandonedReopenCloseDoesNotWipeRetryPermissions(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	t.Cleanup(func() {
		_ = c2sW.Close()
		_ = c2sR.Close()
		_ = s2cW.Close()
		_ = s2cR.Close()
	})

	p := &Proc{
		log:          slog.New(slog.DiscardHandler),
		canResume:    true,
		done:         make(chan struct{}),
		listeners:    map[string]func(json.RawMessage){},
		suppressed:   map[string]bool{},
		live:         map[string]bool{},
		allowedTools: map[string]map[string]bool{},
		reopening:    map[string]int{},
		sessionGen:   map[string]uint64{},
		closing:      map[string]chan struct{}{},
	}
	p.rpc = newRPCConn(c2sW, rpcHandlers{
		onRequest: p.onServerRequest,
		onNotify:  p.onNotification,
	})
	go func() {
		_ = p.rpc.readLoop(s2cR)
	}()

	type rpcReq struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	reqs := make(chan rpcReq, 8)
	go func() {
		sc := bufio.NewScanner(c2sR)
		for sc.Scan() {
			var req rpcReq
			if err := json.Unmarshal(sc.Bytes(), &req); err == nil {
				reqs <- req
			}
		}
	}()
	reply := func(id json.RawMessage) {
		t.Helper()
		if _, err := fmt.Fprintf(s2cW, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id); err != nil {
			t.Fatalf("write reply: %v", err)
		}
	}

	// 1. Start Reopen A and cancel it before the server answers.
	ctxA, cancelA := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	go func() {
		errChA <- p.ReopenSession(ctxA, "sess-1", SessionSpec{Cwd: "/tmp", AllowedTools: []string{"alpha"}})
	}()
	reqA := <-reqs
	if reqA.Method != "session/resume" {
		t.Fatalf("reqA method = %q, want session/resume", reqA.Method)
	}
	cancelA()
	if err := <-errChA; !errors.Is(err, context.Canceled) {
		t.Fatalf("Reopen A err = %v, want context.Canceled", err)
	}

	// 2. Late answer for A triggers abandoned session/close; hold the close in flight.
	reply(reqA.ID)
	reqClose := <-reqs
	if reqClose.Method != "session/close" {
		t.Fatalf("reqClose method = %q, want session/close", reqClose.Method)
	}

	// 3. Start Reopen B while A's session/close is still in flight; B must wait
	// for A's close to complete rather than racing on the wire or having its
	// live/allowedTools wiped by A's close completion.
	errChB := make(chan error, 1)
	go func() {
		errChB <- p.ReopenSession(context.Background(), "sess-1", SessionSpec{Cwd: "/tmp", AllowedTools: []string{"beta"}})
	}()
	select {
	case unexpected := <-reqs:
		t.Fatalf("Reopen B sent %q while abandoned session/close was still in flight", unexpected.Method)
	case <-time.After(30 * time.Millisecond):
	}

	// 4. Finish A's close; B now sends session/resume and completes.
	reply(reqClose.ID)
	reqB := <-reqs
	if reqB.Method != "session/resume" {
		t.Fatalf("reqB method = %q, want session/resume", reqB.Method)
	}
	reply(reqB.ID)
	if err := <-errChB; err != nil {
		t.Fatalf("Reopen B err = %v", err)
	}

	if !p.HasSession("sess-1") {
		t.Fatal("sess-1 lost from live map after abandoned close")
	}
	params, _ := json.Marshal(map[string]any{
		"sessionId": "sess-1",
		"toolCall":  map[string]any{"name": ModelToolName("beta")},
		"options": []permissionOption{
			{OptionID: "allow-1", Kind: "allow_once"},
			{OptionID: "deny-1", Kind: "reject_once"},
		},
	})
	resp, err := p.onServerRequest("session/request_permission", params)
	if err != nil {
		t.Fatalf("permission check error: %v", err)
	}
	got, _ := json.Marshal(resp)
	if !strings.Contains(string(got), `"allow-1"`) {
		t.Fatalf("Reopen B tool permission = %s, want allow-1", got)
	}
}

func TestTerminalToolCallFrameEmitsEventAndKeepsIdleTimer(t *testing.T) {
	turn := &Turn{
		idleAfter: time.Hour,
		wake:      make(chan struct{}, 1),
		natives:   map[string]string{},
		echoSeen:  true,
		done:      make(chan struct{}),
	}
	defer func() {
		turn.mu.Lock()
		turn.stopIdleLocked()
		turn.mu.Unlock()
	}()

	// Terminal tool_call for an unregistered built-in (e.g. update_steps):
	// single frame with status="failed", no subsequent tool_call_update.
	turn.onUpdate(json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"tc-1","name":"update_steps","status":"failed"}`))
	// Terminal tool_call for a bridge MCP tool must remain ignored.
	turn.onUpdate(json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"tc-2","name":"mcp_local_echo","status":"failed"}`))

	turn.mu.Lock()
	defer turn.mu.Unlock()
	if len(turn.natives) != 0 {
		t.Fatalf("natives leaked = %v, want empty", turn.natives)
	}
	if turn.idleTimer == nil {
		t.Fatal("idleTimer disarmed after terminal-only tool_call")
	}
	if len(turn.events) != 1 || turn.events[0].Kind != EventNativeTool || turn.events[0].Tool != "update_steps" || !turn.events[0].Failed {
		t.Fatalf("events = %+v, want single failed EventNativeTool for update_steps", turn.events)
	}
}
