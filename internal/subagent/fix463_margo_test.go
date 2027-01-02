package subagent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// TestFix463ConcurrentApprovalIDsNeverCollide verifies Finding #2:
// Two concurrent write subagents whose private child approval engines both
// emit local RequestID "act_1" MUST receive globally unique coordinator IDs,
// targeted approve MUST settle only the intended task, and RevokeAll MUST
// revoke every pending ticket.
func TestFix463ConcurrentApprovalIDsNeverCollide(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.txt")
	pathB := filepath.Join(dir, "b.txt")

	type seenPrompt struct {
		req TaskApprovalRequest
	}
	promptCh := make(chan seenPrompt, 4)

	policy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatalf("NewScopedWritePolicy: %v", err)
	}

	mgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-collide",
		ParentHostCaps:  hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WritePolicy:     policy,
		WorkDir:         dir,
		ApprovalBridge: ApprovalBridgeFunc(func(ctx context.Context, req TaskApprovalRequest) (approval.Reply, error) {
			promptCh <- seenPrompt{req: req}
			<-ctx.Done()
			return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, ctx.Err()
		}),
		ChildSessionFactory: func(_ context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			_ = reg.RegisterModule(mode.NativeModule{
				Name: "writer",
				Exports: map[string]any{
					"write": mode.NewFunc("writer.write", func(ctx context.Context, args []any) (any, error) {
						target, _ := args[0].(string)
						if err := params.Approval.Check(ctx, approval.Action{
							Kind:         approval.ActionFSWrite,
							Mutating:     true,
							Target:       filepath.Base(target),
							ResolvedPath: target,
						}, nil); err != nil {
							return nil, err
						}
						if err := os.WriteFile(target, []byte("ok:"+params.TaskID), 0o644); err != nil {
							return nil, err
						}
						return "written", nil
					}),
				},
			})
			s, err := mode.New(mode.Options{Modules: DenySubagentRegistry(reg)})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	snapA, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title:      "write-a",
		Mode:       CapabilityWrite,
		WritePaths: []string{pathA},
		Code:       `await require("writer").write(inputs.p)`,
		Inputs:     map[string]any{"p": pathA},
	})
	if err != nil {
		t.Fatalf("spawn A: %v", err)
	}
	snapB, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title:      "write-b",
		Mode:       CapabilityWrite,
		WritePaths: []string{pathB},
		Code:       `await require("writer").write(inputs.p)`,
		Inputs:     map[string]any{"p": pathB},
	})
	if err != nil {
		t.Fatalf("spawn B: %v", err)
	}

	var prompts []TaskApprovalRequest
	deadline := time.After(5 * time.Second)
	for len(prompts) < 2 {
		select {
		case p := <-promptCh:
			prompts = append(prompts, p.req)
		case <-deadline:
			t.Fatalf("timed out waiting for 2 concurrent prompts, got %d", len(prompts))
		}
	}

	if prompts[0].RequestID == prompts[1].RequestID {
		t.Fatalf("concurrent approval RequestIDs collided: both %q", prompts[0].RequestID)
	}
	pending := mgr.PendingApprovals()
	if len(pending) != 2 {
		t.Fatalf("expected 2 distinct pending approvals in coordinator, got %d: %+v", len(pending), pending)
	}

	// Approve ONLY snapB's ticket; snapA MUST stay pending and untouched!
	var reqA, reqB TaskApprovalRequest
	for _, p := range prompts {
		switch p.TaskID {
		case snapA.ID:
			reqA = p
		case snapB.ID:
			reqB = p
		}
	}
	if err := mgr.ApprovalCoordinator().Resolve(reqB.RequestID, approval.Reply{Decision: approval.AllowOnce, Reason: "allow-B"}, nil); err != nil {
		t.Fatalf("resolve B: %v", err)
	}
	resB, err := mgr.Wait(t.Context(), snapB.ID, 5*time.Second)
	if err != nil || !resB.OK {
		t.Fatalf("expected task B to succeed, got res=%+v err=%v", resB, err)
	}
	if _, err := os.Stat(pathA); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("approving task B must NOT have written task A's file! stat err=%v", err)
	}
	if rem := mgr.PendingApprovals(); len(rem) != 1 || rem[0].RequestID != reqA.RequestID {
		t.Fatalf("expected only task A pending, got %+v", rem)
	}

	// RevokeAll must revoke task A's pending ticket cleanly.
	if n := mgr.RevokePendingApprovals("takeover"); n != 1 {
		t.Fatalf("expected RevokePendingApprovals to revoke 1 remaining ticket, got %d", n)
	}
	resA, err := mgr.Wait(t.Context(), snapA.ID, 5*time.Second)
	if err != nil || resA.OK {
		t.Fatalf("expected task A to fail after revoke, got res=%+v err=%v", resA, err)
	}
}

// TestFix463ApprovedBaselineCatchesPostApprovalConcurrentWrite verifies Finding #4:
// A write landing between approval verification and BeginWrite MUST trigger *WriteConflictError.
func TestFix463ApprovedBaselineCatchesPostApprovalConcurrentWrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.txt")
	if err := os.WriteFile(target, []byte("v1"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	wg := approval.NewWriteGuard()
	policy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatalf("policy: %v", err)
	}

	var beginErr error
	mgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-race",
		ParentHostCaps:  hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WritePolicy:     policy,
		WriteGuard:      wg,
		WorkDir:         dir,
		ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, _ TaskApprovalRequest) (approval.Reply, error) {
			return approval.Reply{Decision: approval.AllowOnce, Reason: "ok"}, nil
		}),
		ChildSessionFactory: func(_ context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			_ = reg.RegisterModule(mode.NativeModule{
				Name: "racefs",
				Exports: map[string]any{
					"write": mode.NewFunc("racefs.write", func(ctx context.Context, _ []any) (any, error) {
						if err := params.Approval.Check(ctx, approval.Action{
							Kind:         approval.ActionFSWrite,
							Mutating:     true,
							Target:       "shared.txt",
							ResolvedPath: target,
						}, nil); err != nil {
							return nil, err
						}
						// Simulate parent committing v2 AFTER approval returned and BEFORE child BeginWrite!
						pLease, pErr := wg.BeginWrite("parent", target, "shared.txt", "")
						if pErr != nil {
							return nil, pErr
						}
						pLease.Commit("sha256:parent-v2", "modified")
						pLease.Release()

						_, beginErr = wg.BeginWrite(params.TaskID, target, "shared.txt", "")
						if beginErr != nil {
							return nil, beginErr
						}
						return "clobbered", nil
					}),
				},
			})
			s, err := mode.New(mode.Options{Modules: DenySubagentRegistry(reg)})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title:      "race-child",
		Mode:       CapabilityWrite,
		WritePaths: []string{target},
		Code:       `await require("racefs").write()`,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	res, err := mgr.Wait(t.Context(), snap.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if res.OK {
		t.Fatalf("expected child write to fail with write conflict, got %+v", res)
	}
	var conflictErr *approval.WriteConflictError
	if !errors.As(beginErr, &conflictErr) {
		t.Fatalf("expected *approval.WriteConflictError, got %v", beginErr)
	}
}

// TestFix463HelpAndResolveDiscoverSubagentWithSortedCatalog verifies Finding #6:
// Even when base registry contains modules sorting after "subagent" (e.g. "zlib"),
// require.resolve("subagent"), help("subagent"), and help.search("subagent") all succeed.
func TestFix463HelpAndResolveDiscoverSubagentWithSortedCatalog(t *testing.T) {
	base := mode.NewStaticRegistry(nil)
	_ = base.RegisterModule(mode.NativeModule{
		Name:        "zlib",
		Description: "compression stub",
		Exports:     map[string]any{"ok": true},
	})
	mgr := NewManager(ManagerConfig{ParentSessionID: "help-check"})
	t.Cleanup(func() { _ = mgr.Close() })

	overlay := NewRegistryOverlay(base, mgr)
	sess, err := mode.New(mode.Options{Modules: overlay})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	res, err := sess.Submit(t.Context(), mode.Request{
		Code: `({
			resolved: require.resolve("subagent"),
			helpByName: help("subagent"),
			helpByID: help(require.resolve("subagent")),
			search: JSON.stringify(help.search("subagent")),
		})`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("submit failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %#v", res.Value)
	}
	if m["resolved"] != "module:subagent:subagent" {
		t.Fatalf("require.resolve('subagent') = %#v, want module:subagent:subagent", m["resolved"])
	}
	helpByName, _ := m["helpByName"].(string)
	if !strings.Contains(helpByName, "spawn") {
		t.Fatalf("help('subagent') missing spawn:\n%s", helpByName)
	}
	helpByID, _ := m["helpByID"].(string)
	if !strings.Contains(helpByID, "subagent (module)") {
		t.Fatalf("help(require.resolve('subagent')) missing module summary:\n%s", helpByID)
	}
	searchText, _ := m["search"].(string)
	if !strings.Contains(searchText, "subagent") {
		t.Fatalf("help.search('subagent') missing subagent:\n%s", searchText)
	}
}

// TestFix463TranscriptRingMaxOneAndCancelNeverOverwritten verifies Findings #7 and #10.
func TestFix463TranscriptRingMaxOneAndCancelNeverOverwritten(t *testing.T) {
	mgr := NewManager(ManagerConfig{
		ParentSessionID: "ring-1",
		Budget:          Budget{MaxTranscriptItems: 1},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title: "ring-one",
		Code:  `console.log("a"); console.log("b"); 42`,
	})
	if err != nil {
		t.Fatalf("spawn with MaxTranscriptItems=1 failed: %v", err)
	}
	res, err := mgr.Wait(t.Context(), snap.ID, 5*time.Second)
	if err != nil || !res.OK {
		t.Fatalf("wait with MaxTranscriptItems=1 failed: res=%+v err=%v", res, err)
	}

	// Finding #10: finishTaskSuccess MUST NEVER overwrite StatusCanceled!
	task := &taskEntry{
		id:            "sub-cancel-race",
		status:        StatusCanceled,
		taskErr:       &TaskError{Code: CodeTaskCanceled, Message: "canceled by caller"},
		maxTranscript: 8,
		done:          make(chan struct{}),
	}
	mgr.finishTaskSuccess(task, true, "late-value", 10, false, 5)
	task.mu.RLock()
	st := task.status
	hasRes := task.hasResult
	task.mu.RUnlock()
	if st != StatusCanceled || hasRes {
		t.Fatalf("finishTaskSuccess overwrote terminal canceled status! status=%s hasResult=%v", st, hasRes)
	}
}

// TestFix463ParentApprovalModeAndMissingResolvedPathFailClosed verifies Findings #8 and #9.
func TestFix463ParentApprovalModeAndMissingResolvedPathFailClosed(t *testing.T) {
	dir := t.TempDir()
	policy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatalf("policy: %v", err)
	}

	// 1. ParentApprovalMode=ModeReadOnly MUST reject write subagents in Spawn.
	roMgr := NewManager(ManagerConfig{
		ParentSessionID:    "parent-ro",
		ParentHostCaps:     hostcap.HostCaps{FS: hostcap.FSReadWrite},
		ParentApprovalMode: approval.ModeReadOnly,
		WritePolicy:        policy,
		WorkDir:            dir,
	})
	t.Cleanup(func() { _ = roMgr.Close() })
	if _, err := roMgr.Spawn(t.Context(), SpawnRequest{
		Title:      "blocked-write",
		Mode:       CapabilityWrite,
		WritePaths: []string{filepath.Join(dir, "x.txt")},
		Code:       "1",
	}); !errors.Is(err, ErrEscalationDenied) {
		t.Fatalf("expected ErrEscalationDenied when parent approval mode is readonly, got %v", err)
	}

	// 2. ParentApprovalMode=ModeAll MUST require approval even for read-only subagents!
	var mu sync.Mutex
	var readApproved []approval.ActionKind
	allMgr := NewManager(ManagerConfig{
		ParentSessionID:    "parent-all",
		ParentHostCaps:     hostcap.HostCaps{FS: hostcap.FSReadWrite},
		ParentApprovalMode: approval.ModeAll,
		WritePolicy:        policy,
		WorkDir:            dir,
		ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, req TaskApprovalRequest) (approval.Reply, error) {
			mu.Lock()
			readApproved = append(readApproved, req.Action.Kind)
			mu.Unlock()
			return approval.Reply{Decision: approval.AllowOnce, Reason: "allow-read"}, nil
		}),
		ChildSessionFactory: func(_ context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			_ = reg.RegisterModule(mode.NativeModule{
				Name: "reader",
				Exports: map[string]any{
					"read": mode.NewFunc("reader.read", func(ctx context.Context, _ []any) (any, error) {
						if err := params.Approval.Check(ctx, approval.Action{
							Kind:     approval.ActionFSRead,
							Mutating: false,
							Target:   "secret.txt",
						}, nil); err != nil {
							return nil, err
						}
						return "ok", nil
					}),
				},
			})
			s, err := mode.New(mode.Options{Modules: DenySubagentRegistry(reg)})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = allMgr.Close() })

	snapR, err := allMgr.Spawn(t.Context(), SpawnRequest{
		Title: "ro-under-mode-all",
		Code:  `await require("reader").read()`,
	})
	if err != nil {
		t.Fatalf("spawn ro-under-mode-all: %v", err)
	}
	resR, err := allMgr.Wait(t.Context(), snapR.ID, 5*time.Second)
	if err != nil || !resR.OK {
		t.Fatalf("expected read-only subagent under ModeAll to succeed after approval, got %+v err=%v", resR, err)
	}
	mu.Lock()
	gotKinds := append([]approval.ActionKind(nil), readApproved...)
	mu.Unlock()
	if len(gotKinds) != 1 || gotKinds[0] != approval.ActionFSRead {
		t.Fatalf("expected read action to prompt under parent ModeAll, got %+v", gotKinds)
	}

	// 3. Finding #9: mutating approval without canonical ResolvedPath MUST fail closed.
	missingPathMgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-missing-resolved",
		ParentHostCaps:  hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WritePolicy:     policy,
		WorkDir:         dir,
		ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, _ TaskApprovalRequest) (approval.Reply, error) {
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
		ChildSessionFactory: func(_ context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			_ = reg.RegisterModule(mode.NativeModule{
				Name: "badwrite",
				Exports: map[string]any{
					"del": mode.NewFunc("badwrite.del", func(ctx context.Context, _ []any) (any, error) {
						return nil, params.Approval.Check(ctx, approval.Action{
							Kind:     approval.ActionFSDelete,
							Mutating: true,
							Target:   "ambiguous.txt",
							// ResolvedPath intentionally omitted!
						}, nil)
					}),
				},
			})
			s, err := mode.New(mode.Options{Modules: DenySubagentRegistry(reg)})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = missingPathMgr.Close() })

	snapM, err := missingPathMgr.Spawn(t.Context(), SpawnRequest{
		Title:      "missing-resolved",
		Mode:       CapabilityWrite,
		WritePaths: []string{filepath.Join(dir, "ambiguous.txt")},
		Code:       `await require("badwrite").del()`,
	})
	if err != nil {
		t.Fatalf("spawn missing-resolved: %v", err)
	}
	resM, err := missingPathMgr.Wait(t.Context(), snapM.ID, 5*time.Second)
	if err != nil || resM.OK {
		t.Fatalf("expected missing ResolvedPath mutating action to fail closed, got res=%+v err=%v", resM, err)
	}
	if resM.Error == nil || !strings.Contains(resM.Error.Message, "ResolvedPath") {
		t.Fatalf("expected ResolvedPath error message, got %+v", resM.Error)
	}
}

// TestFix463R2RenameScopeDynamicScrubberCancelUnblockArchiveValueAndIsolatedRO verifies R2 #3, #5, #6, #7, #8.
func TestFix463R2RenameScopeDynamicScrubberCancelUnblockArchiveValueAndIsolatedRO(t *testing.T) {
	dir := t.TempDir()

	// R2 #8: ReadOnlyWritePolicy MUST explicitly reject isolatedWorkspace: true.
	roMgr := NewManager(ManagerConfig{ParentSessionID: "ro-iso"})
	t.Cleanup(func() { _ = roMgr.Close() })
	if _, err := roMgr.Spawn(t.Context(), SpawnRequest{
		Title:             "iso-blocked",
		IsolatedWorkspace: true,
		Code:              "1+1",
	}); !errors.Is(err, ErrReadOnlyViolation) {
		t.Fatalf("expected ErrReadOnlyViolation for isolatedWorkspace under ReadOnlyWritePolicy, got %v", err)
	}

	// R2 #3: Dynamic ScrubberFunc catches runtime-registered secrets.
	liveScrubber := secrets.NewSecretScrubber()
	secMgr := NewManager(ManagerConfig{
		ParentSessionID: "live-sec",
		ScrubberFunc:    func() *secrets.SecretScrubber { return liveScrubber },
	})
	t.Cleanup(func() { _ = secMgr.Close() })
	liveScrubber.AddValue("super-secret-runtime-token-999")
	if _, err := secMgr.Spawn(t.Context(), SpawnRequest{
		Title: "leak-secret",
		Code:  `"super-secret-runtime-token-999"`,
	}); !errors.Is(err, ErrSecretRejected) {
		t.Fatalf("expected ErrSecretRejected from dynamic ScrubberFunc, got %v", err)
	}

	// R2 #5: Multi-path rename with out-of-scope source MUST be rejected by scope gate.
	allowedPath := filepath.Join(dir, "allowed.txt")
	outsidePath := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(outsidePath, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	renameMgr := NewManager(ManagerConfig{
		ParentSessionID: "rename-scope",
		ParentHostCaps:  hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WritePolicy:     policy,
		WorkDir:         dir,
		ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, _ TaskApprovalRequest) (approval.Reply, error) {
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
		ChildSessionFactory: func(_ context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			_ = reg.RegisterModule(mode.NativeModule{
				Name: "renamer",
				Exports: map[string]any{
					"mv": mode.NewFunc("renamer.mv", func(ctx context.Context, _ []any) (any, error) {
						return nil, params.Approval.Check(ctx, approval.Action{
							Kind:          approval.ActionFSWrite,
							Mutating:      true,
							Target:        "allowed.txt",
							ResolvedPath:  allowedPath,
							ResolvedPaths: []string{outsidePath, allowedPath},
						}, nil)
					}),
				},
			})
			s, err := mode.New(mode.Options{Modules: DenySubagentRegistry(reg)})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = renameMgr.Close() })
	rSnap, err := renameMgr.Spawn(t.Context(), SpawnRequest{
		Title:      "rename-escape",
		Mode:       CapabilityWrite,
		WritePaths: []string{allowedPath},
		Code:       `await require("renamer").mv()`,
	})
	if err != nil {
		t.Fatalf("spawn rename-escape: %v", err)
	}
	rRes, err := renameMgr.Wait(t.Context(), rSnap.ID, 5*time.Second)
	if err != nil || rRes.OK {
		t.Fatalf("expected out-of-scope rename source to fail, got res=%+v err=%v", rRes, err)
	}

	// R2 #6: ArchivedTaskRecord preserves structured result value (not truncated preview string).
	archMgr := NewManager(ManagerConfig{ParentSessionID: "arch-val"})
	t.Cleanup(func() { _ = archMgr.Close() })
	aSnap, err := archMgr.Spawn(t.Context(), SpawnRequest{
		Title: "structured-res",
		Code:  `({ count: 7, tag: "ok" })`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archMgr.Wait(t.Context(), aSnap.ID, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	exported := archMgr.ExportArchivedTasks()
	archMgr2 := NewManager(ManagerConfig{ParentSessionID: "arch-val-2"})
	t.Cleanup(func() { _ = archMgr2.Close() })
	archMgr2.LoadArchivedTasks(exported)
	arRes, err := archMgr2.Result(aSnap.ID)
	if err != nil || !arRes.HasResult {
		t.Fatalf("archived Result failed: res=%+v err=%v", arRes, err)
	}
	valMap, ok := arRes.Value.(map[string]any)
	if !ok || valMap["tag"] != "ok" {
		t.Fatalf("expected structured map result from archive, got %#v", arRes.Value)
	}

	// R2 #7: Cancel immediately unblocks Wait and frees concurrency slot even if child is slow to exit.
	stuckCh := make(chan struct{})
	t.Cleanup(func() { close(stuckCh) })
	concMgr := NewManager(ManagerConfig{
		ParentSessionID: "cancel-slot",
		Budget:          Budget{MaxConcurrent: 1},
		ChildSessionFactory: func(_ context.Context, _ ChildSessionParams) (*mode.Session, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			_ = reg.RegisterModule(mode.NativeModule{
				Name: "blocker",
				Exports: map[string]any{
					"hang": mode.NewFunc("blocker.hang", func(_ context.Context, _ []any) (any, error) {
						<-stuckCh
						return nil, nil
					}),
				},
			})
			s, err := mode.New(mode.Options{Modules: DenySubagentRegistry(reg)})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = concMgr.Close() })
	s1, err := concMgr.Spawn(t.Context(), SpawnRequest{Title: "hang", Code: `await require("blocker").hang()`})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, canceled, err := concMgr.Cancel(s1.ID, "cancel-now"); err != nil || !canceled {
		t.Fatalf("Cancel failed: canceled=%v err=%v", canceled, err)
	}
	wRes, err := concMgr.Wait(t.Context(), s1.ID, 500*time.Millisecond)
	if err != nil || wRes.Status != StatusCanceled {
		t.Fatalf("Wait did not immediately unblock after Cancel: res=%+v err=%v", wRes, err)
	}
	// Concurrency slot must be available immediately for a second task!
	if _, err := concMgr.Spawn(t.Context(), SpawnRequest{Title: "slot-freed", Code: "1+1"}); err != nil {
		t.Fatalf("expected concurrency slot to be freed immediately after Cancel, got %v", err)
	}

	// PR #464 #7: Directory FilePrecondition detects child file edits after approval!
	treeDir := filepath.Join(dir, "tree-precond")
	if err := os.MkdirAll(treeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	childFile := filepath.Join(treeDir, "child.txt")
	if err := os.WriteFile(childFile, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirPre, err := CaptureFilePrecondition(treeDir, []string{dir})
	if err != nil {
		t.Fatalf("CaptureFilePrecondition dir: %v", err)
	}
	if err := os.WriteFile(childFile, []byte("v2-edited-after-approval"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dirPre.Verify(treeDir, []string{dir}); err == nil {
		t.Fatal("expected directory FilePrecondition.Verify to fail after child file edit")
	}

	// PR #464 #14: Rejected isolatedWorkspace spawn MUST NOT leave .doro-subagent-work/<id> dir behind!
	isoRoot := filepath.Join(dir, "iso-reject-root")
	isoPolicy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
		IsolatedRoot:   isoRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	roParentMgr := NewManager(ManagerConfig{
		ParentSessionID:    "iso-ro-parent",
		ParentHostCaps:     hostcap.HostCaps{FS: hostcap.FSReadWrite},
		ParentApprovalMode: approval.ModeReadOnly,
		WritePolicy:        isoPolicy,
		WorkDir:            dir,
	})
	t.Cleanup(func() { _ = roParentMgr.Close() })
	if _, err := roParentMgr.Spawn(t.Context(), SpawnRequest{
		Title:             "rejected-iso",
		Mode:              CapabilityWrite,
		IsolatedWorkspace: true,
		Code:              "1",
	}); !errors.Is(err, ErrEscalationDenied) {
		t.Fatalf("expected ErrEscalationDenied, got %v", err)
	}
	if _, statErr := os.Stat(isoRoot); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("rejected isolatedWorkspace spawn should not have created %q (stat err=%v)", isoRoot, statErr)
	}
}
