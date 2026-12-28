package agybin

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

const (
	// agy's default MCP tool-call timeout (180 s) is replaced with 24 h;
	// the relay's own wait (ParkTTL) ends a call long before this.
	defaultMCPCallTimeout = 180 * time.Second
	patchedMCPCallTimeout = 24 * time.Hour

	// 256K token clamp in utils.GetCheckpointConfig.
	checkpointClampLimit uint32 = 256_000

	// Owner-only mode (0600) passed to os.WriteFile at auth/token file writers,
	// matching the 0600 mode os.CreateTemp enforces inside authstore.writeFileAtomic.
	privateFileMode uint32 = 0o600

	// Protobuf step-type enum values for USER_INPUT / CHECKPOINT.
	cortexStepUserInput      int8 = 0x08
	cortexStepUserInputAlt   int8 = 0x13
	oneHarnessStepUserInput  int8 = 0x0e
	oneHarnessStepCheckpoint int8 = 0x17

	// Protobuf CustomizationScope value for CUSTOMIZATION_SCOPE_ORG_REQUIRED.
	customizationScopeOrgRequired int8 = 6

	overrideScanWindow          = 96
	epilogueScanWindow          = 64
	truncRetScanWindow          = 32
	selectPreScanWindow         = 32
	gateKindsPreScanWindow      = 48
	writeFilePermPreScanWindow  = 32
	morestackPrologueScanWindow = 24
	recoveryEpilogueWindow      = 16
	recoveryNoticeBranches      = 2
	offloadWriteGuardScanWindow = 48
	offloadNotesScanWindow      = 96
	maxStepLoadSlotBytes        = 32
	zeroReturnPatchSize         = 7 // xor eax, eax (2) + jmp rel32 (5)
	callRel32Size               = 5
	cmpRR64Size                 = 3
)

// Trailing package-qualified Go symbol names resolved uniquely via pclntab.
const (
	fnCallToolMCP                     = "mcpcore.(*McpClientSessionInstance).callToolMCP"
	fnCallToolTimeoutError            = "mcpcore.(*McpClientSessionInstance).formatCallToolTimeoutError"
	fnOutputTruncation                = "tooldecorators.newOutputTruncationDecoratorWithMode.func1"
	fnOffersContextWindow             = "model.SelectorModel.offersContextWindow"
	fnStoreContextWindow              = "store.(*Store).ContextWindow"
	fnStoreWindowChoice               = "store.(*Store).ContextWindowChoice"
	fnCheckpointConfig                = "utils.GetCheckpointConfig"
	fnCheckpointOverride              = "config.applyCheckpointExperimentOverride"
	fnSelectCheckpointExpKey          = "config.selectCheckpointExperimentKey"
	fnMergeCheckpointConfigsDedup     = "config.MergeConfigsDedup[go.shape.*uint8]"
	fnMaxTokensForStep                = "chatconverters.(*TrajectoryChatConverter).getMaxTokensForStep"
	fnStepToMessage                   = "serializers.DefaultSerializer.stepToMessage"
	fnFileWatcherListen               = "file_watcher.(*FileWatcherDefault).listenAndForwardEvents"
	fnRuntimeSelectgo                 = "runtime.selectgo"
	fnRuntimeConcatstring2            = "runtime.concatstring2"
	fnRuntimeMorestackNoCtxt          = "runtime.morestack_noctxt"
	fnACPImageMimeType                = "acp.isImageMimeType"
	fnACPServerImageMimeType          = "server.isImageMimeType"
	fnGateKinds                       = "customizations.gateKinds"
	fnCustomizationDiscoveryOverrides = "config.applyCustomizationDiscoveryOverrides"
	fnOSWriteFile                     = "os.WriteFile"
	fnOSCreateTemp                    = "os.CreateTemp"
	fnOSFileWrite                     = "os.(*File).Write"
	fnOSRename                        = "os.rename"
	fnOSRenameExported                = "os.Rename"
	fnAuthstoreWriteFileAtomic        = "authstore.writeFileAtomic"
	fnFileTokenUpdate                 = "codeassistclient.(*fileTokenStorage).UpdateStoredToken"
	fnAuthRememberMethod              = "auth.RememberMethod"
	fnSendRecoveryMessage             = "cortex.(*CascadeManager).sendRecoveryMessage"
	fnFmtSprintf                      = "fmt.Sprintf"
	fnMessagesClientSend              = "messages.(*Client).Send"
	fnJSONHookIsFailClosed            = "jsonhook.(*Caller).IsFailClosed"
	fnJSONHookCallHook                = "jsonhook.(*Caller).CallHook"
	fnProviderOffloadMedia            = "tools.(*providerToolWrapper).offloadMedia"
	fnProviderExecuteNotes            = "tools.(*providerToolWrapper).Execute.func3"
	fnGetMediaExtension               = "artifacts.GetMediaExtension"
	fnMaybeMakeFile                   = "fs.MaybeMakeFile"
	fnFSPathWriteFile                 = "fs.Path.WriteFile"
	fnFSPathUri                       = "fs.Path.Uri"
	fnValidateInlineMedia             = "media.ValidateInlineMedia"
	fnStringsJoin                     = "strings.Join"
	fnSaveUserMediaArtifacts          = "artifacts.SaveMediaAsUserMediaArtifacts"
	fnGetUserMediaArtifactsDir        = "artifacts.GetUserMediaArtifactsDirectoryPath"
	fnCompressMedia                   = "media.CompressMedia"
	fnSaveMediaToFile                 = "artifacts.saveMediaToFile"
)

// x86-64 integer register numbers used by structural matchers and ABI checks.
const (
	regRAX uint8 = 0
	regRCX uint8 = 1
	regRBX uint8 = 3
	regRSI uint8 = 6
	regRDI uint8 = 7
	regR8  uint8 = 8

	// Go amd64 ABIInternal argument register set for func(path string, data []byte) error:
	// path in (rax, rbx), data in (rcx, rdi, rsi).
	atomicWriteArgRegMask uint16 = 1<<regRAX | 1<<regRBX | 1<<regRCX | 1<<regRDI | 1<<regRSI
)

var (
	retTrueX64  = []byte{0xb8, 0x01, 0x00, 0x00, 0x00, opRet} // mov eax, 1; ret
	retZeroX64  = []byte{0x31, 0xc0, 0x31, 0xdb, opRet}       // xor eax, eax; xor ebx, ebx; ret
	testBLBLNop = []byte{0x84, 0xdb, opNOP}                   // test bl, bl; nop
	testALAL    = []byte{0x84, 0xc0}                          // test al, al
	xorEDIEDI   = []byte{0x31, 0xff}                          // xor edi, edi
	movEDI0     = []byte{0xbf, 0x00, 0x00, 0x00, 0x00}        // mov edi, 0
	movESI2     = []byte{0xbe, 0x02, 0x00, 0x00, 0x00}        // mov esi, 2
	movR8D1     = []byte{0x41, 0xb8, 0x01, 0x00, 0x00, 0x00}  // mov r8d, 1
	xorEAXEAX   = []byte{0x31, 0xc0}                          // xor eax, eax
)

// patch is one behaviour change, made at one or more sites.
type patch struct {
	name  string
	sites []site
}

// site locates candidate rewrites inside one named Go function.
// locate must not mutate fn.body; applySite runs the rewrite only when
// len(rewrites) == 1.
type site struct {
	function string
	// aliases are alternative short names when an agy release renames the
	// package holding the function; all names together must still match once.
	aliases []string
	locate  func(im *image, fn function) ([]func() error, error)
}

// Binary patches applied to agy using structural amd64 locators instead
// of register- or prologue-bound byte strings.
var patches = []patch{
	{
		// Replace the 180 s default MCP timeout immediate in both the call
		// and its error message so they agree.
		name: "mcp-call-timeout",
		sites: []site{
			{function: fnCallToolMCP, locate: locateImm64(defaultMCPCallTimeout.Nanoseconds(), patchedMCPCallTimeout.Nanoseconds())},
			{function: fnCallToolTimeoutError, locate: locateImm64(defaultMCPCallTimeout.Nanoseconds(), patchedMCPCallTimeout.Nanoseconds())},
		},
	},
	{
		// Turn `test r64, r64; jle return_original_tool` into an unconditional
		// JMP to the same return path, so tools are never wrapped in the
		// truncating decorator.
		name: "full-tool-output",
		sites: []site{
			{function: fnOutputTruncation, locate: locateOutputTruncation},
		},
	},
	{
		// Gate 1: every model offers a selectable context window.
		name: "context-gate-1",
		sites: []site{
			{function: fnOffersContextWindow, locate: locateReturnTrue},
		},
	},
	{
		// Gate 2: Store.ContextWindow returns the stored choice without the
		// model whitelist.
		name: "context-gate-2",
		sites: []site{
			{function: fnStoreContextWindow, locate: locateTailJump(fnStoreWindowChoice)},
		},
	},
	{
		// Gate 3A: remove the 256K checkpoint clamp (`cmp/mov/cmovb` -> `mov`).
		name: "context-gate-3a",
		sites: []site{
			{function: fnCheckpointConfig, locate: locateClamp256K},
		},
	},
	{
		// Gate 3B: after selectCheckpointExperimentKey and the indirect flag
		// check, turn `je return_original` into an unconditional JMP so
		// experiments never override checkpointing.
		name: "context-gate-3b",
		sites: []site{
			{function: fnCheckpointOverride, locate: locateCheckpointOverride},
		},
	},
	{
		// Gate 4A: step types 0x08 and 0x13 (USER_INPUT) get a token limit of
		// 0 (none): xor eax,eax; jmp to the function epilogue.
		name: "context-gate-4a",
		sites: []site{
			{function: fnMaxTokensForStep, locate: locateUserInputMaxTokens},
		},
	},
	{
		// Bypass the OneHarness serializer per-step truncation gate for both
		// USER_INPUT (0x0e) and default/tool steps so large prompts and tool
		// results are not truncated with "<truncated N bytes>".
		name: "full-step-output",
		sites: []site{
			{function: fnStepToMessage, locate: locateStepTruncationGate},
		},
	},
	{
		// runtime.selectgo returns (chosen in rax, recvOK in bl). Checking
		// rax == 0 alone ignores a closed watcher.Events channel, spinning
		// between watcher.Close() and close(done). Neither done nor a closed
		// Events yields recvOK == 1, so testing bl exits on either close.
		name: "file-watcher-closed-channel",
		sites: []site{
			{function: fnFileWatcherListen, locate: locateFileWatcherSelect},
		},
	},
	{
		// Allow non-image inline media and documents (audio/*, video/*,
		// application/pdf, Office/text files, …) through ACP image content
		// blocks into agy's inlineData pipeline. agy 1.5.32's embedded
		// resource/blob handler silently drops text/* and Office MIME types.
		name: "acp-media-mime",
		sites: []site{
			{
				function: fnACPImageMimeType,
				aliases:  []string{fnACPServerImageMimeType},
				locate:   locateReturnTrue,
			},
		},
	},
	{
		// Never let Mendel experiment flags disable customization kinds
		// (agent, mcp, ...). When ListExperiments fails on worker startup,
		// agy still opens experimentsGate with an empty cache, so gateKinds
		// disables agent & mcp and silently falls back to its default agent.
		// applyCustomizationDiscoveryOverrides also copies explicit false
		// flags into CascadeConfig overrides checked before gateKinds' checker.
		name: "customization-kind-gate",
		sites: []site{
			{function: fnGateKinds, locate: locateCustomizationGateKinds},
			{function: fnCustomizationDiscoveryOverrides, locate: locateCustomizationDiscoveryOverrides},
		},
	},
	{
		// Make auth/token file writes atomic across concurrent --process-per-session
		// workers. agy writes antigravity-oauth-token and cache/acp-auth-state.json
		// directly via os.WriteFile(path, data, 0o600) (O_WRONLY|O_CREATE|O_TRUNC).
		// When two workers refresh an expired OAuth token concurrently and produce
		// different JSON lengths (e.g. RFC3339Nano trimming trailing fractional
		// zeros), interleaved O_TRUNC/write leaves trailing garbage like `}}` and
		// permanently corrupts the token file; concurrent readers or SIGKILL can
		// also observe an empty/truncated file.
		//
		// Fix: redirect the single `call os.WriteFile` in the remaining
		// non-atomic writers to agy's own standalone helper
		// authstore.writeFileAtomic(path, data) error, which creates an
		// exclusive 0600 temp file (".<base>-*") in the same directory, writes,
		// closes, atomically renames over path, and defers os.Remove(tmp).
		// (cliFileTokenStorage switched to auth.writeTokenFileAtomically in
		// agy 1.5.32.)
		//
		// Go amd64 ABIInternal bridge contract (verified in locateAtomicAuthWrite):
		//   os.WriteFile(name string, data []byte, perm FileMode) error
		//     in:  rax=name.ptr, rbx=name.len, rcx=data.ptr, rdi=data.len, rsi=data.cap, r8d=0o600
		//     out: rax=err.tab, rbx=err.data
		//   authstore.writeFileAtomic(path string, data []byte) error
		//     in:  rax=path.ptr, rbx=path.len, rcx=data.ptr, rdi=data.len, rsi=data.cap
		//     out: rax=err.tab, rbx=err.data
		// Both take register-only arguments (no stack args); r8d is caller-saved and
		// ignored by writeFileAtomic, while os.CreateTemp still enforces mode 0600.
		//
		// Future agy migration notes:
		//   - If a site reports 0 matches, check whether upstream already switched
		//     that writer to atomic temp+rename (then drop that site) or inlined /
		//     moved the helper (add alias or update fn*).
		//   - If authstore.writeFileAtomic fails ABI verification or disappears,
		//     re-audit its signature/spills in disassembly before updating, or
		//     locate another standalone atomic-write helper with matching ABI.
		name: "atomic-auth-write",
		sites: []site{
			{function: fnFileTokenUpdate, locate: locateAtomicAuthWrite},
			{function: fnAuthRememberMethod, locate: locateAtomicAuthWrite},
		},
	},
	{
		// Suppress the "<SYSTEM_MESSAGE> ... [Notice] All your (subagents and )?
		// background tasks have been stopped due to server restart..." notice
		// injected after a worker restart. Under --process-per-session, closing
		// an idle worker and later reopening the session (session/resume or
		// session/load) runs cortex.(*CascadeManager).processLoadedTrajectory,
		// which unconditionally sets runState's deferred-recovery flag ([rs+0xc0])
		// whenever traj.NumSteps() > 0. On the next prompt, executeOne calls
		// maybeSendDeferredRecoveryMessage -> sendRecoveryMessage ->
		// messages.(*Client).Send("system", ...), persisting a SYSTEM_MESSAGE
		// step into conversations/<id>.db and appending <SYSTEM_MESSAGE> to the
		// model prompt (shared by both cortex and oneharness executors). The
		// relay's custom agent disables agy's native subagents and background
		// tasks, so this notice only misleads the model.
		//
		// Fix: return early at the entry of cortex.(*CascadeManager).sendRecoveryMessage
		// via `xor eax, eax; xor ebx, ebx; ret`, while keeping
		// maybeSendDeferredRecoveryMessage intact so runState's deferred flag is
		// still consumed and cleared.
		//
		// Go amd64 ABIInternal return contract (verified in matchSendRecoveryMessage):
		//   sendRecoveryMessage(ctx, cascadeID, reason, autoResume, priority)
		//   has 2 fmt.Sprintf calls (the auto-resume and manual-revive [Notice]
		//   templates) and 1 messages.(*Client).Send call followed immediately by
		//   `test rax, rax; je <epilogue>` (jumping straight to epilogue when
		//   Send returns err == nil, rax == 0), confirming void or nil-error return.
		//
		// Future agy migration notes:
		//   - If fnSendRecoveryMessage is missing (errNoFunction), scan .rodata
		//     for "[Notice] All your" / "due to server restart" (RIP-relative LEA)
		//     or direct callers of messages.(*Client).Send to find the renamed or
		//     relocated helper (also check whether oneharness added its own
		//     restart-notice producer outside CascadeManager), then add an alias
		//     or update fnSendRecoveryMessage.
		//   - If 0 signature matches: check whether upstream changed the number
		//     of fmt.Sprintf branches (currently 2) or messages.(*Client).Send
		//     calls (currently 1), or altered the post-Send return path. If
		//     upstream changed sendRecoveryMessage to return a non-zero value on
		//     success, re-audit callers in disassembly before patching entry.
		name: "no-recovery-message",
		sites: []site{
			{function: fnSendRecoveryMessage, locate: locateSendRecoveryMessage},
		},
	},
	{
		// Enforce fail-closed semantics on PreToolUse JSON hooks even when loaded
		// from local config rather than an org-required customization scope.
		// Without this, ordinary user hooks fail open on non-zero exit codes,
		// spawn/timeout errors, or malformed JSON output, allowing built-in tools to run.
		//
		// Two sites work together:
		//   1. jsonhook.(*Caller).IsFailClosed -> always return true so
		//      components.(*JSONHookLoader).Load registers the provider hook
		//      without pretoolhooks.WithFailOpen().
		//   2. jsonhook.(*Caller).CallHook -> NOP the branch skipping `edx = 1`
		//      in the PreToolUse fail-closed check (`h.FailClosed || h.Scope == 6`)
		//      so non-zero hook exits and malformed JSON outputs return an error
		//      instead of being logged and swallowed before reaching the provider hook.
		name: "hook-fail-closed",
		sites: []site{
			{function: fnJSONHookIsFailClosed, locate: locateReturnTrue},
			{function: fnJSONHookCallHook, locate: locateCallHookPreToolFailClosed},
		},
	},
	{
		// Keep MCP tool result media inline instead of offloading to
		// .system_generated/steps/<N>/media_* and dropping payloads larger
		// than McpToolConfig.MaxOutputBytes (10 KiB default).
		//
		// Three sites work together along existing Go CFG edges:
		//   1. providerToolWrapper.offloadMedia (skip disk write): turn the
		//      `len(m.Uri) != 0` JNE into JMP so media is never written to
		//      disk and m.Uri stays empty (no host paths in downstream notes).
		//   2. providerToolWrapper.offloadMedia (skip 10 KiB gate): NOP the
		//      `maxMediaBytes > 0` JG so every item takes the compiler's own
		//      `maxMediaBytes <= 0` fallthrough into ValidateInlineMedia and
		//      modelMedia (still subject to mediaresolve's 24 MiB wire budget).
		//   3. providerToolWrapper.Execute.func3 (skip offload notes): turn
		//      the `len(res.notes) == 0` JE into JMP so `[Resource offloaded
		//      to ...]` lines are never appended to tool text/JSON output.
		//
		// Future agy migration note:
		//   - Execute.func3 is a closure name; if upstream renumbers closures,
		//     locate the unique caller of (*providerToolWrapper).offloadMedia.
		name: "mcp-inline-media",
		sites: []site{
			{function: fnProviderOffloadMedia, locate: locateOffloadMediaSkipWrite},
			{function: fnProviderOffloadMedia, locate: locateOffloadMediaSizeGate},
			{function: fnProviderExecuteNotes, locate: locateOffloadMediaSkipNotes},
		},
	},
	{
		// Keep user-uploaded ACP media inline instead of saving files under
		// brain/<id>/.user_uploaded/ and stamping m.Uri with the host path.
		// With m.Uri populated, 13+ downstream callers (serializeUserInput's
		// <ADDITIONAL_METADATA>, media.Describe on model-omitted MIME types,
		// etc.) expose the relay's data directory and account UUID to upstream.
		//
		// artifacts.SaveMediaAsUserMediaArtifacts is a void helper with a
		// single caller (local.(*Backend).SendUserCascadeMessage); returning
		// immediately preserves InlineData for mediaresolve (which still
		// compresses large images and enforces the 24 MiB wire budget) and
		// SQLite trajectory persistence across worker restarts.
		name: "no-user-media-offload",
		sites: []site{
			{function: fnSaveUserMediaArtifacts, locate: locateUserMediaOffload},
		},
	},
}

func locateImm64(want, replace int64) func(*image, function) ([]func() error, error) {
	return func(_ *image, fn function) ([]func() error, error) {
		var hits []func() error
		for at := 0; at+10 <= len(fn.body); at++ {
			imm, _, ok := decodeMovAbsImm64(fn.body, at)
			if !ok || imm != uint64(want) {
				continue
			}
			off := at
			hits = append(hits, func() error {
				binary.LittleEndian.PutUint64(fn.body[off+2:], uint64(replace))
				return nil
			})
		}
		return hits, nil
	}
}

func locateOutputTruncation(_ *image, fn function) ([]func() error, error) {
	var hits []func() error
	for at := 0; at < len(fn.body); at++ {
		_, testSize, ok := decodeTestRR64(fn.body, at)
		if !ok {
			continue
		}
		jle, ok := decodeJcc(fn.body, at+testSize, ccLE)
		if !ok || jle.target < 0 || jle.target >= len(fn.body) {
			continue
		}
		if _, ok := findEpilogue(fn.body, jle.target, truncRetScanWindow); !ok {
			continue
		}
		b := jle
		hits = append(hits, func() error {
			return rewriteJccToJmp(fn.body, b)
		})
	}
	return hits, nil
}

func locateReturnTrue(_ *image, fn function) ([]func() error, error) {
	if len(fn.body) < len(retTrueX64) || bytes.IndexByte(fn.body, opRet) < 0 {
		return nil, nil
	}
	return []func() error{func() error {
		copy(fn.body, retTrueX64)
		return nil
	}}, nil
}

func locateTailJump(targetName string) func(*image, function) ([]func() error, error) {
	return func(im *image, fn function) ([]func() error, error) {
		target, err := im.function(targetName)
		if err != nil {
			return nil, fmt.Errorf("jump target %s: %w", targetName, err)
		}
		if len(fn.body) < 5 {
			return nil, nil
		}
		rel := int64(target.addr) - int64(fn.addr+5)
		return []func() error{func() error {
			if err := encodeJmpRel32(fn.body[:5], rel); err != nil {
				return fmt.Errorf("jump to %s: %w", targetName, err)
			}
			return nil
		}}, nil
	}
}

func locateClamp256K(_ *image, fn function) ([]func() error, error) {
	var hits []func() error
	for at := 0; at < len(fn.body); at++ {
		dst, src, totalLen, ok := matchClamp256KAt(fn.body, at)
		if !ok {
			continue
		}
		off, length, d, s := at, totalLen, dst, src
		hits = append(hits, func() error {
			mov := encodeMovR32(d, s)
			copy(fn.body[off:], mov)
			nopFill(fn.body[off+len(mov) : off+length])
			return nil
		})
	}
	return hits, nil
}

// matchClamp256KAt matches either `cmp src, 256K; mov dst, 256K; cmov{b,l} dst, src`
// or `mov dst, 256K; cmp src, 256K; cmov{b,l} dst, src`.
func matchClamp256KAt(body []byte, at int) (dst, src uint8, totalLen int, ok bool) {
	if cReg, cImm, cSize, ok := decodeCmpR32Imm32(body, at); ok && cImm == checkpointClampLimit {
		if mReg, mImm, mSize, ok := decodeMovR32Imm32(body, at+cSize); ok && mImm == checkpointClampLimit {
			if cc, cdst, csrc, cmSize, ok := decodeCmovR32(body, at+cSize+mSize); ok &&
				(cc == ccB || cc == ccL) && cdst == mReg && csrc == cReg {
				return mReg, cReg, cSize + mSize + cmSize, true
			}
		}
	}
	if mReg, mImm, mSize, ok := decodeMovR32Imm32(body, at); ok && mImm == checkpointClampLimit {
		if cReg, cImm, cSize, ok := decodeCmpR32Imm32(body, at+mSize); ok && cImm == checkpointClampLimit {
			if cc, cdst, csrc, cmSize, ok := decodeCmovR32(body, at+mSize+cSize); ok &&
				(cc == ccB || cc == ccL) && cdst == mReg && csrc == cReg {
				return mReg, cReg, mSize + cSize + cmSize, true
			}
		}
	}
	return 0, 0, 0, false
}

func locateCheckpointOverride(im *image, fn function) ([]func() error, error) {
	selectCalls, err := im.callsTo(fn, fnSelectCheckpointExpKey)
	if err != nil {
		return nil, err
	}
	mergeCalls, err := im.callsTo(fn, fnMergeCheckpointConfigsDedup)
	if err != nil {
		return nil, err
	}
	return matchCheckpointOverride(fn.body, selectCalls, mergeCalls), nil
}

// matchCheckpointOverride finds `call <indirect>; test al, al; je <return_original>`
// after selectCheckpointExperimentKey whose fallthrough block merges the
// experiment config, and rewrites the JE into an unconditional JMP.
func matchCheckpointOverride(body []byte, selectCalls, mergeCalls []int) []func() error {
	var hits []func() error
	for _, callAt := range selectCalls {
		end := min(len(body), callAt+callRel32Size+overrideScanWindow)
		for pos := callAt + callRel32Size; pos < end; pos++ {
			callSize, ok := decodeIndirectCall(body, pos)
			if !ok {
				continue
			}
			testAt := skipAlignNOPs(body, pos+callSize)
			if testAt+len(testALAL) > end || !bytes.Equal(body[testAt:testAt+len(testALAL)], testALAL) {
				continue
			}
			je, ok := decodeJcc(body, testAt+len(testALAL), ccE)
			if !ok || je.target <= je.at+je.size || je.target >= len(body) {
				continue
			}
			if !hasCallInRange(mergeCalls, je.at+je.size, je.target) {
				continue
			}
			if _, ok := findEpilogue(body, je.target, recoveryEpilogueWindow); !ok {
				continue
			}
			b := je
			hits = append(hits, func() error {
				return rewriteJccToJmp(body, b)
			})
			break
		}
	}
	return hits
}

func hasCallInRange(calls []int, lo, hi int) bool {
	for _, at := range calls {
		if at >= lo && at+callRel32Size <= hi {
			return true
		}
	}
	return false
}

func locateUserInputMaxTokens(_ *image, fn function) ([]func() error, error) {
	var hits []func() error
	for at := 0; at < len(fn.body); at++ {
		reg1, imm1, sz1, ok := decodeCmpR32Imm8(fn.body, at)
		if !ok || (imm1 != cortexStepUserInput && imm1 != cortexStepUserInputAlt) {
			continue
		}
		je, ok := decodeJcc(fn.body, at+sz1, ccE)
		if !ok {
			continue
		}
		next := skipAlignNOPs(fn.body, je.at+je.size)
		reg2, imm2, sz2, ok := decodeCmpR32Imm8(fn.body, next)
		want2 := cortexStepUserInputAlt
		if imm1 == cortexStepUserInputAlt {
			want2 = cortexStepUserInput
		}
		if !ok || reg2 != reg1 || imm2 != want2 {
			continue
		}
		jne, ok := decodeJcc(fn.body, next+sz2, ccNE)
		if !ok {
			continue
		}
		userStart, nonUser := jne.at+jne.size, jne.target
		if je.target != userStart || nonUser < userStart+zeroReturnPatchSize || nonUser >= len(fn.body) {
			continue
		}
		epilogue, ok := findEpilogue(fn.body, nonUser, epilogueScanWindow)
		if !ok {
			continue
		}
		from, target := userStart, epilogue
		hits = append(hits, func() error {
			copy(fn.body[from:], xorEAXEAX)
			return encodeJmpRel32(fn.body[from+2:from+zeroReturnPatchSize], int64(target-(from+zeroReturnPatchSize)))
		})
	}
	return hits, nil
}

// locateStepTruncationGate matches the step-type limit dispatch in
// DefaultSerializer.stepToMessage:
//
//	switch step.Type {
//	case 0x0e (USER_INPUT):  limit = maxTokensPerUserInput
//	case 0x17 (CHECKPOINT):  limit = 0
//	default:                 limit = maxTokensPerStep
//	}
//	if limit <= 0 { goto skip_truncation }
//
// and turns the final `jle skip_truncation` into an unconditional JMP.
func locateStepTruncationGate(_ *image, fn function) ([]func() error, error) {
	var hits []func() error
	for at := 0; at < len(fn.body); at++ {
		jle, ok := matchStepTruncationGateAt(fn.body, at)
		if !ok {
			continue
		}
		b := jle
		hits = append(hits, func() error {
			return rewriteJccToJmp(fn.body, b)
		})
	}
	return hits, nil
}

func matchStepTruncationGateAt(body []byte, at int) (branch, bool) {
	typeReg, imm, sz1, ok := decodeCmpR32Imm8(body, at)
	if !ok || imm != oneHarnessStepUserInput {
		return branch{}, false
	}
	jne1, ok := decodeJcc(body, at+sz1, ccNE)
	if !ok {
		return branch{}, false
	}
	userStart, cmp17At := jne1.at+jne1.size, jne1.target
	if cmp17At <= userStart || cmp17At >= len(body) {
		return branch{}, false
	}

	reg2, imm2, sz2, ok := decodeCmpR32Imm8(body, cmp17At)
	if !ok || reg2 != typeReg || imm2 != oneHarnessStepCheckpoint {
		return branch{}, false
	}
	jne2, ok := decodeJcc(body, cmp17At+sz2, ccNE)
	if !ok {
		return branch{}, false
	}
	zeroAt := jne2.at + jne2.size
	dstReg, zeroSize, ok := decodeZeroXor32(body, zeroAt)
	if !ok {
		return branch{}, false
	}
	jmp2, ok := decodeJmp(body, zeroAt+zeroSize)
	if !ok {
		return branch{}, false
	}

	defaultStart, merge := jne2.target, jmp2.target
	if defaultStart < jmp2.at+jmp2.size || merge <= defaultStart || merge >= len(body) {
		return branch{}, false
	}
	userJmp, ok := trailingJmpTo(body, userStart, cmp17At, merge)
	if !ok {
		return branch{}, false
	}
	userSlotLen := userJmp.at - userStart
	defaultSlotLen := merge - defaultStart
	if userSlotLen < zeroSize || userSlotLen > maxStepLoadSlotBytes ||
		defaultSlotLen < zeroSize || defaultSlotLen > maxStepLoadSlotBytes {
		return branch{}, false
	}

	testReg, testSize, ok := decodeTestRR64(body, merge)
	if !ok || testReg != dstReg {
		return branch{}, false
	}
	jle, ok := decodeJcc(body, merge+testSize, ccLE)
	if !ok || jle.target <= jle.at+jle.size || jle.target >= len(body) {
		return branch{}, false
	}
	return jle, true
}

// trailingJmpTo finds a short (2B) or near (5B) JMP ending right at end whose
// target is wantTarget and whose start is after minStart.
func trailingJmpTo(body []byte, minStart, end, wantTarget int) (branch, bool) {
	for _, size := range []int{2, 5} {
		at := end - size
		if at < minStart {
			continue
		}
		if j, ok := decodeJmp(body, at); ok && j.size == size && j.target == wantTarget {
			return j, true
		}
	}
	return branch{}, false
}

func locateFileWatcherSelect(im *image, fn function) ([]func() error, error) {
	selectCalls, err := im.callsTo(fn, fnRuntimeSelectgo)
	if err != nil {
		return nil, err
	}
	var hits []func() error
	for _, callAt := range selectCalls {
		pre := fn.body[max(0, callAt-selectPreScanWindow):callAt]
		hasNSendsZero := bytes.Contains(pre, xorEDIEDI) || bytes.Contains(pre, movEDI0)
		hasTwoRecvs := bytes.Contains(pre, movESI2)
		hasBlocking := bytes.Contains(pre, movR8D1)
		if !hasNSendsZero || !hasTwoRecvs || !hasBlocking {
			continue
		}

		after := callAt + 5
		testReg, testSize, ok := decodeTestRR64(fn.body, after)
		if !ok || testReg != regRAX || testSize != len(testBLBLNop) {
			continue
		}
		je, ok := decodeJcc(fn.body, after+testSize, ccE)
		if !ok || je.target < 0 || je.target >= len(fn.body) {
			continue
		}

		patchAt := after
		hits = append(hits, func() error {
			copy(fn.body[patchAt:], testBLBLNop)
			return nil
		})
	}
	return hits, nil
}

func locateCustomizationGateKinds(im *image, fn function) ([]func() error, error) {
	concatCalls, err := im.callsTo(fn, fnRuntimeConcatstring2)
	if err != nil {
		return nil, err
	}
	var hits []func() error
	for _, callAt := range concatCalls {
		hits = append(hits, matchGateKindsAroundConcat(fn.body, callAt)...)
	}
	return hits, nil
}

// matchGateKindsAroundConcat matches the `test checker, checker; je skip` guard
// before `concatstring2("enable-customization-kind-", kind)` whose target skips
// the indirect `checker.IsEnabled` call and lands on `test al, al`.
func matchGateKindsAroundConcat(body []byte, concatCallAt int) []func() error {
	lo := max(0, concatCallAt-gateKindsPreScanWindow)
	var hits []func() error
	for at := lo; at < concatCallAt; at++ {
		_, testSize, ok := decodeTestRR64(body, at)
		if !ok {
			continue
		}
		je, ok := decodeJcc(body, at+testSize, ccE)
		if !ok || je.target <= concatCallAt+5 || je.target+len(testALAL) > len(body) {
			continue
		}
		if !bytes.Equal(body[je.target:je.target+len(testALAL)], testALAL) {
			continue
		}
		if !endsWithIndirectCall(body, concatCallAt+5, je.target) {
			continue
		}
		b := je
		hits = append(hits, func() error {
			return rewriteJccToJmp(body, b)
		})
	}
	return hits
}

func endsWithIndirectCall(body []byte, minStart, end int) bool {
	for _, size := range []int{2, 3} {
		at := end - size
		if at < minStart {
			continue
		}
		if got, ok := decodeIndirectCall(body, at); ok && got == size {
			return true
		}
	}
	return false
}

func locateCustomizationDiscoveryOverrides(im *image, fn function) ([]func() error, error) {
	concatCalls, err := im.callsTo(fn, fnRuntimeConcatstring2)
	if err != nil {
		return nil, err
	}
	if len(concatCalls) != 1 || len(fn.body) < 1 || bytes.IndexByte(fn.body, opRet) < 0 {
		return nil, nil
	}
	return []func() error{func() error {
		fn.body[0] = opRet
		return nil
	}}, nil
}

// locateAtomicAuthWrite redirects a direct `call os.WriteFile(..., 0o600)` to
// authstore.writeFileAtomic after verifying the helper's ABI and implementation.
func locateAtomicAuthWrite(im *image, fn function) ([]func() error, error) {
	target, err := im.function(fnAuthstoreWriteFileAtomic)
	if err != nil {
		return nil, fmt.Errorf("atomic write target %s: %w", fnAuthstoreWriteFileAtomic, err)
	}
	if err := verifyAtomicWriteHelper(im, target); err != nil {
		return nil, fmt.Errorf("verify %s: %w", target.name, err)
	}

	writeCalls, err := im.callsTo(fn, fnOSWriteFile)
	if err != nil {
		return nil, err
	}

	var hits []func() error
	for _, callAt := range writeCalls {
		if !hasPrivateFileModeSetup(fn.body, callAt) {
			continue
		}
		off := callAt
		rel := int64(target.addr) - int64(fn.addr+uint64(off)+5)
		hits = append(hits, func() error {
			return encodeCallRel32(fn.body[off:off+5], rel)
		})
	}
	return hits, nil
}

// verifyAtomicWriteHelper guards the cross-function call redirect against
// silent ABI or semantic drift when migrating to a newer agy build:
//  1. target's morestack prologue spills exactly {rax, rbx, rcx, rdi, rsi}
//     (confirming the 5-register `(path string, data []byte)` entry ABI).
//  2. target calls os.CreateTemp, os.(*File).Write, and os.rename/os.Rename
//     (confirming temp-file + atomic rename semantics).
func verifyAtomicWriteHelper(im *image, target function) error {
	morestackCalls, err := im.callsTo(target, fnRuntimeMorestackNoCtxt)
	if err != nil {
		return err
	}
	if len(morestackCalls) != 1 || !matchesMorestackSpill(target.body, morestackCalls[0], atomicWriteArgRegMask) {
		return fmt.Errorf("unexpected morestack argument spill set (expected rax,rbx,rcx,rdi,rsi for (string, []byte))")
	}

	checks := []struct {
		label string
		names []string
	}{
		{"os.CreateTemp", []string{fnOSCreateTemp}},
		{"os.(*File).Write", []string{fnOSFileWrite}},
		{"os.rename/Rename", []string{fnOSRename, fnOSRenameExported}},
	}
	for _, c := range checks {
		ok, err := hasCallToAny(im, target, c.names...)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("missing expected call to %s", c.label)
		}
	}
	return nil
}

// matchesMorestackSpill locates the entry stack-check `jbe` jump to the
// runtime.morestack_noctxt stub and verifies that every instruction between
// the stub entry and the morestack call is a 64-bit register spill (or NOP),
// covering exactly wantMask.
func matchesMorestackSpill(body []byte, morestackCallAt int, wantMask uint16) bool {
	scanEnd := min(len(body), morestackPrologueScanWindow)
	for at := 0; at < scanEnd; at++ {
		jbe, ok := decodeJcc(body, at, ccBE)
		if !ok || jbe.target <= at || jbe.target >= morestackCallAt {
			continue
		}
		if spillMaskAt(body, jbe.target, morestackCallAt) == wantMask {
			return true
		}
	}
	return false
}

// spillMaskAt walks [start, end) expecting only 64-bit stack spills and
// alignment NOPs. Returns 0 if any other instruction is encountered or if the
// walk does not land exactly on end.
func spillMaskAt(body []byte, start, end int) uint16 {
	var mask uint16
	pos := start
	for pos < end {
		pos = skipAlignNOPs(body, pos)
		if pos >= end {
			break
		}
		reg, size, ok := decodeStackSpill64(body, pos)
		if !ok {
			return 0
		}
		mask |= 1 << reg
		pos += size
	}
	if pos != end {
		return 0
	}
	return mask
}

// hasPrivateFileModeSetup checks that the call site loads perm = 0o600 into
// r8d immediately before `call os.WriteFile`, matching the 0600 mode created by
// authstore.writeFileAtomic's os.CreateTemp.
func hasPrivateFileModeSetup(body []byte, callAt int) bool {
	lo := max(0, callAt-writeFilePermPreScanWindow)
	for at := lo; at < callAt; at++ {
		reg, imm, size, ok := decodeMovR32Imm32(body, at)
		if ok && reg == regR8 && imm == privateFileMode && at+size <= callAt {
			return true
		}
	}
	return false
}

func hasCallToAny(im *image, fn function, names ...string) (bool, error) {
	for _, name := range names {
		calls, err := im.callsTo(fn, name)
		if errors.Is(err, errNoFunction) {
			continue
		}
		if err != nil {
			return false, err
		}
		if len(calls) > 0 {
			return true, nil
		}
	}
	return false, nil
}

func locateSendRecoveryMessage(im *image, fn function) ([]func() error, error) {
	sprintfCalls, err := im.callsTo(fn, fnFmtSprintf)
	if err != nil {
		return nil, err
	}
	sendCalls, err := im.callsTo(fn, fnMessagesClientSend)
	if err != nil {
		return nil, err
	}
	return matchSendRecoveryMessage(fn.body, sprintfCalls, sendCalls), nil
}

// matchSendRecoveryMessage verifies sendRecoveryMessage's internal call shape
// and void/nil-error return path before rewriting its entry to return early.
func matchSendRecoveryMessage(body []byte, sprintfCalls, sendCalls []int) []func() error {
	hasExpectedCallCounts := len(sprintfCalls) == recoveryNoticeBranches && len(sendCalls) == 1
	if len(body) < len(retZeroX64) || !hasExpectedCallCounts {
		return nil
	}

	sendCallAt := sendCalls[0]
	if sendCallAt < 0 || sendCallAt+callRel32Size > len(body) {
		return nil
	}

	afterSend := skipAlignNOPs(body, sendCallAt+callRel32Size)
	testReg, testSize, ok := decodeTestRR64(body, afterSend)
	if !ok || testReg != regRAX {
		return nil
	}

	je, ok := decodeJcc(body, afterSend+testSize, ccE)
	if !ok || je.target < 0 || je.target >= len(body) {
		return nil
	}

	target := skipAlignNOPs(body, je.target)
	epilogue, ok := findEpilogue(body, target, recoveryEpilogueWindow)
	if !ok || epilogue != target {
		return nil
	}

	return []func() error{func() error {
		copy(body, retZeroX64)
		return nil
	}}
}

func locateCallHookPreToolFailClosed(_ *image, fn function) ([]func() error, error) {
	return matchCallHookPreToolFailClosed(fn.body), nil
}

// matchCallHookPreToolFailClosed locates the inline PreToolUse fail-closed
// expression inside jsonhook.(*Caller).CallHook:
//
//	je   checkScope           ; skip if !h.FailClosed
//	mov  r32, 1               ; failClosed = true
//	jmp  merge
//
// checkScope:
//
//	cmp  dword ptr [rsp+...], 6  ; h.CustomizationScope == ORG_REQUIRED
//	sete r8                      ; matching r32
//	jmp  merge
//
// NOPing the JE forces failClosed = true for every PreToolUse hook invocation.
func matchCallHookPreToolFailClosed(body []byte) []func() error {
	var hits []func() error
	for at := 0; at < len(body); at++ {
		je, ok := decodeJcc(body, at, ccE)
		if !ok {
			continue
		}
		reg, imm, movSize, ok := decodeMovR32Imm32(body, at+je.size)
		if !ok || imm != 1 {
			continue
		}
		trueJmp, ok := decodeJmp(body, at+je.size+movSize)
		if !ok || je.target != at+je.size+movSize+trueJmp.size {
			continue
		}

		scopeImm, cmpSize, ok := decodeCmpStack32Imm8(body, je.target)
		if !ok || scopeImm != customizationScopeOrgRequired {
			continue
		}
		setReg, setSize, ok := decodeSetccR8(body, je.target+cmpSize, ccE)
		if !ok || setReg != reg {
			continue
		}
		scopeJmp, ok := decodeJmp(body, je.target+cmpSize+setSize)
		if !ok || scopeJmp.target != trueJmp.target {
			continue
		}

		b := je
		hits = append(hits, func() error {
			nopFill(body[b.at : b.at+b.size])
			return nil
		})
	}
	return hits
}

func locateOffloadMediaSkipWrite(im *image, fn function) ([]func() error, error) {
	extCalls, err := im.callsTo(fn, fnGetMediaExtension)
	if err != nil {
		return nil, err
	}
	makeCalls, err := im.callsTo(fn, fnMaybeMakeFile)
	if err != nil {
		return nil, err
	}
	writeCalls, err := im.callsTo(fn, fnFSPathWriteFile)
	if err != nil {
		return nil, err
	}
	uriCalls, err := im.callsTo(fn, fnFSPathUri)
	if err != nil {
		return nil, err
	}
	validateCalls, err := im.callsTo(fn, fnValidateInlineMedia)
	if err != nil {
		return nil, err
	}
	return matchOffloadMediaSkipWrite(fn.body, extCalls, makeCalls, writeCalls, uriCalls, validateCalls), nil
}

// matchOffloadMediaSkipWrite locates the `test len(m.Uri), len(m.Uri); jne merge`
// guard before writing media_<i><ext> to disk and turns the JNE into an
// unconditional JMP to the same merge point.
func matchOffloadMediaSkipWrite(body []byte, extCalls, makeCalls, writeCalls, uriCalls, validateCalls []int) []func() error {
	singleAnchors := len(extCalls) == 1 && len(makeCalls) == 1 &&
		len(writeCalls) == 1 && len(uriCalls) == 1 && len(validateCalls) == 1
	if !singleAnchors {
		return nil
	}
	extAt, uriAt, validateAt := extCalls[0], uriCalls[0], validateCalls[0]
	lo := max(0, extAt-offloadWriteGuardScanWindow)

	var hits []func() error
	for at := lo; at < extAt; at++ {
		_, testSize, ok := decodeTestRR64(body, at)
		if !ok {
			continue
		}
		jne, ok := decodeJcc(body, at+testSize, ccNE)
		if !ok {
			continue
		}
		fallStart := jne.at + jne.size
		validSpan := fallStart <= extAt && jne.target >= uriAt+callRel32Size &&
			jne.target <= validateAt && jne.target < len(body)
		if !validSpan {
			continue
		}
		skipsDiskWrite := hasCallInRange(extCalls, fallStart, jne.target) &&
			hasCallInRange(makeCalls, fallStart, jne.target) &&
			hasCallInRange(writeCalls, fallStart, jne.target) &&
			hasCallInRange(uriCalls, fallStart, jne.target)
		if !skipsDiskWrite {
			continue
		}
		b := jne
		hits = append(hits, func() error {
			return rewriteJccToJmp(body, b)
		})
	}
	return hits
}

func locateOffloadMediaSizeGate(im *image, fn function) ([]func() error, error) {
	uriCalls, err := im.callsTo(fn, fnFSPathUri)
	if err != nil {
		return nil, err
	}
	validateCalls, err := im.callsTo(fn, fnValidateInlineMedia)
	if err != nil {
		return nil, err
	}
	return matchOffloadMediaSizeGate(fn.body, uriCalls, validateCalls), nil
}

// matchOffloadMediaSizeGate locates the `if w.maxMediaBytes > 0` diamond before
// media.ValidateInlineMedia:
//
//	test maxReg, maxReg
//	jg   checkSize
//	...; jmp validateEntry          ; maxMediaBytes <= 0 path
//
// checkSize:
//
//	...; cmp lenReg, maxReg; jg skipModel
//
// validateEntry:
//
//	...; call media.ValidateInlineMedia
//
// NOPing the first JG sends every media item through the compiler's own
// unlimited fallthrough path into ValidateInlineMedia and modelMedia.
func matchOffloadMediaSizeGate(body []byte, uriCalls, validateCalls []int) []func() error {
	if len(uriCalls) != 1 || len(validateCalls) != 1 {
		return nil
	}
	lo, validateAt := uriCalls[0]+callRel32Size, validateCalls[0]
	if lo >= validateAt || validateAt >= len(body) {
		return nil
	}

	var hits []func() error
	for at := lo; at < validateAt; at++ {
		maxReg, testSize, ok := decodeTestRR64(body, at)
		if !ok {
			continue
		}
		jg, ok := decodeJcc(body, at+testSize, ccG)
		if !ok {
			continue
		}
		fallStart, checkStart := jg.at+jg.size, jg.target
		if checkStart <= fallStart || checkStart >= validateAt {
			continue
		}
		if !matchesSizeGateDiamond(body, fallStart, checkStart, validateAt, maxReg) {
			continue
		}
		b := jg
		hits = append(hits, func() error {
			nopFill(body[b.at : b.at+b.size])
			return nil
		})
	}
	return hits
}

func matchesSizeGateDiamond(body []byte, fallStart, checkStart, validateAt int, maxReg uint8) bool {
	for _, jmpSize := range []int{2, 5} {
		jmpAt := checkStart - jmpSize
		if jmpAt < fallStart {
			continue
		}
		j, ok := decodeJmp(body, jmpAt)
		if !ok || j.size != jmpSize {
			continue
		}
		validateEntry := j.target
		if validateEntry <= checkStart || validateEntry > validateAt {
			continue
		}
		if endsWithSizeGateCompare(body, checkStart, validateEntry, maxReg, validateAt) {
			return true
		}
	}
	return false
}

func endsWithSizeGateCompare(body []byte, checkStart, validateEntry int, maxReg uint8, validateAt int) bool {
	for _, jccSize := range []int{2, 6} {
		cmpAt := validateEntry - jccSize - cmpRR64Size
		if cmpAt < checkStart {
			continue
		}
		left, right, size, ok := decodeCmpRR64(body, cmpAt)
		if !ok || size != cmpRR64Size || left == right {
			continue
		}
		jccAt := cmpAt + size
		if right == maxReg {
			if jg, ok := decodeJcc(body, jccAt, ccG); ok && jg.size == jccSize && jg.target > validateAt && jg.target < len(body) {
				return true
			}
		}
		if left == maxReg {
			if jl, ok := decodeJcc(body, jccAt, ccL); ok && jl.size == jccSize && jl.target > validateAt && jl.target < len(body) {
				return true
			}
		}
	}
	return false
}

func locateOffloadMediaSkipNotes(im *image, fn function) ([]func() error, error) {
	offloadCalls, err := im.callsTo(fn, fnProviderOffloadMedia)
	if err != nil {
		return nil, err
	}
	joinCalls, err := im.callsTo(fn, fnStringsJoin)
	if err != nil {
		return nil, err
	}
	concatCalls, err := im.callsTo(fn, fnRuntimeConcatstring2)
	if err != nil {
		return nil, err
	}
	return matchOffloadMediaSkipNotes(fn.body, offloadCalls, joinCalls, concatCalls), nil
}

// matchOffloadMediaSkipNotes locates the `len(res.notes) == 0` guard after
// offloadMedia whose fallthrough joins and concatenates offload notes onto the
// tool output, and turns the JE into an unconditional JMP.
func matchOffloadMediaSkipNotes(body []byte, offloadCalls, joinCalls, concatCalls []int) []func() error {
	if len(offloadCalls) != 1 || len(joinCalls) == 0 || len(concatCalls) == 0 {
		return nil
	}
	scanStart := offloadCalls[0] + callRel32Size
	scanEnd := min(len(body), scanStart+offloadNotesScanWindow)

	var hits []func() error
	for at := scanStart; at < scanEnd; at++ {
		checkSize, ok := decodeZeroCheck64(body, at)
		if !ok {
			continue
		}
		je, ok := decodeJcc(body, at+checkSize, ccE)
		if !ok {
			continue
		}
		fallStart := je.at + je.size
		if je.target <= fallStart || je.target >= len(body) {
			continue
		}
		skipsNotesAppend := hasCallInRange(joinCalls, fallStart, je.target) &&
			hasCallInRange(concatCalls, fallStart, je.target)
		if !skipsNotesAppend {
			continue
		}
		b := je
		hits = append(hits, func() error {
			return rewriteJccToJmp(body, b)
		})
	}
	return hits
}

func decodeZeroCheck64(body []byte, at int) (size int, ok bool) {
	if imm, size, ok := decodeCmpMem64Imm8(body, at); ok && imm == 0 {
		return size, true
	}
	if _, size, ok := decodeTestRR64(body, at); ok {
		return size, true
	}
	return 0, false
}

func locateUserMediaOffload(im *image, fn function) ([]func() error, error) {
	dirCalls, err := im.callsTo(fn, fnGetUserMediaArtifactsDir)
	if err != nil {
		return nil, err
	}
	compressCalls, err := im.callsTo(fn, fnCompressMedia)
	if err != nil {
		return nil, err
	}
	saveCalls, err := im.callsTo(fn, fnSaveMediaToFile)
	if err != nil {
		return nil, err
	}
	return matchUserMediaOffload(fn.body, dirCalls, compressCalls, saveCalls), nil
}

// matchUserMediaOffload verifies SaveMediaAsUserMediaArtifacts's internal call
// chain and void return contract (empty-slice guard jumping directly to an
// epilogue without setting return registers) before patching entry to RET.
func matchUserMediaOffload(body []byte, dirCalls, compressCalls, saveCalls []int) []func() error {
	if len(body) < 1 || len(dirCalls) != 1 || len(compressCalls) != 1 || len(saveCalls) != 1 {
		return nil
	}
	dirAt, compressAt, saveAt := dirCalls[0], compressCalls[0], saveCalls[0]
	if dirAt <= 0 || dirAt >= compressAt || compressAt >= saveAt || saveAt+callRel32Size > len(body) {
		return nil
	}

	earlyVoidReturns := 0
	for at := 0; at < dirAt; at++ {
		_, testSize, ok := decodeTestRR64(body, at)
		if !ok {
			continue
		}
		je, ok := decodeJcc(body, at+testSize, ccE)
		if !ok || je.target <= je.at+je.size || je.target >= len(body) {
			continue
		}
		target := skipAlignNOPs(body, je.target)
		if epilogue, ok := findEpilogue(body, target, recoveryEpilogueWindow); ok && epilogue == target {
			earlyVoidReturns++
		}
	}
	if earlyVoidReturns != 1 {
		return nil
	}

	return []func() error{func() error {
		body[0] = opRet
		return nil
	}}
}
