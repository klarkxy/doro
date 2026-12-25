package host

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/klarkxy/doro/mode"
)

type snapshotPolicyCtxKey struct{}
type restoreConstMapCtxKey struct{}

func withSnapshotPolicy(ctx context.Context, policy SnapshotPolicy) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, snapshotPolicyCtxKey{}, policy)
}

func snapshotPolicyFromContext(ctx context.Context) SnapshotPolicy {
	if ctx == nil {
		return DefaultSnapshotPolicy()
	}
	if p, ok := ctx.Value(snapshotPolicyCtxKey{}).(SnapshotPolicy); ok {
		return p
	}
	return DefaultSnapshotPolicy()
}

func withRestoreConstMap(ctx context.Context, isConst map[string]bool) context.Context {
	if len(isConst) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, restoreConstMapCtxKey{}, isConst)
}

// RestoreConstMapFromContext returns a copy of the archive binding mutability
// map (binding name -> isConst) attached to ctx by host.Manager during restore,
// or nil if none was provided.
func RestoreConstMapFromContext(ctx context.Context) map[string]bool {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(restoreConstMapCtxKey{}).(map[string]bool)
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

const (
	// DefaultMaxVarSnapshotBytes is the default per-variable JSON snapshot limit (1 MiB).
	DefaultMaxVarSnapshotBytes = 1 << 20

	// DefaultMaxSessionSnapshotBytes is the default cumulative per-session JSON snapshot limit (8 MiB).
	DefaultMaxSessionSnapshotBytes = 8 << 20
)

// SnapshotPolicy bounds optional lightweight JSON value snapshots stored in cold archives.
type SnapshotPolicy struct {
	// MaxVarBytes caps the serialized JSON byte size of any single top-level binding.
	// Zero uses DefaultMaxVarSnapshotBytes (1 MiB); negative values are rejected.
	MaxVarBytes int

	// MaxSessionBytes caps total serialized JSON snapshot bytes stored for one session.
	// Zero uses DefaultMaxSessionSnapshotBytes (8 MiB); negative values are rejected.
	MaxSessionBytes int

	// DisableValueSnapshots keeps the top-level binding manifest while skipping value snapshots.
	DisableValueSnapshots bool
}

// DefaultSnapshotPolicy returns the recommended snapshot limits (1 MiB per var, 8 MiB per session).
func DefaultSnapshotPolicy() SnapshotPolicy {
	return SnapshotPolicy{
		MaxVarBytes:     DefaultMaxVarSnapshotBytes,
		MaxSessionBytes: DefaultMaxSessionSnapshotBytes,
	}
}

func (p SnapshotPolicy) validate() error {
	if p.MaxVarBytes < 0 {
		return fmt.Errorf("host: invalid MaxVarBytes %d: must be >= 0", p.MaxVarBytes)
	}
	if p.MaxSessionBytes < 0 {
		return fmt.Errorf("host: invalid MaxSessionBytes %d: must be >= 0", p.MaxSessionBytes)
	}
	return nil
}

func (p SnapshotPolicy) effective() (maxVar, maxSession int) {
	maxVar = p.MaxVarBytes
	if maxVar == 0 {
		maxVar = DefaultMaxVarSnapshotBytes
	}
	maxSession = p.MaxSessionBytes
	if maxSession == 0 {
		maxSession = DefaultMaxSessionSnapshotBytes
	}
	return maxVar, maxSession
}

// SlotEntry describes one top-level binding inspected from a physical VM prior to archiving.
type SlotEntry struct {
	Name          string          `json:"name"`
	IsConst       bool            `json:"is_const,omitempty"`
	Type          string          `json:"type"`
	Summary       string          `json:"summary,omitempty"`
	Serializable  bool            `json:"serializable,omitempty"`
	ValueJSON     json.RawMessage `json:"value_json,omitempty"`
	SizeBytes     int             `json:"size_bytes,omitempty"`
	DroppedReason string          `json:"dropped_reason,omitempty"`
}

// SlotInspector is an optional interface implemented by physical VMs (such as mode.Session
// once #76 lands) to expose top-level bindings before VM archival/closure.
type SlotInspector interface {
	InspectSlots(ctx context.Context) ([]SlotEntry, error)
}

// SkippedBinding explains why a binding was not restored by session.restore().
type SkippedBinding struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// RestoreReport summarizes the outcome of a best-effort session.restore(names?) call.
type RestoreReport struct {
	Restored []string         `json:"restored"`
	Skipped  []SkippedBinding `json:"skipped,omitempty"`
	Values   map[string]any   `json:"values,omitempty"`
}

// SlotRestorer is an optional interface implemented by physical VMs (such as mode.Session
// once #76 lands) to restore serialized JSON bindings directly into top-level VM slots.
type SlotRestorer interface {
	RestoreSlots(ctx context.Context, values map[string]json.RawMessage) (RestoreReport, error)
}

type vmUnwrapper interface {
	UnwrapVM() VM
}

func findSlotInspector(vm VM) (SlotInspector, bool) {
	for cur := vm; cur != nil; {
		if insp, ok := cur.(SlotInspector); ok {
			return insp, true
		}
		if sess, ok := cur.(*mode.Session); ok {
			return NewModeVM(sess), true
		}
		u, ok := cur.(vmUnwrapper)
		if !ok {
			return nil, false
		}
		next := u.UnwrapVM()
		if next == cur {
			return nil, false
		}
		cur = next
	}
	return nil, false
}

func findSlotRestorer(vm VM) (SlotRestorer, bool) {
	for cur := vm; cur != nil; {
		if rest, ok := cur.(SlotRestorer); ok {
			return rest, true
		}
		if sess, ok := cur.(*mode.Session); ok {
			return NewModeVM(sess), true
		}
		u, ok := cur.(vmUnwrapper)
		if !ok {
			return nil, false
		}
		next := u.UnwrapVM()
		if next == cur {
			return nil, false
		}
		cur = next
	}
	return nil, false
}

// InspectAndExtractArchive queries vm via SlotInspector (if implemented) and builds a
// deterministic binding manifest plus threshold-bounded JSON value snapshots.
func InspectAndExtractArchive(ctx context.Context, vm VM, policy SnapshotPolicy) ([]BindingSummary, map[string]json.RawMessage, error) {
	if vm == nil {
		return nil, nil, nil
	}
	insp, ok := findSlotInspector(vm)
	if !ok {
		return nil, nil, nil
	}
	entries, err := insp.InspectSlots(withSnapshotPolicy(ctx, policy))
	if err != nil {
		return nil, nil, err
	}
	bindings, snapshots := ExtractBindingsAndSnapshots(entries, policy)
	return bindings, snapshots, nil
}

// ExtractBindingsAndSnapshots converts inspected VM slots into a sorted BindingSummary
// manifest and bounded JSON value snapshots enforcing policy.MaxVarBytes and policy.MaxSessionBytes.
func ExtractBindingsAndSnapshots(entries []SlotEntry, policy SnapshotPolicy) ([]BindingSummary, map[string]json.RawMessage) {
	if len(entries) == 0 {
		return nil, nil
	}
	maxVar, maxSession := policy.effective()

	sorted := append([]SlotEntry(nil), entries...)
	slices.SortFunc(sorted, func(a, b SlotEntry) int {
		return cmp.Compare(a.Name, b.Name)
	})

	bindings := make([]BindingSummary, 0, len(sorted))
	var snapshots map[string]json.RawMessage
	totalBytes := 0

	for _, entry := range sorted {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			continue
		}
		sizeBytes := entry.SizeBytes
		if len(entry.ValueJSON) > 0 && sizeBytes <= 0 {
			sizeBytes = len(entry.ValueJSON)
		}

		bs := BindingSummary{
			Name:      name,
			IsConst:   entry.IsConst,
			Type:      entry.Type,
			SizeBytes: sizeBytes,
			Summary:   entry.Summary,
		}

		if policy.DisableValueSnapshots {
			bs.Restorable = false
			if entry.DroppedReason != "" {
				bs.DroppedReason = entry.DroppedReason
			} else {
				bs.DroppedReason = "value snapshots disabled"
			}
			bindings = append(bindings, bs)
			continue
		}

		if !entry.Serializable {
			bs.Restorable = false
			if entry.DroppedReason != "" {
				bs.DroppedReason = entry.DroppedReason
			} else {
				bs.DroppedReason = "non-serializable value"
			}
			bindings = append(bindings, bs)
			continue
		}

		raw := entry.ValueJSON
		var compacted bytes.Buffer
		if len(raw) == 0 || json.Compact(&compacted, raw) != nil {
			bs.Restorable = false
			bs.DroppedReason = "invalid JSON snapshot"
			bindings = append(bindings, bs)
			continue
		}
		compactBytes := compacted.Bytes()

		bs.SizeBytes = len(compactBytes)
		if len(compactBytes) > maxVar {
			bs.Restorable = false
			bs.DroppedReason = fmt.Sprintf("exceeds per-variable snapshot limit (%d bytes > %d bytes)", len(compactBytes), maxVar)
			bindings = append(bindings, bs)
			continue
		}
		if totalBytes+len(compactBytes) > maxSession {
			bs.Restorable = false
			bs.DroppedReason = fmt.Sprintf("exceeds per-session snapshot limit (%d bytes)", maxSession)
			bindings = append(bindings, bs)
			continue
		}

		bs.Restorable = true
		totalBytes += len(compactBytes)
		if snapshots == nil {
			snapshots = make(map[string]json.RawMessage)
		}
		cp := make(json.RawMessage, len(compactBytes))
		copy(cp, compactBytes)
		snapshots[name] = cp
		bindings = append(bindings, bs)
	}

	return bindings, snapshots
}
