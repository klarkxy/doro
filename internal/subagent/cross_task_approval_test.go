package subagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func buildScopedChildFactory(workDir string, wg *approval.WriteGuard) ChildSessionFactory {
	return func(ctx context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
		effDir := workDir
		confine := true
		if params.IsolatedWorkspaceDir != "" {
			effDir = params.IsolatedWorkspaceDir
		}
		buildRes, err := hostcap.Build(ctx, params.HostCaps, hostcap.ApplyOptions{
			TrustMode:      !params.ReadOnly && params.HostCaps.HasFSWrite(),
			WorkDir:        effDir,
			WorkDirs:       []string{effDir},
			ConfineWorkDir: confine,
			Approval:       params.Approval,
			InitialEnv:     params.Env,
		}, nil)
		if err != nil {
			return nil, nil, err
		}
		reg := DenySubagentRegistry(buildRes.Registry)
		sess, err := mode.New(mode.Options{
			Modules:        reg,
			MaxResultBytes: params.MaxResultBytes,
			MaxLogBytes:    params.MaxLogBytes,
			WithHostContext: func(hCtx context.Context) context.Context {
				if params.Approval != nil {
					hCtx = approval.WithEngine(hCtx, params.Approval)
				}
				if wg != nil {
					hCtx = approval.WithWriteGuard(hCtx, wg, params.TaskID)
				}
				return hCtx
			},
		})
		if err != nil {
			_ = buildRes.Close()
			return nil, nil, err
		}
		return sess, buildRes.Close, nil
	}
}

func TestParentAwaitSubagentApprovalApproveDenyCancelNoDeadlock(t *testing.T) {
	dir := t.TempDir()
	targetFile := filepath.Join(dir, "out.txt")
	if err := os.WriteFile(targetFile, []byte("initial"), 0o644); err != nil {
		t.Fatal(err)
	}

	policy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatalf("NewScopedWritePolicy: %v", err)
	}

	type promptEvent struct {
		req   TaskApprovalRequest
		reply chan approval.Reply
	}
	promptCh := make(chan promptEvent, 4)

	wg := approval.NewWriteGuard()
	mgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-await-1",
		Dispatcher:      "doro",
		ParentHostCaps:  hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDir:         dir,
		WritePolicy:     policy,
		WriteGuard:      wg,
		Budget:          Budget{MaxConcurrent: 4, MaxDuration: 15 * time.Second},
		Getenv:          func(string) string { return "" },
		ApprovalBridge: ApprovalBridgeFunc(func(ctx context.Context, req TaskApprovalRequest) (approval.Reply, error) {
			repCh := make(chan approval.Reply, 1)
			select {
			case promptCh <- promptEvent{req: req, reply: repCh}:
			case <-ctx.Done():
				return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, ctx.Err()
			}
			select {
			case rep := <-repCh:
				return rep, nil
			case <-ctx.Done():
				return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, ctx.Err()
			}
		}),
		ChildSessionFactory: buildScopedChildFactory(dir, wg),
	})
	t.Cleanup(func() { _ = mgr.Close() })

	parentSess := newParentSessionWithSubagent(t, mgr, nil)

	// Case 1: Parent blocked in `await subagent.wait(id)` while child requests write approval -> APPROVE succeeds!
	done1 := make(chan mode.Result, 1)
	go func() {
		res, _ := parentSess.Submit(t.Context(), mode.Request{Code: `
			const sa = require("subagent");
			const t = sa.spawn({
				title: "write-approved",
				mode: "write",
				writePaths: ["out.txt"],
				code: 'const fsp = require("node:fs/promises"); await fsp.writeFile("out.txt", "approved-content"); "ok-written"'
			});
			await sa.wait(t.id);
		`})
		done1 <- res
	}()

	select {
	case ev := <-promptCh:
		if ev.req.Dispatcher != "doro" || ev.req.TaskID == "" || ev.req.TaskTitle != "write-approved" {
			t.Fatalf("approval request missing dispatcher/task metadata: %+v", ev.req)
		}
		if ev.req.TargetPath == "" || ev.req.ImpactScope == "" || ev.req.ArgsHash == "" || ev.req.Precondition == "" {
			t.Fatalf("approval request missing target/scope/binding metadata: %+v", ev.req)
		}
		ev.reply <- approval.Reply{Decision: approval.AllowOnce, Reason: "user approved"}
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: host never received child approval request while parent awaited subagent.wait()")
	}

	res1 := <-done1
	m1, _ := res1.Value.(map[string]any)
	if res1.Status != mode.StatusCompleted || m1["ok"] != true || m1["value"] != "ok-written" {
		t.Fatalf("approved cross-task write failed: status=%s val=%#v err=%v", res1.Status, res1.Value, res1.Error)
	}
	disk1, _ := os.ReadFile(targetFile)
	if string(disk1) != "approved-content" {
		t.Fatalf("expected disk content 'approved-content', got %q", string(disk1))
	}

	// Case 2: Parent awaiting child approval -> DENY cleanly rejects write with zero disk mutation!
	done2 := make(chan mode.Result, 1)
	go func() {
		res, _ := parentSess.Submit(t.Context(), mode.Request{Code: `
			const sa = require("subagent");
			const t = sa.spawn({
				title: "write-denied",
				mode: "write",
				writePaths: ["out.txt"],
				code: 'const fsp = require("node:fs/promises"); await fsp.writeFile("out.txt", "must-not-write"); "bad"'
			});
			await sa.wait(t.id);
		`})
		done2 <- res
	}()

	select {
	case ev := <-promptCh:
		ev.reply <- approval.Reply{Decision: approval.DenyOnce, Reason: "denied by user"}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for case 2 approval prompt")
	}

	res2 := <-done2
	m2, _ := res2.Value.(map[string]any)
	if res2.Status != mode.StatusCompleted || m2["ok"] != false {
		t.Fatalf("denied write should fail cleanly: %#v", m2)
	}
	disk2, _ := os.ReadFile(targetFile)
	if string(disk2) != "approved-content" {
		t.Fatalf("denied write modified disk! got %q", string(disk2))
	}

	// Case 3: Parent awaiting child approval -> CANCEL child task unblocks cleanly with zero disk mutation!
	done3 := make(chan mode.Result, 1)
	go func() {
		res, _ := parentSess.Submit(t.Context(), mode.Request{Code: `
			const sa = require("subagent");
			const t = sa.spawn({
				title: "write-canceled",
				mode: "write",
				writePaths: ["out.txt"],
				code: 'const fsp = require("node:fs/promises"); await fsp.writeFile("out.txt", "never-canceled"); "bad"'
			});
			await sa.wait(t.id);
		`})
		done3 <- res
	}()

	select {
	case ev := <-promptCh:
		_, cur, canceled, cErr := mgr.Cancel(ev.req.TaskID, "canceled while awaiting approval")
		if cErr != nil || !canceled || cur != StatusCanceled {
			t.Fatalf("Cancel failed: cur=%s canceled=%v err=%v", cur, canceled, cErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for case 3 approval prompt")
	}

	res3 := <-done3
	m3, _ := res3.Value.(map[string]any)
	if res3.Status != mode.StatusCompleted || m3["status"] != "canceled" {
		t.Fatalf("canceled task should settle as canceled: %#v", m3)
	}
	disk3, _ := os.ReadFile(targetFile)
	if string(disk3) != "approved-content" {
		t.Fatalf("canceled write modified disk! got %q", string(disk3))
	}
}

func TestStaleApprovalRejectionFileDriftVMGenAndDuplicateReply(t *testing.T) {
	dir := t.TempDir()
	targetFile := filepath.Join(dir, "config.txt")
	if err := os.WriteFile(targetFile, []byte("v1-original"), 0o644); err != nil {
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

	var vmGen atomic.Int32
	vmGen.Store(1)

	// Sub-test 1: File content changed on disk while approval was pending -> REJECT stale approval!
	t.Run("file_modified_while_pending", func(t *testing.T) {
		wg := approval.NewWriteGuard()
		mgr := NewManager(ManagerConfig{
			ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
			WorkDir:        dir,
			WritePolicy:    policy,
			WriteGuard:     wg,
			VMGeneration:   func() int { return int(vmGen.Load()) },
			Getenv:         func(string) string { return "" },
			ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, req TaskApprovalRequest) (approval.Reply, error) {
				// Simulate external/parent edit occurring BEFORE user clicks Allow!
				time.Sleep(15 * time.Millisecond)
				if err := os.WriteFile(targetFile, []byte("v2-modified-externally"), 0o644); err != nil {
					t.Errorf("external write: %v", err)
				}
				return approval.Reply{Decision: approval.AllowOnce, Reason: "stale user click"}, nil
			}),
			ChildSessionFactory: buildScopedChildFactory(dir, wg),
		})
		t.Cleanup(func() { _ = mgr.Close() })

		snap, err := mgr.Spawn(t.Context(), SpawnRequest{
			Title:      "stale-file-write",
			Mode:       CapabilityWrite,
			WritePaths: []string{"config.txt"},
			Code:       `const fsp = require("node:fs/promises"); await fsp.writeFile("config.txt", "clobber-attempt"); "clobbered"`,
		})
		if err != nil {
			t.Fatalf("spawn: %v", err)
		}
		res, err := mgr.Wait(t.Context(), snap.ID, 5*time.Second)
		if err != nil {
			t.Fatalf("wait: %v", err)
		}
		if res.OK {
			t.Fatalf("stale approval MUST be rejected when file changed on disk! res=%+v", res)
		}
		got, _ := os.ReadFile(targetFile)
		if string(got) != "v2-modified-externally" {
			t.Fatalf("stale approval clobbered file! got=%q", string(got))
		}
	})

	// Sub-test 2: VM generation changed while approval was pending -> REJECT stale approval!
	t.Run("vm_generation_changed_while_pending", func(t *testing.T) {
		if err := os.WriteFile(targetFile, []byte("v2-stable"), 0o644); err != nil {
			t.Fatal(err)
		}
		vmGen.Store(2)
		wg := approval.NewWriteGuard()
		mgr := NewManager(ManagerConfig{
			ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
			WorkDir:        dir,
			WritePolicy:    policy,
			WriteGuard:     wg,
			VMGeneration:   func() int { return int(vmGen.Load()) },
			Getenv:         func(string) string { return "" },
			ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, _ TaskApprovalRequest) (approval.Reply, error) {
				vmGen.Store(3) // Parent VM reset while approval was pending!
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}),
			ChildSessionFactory: buildScopedChildFactory(dir, wg),
		})
		t.Cleanup(func() { _ = mgr.Close() })

		snap, err := mgr.Spawn(t.Context(), SpawnRequest{
			Title:      "vm-gen-drift",
			Mode:       CapabilityWrite,
			WritePaths: []string{"config.txt"},
			Code:       `const fsp = require("node:fs/promises"); await fsp.writeFile("config.txt", "stale-gen-write"); "bad"`,
		})
		if err != nil {
			t.Fatalf("spawn: %v", err)
		}
		res, err := mgr.Wait(t.Context(), snap.ID, 5*time.Second)
		if err != nil {
			t.Fatalf("wait: %v", err)
		}
		if res.OK {
			t.Fatalf("approval across VM generation change MUST be rejected! res=%+v", res)
		}
		got, _ := os.ReadFile(targetFile)
		if string(got) != "v2-stable" {
			t.Fatalf("stale VM-gen approval modified disk! got=%q", string(got))
		}
	})

	// Sub-test 3: Coordinator strict binding mismatch & duplicate reply rejection!
	t.Run("binding_mismatch_and_duplicate_reply", func(t *testing.T) {
		coord := NewApprovalCoordinator(nil)
		binding := ApprovalBinding{
			TaskID:             "sub-9",
			RequestID:          "req-9",
			VMGeneration:       2,
			ActionKind:         approval.ActionFSWrite,
			TargetPath:         "a.txt",
			ResolvedPath:       filepath.Join(dir, "a.txt"),
			ArgsHash:           "sha256:abc",
			PreconditionDigest: "missing scope=1234",
		}
		ticket := coord.Open(TaskApprovalRequest{
			RequestID:  "req-9",
			TaskID:     "sub-9",
			TargetPath: "a.txt",
		}, binding)

		// Wrong ArgsHash -> rejected as stale!
		wrong := binding
		wrong.ArgsHash = "sha256:tampered"
		if err := coord.Resolve("req-9", approval.Reply{Decision: approval.AllowOnce}, &wrong); !errors.Is(err, ErrStaleApproval) {
			t.Fatalf("expected ErrStaleApproval for tampered ArgsHash, got %v", err)
		}
		if ticket.State() != ApprovalRejectedStale {
			t.Fatalf("expected ApprovalRejectedStale, got %s", ticket.State())
		}

		// Duplicate reply after settlement -> rejected with ErrDuplicateReply!
		if err := coord.Resolve("req-9", approval.Reply{Decision: approval.AllowOnce}, &binding); !errors.Is(err, approval.ErrDuplicateReply) {
			t.Fatalf("expected ErrDuplicateReply on second resolve, got %v", err)
		}
	})
}

func TestFailClosedNoApprovalChannelAndNoPrivilegeEscalation(t *testing.T) {
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	allowedFile := filepath.Join(dir, "allowed.txt")
	otherFile := filepath.Join(dir, "other.txt")
	if err := os.WriteFile(allowedFile, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherFile, []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Fail closed when ApprovalBridge is nil (NEVER auto-approves!).
	policy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	wg := approval.NewWriteGuard()
	mgrNoBridge := NewManager(ManagerConfig{
		ParentHostCaps:      hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDir:             dir,
		WritePolicy:         policy,
		WriteGuard:          wg,
		ApprovalBridge:      nil, // No channel!
		Getenv:              func(string) string { return "" },
		ChildSessionFactory: buildScopedChildFactory(dir, wg),
	})
	t.Cleanup(func() { _ = mgrNoBridge.Close() })

	snap, err := mgrNoBridge.Spawn(t.Context(), SpawnRequest{
		Title:      "no-channel-write",
		Mode:       CapabilityWrite,
		WritePaths: []string{"allowed.txt"},
		Code:       `const fsp = require("node:fs/promises"); await fsp.writeFile("allowed.txt", "auto-approved-bad"); "bad"`,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	res, err := mgrNoBridge.Wait(t.Context(), snap.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if res.OK {
		t.Fatalf("write with nil ApprovalBridge MUST fail closed, got %+v", res)
	}
	if raw, _ := os.ReadFile(allowedFile); string(raw) != "a" {
		t.Fatalf("nil ApprovalBridge allowed file mutation! got=%q", string(raw))
	}

	// 2. No privilege escalation: parent only has FSRead -> child cannot request mode: "write"!
	roPolicy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.ReadOnly(),
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgrROParent := NewManager(ManagerConfig{
		ParentHostCaps: hostcap.ReadOnly(),
		WorkDir:        dir,
		WritePolicy:    roPolicy,
		Getenv:         func(string) string { return "" },
	})
	t.Cleanup(func() { _ = mgrROParent.Close() })
	if _, err := mgrROParent.Spawn(t.Context(), SpawnRequest{
		Mode:       CapabilityWrite,
		WritePaths: []string{"allowed.txt"},
		Code:       "1",
	}); !errors.Is(err, ErrEscalationDenied) {
		t.Fatalf("expected ErrEscalationDenied when parent is read-only, got %v", err)
	}

	// 3. Out-of-scope write rejected BEFORE even prompting!
	var prompted atomic.Int32
	mgrScoped := NewManager(ManagerConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDir:        dir,
		WritePolicy:    policy,
		WriteGuard:     wg,
		Getenv:         func(string) string { return "" },
		ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, _ TaskApprovalRequest) (approval.Reply, error) {
			prompted.Add(1)
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
		ChildSessionFactory: buildScopedChildFactory(dir, wg),
	})
	t.Cleanup(func() { _ = mgrScoped.Close() })

	// Task is ONLY allowed to write allowed.txt, tries to write other.txt!
	snapEsc, err := mgrScoped.Spawn(t.Context(), SpawnRequest{
		Title:      "scope-escape",
		Mode:       CapabilityWrite,
		WritePaths: []string{"allowed.txt"},
		Code:       `const fsp = require("node:fs/promises"); await fsp.writeFile("other.txt", "escaped!"); "bad"`,
	})
	if err != nil {
		t.Fatalf("spawn scope-escape: %v", err)
	}
	resEsc, err := mgrScoped.Wait(t.Context(), snapEsc.ID, 5*time.Second)
	if err != nil || resEsc.OK {
		t.Fatalf("out-of-scope write MUST fail: res=%+v err=%v", resEsc, err)
	}
	if prompted.Load() != 0 {
		t.Fatalf("out-of-scope write should be rejected BEFORE prompting host! prompts=%d", prompted.Load())
	}
	if raw, _ := os.ReadFile(otherFile); string(raw) != "b" {
		t.Fatalf("out-of-scope write modified other.txt! got=%q", string(raw))
	}

	// 4. IsolatedWorkspace confines writes strictly inside per-task isolated directory!
	snapIso, err := mgrScoped.Spawn(t.Context(), SpawnRequest{
		Title:             "isolated-ws-write",
		Mode:              CapabilityWrite,
		IsolatedWorkspace: true,
		Code:              `const fsp = require("node:fs/promises"); await fsp.writeFile("iso.txt", "inside-isolated"); await fsp.readFile("iso.txt", "utf8")`,
	})
	if err != nil {
		t.Fatalf("spawn isolated workspace: %v", err)
	}
	resIso, err := mgrScoped.Wait(t.Context(), snapIso.ID, 5*time.Second)
	if err != nil || !resIso.OK || resIso.Value != "inside-isolated" {
		t.Fatalf("isolated workspace write failed: res=%+v taskErr=%+v err=%v", resIso, resIso.Error, err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "iso.txt")); statErr == nil {
		t.Fatalf("isolated workspace wrote into parent root dir instead of isolated subdir!")
	}
}

func TestConcurrentSubagentsSameFileWriteConflict(t *testing.T) {
	dir := t.TempDir()
	shared := filepath.Join(dir, "shared.txt")
	if err := os.WriteFile(shared, []byte("v0"), 0o644); err != nil {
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

	// Hold both approval requests until BOTH have captured the same v0 precondition,
	// then approve sub-1 first, let sub-1 commit v1, then approve sub-2 -> sub-2 MUST
	// be rejected as stale/conflict and NEVER silently clobber sub-1's write!
	var mu sync.Mutex
	var reqs []struct {
		req TaskApprovalRequest
		ch  chan approval.Reply
	}
	bothArrived := make(chan struct{})

	wg := approval.NewWriteGuard()
	mgr := NewManager(ManagerConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDir:        dir,
		WritePolicy:    policy,
		WriteGuard:     wg,
		Budget:         Budget{MaxConcurrent: 4, MaxDuration: 15 * time.Second},
		Getenv:         func(string) string { return "" },
		ApprovalBridge: ApprovalBridgeFunc(func(ctx context.Context, req TaskApprovalRequest) (approval.Reply, error) {
			ch := make(chan approval.Reply, 1)
			mu.Lock()
			reqs = append(reqs, struct {
				req TaskApprovalRequest
				ch  chan approval.Reply
			}{req: req, ch: ch})
			if len(reqs) == 2 {
				close(bothArrived)
			}
			mu.Unlock()
			select {
			case rep := <-ch:
				return rep, nil
			case <-ctx.Done():
				return approval.Reply{Decision: approval.DenyOnce}, ctx.Err()
			}
		}),
		ChildSessionFactory: buildScopedChildFactory(dir, wg),
	})
	t.Cleanup(func() { _ = mgr.Close() })

	t1, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title:      "writer-1",
		Mode:       CapabilityWrite,
		WritePaths: []string{"shared.txt"},
		Code:       `const fsp = require("node:fs/promises"); await fsp.readFile("shared.txt", "utf8"); await fsp.writeFile("shared.txt", "from-writer-1"); "w1"`,
	})
	if err != nil {
		t.Fatalf("spawn t1: %v", err)
	}
	t2, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title:      "writer-2",
		Mode:       CapabilityWrite,
		WritePaths: []string{"shared.txt"},
		Code:       `const fsp = require("node:fs/promises"); await fsp.readFile("shared.txt", "utf8"); await fsp.writeFile("shared.txt", "from-writer-2"); "w2"`,
	})
	if err != nil {
		t.Fatalf("spawn t2: %v", err)
	}

	select {
	case <-bothArrived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for both concurrent subagent write approvals")
	}

	mu.Lock()
	first, second := reqs[0], reqs[1]
	mu.Unlock()

	// Approve first writer and wait for it to finish cleanly.
	first.ch <- approval.Reply{Decision: approval.AllowOnce}
	resFirst, err := mgr.Wait(t.Context(), first.req.TaskID, 5*time.Second)
	if err != nil || !resFirst.OK {
		t.Fatalf("first writer should succeed: res=%+v err=%v", resFirst, err)
	}

	// Now approve second writer -> MUST be rejected (stale/conflict), NEVER clobbering first writer!
	second.ch <- approval.Reply{Decision: approval.AllowOnce}
	resSecond, err := mgr.Wait(t.Context(), second.req.TaskID, 5*time.Second)
	if err != nil {
		t.Fatalf("wait second writer: %v", err)
	}
	if resSecond.OK {
		t.Fatalf("second concurrent writer MUST fail with conflict/stale error, got %+v", resSecond)
	}
	if t1.ID == t2.ID {
		t.Fatalf("expected distinct task IDs for concurrent writers, got %q", t1.ID)
	}

	finalDisk, _ := os.ReadFile(shared)
	want := "from-writer-1"
	if first.req.TaskTitle == "writer-2" {
		want = "from-writer-2"
	}
	if string(finalDisk) != want {
		t.Fatalf("concurrent write clobbered winner! got=%q want=%q", string(finalDisk), want)
	}
}

func TestRevokeVsApproveRaceAtomicExactlyOnce(t *testing.T) {
	// Hammer concurrent Revoke vs Approve across 100 rounds to verify the atomic
	// state machine NEVER mis-approves and NEVER executes twice.
	for i := 0; i < 100; i++ {
		coord := NewApprovalCoordinator(nil)
		reqID := fmt.Sprintf("race-req-%d", i)
		binding := ApprovalBinding{
			TaskID:             "sub-race",
			RequestID:          reqID,
			VMGeneration:       1,
			ActionKind:         approval.ActionFSWrite,
			TargetPath:         "x.txt",
			ArgsHash:           "sha256:fixed",
			PreconditionDigest: "missing scope=abcd",
		}
		ticket := coord.Open(TaskApprovalRequest{
			RequestID:  reqID,
			TaskID:     "sub-race",
			TargetPath: "x.txt",
		}, binding)

		start := make(chan struct{})
		var approved atomic.Int32
		var revoked atomic.Int32
		var wg sync.WaitGroup
		wg.Add(3)

		// Goroutine 1: Approve
		go func() {
			defer wg.Done()
			<-start
			if st, err := ticket.Resolve(approval.Reply{Decision: approval.AllowOnce}, &binding); err == nil && st == ApprovalApproved {
				approved.Add(1)
			}
		}()
		// Goroutine 2: Duplicate Approve
		go func() {
			defer wg.Done()
			<-start
			if st, err := ticket.Resolve(approval.Reply{Decision: approval.AllowOnce}, &binding); err == nil && st == ApprovalApproved {
				approved.Add(1)
			}
		}()
		// Goroutine 3: Concurrent Revoke
		go func() {
			defer wg.Done()
			<-start
			if ticket.Revoke("human takeover") {
				revoked.Add(1)
			}
		}()

		close(start)
		wg.Wait()

		totalWinners := approved.Load() + revoked.Load()
		if totalWinners != 1 {
			t.Fatalf("round %d: expected exactly 1 atomic state transition winner, got approved=%d revoked=%d state=%s",
				i, approved.Load(), revoked.Load(), ticket.State())
		}
		if revoked.Load() == 1 && ticket.State() != ApprovalRevoked {
			t.Fatalf("round %d: revoke won but state=%s", i, ticket.State())
		}
		if approved.Load() == 1 && ticket.State() != ApprovalApproved {
			t.Fatalf("round %d: approve won but state=%s", i, ticket.State())
		}
		// Any subsequent late Resolve after settlement MUST fail.
		if _, err := ticket.Resolve(approval.Reply{Decision: approval.AllowOnce}, &binding); err == nil {
			t.Fatalf("round %d: late Resolve unexpectedly succeeded after terminal state %s", i, ticket.State())
		}
	}
}

func TestLateToolCallAfterCancelRejectedCleanly(t *testing.T) {
	dir := t.TempDir()
	policy, err := NewScopedWritePolicy(ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var capturedEngine atomic.Pointer[approval.Engine]
	ready := make(chan struct{})
	mgr := NewManager(ManagerConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDir:        dir,
		WritePolicy:    policy,
		Getenv:         func(string) string { return "" },
		ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, _ TaskApprovalRequest) (approval.Reply, error) {
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
		ChildSessionFactory: func(_ context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
			capturedEngine.Store(params.Approval)
			close(ready)
			s, err := mode.New(mode.Options{MaxResultBytes: params.MaxResultBytes})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title:      "cancel-me",
		Mode:       CapabilityWrite,
		WritePaths: []string{"late.txt"},
		Code:       `await new Promise(r => setTimeout(r, 5000)); "never"`,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	<-ready

	_, _, canceled, err := mgr.Cancel(snap.ID, "takeover cancel")
	if err != nil || !canceled {
		t.Fatalf("cancel failed: canceled=%v err=%v", canceled, err)
	}
	_, _ = mgr.Wait(t.Context(), snap.ID, 5*time.Second)

	// Simulate a late tool call arriving on the canceled task's approval engine with a fresh context!
	eng := capturedEngine.Load()
	if eng == nil {
		t.Fatal("missing captured child approval engine")
	}
	lateErr := eng.Check(context.Background(), approval.Action{
		Kind:         approval.ActionFSWrite,
		Mutating:     true,
		Target:       "late.txt",
		ResolvedPath: filepath.Join(dir, "late.txt"),
	}, nil)
	if lateErr == nil || !strings.Contains(lateErr.Error(), "revoked") && !errors.Is(lateErr, ErrApprovalRevoked) {
		t.Fatalf("expected late tool call after cancel to be rejected cleanly, got %v", lateErr)
	}
}
