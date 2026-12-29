package verify

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/verify/evidence"
)

// TestMain is defined ONLY in catalog_test.go across the entire verify package.
// When DORO_VERIFY_EVIDENCE_OUT is set, it writes the sanitized aggregated
// evidence report after all verification tests finish.
func TestMain(m *testing.M) {
	code := m.Run()
	if outPath := strings.TrimSpace(os.Getenv("DORO_VERIFY_EVIDENCE_OUT")); outPath != "" {
		report := evidence.Default().BuildReportWithCatalog(CanonicalCatalog68(), evidence.DeferredSpecs())
		if err := evidence.WriteReportFile(outPath, report); err != nil {
			fmt.Fprintf(os.Stderr, "verify: failed to write evidence report: %s\n", evidence.SanitizeString(err.Error()))
			if code == 0 {
				code = 1
			}
		}
	}
	os.Exit(code)
}

// CanonicalCatalog68 returns the authoritative 68-case verification catalog:
// W01-W12 (12), H01-H12 (12), I01-I08 (8), P01-P08 (8), C01-C10 (10), S01-S10 (10), T01-T08 (8).
// Every ExistingTests entry maps to real verified tests in mode/, internal/, or root,
// and every VerifyTests entry maps to an executable TestVerify_* function in verify/.
func CanonicalCatalog68() []evidence.CatalogEntry {
	return []evidence.CatalogEntry{
		// --- Group W: Window & JS Runtime Semantics (W01-W12) ---
		{
			ID:     "W01",
			Group:  "W",
			Title:  "Expression turns: trailing expression returns value; statements-only has has_result=false",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestRuntime_Issue3ComprehensiveEvalSemantics",
				"mode/internal/engine:TestRuntime_PerTurnInputsAndResultSemantics",
				"mode:TestMode_TwoTurnAndBoundary",
			},
			VerifyTests: []string{"TestVerify_W01"},
		},
		{
			ID:     "W02",
			Group:  "W",
			Title:  "Cross-turn state persistence and per-turn immutable inputs snapshot",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestRuntime_CrossTurnBindings",
				"mode/internal/engine:TestHostFunc_PlainJSONCannotForgeFunctionsAndSnapshotIsolation",
				"mode/internal/session:TestSession_PerTurnInputsAliceBobAndConsoleSeparation",
			},
			VerifyTests: []string{"TestVerify_W02"},
		},
		{
			ID:     "W03",
			Group:  "W",
			Title:  "Assignments return has_result=false distinct from falsy/undefined has_result=true",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestRuntime_Issue3ComprehensiveEvalSemantics",
				"mode/internal/engine:TestResult_JSONAndPreviewConversions",
				"internal/cli:TestREPL_Issue3EvalSemanticsBackgroundLogsPreviewAndMultiline",
			},
			VerifyTests: []string{"TestVerify_W03"},
		},
		{
			ID:     "W04",
			Group:  "W",
			Title:  "Object expressions, early return vs bare return, and single-parse bare block",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestRuntime_Issue3ComprehensiveEvalSemantics",
				"mode/internal/engine:TestRuntime_SingleTurnRulesAndZeroSideEffects",
				"mode:TestMode_ErrorLineMappingAndSingleEvalSurface",
			},
			VerifyTests: []string{"TestVerify_W04"},
		},
		{
			ID:     "W05",
			Group:  "W",
			Title:  "Top-level await, returned Promise awaiting, and async host functions",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestHostFunc_PromiseAllConcurrencyAndErrorCatching",
				"mode/internal/session:TestSession_AsyncHostFuncsPromiseAllAndModulePath",
				"mode:TestMode_HostFunctionsInputsAndZeroGojaBoundary",
			},
			VerifyTests: []string{"TestVerify_W05"},
		},
		{
			ID:     "W06",
			Group:  "W",
			Title:  "Syntax error line/col mapping with zero execution; runtime error and stack overflow recovery",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestRuntime_ErrorLocationMapping",
				"mode/internal/engine:TestRuntime_MaxCallStackSizeRecoversCleanly",
				"mode/internal/session:TestSession_InfiniteRecursionReturnsRuntimeErrorAndStaysHealthy",
			},
			VerifyTests: []string{"TestVerify_W06"},
		},
		{
			ID:     "W07",
			Group:  "W",
			Title:  "_, _n, _error references, failure preservation, user assignment lock, and monotonic _n",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestBuiltins_ResultHistoryUnderscoreErrorAndTurnN",
				"mode:TestMode_WindowBuiltinsAndSlotsSnapshotZeroGojaBoundary",
			},
			VerifyTests: []string{"TestVerify_W07"},
		},
		{
			ID:     "W08",
			Group:  "W",
			Title:  "Large value folding preserves untruncated live _n; session.history/show/save export",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestSession_PreviewsTruncationAndBoundedLogsOverflow",
				"internal/agent:TestTurnRef_OutputBudgetTruncationEmitsIndexHintAndAllowsSlicing",
				"internal/window:TestIncrementalFoldedContextAndSessionShowSaveReset",
			},
			VerifyTests: []string{"TestVerify_W08"},
		},
		{
			ID:     "W09",
			Group:  "W",
			Title:  "Cross-turn redeclaration, const read-only semantics, failed initializer preservation, and closures",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestRuntime_CrossTurnBindings",
				"mode/internal/engine:TestRuntime_SingleTurnRulesAndZeroSideEffects",
				"internal/host:TestNativeModeSessionArchiveAndRestorePreservesConst",
			},
			VerifyTests: []string{"TestVerify_W09"},
		},
		{
			ID:     "W10",
			Group:  "W",
			Title:  "CommonJS require caching, circular deps, failed load eviction, isolation, list/available, no disk probing",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestCommonJS_TwoLevelDepsCacheReuseAndExports",
				"mode/internal/engine:TestCommonJS_CircularDepsAndFailureCacheEviction",
				"mode/internal/engine:TestCommonJS_ForbiddenOSPathsNeverTouchDisk",
				"mode:TestMode_ControlledCommonJSAndIsolation",
			},
			VerifyTests: []string{"TestVerify_W10"},
		},
		{
			ID:     "W11",
			Group:  "W",
			Title:  "Background timer console.log and unhandled Promise rejection delivered via bounded background_logs",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestSession_LogsAndBackgroundLogs",
				"mode/internal/session:TestSession_PriorTurnTimerDoesNotPolluteNextTurnLogs",
				"mode/internal/engine:TestRuntime_UnhandledRejectionFiltering",
			},
			VerifyTests: []string{"TestVerify_W11"},
		},
		{
			ID:     "W12",
			Group:  "W",
			Title:  "help()/dir() safe read-only discovery without getter side effects, Proxy placeholder, and misuse hints",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestBuiltins_HelpDirRequireIntrospectionAndNoSideEffects",
				"mode/internal/session:TestBuiltins_ActionableMisuseHints",
				"internal/mcpserver:TestServer_RuntimeIntrospectionHelpAndRequireHelpers",
			},
			VerifyTests: []string{"TestVerify_W12"},
		},

		// --- Group H: Host Pool, Archival & Lifecycle (H01-H12) ---
		{
			ID:     "H01",
			Group:  "H",
			Title:  "24 concurrent named sessions running in parallel with zero pool or naming collisions",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestManager_20PlusConcurrentNamedSessions",
				"internal/host:TestManager_ResolveSessionKeyUniqueAllocation",
				"internal/mcpserver:TestServer_24ConcurrentSwarmSessionsAndNewAllocation",
			},
			VerifyTests: []string{"TestVerify_H01"},
		},
		{
			ID:     "H02",
			Group:  "H",
			Title:  "22 logical sessions over MaxHotVMs=6 hot pool with LRU demotion preserving identity and history",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestManager_UnlimitedLogicalSessionsOverSmallHotPool",
				"internal/host:TestManager_FullPoolLRUDemotionAndBusyPoolOverload",
			},
			VerifyTests: []string{"TestVerify_H02"},
		},
		{
			ID:     "H03",
			Group:  "H",
			Title:  "Same session name across distinct namespaces/workspaces strictly isolated in memory and on disk",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestFileArchiveStore_PersistenceScopeIsolationSecretFilterAndDisabled",
				"internal/host:TestManager_TwoBeatLRUContinuityNilFactoryAndExtraIsolation",
			},
			VerifyTests: []string{"TestVerify_H03"},
		},
		{
			ID:     "H04",
			Group:  "H",
			Title:  "Deterministic clock IdleTTL demotion; residual setInterval does not extend TTL; busy sessions never evicted",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestManager_IdleTTLDeterministicClockAndBusyProtection",
				"internal/host:TestManager_BackgroundReaperAutoDemotesAndZeroGoroutineLeaks",
			},
			VerifyTests: []string{"TestVerify_H04"},
		},
		{
			ID:     "H05",
			Group:  "H",
			Title:  "All MaxHotVMs slots busy returns retryable ErrPoolBusy without killing running VMs",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestManager_FullPoolLRUDemotionAndBusyPoolOverload",
				"internal/mcpserver:TestServer_PoolBusyRetryableAndTruncationHint",
			},
			VerifyTests: []string{"TestVerify_H05"},
		},
		{
			ID:     "H06",
			Group:  "H",
			Title:  "Cold archive manifest, metadata, cwd/env secret stripping, binding summaries, snapshots and thresholds",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestFileArchiveStore_PersistenceScopeIsolationSecretFilterAndDisabled",
				"internal/host:TestSnapshotExtraction_ThresholdsAndUnarchivedReasons",
				"mode/internal/session:TestBuiltins_InspectAndRestoreBindingsNoSideEffectsAndCaps",
			},
			VerifyTests: []string{"TestVerify_H06"},
		},
		{
			ID:     "H07",
			Group:  "H",
			Title:  "Two-beat wake Beat 1 on archived session returns session_archived with zero code execution or side effects",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestManager_TwoBeatWakeArchiveStoreResetAndLifecycle",
				"internal/host:TestColdArchive_TwoBeatWakeCrossRestartAndInWindowSessionControl",
				"internal/mcpserver:TestServer_TwoBeatArchiveWakeCrossRestartAndInWindowSessionControl",
			},
			VerifyTests: []string{"TestVerify_H07"},
		},
		{
			ID:     "H08",
			Group:  "H",
			Title:  "Beat 2 runs on same session_id with vm_generation+1; read-only session.archive() and session.restore() report",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestColdArchive_TwoBeatWakeCrossRestartAndInWindowSessionControl",
				"internal/host:TestNativeModeSessionArchiveAndRestorePreservesConst",
				"internal/mcpserver:TestServer_RealSessionSlotArchiveAndRestore",
			},
			VerifyTests: []string{"TestVerify_H08"},
		},
		{
			ID:     "H09",
			Group:  "H",
			Title:  "Manager shutdown and fresh restart loading cold archive from disk to resume same logical session",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				"internal/host:TestColdArchive_TwoBeatWakeCrossRestartAndInWindowSessionControl",
				"internal/mcpserver:TestServer_ResumeBySessionIDAcrossRestart",
			},
			VerifyTests: []string{"TestVerify_H09"},
		},
		{
			ID:     "H10",
			Group:  "H",
			Title:  "CloseSession tombstone on hot and archived sessions without VM allocation or archive resurrection",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestManager_CloseSessionTombstonePreventsResurrectionAndClosesDiskOnly",
			},
			VerifyTests: []string{"TestVerify_H10"},
		},
		{
			ID:     "H11",
			Group:  "H",
			Title:  "Corrupt archive and expired retention self-heal/prune without harming healthy sibling sessions",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestFileArchiveStore_CorruptArchiveSelfHealsAndUnrelatedDirUntouched",
				"internal/host:TestFileArchiveStore_RetentionExpirationAndPrune",
			},
			VerifyTests: []string{"TestVerify_H11"},
		},
		{
			ID:     "H12",
			Group:  "H",
			Title:  "session.reset() preserves session_id and history with vm_generation+1; WakeDirect vs WakeTwoBeat contrast",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/host:TestManager_TwoBeatWakeArchiveStoreResetAndLifecycle",
				"internal/window:TestWindowExecuteAgentTool_IndexAndVMGenerationAcrossReset",
				"internal/acp:TestHostSessionRunner_PostTurnResetClearsIndexAndMarksRebuilt",
			},
			VerifyTests: []string{"TestVerify_H12"},
		},

		// --- Group I: Interrupt, Recovery & Concurrency (I01-I08) ---
		{
			ID:     "I01",
			Group:  "I",
			Title:  "Model streaming cancel preserves persistent JS window and live variables",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/agent:TestCtrlCDuringModelStreamPreservesWindow",
				"internal/llm:TestAnthropicContextCancellationMidStream",
				"internal/llm:TestOpenAIContextCancellationMidStream",
			},
			VerifyTests: []string{"TestVerify_I01"},
		},
		{
			ID:     "I02",
			Group:  "I",
			Title:  "Infinite loop try/catch/finally soft-interrupts without being swallowed and preserves live VM",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestSession_SoftInterruptThreeScenarios",
				"internal/agent:TestCtrlCDuringJSExecutionSoftInterruptsAndPreservesWindow",
			},
			VerifyTests: []string{"TestVerify_I02"},
		},
		{
			ID:     "I03",
			Group:  "I",
			Title:  "Soft-interrupt during top-level await cancels turn-scoped timers cleanly without late wakeups",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestSession_SoftInterruptCancelsTurnTimersAndIsolatesPromises",
				"mode/internal/session:TestBuiltins_SleepSoftInterruptAndExitSemantics",
				"mode/internal/engine:TestRuntime_InterruptAndCloseWhileAwaiting",
			},
			VerifyTests: []string{"TestVerify_I03"},
		},
		{
			ID:     "I04",
			Group:  "I",
			Title:  "Ordinary host errors and rejected promises remain catchable in JS try/catch unlike soft interrupt",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/engine:TestHostFunc_TryCatchAllErrorKindsAndReturnValidation",
				"mode/internal/session:TestSession_SoftInterruptThreeScenarios",
			},
			VerifyTests: []string{"TestVerify_I04"},
		},
		{
			ID:     "I05",
			Group:  "I",
			Title:  "Uninterruptible host call exceeding grace or forced second interrupt hard-destroys and rebuilds VM generation",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestSession_NonPreemptibleSyncHostCallTimeoutReturnsPromptly",
				"internal/agent:TestAgentLoop_ToolTimeoutSoftInterruptPreservesWindowAndStuckDestroys",
				"internal/mcpserver:TestServer_TimeoutOverridesSoftInterruptAndStuckRebuild",
			},
			VerifyTests: []string{"TestVerify_I05"},
		},
		{
			ID:     "I06",
			Group:  "I",
			Title:  "Nested ask child-frame independent cancel vs top-level LIFO cascade without swallowing",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestFloor_InterruptRulesTopCascadeHardDestroyAndUnawaited",
				"mode/internal/engine:TestRuntime_PostAwaitContinuationInterruptibleAndConcurrentNestedCancel",
				"mode:TestMode_FloorStackPublicAPIAndZeroGojaBoundary",
			},
			VerifyTests: []string{"TestVerify_I06"},
		},
		{
			ID:     "I07",
			Group:  "I",
			Title:  "Abandoned Promise never resurrects in next turn; interrupting $/exec kills full process tree including grandchild",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestSession_SoftInterruptCancelsTurnTimersAndIsolatesPromises",
				"internal/hostcap:TestExecProcessTreeTerminationKillsGrandchild",
			},
			VerifyTests: []string{"TestVerify_I07"},
		},
		{
			ID:     "I08",
			Group:  "I",
			Title:  "Concurrent non-floor-top submission to same window returns ErrBusy",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"mode/internal/session:TestSession_BusyRejectsConcurrentSubmit",
				"mode/internal/session:TestFloor_ConcurrentSiblingAsksReturnBusy",
				"internal/mcpserver:TestServer_ConcurrentSameKeyBusyAndCWDMaterialization",
			},
			VerifyTests: []string{"TestVerify_I08"},
		},

		// --- Group P: Participant, Floor Stack & Agent Loop (P01-P08) ---
		{
			ID:     "P01",
			Group:  "P",
			Title:  "Actor public record, model incremental folded context parity, and private thinking isolation",
			Layers: []evidence.Layer{evidence.LayerL1},
			ExistingTests: []string{
				"internal/window:TestIncrementalFoldedContextAndSessionShowSaveReset",
				"internal/agent:TestLoopPreservesOrderedBlocksAndIsolatesProviderPayloadFromPublicEvents",
			},
			VerifyTests: []string{"TestVerify_P01"},
		},
		{
			ID:     "P02",
			Group:  "P",
			Title:  "ask borrows/returns floor sharing live VM across human-agent-human-agent collaborative loop",
			Layers: []evidence.Layer{evidence.LayerL1},
			ExistingTests: []string{
				"mode/internal/session:TestFloor_OuterAskWithMultiTurnNestedExecutionAndEvents",
				"internal/window:TestCommentSugarDoroAskAndResultBinding",
				"internal/cli:TestWindowCLI_MultiTurnChineseInterleavedAskCtrlCAndFolding",
			},
			VerifyTests: []string{"TestVerify_P02"},
		},
		{
			ID:     "P03",
			Group:  "P",
			Title:  "Cyclic ask rejected clearly; legitimate nested user -> doro -> user.ask succeeds within depth limit",
			Layers: []evidence.Layer{evidence.LayerL1},
			ExistingTests: []string{
				"mode/internal/session:TestFloor_TwoLevelNestingUserDoroUser",
				"mode/internal/session:TestFloor_BusyCycleMaxDepthInputsAndLogIsolation",
				"internal/window:TestAskCycleRejectionSecretUnsupportedAndFrozenGlobals",
			},
			VerifyTests: []string{"TestVerify_P03"},
		},
		{
			ID:     "P04",
			Group:  "P",
			Title:  "Model receives single run_code tool with code/inputs only; no session or subagent tools on Agent entries",
			Layers: []evidence.Layer{evidence.LayerL1},
			ExistingTests: []string{
				"internal/agent:TestZeroModuleNoCodingPromptDirectReply",
				"internal/agent:TestParallelLoopInstancesDoNotShareStateWindowOrCapabilities",
			},
			VerifyTests: []string{"TestVerify_P04"},
		},
		{
			ID:     "P05",
			Group:  "P",
			Title:  "Error/misuse self-correction; doro.set({ model }), doro.compact(), and doro.forget() preserve live JS window",
			Layers: []evidence.Layer{evidence.LayerL1},
			ExistingTests: []string{
				"internal/agent:TestMultiTurnExecutionErrorCorrectionAndBackgroundLogs",
				"internal/cli:TestWindowCLI_ConfiguredModelJoinsDoroAndModelSwitching",
				"internal/cli:TestWindow_DynamicModelSwitchReResolvesCapabilitiesAndEffort",
			},
			VerifyTests: []string{"TestVerify_P05"},
		},
		{
			ID:     "P06",
			Group:  "P",
			Title:  "loop_guard warns once per repeated-call/repeated-error streak without terminating; progressing polling no false positive",
			Layers: []evidence.Layer{evidence.LayerL1},
			ExistingTests: []string{
				"internal/agent:TestLoopGuard_RepeatedCallTriggersOncePerStreakAndDoesNotTerminate",
				"internal/agent:TestLoopGuard_RepeatedErrorTriggersOncePerStreak",
				"internal/agent:TestLoopGuard_NoFalsePositiveOnProgressingPollingOrDifferentInputs",
			},
			VerifyTests: []string{"TestVerify_P06"},
		},
		{
			ID:     "P07",
			Group:  "P",
			Title:  "Context compaction and Thinking Pruner never split tool_use/tool_result pairs",
			Layers: []evidence.Layer{evidence.LayerL1},
			ExistingTests: []string{
				"internal/agent:TestWindowCompactorNeverSplitsToolPairs",
				"internal/agent:TestThinkingPruner_BatchPrunesHistoricalThinkingPreservingAllOtherContent",
				"internal/agent:TestThinkingPruner_ProtocolRetentionConstraints",
			},
			VerifyTests: []string{"TestVerify_P07"},
		},
		{
			ID:     "P08",
			Group:  "P",
			Title:  "Unattended user.ask() throws catchable error in -p/run and emits ask_prompt event in -p --json",
			Layers: []evidence.Layer{evidence.LayerL1},
			ExistingTests: []string{
				"internal/window:TestNestedUserAskTUIAndUnattendedAndCycle",
				"internal/cli:TestWindowCLI_ThreeWayParityTUIPrintJSONAndACP",
			},
			VerifyTests: []string{"TestVerify_P08"},
		},

		// --- Group C: Clients, Protocols & Headless Contracts (C01-C10) ---
		{
			ID:     "C01",
			Group:  "C",
			Title:  "Equivalence across line mode, -p, -p --json, ACP, and in-process entrypoints",
			Layers: []evidence.Layer{evidence.LayerL1, evidence.LayerL3},
			ExistingTests: []string{
				"internal/cli:TestAgent_ThreeWayParityLineModePrintJSONAndInProcess",
				"internal/cli:TestACP_ThreeWayParityWithLineModeAndInProcess",
				"internal/cli:TestWindowCLI_ThreeWayParityTUIPrintJSONAndACP",
			},
			VerifyTests: []string{"TestVerify_C01"},
		},
		{
			ID:     "C02",
			Group:  "C",
			Title:  "Built doro mcp subprocess stdio handshake, single run_code without subagent, stdout hygiene, zero-model start",
			Layers: []evidence.Layer{evidence.LayerL3},
			ExistingTests: []string{
				".:TestCLIMCPSubprocessStdio",
				".:TestCLIMCPSubprocessWithPresetAndNoModelConfig",
				"internal/mcpserver:TestMCPToolDescriptionReflectsMountedCapabilitiesWithoutSyntaxDetails",
			},
			VerifyTests: []string{"TestVerify_C02"},
		},
		{
			ID:     "C03",
			Group:  "C",
			Title:  "Built doro mcp subprocess: session='new' unique allocation, named persistence, omitted ephemeral close",
			Layers: []evidence.Layer{evidence.LayerL3},
			ExistingTests: []string{
				"internal/mcpserver:TestServer_24ConcurrentSwarmSessionsAndNewAllocation",
				"internal/mcpserver:TestServer_E2E_EphemeralNamedTimeoutRebuildAndErrors",
			},
			VerifyTests: []string{"TestVerify_C03"},
		},
		{
			ID:     "C04",
			Group:  "C",
			Title:  "Built doro mcp two-beat wake and process restart from disk archive with external zero-side-effect ledger",
			Layers: []evidence.Layer{evidence.LayerL3},
			ExistingTests: []string{
				"internal/mcpserver:TestServer_TwoBeatArchiveWakeCrossRestartAndInWindowSessionControl",
				"internal/mcpserver:TestServer_RealSessionSlotArchiveAndRestore",
				"internal/mcpserver:TestServer_ResumeBySessionIDAcrossRestart",
			},
			VerifyTests: []string{"TestVerify_C04"},
		},
		{
			ID:     "C05",
			Group:  "C",
			Title:  "Built doro acp stdio subprocess initialize, session/new, session/prompt, streaming updates, no subagent",
			Layers: []evidence.Layer{evidence.LayerL1, evidence.LayerL3},
			ExistingTests: []string{
				"internal/acp:TestACPInitializeCapabilitiesAndEndToEndPrompt",
				"internal/cli:TestACPNestingGuardAndStdioHygiene",
			},
			VerifyTests: []string{"TestVerify_C05"},
		},
		{
			ID:     "C06",
			Group:  "C",
			Title:  "ACP user.ask() client elicitation mapping and clean unsupported-client fallback",
			Layers: []evidence.Layer{evidence.LayerL1, evidence.LayerL3},
			ExistingTests: []string{
				"internal/acp:TestACPUserAskViaClientElicitationAndUnsupportedFallback",
			},
			VerifyTests: []string{"TestVerify_C06"},
		},
		{
			ID:     "C07",
			Group:  "C",
			Title:  "ACP session/cancel soft-interrupt preserving variables and clean disconnect session cleanup",
			Layers: []evidence.Layer{evidence.LayerL1, evidence.LayerL3},
			ExistingTests: []string{
				"internal/acp:TestACPSessionCancelPreservesVariablesSoftInterrupt",
				"internal/acp:TestACPDisconnectCleansUpHostSessions",
			},
			VerifyTests: []string{"TestVerify_C07"},
		},
		{
			ID:     "C08",
			Group:  "C",
			Title:  "Headless -p --json single turn_end, exit codes, system-prompt flags, convergence, stream retry, pending_verification",
			Layers: []evidence.Layer{evidence.LayerL1, evidence.LayerL3},
			ExistingTests: []string{
				"internal/cli:TestHeadlessJSONEventStreamDurationUsageEventsAndOutcomeCategories",
				"internal/cli:TestHeadlessSystemPromptReplaceAppendOrderAndPreFlightErrors",
				"internal/agent:TestUnifiedLimitReminderMergesMultipleLimitsWithStrictestPolicy",
				"internal/agent:TestStreamRetrySucceedsWithoutDuplicatingToolsAndPreservesUsage",
				"internal/agent:TestUnconfirmedWriteTransitionsToPendingVerificationWithoutReplay",
			},
			VerifyTests: []string{"TestVerify_C08"},
		},
		{
			ID:     "C09",
			Group:  "C",
			Title:  "-o atomic output and --output-schema startup validation, native protocol constraints, and single tool-disabled repair",
			Layers: []evidence.Layer{evidence.LayerL1, evidence.LayerL3},
			ExistingTests: []string{
				"internal/cli:TestHeadlessOutputFileAtomicWriteOverwriteFailurePreservationAndDecoupling",
				"internal/cli:TestCLI_OutputSchemaStartupValidationAndHelp",
				"internal/cli:TestCLI_OutputSchemaEndToEndRepairAndAtomicFileGating",
				"internal/llm:TestProtocolNativeOutputSchemaEncodingAndToolPreservation",
			},
			VerifyTests: []string{"TestVerify_C09"},
		},
		{
			ID:     "C10",
			Group:  "C",
			Title:  "Built doro binary CLI checks: version, smoke, run (argv/stdin/shebang/exit), --mcp-server bridge, frontend policies",
			Layers: []evidence.Layer{evidence.LayerL3},
			ExistingTests: []string{
				".:TestCLIVersion",
				".:TestCLISmoke",
				"internal/cli:TestRun_CodingDefaultsArgvShebangExitStdinStreamingAndCtrlC",
				"internal/mcpbridge:TestMCPBridgeStreamableHTTPRegisterCallAndClose",
			},
			VerifyTests: []string{"TestVerify_C10"},
		},

		// --- Group S: Security, Guardrails & Cross-Platform (S01-S10) ---
		{
			ID:     "S01",
			Group:  "S",
			Title:  "Entry default capabilities and --trust-mode=false enforcement with pure-JS degradation",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				"internal/cli:TestTrustModeEnforcementAcrossModes",
				"internal/cli:TestZeroModulesByDefaultAndPresetConsistencyAcrossAllModes",
				"internal/mcpserver:TestNew_RequiresTrustMode",
			},
			VerifyTests: []string{"TestVerify_S01"},
		},
		{
			ID:     "S02",
			Group:  "S",
			Title:  "Explicit --cap fs,exec / fs:read capability validation, none/all rejection, --modules-dir virtual CJS, and --mcp-server",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				"internal/hostcap:TestReadOnlyPresetPositiveCapabilitiesAndStrictExclusion",
				"internal/hostcap:TestHostCapsCanonicalCombinations",
				"internal/cli:TestCLIReadOnlyPresetEndToEnd_PromptRunAndSessionExportBlocked",
				"internal/cli:TestPresetApplyRunsOnceAndComposesWithModulesDir",
				"internal/cli:TestCLICodingPresetAndMCPServerFlags",
			},
			VerifyTests: []string{"TestVerify_S02"},
		},
		{
			ID:     "S03",
			Group:  "S",
			Title:  "In-window session.*/doro.* privilege escalation rejected; --confirm denial feeds back without persistent grant",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/window:TestPrivilegeEscalationRejected",
				"internal/agent:TestSingleLoopNeverGrantsFuturePermissions",
				"internal/agent:TestPermissionDenyFeedbackToModelAndMissingCapability",
			},
			VerifyTests: []string{"TestVerify_S03"},
		},
		{
			ID:     "S04",
			Group:  "S",
			Title:  "Multi-workspace --workdir unconfined vs --confine-workdir including symlink and Windows NTFS junction escape block",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/hostcap:TestDefaultUnconfinedAllowsCrossDirWhileStillEnforcingGuardrails",
				"internal/hostcap:TestMultiWorkspaceConfineWorkDirWithSymlinksAndJunctions",
				"internal/cli:TestMultiWorkDirConfineFlagConfigAndMaxStepsZero",
			},
			VerifyTests: []string{"TestVerify_S04"},
		},
		{
			ID:     "S05",
			Group:  "S",
			Title:  "Sensitive path guardrails, .env.example template exceptions, .git write/delete block, and workspace .doro.json non-relaxation",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/pathguard:TestPathGuardBuiltinRulesWindowsAndPOSIX",
				"internal/hostcap:TestCodingPresetWorkspaceConfinementAndProtectedPaths",
				"internal/cli:TestLoadMCPConfigFile_RelativePathsAndWorkspaceTrustBoundary",
				"internal/cli:TestMCPProtectedPathsBlockArchiveAndConfigRead",
			},
			VerifyTests: []string{"TestVerify_S05"},
		},
		{
			ID:     "S06",
			Group:  "S",
			Title:  "Per-window isolated cwd/env/fs/glob/$, shell-free $ execution, and Windows .cmd/.bat metacharacter rejection",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/hostcap:TestWindowStateCWDAndEnvIsolation",
				"internal/hostcap:TestDollarTemplateEdgeCasesAndBareFinalAwait",
				"internal/hostcap:TestWindowsBatchMetacharacterRejection",
			},
			VerifyTests: []string{"TestVerify_S06"},
		},
		{
			ID:     "S07",
			Group:  "S",
			Title:  "API key stripping from process.env/$/archive, *** output redaction, and workspace .doro.json api_key rejection",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/secrets:TestSecretScrubberEnvAndRedaction",
				"internal/hostcap:TestExecRunStripsAPIKeysAndRedactsOutputAndWidensStreamCap",
				"internal/cli:TestWorkspaceDoroJSONRejectsAPIKeyAndAllowlist",
			},
			VerifyTests: []string{"TestVerify_S07"},
		},
		{
			ID:     "S08",
			Group:  "S",
			Title:  "Ordinary non-secret env vars accessible/writable per-window, inherited by $ child, case-insensitive lookup",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/hostcap:TestWindowStateEnvCaseSensitivityAndSecretScrubbing",
				"internal/hostcap:TestSharedRegistryWithPerSessionWindowStateAndProxySemantics",
			},
			VerifyTests: []string{"TestVerify_S08"},
		},
		{
			ID:     "S09",
			Group:  "S",
			Title:  "DORO_NESTED recursion guard blocks nested Agent at depth 1; --allow-nested allows; pure no-model REPL exempt",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				"internal/cli:TestRecursionGuardAndChildEnv",
				"internal/cli:TestAgent_CleanTeardownAndNoSelfRecursionWithCodingPreset",
				"internal/cli:TestACPNestingGuardAndStdioHygiene",
			},
			VerifyTests: []string{"TestVerify_S09"},
		},
		{
			ID:     "S10",
			Group:  "S",
			Title:  "Cross-platform Chinese and space paths across doro run, fs.*, cd/pwd, glob, $, --modules-dir, and archive dir",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				".:TestCLIRunInChineseSpacePath",
				"internal/hostcap:TestCrossPlatformJSParitySuite",
				"internal/hostcap:TestWindowsCodePageGBKDecoding",
			},
			VerifyTests: []string{"TestVerify_S10"},
		},

		// --- Group T: TUI, Input & Rendering (T01-T08) ---
		{
			ID:     "T01",
			Group:  "T",
			Title:  "First run without model opens pure JS REPL exit 0; --no-setup skips wizard; wizard writes 0600 config without key leak",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				"internal/cli:TestWindowCLI_PureREPLWithoutModelAndCodingGlobals",
				"internal/cli:TestWindowCLI_FirstRunSetupSkipAndWrite0600NoSecretLeak",
			},
			VerifyTests: []string{"TestVerify_T01"},
		},
		{
			ID:     "T02",
			Group:  "T",
			Title:  "Pure line/block comment invokes doro.ask sugar when model configured, no-op + one-time notice without model",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/window:TestCommentSugarDoroAskAndResultBinding",
				"internal/window:TestPureREPLModeNoModelCommentNoticeOnce",
				"internal/console:TestClassifyInput",
			},
			VerifyTests: []string{"TestVerify_T02"},
		},
		{
			ID:     "T03",
			Group:  "T",
			Title:  "Mixed JS + comment executes as ordinary JS and never calls Agent",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/console:TestClassifyInput",
				"internal/window:TestCommentSugarDoroAskAndResultBinding",
			},
			VerifyTests: []string{"TestVerify_T03"},
		},
		{
			ID:     "T04",
			Group:  "T",
			Title:  "Multiline continuation, history, CJK rune width & error caret alignment; physical Windows Terminal Chinese IME manual-only",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				"internal/tui:TestReadlineEditorWithAutoPilotCJKAndEditing",
				"internal/tui:TestReadMultilineContinuationAndComments",
				"internal/tui:TestCJKErrorCaretAlignment",
			},
			VerifyTests: []string{"TestVerify_T04"},
			ManualNote:  "MANUAL-ONLY (unverified in automated CI): Physical Windows Terminal + real Chinese IME candidate box positioning cannot be substituted by PTY or redirected pipes; automated CI verifies multiline continuation, history, CJK rune width, and error caret alignment while recording the physical Windows Terminal + real Chinese IME check as status=unverified.",
		},
		{
			ID:     "T05",
			Group:  "T",
			Title:  "Ctrl+C recovery: idle, multiline buffer clear, running soft-interrupt preserving vars, second Ctrl+C hard destroy & rebuild",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/tui:TestReadlineEditorCtrlCAndEOF",
				"internal/tui:TestReadMultilineCtrlCClearsBuffer",
				"internal/tui:TestInterruptControllerTwoStageAndGrace",
				"internal/cli:TestREPL_CtrlCSoftInterruptPreservesWindowAndSecondCtrlCDestroys",
			},
			VerifyTests: []string{"TestVerify_T05"},
		},
		{
			ID:     "T06",
			Group:  "T",
			Title:  "Append-only scroll rendering, user/doro/continuation prompts, nested ask indentation, and long output/code folding with _n hint",
			Layers: []evidence.Layer{evidence.LayerL0},
			ExistingTests: []string{
				"internal/tui:TestPromptsAndNestedAskIndentation",
				"internal/tui:TestFoldingHumanVsAgentCodeAndResults",
				"internal/tui:TestHumanVsAgentCommentStyling",
			},
			VerifyTests: []string{"TestVerify_T06"},
		},
		{
			ID:     "T07",
			Group:  "T",
			Title:  "NO_COLOR=1 strips ANSI styling cleanly and piped stdin/stdout falls back cleanly to line mode",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				"internal/tui:TestTaskSummaryAndNoColor",
				"internal/tui:TestTUIConsumerAndPlainConsumerParity",
				"internal/tui:TestPlainModeSharesRendererAndSessionClosedNotice",
			},
			VerifyTests: []string{"TestVerify_T07"},
		},
		{
			ID:     "T08",
			Group:  "T",
			Title:  "Non-TTY / EOF / closed stdin terminates cleanly without hanging or leaking goroutines",
			Layers: []evidence.Layer{evidence.LayerL0, evidence.LayerL3},
			ExistingTests: []string{
				"internal/tui:TestReadlineEditorCtrlCAndEOF",
				"internal/tui:TestReaderEditorCloseUnblocksReadLine",
				"internal/tui:TestTUIRunIdleCtrlCAndExitOutcome",
			},
			VerifyTests: []string{"TestVerify_T08"},
		},
	}
}

func expectedCanonicalIDs() []string {
	var ids []string
	addRange := func(prefix string, n int) {
		for i := 1; i <= n; i++ {
			ids = append(ids, fmt.Sprintf("%s%02d", prefix, i))
		}
	}
	addRange("W", 12)
	addRange("H", 12)
	addRange("I", 8)
	addRange("P", 8)
	addRange("C", 10)
	addRange("S", 10)
	addRange("T", 8)
	return ids
}

func parseTestFuncsInDir(t *testing.T, dir string) map[string]bool {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatalf("glob *_test.go in %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	funcs := make(map[string]bool)
	for _, file := range matches {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse AST %s: %v", filepath.Base(file), err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name == nil {
				continue
			}
			if !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			if fn.Type == nil || fn.Type.Params == nil || len(fn.Type.Params.List) != 1 {
				continue
			}
			// Verify parameter type is *testing.T.
			star, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
			if !ok {
				continue
			}
			sel, ok := star.X.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != "testing" || sel.Sel.Name != "T" {
				continue
			}
			funcs[fn.Name.Name] = true
		}
	}
	return funcs
}

func TestVerify_Catalog68AndDeferred(t *testing.T) {
	cat := CanonicalCatalog68()
	wantIDs := expectedCanonicalIDs()
	if len(wantIDs) != 68 {
		t.Fatalf("internal bug: expectedCanonicalIDs len=%d, want 68", len(wantIDs))
	}
	if len(cat) != 68 {
		t.Fatalf("len(CanonicalCatalog68()) = %d, want 68", len(cat))
	}

	seen := make(map[string]bool, len(cat))
	verifyFuncs := parseTestFuncsInDir(t, ".")
	existingCache := make(map[string]map[string]bool)

	var foundT04Manual bool
	for i, entry := range cat {
		if entry.ID != wantIDs[i] {
			t.Errorf("catalog[%d].ID = %q, want %q", i, entry.ID, wantIDs[i])
		}
		if seen[entry.ID] {
			t.Errorf("duplicate catalog ID %q", entry.ID)
		}
		seen[entry.ID] = true

		if strings.TrimSpace(entry.Group) == "" {
			t.Errorf("%s: empty Group", entry.ID)
		}
		if strings.TrimSpace(entry.Title) == "" {
			t.Errorf("%s: empty Title", entry.ID)
		}
		if len(entry.Layers) == 0 {
			t.Errorf("%s: empty Layers", entry.ID)
		}
		if len(entry.VerifyTests) == 0 {
			t.Errorf("%s: empty VerifyTests", entry.ID)
		}
		if len(entry.ExistingTests) == 0 {
			t.Errorf("%s: empty ExistingTests", entry.ID)
		}

		// Zero paper-only checklists: every VerifyTests entry MUST exist in verify/*_test.go AST.
		for _, vt := range entry.VerifyTests {
			if !strings.HasPrefix(vt, "TestVerify_") {
				t.Errorf("%s: VerifyTests entry %q must start with TestVerify_", entry.ID, vt)
			}
			if !verifyFuncs[vt] {
				t.Errorf("%s: executable verification test %q not found in verify/*_test.go AST", entry.ID, vt)
			}
		}

		// Every ExistingTests entry MUST resolve to a real func Test*(t *testing.T) in repo.
		for _, et := range entry.ExistingTests {
			pkgRel, fnName, ok := strings.Cut(et, ":")
			if !ok || strings.TrimSpace(pkgRel) == "" || strings.TrimSpace(fnName) == "" {
				t.Errorf("%s: ExistingTests entry %q must be formatted as <relpkg>:<TestName>", entry.ID, et)
				continue
			}
			pkgFuncs, cached := existingCache[pkgRel]
			if !cached {
				pkgDir := filepath.Clean(filepath.Join("..", filepath.FromSlash(pkgRel)))
				pkgFuncs = parseTestFuncsInDir(t, pkgDir)
				existingCache[pkgRel] = pkgFuncs
			}
			if !pkgFuncs[fnName] {
				t.Errorf("%s: ExistingTests function %q not found in package %q", entry.ID, fnName, pkgRel)
			}
		}

		if entry.ID == "T04" {
			noteLower := strings.ToLower(entry.ManualNote)
			if strings.Contains(noteLower, "windows terminal") &&
				strings.Contains(noteLower, "chinese ime") &&
				strings.Contains(noteLower, "unverified") {
				foundT04Manual = true
			} else {
				t.Errorf("T04 ManualNote must explicitly document physical Windows Terminal + real Chinese IME as unverified; got %q", entry.ManualNote)
			}
		}
	}
	if !foundT04Manual {
		t.Errorf("T04 manual-only Windows Terminal + Chinese IME documentation not verified")
	}

	// Verify DeferredSpecs covers all 7 post-v0.1 deferred visions and excludes them from denominator.
	deferred := evidence.DeferredSpecs()
	if len(deferred) == 0 {
		t.Fatalf("evidence.DeferredSpecs() must not be empty")
	}
	requiredAreas := map[string]bool{
		"async_observation":                      false,
		"npm_and_hot_reload":                     false,
		"fine_grained_approval_and_full_secrets": false,
		"process_isolation":                      false,
		"shared_daemon":                          false,
		"tui_multi_agent":                        false,
		"gui_and_doro_code":                      false,
	}
	for _, spec := range deferred {
		if strings.TrimSpace(spec.ID) == "" || strings.TrimSpace(spec.Area) == "" ||
			strings.TrimSpace(spec.Specification) == "" || strings.TrimSpace(spec.CurrentContract) == "" {
			t.Errorf("deferred spec %+v has empty required fields", spec)
		}
		if !spec.ExcludedFromDenom {
			t.Errorf("deferred spec %s (%s) MUST have ExcludedFromDenom=true", spec.ID, spec.Area)
		}
		if _, ok := requiredAreas[spec.Area]; ok {
			requiredAreas[spec.Area] = true
		}
	}
	for area, seenArea := range requiredAreas {
		if !seenArea {
			t.Errorf("evidence.DeferredSpecs() missing required deferred area %q", area)
		}
	}
}

func TestVerify_EvidenceSanitizerAndReport(t *testing.T) {
	// 1. Verify SanitizeRecord strips Windows paths, POSIX paths, synthetic API keys,
	//    and private thinking/reasoning details.
	raw := evidence.Record{
		ID:     "SAN-01",
		Layer:  evidence.LayerL2,
		Status: evidence.StatusFail,
		Env: evidence.EnvSnapshot{
			Commit: "deadbeef",
			Entry:  "agent-loop",
		},
		ModelBudget: &evidence.ModelBudget{
			Model:    "test-model",
			Protocol: "openai",
		},
		ModelPromptBrief: `Read C:\Users\alice\project\secret.txt and /Users/alice/.doro/config.json with sk-proj-synth1234567890`,
		PublicFeedback: []string{
			`error at Z:\workspace\demo\tmp\x.js using doro_api_key=doro-synth-secret-999`,
			`home path /home/dev/.ssh/id_rsa bearer=my-secret-token-abc`,
			`header Authorization: Bearer eyJsynthBearerToken987654 at \\filesrv\share\vault\cfg.json`,
			`generic token=raw-synth-tok-4321 key=plain-nonprefix-key-7777 in /workspace/demo/app.go`,
		},
		ToolReceipts: []evidence.PublicToolReceipt{
			{
				CallID:      "call_1",
				ToolName:    "run_code",
				CodeSummary: `fs.read("/tmp/test/data.json")`,
				Status:      "runtime_error",
				IsError:     true,
				ErrorBrief:  `denied C:\Users\alice\.env key=fake-secret-0001`,
			},
		},
		Events: []evidence.EventSummary{
			{Type: "thinking_delta", Step: 1, Detail: "PRIVATE CHAIN OF THOUGHT: secret scratchpad"},
			{Type: "model_reasoning", Step: 1, Detail: "PRIVATE REASONING BLOCK"},
			{Type: "tool_call_start", Step: 1, Detail: "run_code in /var/tmp/work"},
		},
		Expected:     "sanitized output",
		Actual:       `failed with ANTHROPIC_API_KEY=sk-ant-synthetic999999 at D:\secret\path.txt`,
		ReproCommand: `go test ./verify -run TestVerify_EvidenceSanitizerAndReport`,
		Attribution: &evidence.AttributionRecord{
			Category:           evidence.AttrModelBehavior,
			Summary:            `diverged at /home/alice/repo with OPENAI_API_KEY=sk-openai-synthetic888`,
			SupportingEvidence: []string{`trace C:\Temp\trace.log`},
		},
	}

	san := evidence.SanitizeRecord(raw)

	if len(san.Events) != 3 {
		t.Fatalf("len(san.Events) = %d, want 3", len(san.Events))
	}
	if san.Events[0].Detail != "[private_reasoning_omitted]" {
		t.Errorf("thinking_delta detail = %q, want [private_reasoning_omitted]", san.Events[0].Detail)
	}
	if san.Events[1].Detail != "[private_reasoning_omitted]" {
		t.Errorf("model_reasoning detail = %q, want [private_reasoning_omitted]", san.Events[1].Detail)
	}

	blob, err := json.Marshal(san)
	if err != nil {
		t.Fatalf("marshal sanitized record: %v", err)
	}
	serialized := string(blob)

	forbidden := []string{
		`C:\Users\alice`,
		`Z:\workspace`,
		`D:\secret`,
		`C:\Temp\trace.log`,
		`/Users/alice`,
		`/home/dev`,
		`/home/alice`,
		`/tmp/test`,
		`/var/tmp/work`,
		`sk-proj-synth1234567890`,
		`doro-synth-secret-999`,
		`my-secret-token-abc`,
		`fake-secret-0001`,
		`sk-ant-synthetic999999`,
		`sk-openai-synthetic888`,
		`eyJsynthBearerToken987654`,
		`raw-synth-tok-4321`,
		`plain-nonprefix-key-7777`,
		`\\filesrv\share`,
		`/workspace/demo`,
		`PRIVATE CHAIN OF THOUGHT`,
		`PRIVATE REASONING BLOCK`,
	}
	for _, needle := range forbidden {
		if strings.Contains(serialized, needle) {
			t.Errorf("sanitized record leaked forbidden substring %q", needle)
		}
	}
	if !strings.Contains(san.ModelPromptBrief, "<ABS_PATH>") {
		t.Errorf("expected <ABS_PATH> placeholder in sanitized record, got %q", san.ModelPromptBrief)
	}
	if !strings.Contains(serialized, "[REDACTED_SECRET]") {
		t.Errorf("expected [REDACTED_SECRET] placeholder in sanitized record")
	}

	// 2. Verify BuildReport layer denominators and separated LiveMetrics rates.
	rec := evidence.NewRecorder("abc1234")
	rec.Record(evidence.Record{ID: "W01", Layer: evidence.LayerL0, Status: evidence.StatusPass})
	rec.Record(evidence.Record{ID: "W02", Layer: evidence.LayerL0, Status: evidence.StatusFail, Attribution: &evidence.AttributionRecord{Category: evidence.AttrDoroMechanism, Summary: "m"}})
	rec.Record(evidence.Record{ID: "P01", Layer: evidence.LayerL1, Status: evidence.StatusPass})
	rec.Record(evidence.Record{ID: "P02", Layer: evidence.LayerL1, Status: evidence.StatusSkip})
	rec.Record(evidence.Record{ID: "T04", Layer: evidence.LayerL3, Status: evidence.StatusUnverified, UnverifiedReason: "manual Windows Terminal IME"})

	// L2 runs: 3 evaluated (2 completed, 1 correct tool use) + 1 blocked => distinct rates 2/3 vs 1/3.
	rec.Record(evidence.Record{
		ID:             "L2-01",
		Layer:          evidence.LayerL2,
		RunIndex:       1,
		Status:         evidence.StatusPass,
		TaskCompleted:  evidence.BoolPtr(true),
		CorrectToolUse: evidence.BoolPtr(true),
	})
	rec.Record(evidence.Record{
		ID:             "L2-01",
		Layer:          evidence.LayerL2,
		RunIndex:       2,
		Status:         evidence.StatusFail,
		TaskCompleted:  evidence.BoolPtr(true),
		CorrectToolUse: evidence.BoolPtr(false),
		Attribution:    &evidence.AttributionRecord{Category: evidence.AttrModelBehavior, Summary: "answered without tool"},
	})
	rec.Record(evidence.Record{
		ID:             "L2-01",
		Layer:          evidence.LayerL2,
		RunIndex:       3,
		Status:         evidence.StatusFail,
		TaskCompleted:  evidence.BoolPtr(false),
		CorrectToolUse: evidence.BoolPtr(false),
		Attribution:    &evidence.AttributionRecord{Category: evidence.AttrBudget, Summary: "budget exhausted"},
	})
	rec.Record(evidence.Record{
		ID:               "L2-02",
		Layer:            evidence.LayerL2,
		RunIndex:         1,
		Status:           evidence.StatusBlocked,
		UnverifiedReason: "gateway unavailable",
		Attribution:      &evidence.AttributionRecord{Category: evidence.AttrEnvGateway, Summary: "gateway unreachable"},
	})

	rep := rec.BuildReport(evidence.DeferredSpecs())
	if rep.SchemaVersion != evidence.SchemaVersion {
		t.Errorf("SchemaVersion = %q, want %q", rep.SchemaVersion, evidence.SchemaVersion)
	}
	if rep.Canonical68 != 68 {
		t.Errorf("Canonical68 = %d, want 68", rep.Canonical68)
	}
	if rep.DeferredCount != len(evidence.DeferredSpecs()) {
		t.Errorf("DeferredCount = %d, want %d", rep.DeferredCount, len(evidence.DeferredSpecs()))
	}

	if got := rep.LayerStats[evidence.LayerL0]; got.Total != 2 || got.Pass != 1 || got.Fail != 1 {
		t.Errorf("L0 LayerSummary = %+v, want total=2 pass=1 fail=1", got)
	}
	if got := rep.LayerStats[evidence.LayerL1]; got.Total != 2 || got.Pass != 1 || got.Skip != 1 {
		t.Errorf("L1 LayerSummary = %+v, want total=2 pass=1 skip=1", got)
	}
	if got := rep.LayerStats[evidence.LayerL2]; got.Total != 4 || got.Pass != 1 || got.Fail != 2 || got.Blocked != 1 {
		t.Errorf("L2 LayerSummary = %+v, want total=4 pass=1 fail=2 blocked=1", got)
	}
	if got := rep.LayerStats[evidence.LayerL3]; got.Total != 1 || got.Unverified != 1 {
		t.Errorf("L3 LayerSummary = %+v, want total=1 unverified=1", got)
	}

	lm := rep.LiveMetrics
	if lm.TotalRuns != 4 || lm.EvaluatedRuns != 3 || lm.BlockedRuns != 1 || lm.CompletedRuns != 2 || lm.CorrectToolUseRuns != 1 {
		t.Errorf("LiveMetrics counts = %+v, want total=4 evaluated=3 blocked=1 completed=2 tool=1", lm)
	}
	if math.Abs(lm.CompletionRate-(2.0/3.0)) > 1e-9 {
		t.Errorf("CompletionRate = %v, want %v", lm.CompletionRate, 2.0/3.0)
	}
	if math.Abs(lm.CorrectToolUseRate-(1.0/3.0)) > 1e-9 {
		t.Errorf("CorrectToolUseRate = %v, want %v", lm.CorrectToolUseRate, 1.0/3.0)
	}
	if rep.Attribution[evidence.AttrModelBehavior] != 1 ||
		rep.Attribution[evidence.AttrBudget] != 1 ||
		rep.Attribution[evidence.AttrEnvGateway] != 1 ||
		rep.Attribution[evidence.AttrDoroMechanism] != 1 {
		t.Errorf("Attribution counts = %+v, unexpected distribution", rep.Attribution)
	}

	// Verify atomic file export produces valid JSON with no leftover .tmp.
	outFile := filepath.Join(t.TempDir(), "nested", "report.json")
	if err := evidence.WriteReportFile(outFile, rep); err != nil {
		t.Fatalf("WriteReportFile: %v", err)
	}
	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read written report: %v", err)
	}
	var decoded evidence.Report
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal written report: %v", err)
	}
	if len(decoded.Records) != len(rep.Records) {
		t.Errorf("decoded records len = %d, want %d", len(decoded.Records), len(rep.Records))
	}
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(outFile), ".doro-verify-*.tmp")); len(matches) != 0 {
		t.Errorf("expected temp files to be cleaned up, found %v", matches)
	}

	// 3. Verify BuildReportWithCatalog deduplicates multi-run canonical (ID, Layer),
	// separates non-canonical records, tracks CoveredCanonical/MissingCanonical,
	// distinguishes L2 SkippedRuns from BlockedRuns, and defaults missing Fail attribution to AttrUnknown.
	catRec := evidence.NewRecorder("abc1234")
	catRec.Record(evidence.Record{ID: "P01", Layer: evidence.LayerL1, RunIndex: 1, Status: evidence.StatusPass})
	catRec.Record(evidence.Record{ID: "P01", Layer: evidence.LayerL1, RunIndex: 2, Status: evidence.StatusFail})
	catRec.Record(evidence.Record{ID: "P01", Layer: evidence.LayerL1, RunIndex: 3, Status: evidence.StatusPass})
	catRec.Record(evidence.Record{ID: "EXTRA-01", Layer: evidence.LayerL3, Status: evidence.StatusPass})
	catRec.Record(evidence.Record{ID: "L2-01", Layer: evidence.LayerL2, RunIndex: 1, Status: evidence.StatusSkip})
	catRep := catRec.BuildReportWithCatalog(CanonicalCatalog68(), evidence.DeferredSpecs())
	if catRep.CoveredCanonical != 1 || len(catRep.MissingCanonical) != 67 {
		t.Errorf("CoveredCanonical=%d MissingCanonical=%d, want 1 and 67", catRep.CoveredCanonical, len(catRep.MissingCanonical))
	}
	if catRep.NonCanonicalCount != 1 {
		t.Errorf("NonCanonicalCount = %d, want 1", catRep.NonCanonicalCount)
	}
	if got := catRep.LayerStats[evidence.LayerL1]; got.Total != 1 || got.Fail != 1 || got.Pass != 0 {
		t.Errorf("deduplicated L1 LayerSummary = %+v, want total=1 fail=1 pass=0", got)
	}
	if catRep.LiveMetrics.BlockedRuns != 0 || catRep.LiveMetrics.SkippedRuns != 1 {
		t.Errorf("L2 skip metrics = %+v, want blocked=0 skipped=1", catRep.LiveMetrics)
	}
	if catRep.Attribution[evidence.AttrUnknown] != 1 {
		t.Errorf("unattributed Fail should default to AttrUnknown=1, got %+v", catRep.Attribution)
	}

	// 4. Verify HasFailedRecord distinguishes entry Pass vs Fail for shared (ID, Layer, RunIndex),
	// concrete attribution overrides AttrUnknown on tied Fail precedence, and disallowed layer
	// records do not mark CoveredCanonical.
	edgeRec := evidence.NewRecorder("abc1234")
	edgeRec.Record(evidence.Record{ID: "P02", Layer: evidence.LayerL1, RunIndex: 1, Status: evidence.StatusPass, Env: evidence.EnvSnapshot{Entry: "window"}})
	if edgeRec.HasFailedRecord("P02", evidence.LayerL1, 1, "cli-window") {
		t.Errorf("HasFailedRecord must be false when only another entry passed")
	}
	edgeRec.Record(evidence.Record{ID: "P02", Layer: evidence.LayerL1, RunIndex: 1, Status: evidence.StatusFail, Env: evidence.EnvSnapshot{Entry: "cli-window"}})
	if !edgeRec.HasFailedRecord("P02", evidence.LayerL1, 1, "cli-window") {
		t.Errorf("HasFailedRecord must be true after StatusFail for matching entry")
	}
	edgeRec.Record(evidence.Record{
		ID: "P02", Layer: evidence.LayerL1, RunIndex: 1, Status: evidence.StatusFail,
		Env:         evidence.EnvSnapshot{Entry: "cli-run"},
		Attribution: &evidence.AttributionRecord{Category: evidence.AttrDoroMechanism, Summary: "concrete defect"},
	})
	edgeRec.Record(evidence.Record{ID: "W01", Layer: evidence.LayerL3, Status: evidence.StatusPass}) // W01 only allows L0
	edgeRep := edgeRec.BuildReportWithCatalog(CanonicalCatalog68(), evidence.DeferredSpecs())
	if edgeRep.CoveredCanonical != 1 || edgeRep.NonCanonicalCount != 1 {
		t.Errorf("disallowed layer must not count as CoveredCanonical: covered=%d nonCanonical=%d", edgeRep.CoveredCanonical, edgeRep.NonCanonicalCount)
	}
	if edgeRep.Attribution[evidence.AttrDoroMechanism] != 1 || edgeRep.Attribution[evidence.AttrUnknown] != 0 {
		t.Errorf("concrete attribution should override AttrUnknown on tied Fail: %+v", edgeRep.Attribution)
	}
}
