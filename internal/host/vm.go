package host

import (
	"context"

	"github.com/klarkxy/doro/mode"
)

// VM abstracts a single physical JavaScript runtime instance (L5).
// *mode.Session satisfies VM directly so Manager stays decoupled from mode/ internals.
type VM interface {
	ID() string
	Submit(ctx context.Context, req mode.Request) (mode.Result, error)
	Close() error
	Closed() bool
}

// VMSpec passes logical Session identity and environment to VMFactory when
// creating a physical VM.
type VMSpec struct {
	SessionID    string
	Key          SessionKey
	VMGeneration int
	Ephemeral    bool
	CWD          string
	Env          map[string]string
}

// VMFactory constructs a fresh physical VM for a logical session or ephemeral run.
type VMFactory func(ctx context.Context, spec VMSpec) (VM, error)

// ModeVMFactory returns a VMFactory backed by *mode.Session using opts.
func ModeVMFactory(opts mode.Options) VMFactory {
	return func(ctx context.Context, _ VMSpec) (VM, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		return mode.New(opts)
	}
}

// ArchiveStore optionally persists archived logical sessions across process restarts.
// All methods are invoked outside Manager's internal mutex.
type ArchiveStore interface {
	// Save persists an archived logical session. When vm is non-nil, the physical VM
	// is still open and idle so the store may inspect top-level bindings before Manager
	// closes it. Returning a non-nil *ArchiveRecord replaces the session's LastArchive.
	Save(ctx context.Context, snap PersistedSession, vm VM) (*ArchiveRecord, error)

	// Load retrieves a previously persisted logical session by key.
	// Returning (nil, nil) indicates no archive exists for key.
	Load(ctx context.Context, key SessionKey) (*PersistedSession, error)

	// Delete removes any persisted archive for key. Must be idempotent if absent.
	Delete(ctx context.Context, key SessionKey) error
}

// ArchiveObserver receives notifications for archive and wake lifecycle transitions.
// All callbacks are invoked outside Manager's internal mutex.
type ArchiveObserver interface {
	// OnBeforeArchive is invoked before vm.Close() during Hot -> Archived demotion.
	// Returning a non-nil *ArchiveRecord enriches the archive record passed to ArchiveStore
	// and stored on the logical session.
	OnBeforeArchive(ctx context.Context, snap PersistedSession, vm VM) *ArchiveRecord

	// OnArchived is invoked after the physical VM is closed and the session is Archived.
	OnArchived(snap SessionSnapshot)

	// OnWoken is invoked after an Archived session attaches a fresh VM and returns to Hot.
	OnWoken(snap SessionSnapshot, prev *ArchiveRecord)
}

// ArchiveObserverFuncs is an adapter allowing callers to provide only the observer
// callbacks they care about.
type ArchiveObserverFuncs struct {
	BeforeArchive func(ctx context.Context, snap PersistedSession, vm VM) *ArchiveRecord
	Archived      func(snap SessionSnapshot)
	Woken         func(snap SessionSnapshot, prev *ArchiveRecord)
}

func (f ArchiveObserverFuncs) OnBeforeArchive(ctx context.Context, snap PersistedSession, vm VM) *ArchiveRecord {
	if f.BeforeArchive != nil {
		return f.BeforeArchive(ctx, snap, vm)
	}
	return nil
}

func (f ArchiveObserverFuncs) OnArchived(snap SessionSnapshot) {
	if f.Archived != nil {
		f.Archived(snap)
	}
}

func (f ArchiveObserverFuncs) OnWoken(snap SessionSnapshot, prev *ArchiveRecord) {
	if f.Woken != nil {
		f.Woken(snap, prev)
	}
}
