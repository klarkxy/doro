package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

// The signal graph belongs to the UI thread. Workers deliver immutable messages
// to that thread, always addressed to the sheet that started the evaluation.
type workspace struct {
	open                        openWindow
	archiveStore                host.ArchiveStore
	panels                      *ui.Signal[[]*panel]
	panel                       *ui.Signal[*panel]
	variables                   *panel
	preview                     *previewHost
	plugins                     *pluginHost
	dir, path, statePath        string
	c                           *ui.Context
	projects                    *ui.Signal[[]*projectRecord]
	selectedProject             *ui.Signal[string]
	current                     *ui.Signal[string]
	sheets                      *ui.Signal[[]*sheet]
	searchQuery                 *ui.Signal[string]
	searchScope                 *ui.Signal[string]
	searchFieldWide             ui.Element
	searchFieldNarrow           ui.Element
	searchRev                   *ui.Signal[int]
	searchThrottleInterval      time.Duration
	searchThrottleMu            sync.Mutex
	searchThrottleTimer         *time.Timer
	searchThrottlePending       bool
	ownedWindows                map[string]bool
	removedWindows              map[string]bool
	removedProjects             map[string]bool
	addProjectOpen              *ui.Signal[bool]
	addProjectInput             *ui.Signal[string]
	addProjectErr               *ui.Signal[string]
	pickingFolder               *ui.Signal[bool]
	onboardingOpen              *ui.Signal[bool]
	onboardingBannerDismissed   *ui.Signal[bool]
	onboardingDismissed         bool
	onboarding                  *onboardingState
	autoOfferOnboarding         bool
	configPathFn                func() string
	configGetenv                func(string) string
	extraCLIArgs                []string
	probeHTTPClient             *http.Client
	renameOpen                  *ui.Signal[bool]
	renameTargetID              string
	renameInput                 *ui.Signal[string]
	renameErr                   *ui.Signal[string]
	left, right                 *ui.Signal[bool]
	leftWidth, rightWidth, zoom *ui.Signal[float32]
	font                        *ui.Signal[int]
	drawer, inspector           *ui.Signal[bool]
	errorText                   *ui.Signal[string]
	picker                      *ui.Signal[bool]
	closeCtx                    context.Context
	closeCancel                 context.CancelFunc
	closed                      atomic.Bool
	restoringState              bool
	stateReadOnly               bool
	next                        int
}

type layout struct {
	Left, Right                 bool
	LeftWidth, RightWidth, Zoom float32
	Font                        int
}

func loadLayout(path string) layout {
	defaults := layout{Left: true, LeftWidth: 244, RightWidth: 304, Zoom: 1, Font: 15}
	if path == "" {
		return defaults
	}
	data, err := os.ReadFile(path)
	l := defaults
	if err != nil || json.Unmarshal(data, &l) != nil {
		return defaults
	}
	l.LeftWidth = max(168, min(420, l.LeftWidth))
	l.RightWidth = max(200, min(500, l.RightWidth))
	l.Zoom = max(.8, min(1.4, l.Zoom))
	l.Font = max(12, min(24, l.Font))
	return l
}

func saveLayout(path string, l layout) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".layout-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(l)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

type workspaceOptions struct {
	Boundary     *capabilityBoundary
	ExtraCLIArgs []string
}

func newWorkspace(dir, path string) (*workspace, error) {
	return workspaceWith(dir, path, standalone)
}

func workspaceWith(dir, path string, open openWindow) (*workspace, error) {
	return workspaceWithOptions(dir, path, open, workspaceOptions{})
}

func workspaceWithStartupArgs(dir, path string, open openWindow, osArgs []string) (*workspace, error) {
	return workspaceWithOptions(dir, path, open, workspaceOptions{
		ExtraCLIArgs: parseDesktopStartupCLIArgs(osArgs),
	})
}

// parseDesktopStartupCLIArgs extracts supported CLI runtime/npm/compat flags
// from Desktop process argv (ignoring OS launcher arguments such as macOS -psn_*).
func parseDesktopStartupCLIArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	valueFlags := map[string]bool{
		"npm-cache-dir":     true,
		"npm-lockfile":      true,
		"npm-registry":      true,
		"npm-auto-fetch":    true,
		"config":            true,
		"modules-dir":       true,
		"cap":               true,
		"approval":          true,
		"mcp-server":        true,
		"mcp-hint":          true,
		"cli":               true,
		"secret-env":        true,
		"timeout":           true,
		"max-result-bytes":  true,
		"max-log-bytes":     true,
		"max-summary-bytes": true,
	}
	boolFlags := map[string]bool{
		"npm-offline":      true,
		"compat-legacy-fs": true,
		"trust-mode":       true,
		"confine-workdir":  true,
		"allow-nested":     true,
	}

	var out []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		trimmed := strings.TrimPrefix(arg, "--")
		if trimmed == arg {
			trimmed = strings.TrimPrefix(arg, "-")
		}
		name, val, hasEq := strings.Cut(trimmed, "=")
		if boolFlags[name] {
			if hasEq {
				out = append(out, "--"+name+"="+val)
			} else {
				out = append(out, "--"+name)
			}
			continue
		}
		if valueFlags[name] {
			if hasEq {
				out = append(out, "--"+name+"="+val)
			} else if i+1 < len(args) {
				out = append(out, "--"+name, args[i+1])
				i++
			}
		}
	}
	return out
}

// extractExtraCLIArgValue returns the last value passed for --<flagName> in args.
func extractExtraCLIArgValue(args []string, flagName string) string {
	var found string
	prefix := "--" + flagName
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == prefix && i+1 < len(args) {
			found = args[i+1]
			i++
			continue
		}
		if v, ok := strings.CutPrefix(arg, prefix+"="); ok {
			found = v
		}
	}
	return strings.TrimSpace(found)
}

func workspaceWithOptions(dir, path string, open openWindow, opts workspaceOptions) (*workspace, error) {
	l := loadLayout(path)
	var store host.ArchiveStore
	if dirPath := archiveStoreDir(path); dirPath != "" {
		cfg := host.DefaultFileArchiveStoreConfig()
		cfg.Dir = dirPath
		fs, err := host.NewFileArchiveStore(cfg)
		if err != nil {
			return nil, err
		}
		store = fs
	} else {
		store = newMemArchiveStore()
	}

	canonDir := canonicalProjectDir(dir)
	closeCtx, closeCancel := context.WithCancel(context.Background())
	a := &workspace{
		dir: canonDir, path: path, statePath: workspaceStatePath(path),
		open: open, archiveStore: store,
		extraCLIArgs: slices.Clone(opts.ExtraCLIArgs),
		closeCtx:     closeCtx, closeCancel: closeCancel,
		panels: ui.NewSignalFunc([]*panel{}, nil), panel: ui.NewSignal[*panel](nil),
		projects: ui.NewSignalFunc([]*projectRecord{}, nil), selectedProject: ui.NewSignal(""),
		sheets: ui.NewSignalFunc([]*sheet{}, nil), current: ui.NewSignal(""),
		searchQuery: ui.NewSignal(""), searchScope: ui.NewSignal(searchScopeProject), searchRev: ui.NewSignal(0),
		ownedWindows: make(map[string]bool), removedWindows: make(map[string]bool), removedProjects: make(map[string]bool),
		addProjectOpen: ui.NewSignal(false), addProjectInput: ui.NewSignal(""), addProjectErr: ui.NewSignal(""),
		pickingFolder:             ui.NewSignal(false),
		onboardingOpen:            ui.NewSignal(false),
		onboardingBannerDismissed: ui.NewSignal(false),
		onboarding:                newOnboardingState(),
		renameOpen:                ui.NewSignal(false), renameInput: ui.NewSignal(""), renameErr: ui.NewSignal(""),
		left: ui.NewSignal(l.Left), right: ui.NewSignal(l.Right),
		leftWidth: ui.NewSignal(l.LeftWidth), rightWidth: ui.NewSignal(l.RightWidth),
		font: ui.NewSignal(l.Font), zoom: ui.NewSignal(l.Zoom),
		drawer: ui.NewSignal(false), inspector: ui.NewSignal(false), errorText: ui.NewSignal(""), picker: ui.NewSignal(false),
	}
	a.variables = &panel{id: "doro.variables", title: "变量与结果", glyph: "braces", render: a.inspectorView}
	if _, err := a.registerPanel(a.variables); err != nil {
		return nil, err
	}
	a.hydrateOrInit(canonDir, opts.Boundary)
	a.initPreview()
	a.initPlugins()
	if len(a.sheets.Peek()) == 0 {
		if err := a.addSheet(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

func (a *workspace) probeProjectBoundary(dir string) (capabilityBoundary, bool) {
	if a.open == nil || strings.TrimSpace(dir) == "" {
		return capabilityBoundary{}, false
	}
	probe := &sheet{
		project:   canonicalProjectDir(dir),
		probeOnly: true,
	}
	if err := a.open(a, probe); err != nil {
		return capabilityBoundary{}, false
	}
	if probe.boundary.PrimaryWorkDir == "" {
		return capabilityBoundary{}, false
	}
	return probe.boundary.normalize(), true
}

func (a *workspace) hydrateOrInit(initialDir string, boundaryOverride *capabilityBoundary) {
	a.restoringState = true
	migratedAny := false
	defer func() {
		a.restoringState = false
		if migratedAny {
			a.persistState()
		}
	}()

	var initialProj *projectRecord
	if initialDir != "" {
		b := boundaryOverride
		regDir := initialDir
		if b == nil {
			if probed, ok := a.probeProjectBoundary(initialDir); ok {
				b = &probed
				if probed.PrimaryWorkDir != "" {
					regDir = probed.PrimaryWorkDir
				}
			}
		} else if b.PrimaryWorkDir != "" {
			regDir = b.PrimaryWorkDir
		}
		initialProj = a.ensureProject(regDir, b)
		a.dir = initialProj.Dir
	}

	var persisted *persistedWorkspaceState
	var loadErr error
	var corruptBackedUp bool
	if a.statePath != "" {
		lockErr := withWorkspaceLock(a.statePath, func() error {
			persisted, loadErr = loadWorkspaceState(a.statePath)
			if loadErr != nil && errors.Is(loadErr, errCorruptWorkspaceState) {
				if renErr := os.Rename(a.statePath, fmt.Sprintf("%s.corrupt-%d", a.statePath, time.Now().UnixNano())); renErr == nil {
					corruptBackedUp = true
				}
			}
			return nil
		})
		if lockErr != nil && loadErr == nil {
			loadErr = lockErr
		}
	}
	if loadErr != nil {
		if corruptBackedUp {
			a.errorText.Set("工作区索引文件损坏，已备份旧文件并以全新状态启动。")
		} else if errors.Is(loadErr, errUnsupportedWorkspaceState) {
			a.stateReadOnly = true
			a.errorText.Set("工作区索引版本不兼容，已以只读模式启动，未覆盖原文件。")
		} else {
			a.stateReadOnly = true
			a.errorText.Set("读取工作区索引失败，已以只读模式启动，未覆盖原文件。")
		}
		if initialProj != nil {
			a.selectedProject.Set(initialProj.ID)
		}
		return
	}
	if persisted == nil {
		if initialProj != nil {
			a.selectedProject.Set(initialProj.ID)
		}
		return
	}
	if persisted.NextSeq > a.next {
		a.next = persisted.NextSeq
	}
	for _, pp := range persisted.Projects {
		if strings.TrimSpace(pp.Dir) == "" {
			continue
		}
		b := pp.Boundary.normalize()
		if len(b.HostCaps) == 0 && len(b.LegacyPresets) > 0 {
			if caps, ok := mapLegacyPresetsToHostCaps(b.LegacyPresets); ok {
				b.HostCaps = caps
				b.LegacyPresets = nil
				b = b.normalize()
			}
		}
		if initialProj != nil && projectIDForDir(pp.Dir) == initialProj.ID && boundaryOverride != nil {
			b = boundaryOverride.normalize()
		} else if probed, ok := a.probeProjectBoundary(pp.Dir); ok {
			b = probed
		}
		a.ensureProject(pp.Dir, &b)
	}
	if initialProj != nil && boundaryOverride != nil {
		initialProj.Boundary = boundaryOverride.normalize()
	}

	authorized := a.authorizedProjectSet()
	var restored []*sheet
	for _, pw := range persisted.Windows {
		proj, ok := authorized[pw.ProjectID]
		if !ok || strings.TrimSpace(pw.ID) == "" {
			continue
		}
		// Previously hot windows were archived on graceful shutdown (or lost their
		// process VM on crash), so after restart they resume explicitly as ARCHIVED.
		st := pw.State
		if st == stateHot || st == "" {
			st = stateArchived
		}
		var loadedHistory []host.TurnRecord
		rawBoundary := pw.Boundary.normalize()
		pwBoundary := rawBoundary
		archiveLookupKey := host.SessionKey{Namespace: rawBoundary.namespace(), Name: pw.ID}
		var legacyArchiveKey host.SessionKey
		var legacyPresets []string
		var identityCorrupt bool
		switch {
		case len(rawBoundary.HostCaps) > 0 && len(rawBoundary.LegacyPresets) > 0:
			// Ambiguous hybrid record containing both host_caps and legacy presets.
			identityCorrupt = true
		case len(rawBoundary.HostCaps) == 0 && len(rawBoundary.LegacyPresets) > 0:
			// Legacy v1 workspace.json with presets/pr fingerprint: verify integrity
			// against the original `pr` fingerprint and map known presets safely.
			legacyFP := rawBoundary.fingerprint()
			legacyKey := host.SessionKey{Namespace: fmt.Sprintf("desk_v%d_%s", archiveScopeVersion, legacyFP), Name: pw.ID}
			identityCorrupt = (pw.SessionKey.Name != "" && pw.SessionKey.Normalize() != legacyKey) ||
				(pw.BoundaryFingerprint != "" && pw.BoundaryFingerprint != legacyFP)
			if !identityCorrupt {
				if mappedCaps, ok := mapLegacyPresetsToHostCaps(rawBoundary.LegacyPresets); ok {
					migrated := rawBoundary
					migrated.HostCaps = mappedCaps
					migrated.LegacyPresets = nil
					pwBoundary = migrated.normalize()
					if st == stateArchived {
						legacyArchiveKey = legacyKey
						legacyPresets = slices.Clone(rawBoundary.LegacyPresets)
					}
					archiveLookupKey = legacyKey
				}
			}
		default:
			expectedKey := host.SessionKey{Namespace: pwBoundary.namespace(), Name: pw.ID}
			identityCorrupt = (pw.SessionKey.Name != "" && pw.SessionKey.Normalize() != expectedKey) ||
				(pw.BoundaryFingerprint != "" && pw.BoundaryFingerprint != pwBoundary.fingerprint())
			archiveLookupKey = expectedKey
		}
		var migratedOnDisk bool
		if st == stateArchived && a.archiveStore != nil && !identityCorrupt &&
			pwBoundary.fingerprint() == proj.Boundary.normalize().fingerprint() {
			// Only load persisted archive details when identity & capability boundary match.
			// Use the exact same precedence as wakeArchiveStore.Load: prefer the migrated
			// new key first, falling back to the verified legacy key if absent.
			newKey := host.SessionKey{Namespace: pwBoundary.namespace(), Name: pw.ID}
			if loaded, migrated, loadErr := a.loadCompatibleArchive(newKey, legacyArchiveKey); loadErr == nil && loaded != nil {
				migratedOnDisk = migrated
				if migrated {
					legacyArchiveKey = host.SessionKey{}
					legacyPresets = nil
					archiveLookupKey = newKey
					pw.SessionKey = newKey
				}
				pw.Bindings = loaded.Archive.Bindings
				pw.FilteredEnvKeys = loaded.Archive.FilteredEnvKeys
				loadedHistory = loaded.History
				if !loaded.Archive.ArchivedAt.IsZero() {
					pw.ArchivedAt = loaded.Archive.ArchivedAt
				}
				if loaded.Archive.Reason != "" {
					pw.ArchiveReason = loaded.Archive.Reason
				}
				if loaded.VMGeneration > 0 {
					pw.VMGeneration = loaded.VMGeneration
				}
				if loaded.CWD != "" {
					pw.CWD = loaded.CWD
				}
			} else if loadErr == nil && loaded == nil {
				// Archive expired or missing on disk: clear stale cached bindings.
				pw.Bindings = nil
				pw.FilteredEnvKeys = nil
			}
		}
		s := newSheetShell(pw.ID, proj, pw.Title, pw.TitleSource, st)
		s.ws = a
		s.sessionKey = pw.SessionKey
		if s.sessionKey.Name == "" {
			s.sessionKey = archiveLookupKey
		}
		s.boundary = pwBoundary
		s.legacyArchiveKey = legacyArchiveKey
		s.legacyPresets = legacyPresets
		s.identityCorrupt = identityCorrupt
		if migratedOnDisk {
			a.ownedWindows[s.id] = true
			migratedAny = true
		}
		if pw.CWD != "" {
			s.cwd.Set(pw.CWD)
		}
		if pw.VMGeneration > 0 {
			s.generation.Set(pw.VMGeneration)
		}
		s.totalTurns = pw.TurnCount
		s.lastActiveAt = pw.LastActiveAt
		s.archivedAt = pw.ArchivedAt
		s.archiveReason = pw.ArchiveReason
		s.archiveSaveFailed = pw.ArchiveSaveFailed
		s.archivedBindings = slices.Clone(pw.Bindings)
		s.filteredEnvKeys = slices.Clone(pw.FilteredEnvKeys)
		s.archivedHistory = slices.Clone(loadedHistory)
		s.ended.Set(st == stateClosed)
		s.live.Set(false)
		if st == stateArchived {
			a.refreshArchiveBoundary(s, proj.Boundary)
		}
		restored = append(restored, s)
	}
	a.sheets.Set(restored)

	if persisted.SelectedProject != "" && a.projectByID(persisted.SelectedProject) != nil {
		a.selectedProject.Set(persisted.SelectedProject)
	} else if initialProj != nil {
		a.selectedProject.Set(initialProj.ID)
	} else if list := a.projects.Peek(); len(list) > 0 {
		a.selectedProject.Set(list[0].ID)
	}

	if persisted.ActiveWindowID != "" && a.sheetByID(persisted.ActiveWindowID) != nil {
		a.current.Set(persisted.ActiveWindowID)
	} else if len(restored) > 0 {
		a.current.Set(restored[0].id)
	}
}

type rowSearchCache struct {
	valid     bool
	frozen    bool
	redactRev uint64
	liveSnap  string
	clean     string
	lower     string
}

type row struct {
	id                  int
	kind, caption, text string
	actor               string
	actorKind           console.ActorKind
	floorDepth          int
	sessionID           string
	vmGeneration        int
	late                bool
	archivedReplay      bool
	segmentID           string
	showSpeaker         bool
	generation          int
	turn                int64
	archived            string
	live                *ui.Signal[string]
	done                *ui.Signal[bool]
	closedText          string
	card                *cardView
	cards               map[int]*cardView
	reconciledText      string
	form                *formState
	filter              func(string) string
	eventID             string
	callID              string
	parentEventID       string
	turnLabel           string
	status              string
	duration            time.Duration
	startedAt           time.Time
	detached            bool
	canceled            bool
	searchCache         rowSearchCache
	receipts            *receipts.TurnSummary
	fileDiffs           []filediff.FileDiff
}

type sheet struct {
	ws                   *workspace
	id                   string
	projectID            string
	title                *ui.Signal[string]
	titleSource          titleSource
	state                *ui.Signal[windowState]
	unread               *ui.Signal[int]
	sessionKey           host.SessionKey
	legacyArchiveKey     host.SessionKey
	legacyPresets        []string
	boundary             capabilityBoundary
	boundaryChanged      *ui.Signal[bool]
	boundaryDiff         []string
	identityCorrupt      bool
	wokeFromArchive      bool
	wokeArchive          *host.ArchiveRecord
	wokeHistory          []host.TurnRecord
	wokeReconcile        *host.ReconcileReport
	reopenCWDNotice      string
	probeOnly            bool
	reopening            bool
	mgr                  *host.Manager
	ctrl                 *host.SessionControl
	sessionLease         *sessionLease
	legacySessionLease   *sessionLease
	archiveHook          func(host.ArchiveReason) (bool, error)
	closeHook            func() error
	recovery             *ui.Signal[*archiveRecoveryState]
	totalTurns           int
	streamUnread         bool
	archiveSaveFailed    bool
	lastActiveAt         time.Time
	archivedAt           time.Time
	archiveReason        host.ArchiveReason
	archivedBindings     []host.BindingSummary
	filteredEnvKeys      []string
	archivedHistory      []host.TurnRecord
	win                  *window.Window
	snapshot             *ui.Signal[*snapshot]
	historical           *ui.Signal[*row]
	redact               func(string) string
	redactRev            uint64
	backend              console.WindowBackend
	release              func()
	model                *ui.Signal[string]
	modelRevision        *ui.Signal[int]
	modelInfo            *ui.Signal[cli.WindowModelInfo]
	modelState           *ui.Signal[modelAvailability]
	modelError           *ui.Signal[string]
	pendingModel         *ui.Signal[string]
	pendingEffort        *ui.Signal[llm.ReasoningEffort]
	pendingEffortSet     *ui.Signal[bool]
	pendingEffortTarget  string
	ai                   *ui.Signal[bool]
	recipient            *ui.Signal[string]
	availableRecipients  *ui.Signal[[]string]
	recipientValidator   func(string) (bool, string)
	recipientDrafts      map[string]*recipientDraftSlot
	participantPanelOpen *ui.Signal[bool]
	inviteNameInput      *ui.Signal[string]
	inviteModelInput     *ui.Signal[string]
	inviteProviderInput  *ui.Signal[string]
	inviteScopeInput     *ui.Signal[window.HistoryScope]
	inviteError          *ui.Signal[string]
	participantsRev      *ui.Signal[int]
	promptNotice         *ui.Signal[string]
	speakerTracker       console.SpeakerSegmentTracker
	activeSessionID      string
	activeVMGen          int
	runningAI            bool
	runningRecipient     string
	alternate            *editor.Buffer
	otherHistory         []string
	otherPos             int
	otherSaved           string
	project              string
	cwd                  *ui.Signal[string]
	lastEnd              *agent.TurnEndEvent
	answerDisplayed      bool
	comment              bool
	waiting              *ui.Signal[*interaction]
	waitingQueue         []*interaction
	forms                map[string]*formState
	pendingFollowups     *ui.Signal[[]string]
	stream               *row
	editors              map[*editor.Buffer]*editor.State
	live                 *ui.Signal[bool]
	list                 *ui.ListElement[docItem, string]
	// rows is owned exclusively by the single-threaded UI loop. Managed tail
	// helpers (beforeBusy, beforeTail, insertNoteBeforePrompt, popTailKind)
	// mutate the backing array in place for amortized O(1) growth and GC slot
	// clearing, so readers must consume slices from rows.Get()/rows.Peek()
	// synchronously and never retain a snapshot across subsequent mutations.
	rows                       *ui.Signal[[]*row]
	draft                      *editor.Buffer
	field                      ui.Element
	history                    []string
	pos                        int
	saved                      string
	run                        *ui.Signal[*execution]
	number                     int
	generation                 *ui.Signal[int]
	ended                      *ui.Signal[bool]
	traceExpanded              map[string]bool
	traceRev                   *ui.Signal[int]
	focusedFailure             *ui.Signal[string]
	activeExecs                map[string]*row
	activeHumanExec            *row
	activeQuestion             *row
	activeQuestionToolReceipts bool
	turnStartCWD               string
	rowGen                     uint64
	cachedRowGen               uint64
	lastManagedRows            []*row
	cachedLastRow              *row
	tailRowStart               int
	tailItemStart              int
	tailFailureStart           int
	tailGroupIDs               []string
	tailDirtyFrom              int
	tailIncrementalOK          bool
	cachedTraceRev             int
	cachedItems                []docItem
	cachedGroups               map[string]*traceGroup
	cachedFailures             []failureTarget
	fileDiffs                  *ui.Signal[[]filediff.FileDiff]
	diffRev                    *ui.Signal[int]
	diffTargets                map[string]diffTargetInfo
	diffSelectedPath           *ui.Signal[string]
	diffUndoStatus             *ui.Signal[string]
	diffUndoErr                *ui.Signal[string]
	diffUndoing                *ui.Signal[bool]
	projectCtxSummary          *ui.Signal[string]
	approvalSummary            *ui.Signal[string]
	suppressPromptAutoFocus    bool
}

func editorLanguageJS() *editor.Language {
	return editor.LanguageFor("prompt.js")
}

func newSheetShell(id string, proj *projectRecord, title string, src titleSource, st windowState) *sheet {
	dir := ""
	projID := ""
	var boundary capabilityBoundary
	if proj != nil {
		dir = proj.Dir
		projID = proj.ID
		boundary = proj.Boundary.normalize()
	}
	if src == "" {
		src = titleDefault
	}
	return &sheet{
		id:                   id,
		projectID:            projID,
		project:              dir,
		title:                ui.NewSignal(title),
		titleSource:          src,
		state:                ui.NewSignal(st),
		unread:               ui.NewSignal(0),
		boundary:             boundary,
		boundaryChanged:      ui.NewSignal(false),
		recovery:             ui.NewSignalFunc[*archiveRecoveryState](nil, nil),
		editors:              make(map[*editor.Buffer]*editor.State),
		live:                 ui.NewSignal(st == stateHot),
		model:                ui.NewSignal(""),
		modelRevision:        ui.NewSignal(0),
		modelInfo:            ui.NewSignalFunc(cli.WindowModelInfo{}, nil),
		modelState:           ui.NewSignal(modelStateMissing),
		modelError:           ui.NewSignal(""),
		pendingModel:         ui.NewSignal(""),
		pendingEffort:        ui.NewSignal(llm.ReasoningEffort("")),
		pendingEffortSet:     ui.NewSignal(false),
		ai:                   ui.NewSignal(false),
		recipient:            ui.NewSignal(console.DefaultAgentRecipient),
		availableRecipients:  ui.NewSignalFunc([]string(nil), slices.Equal),
		recipientDrafts:      make(map[string]*recipientDraftSlot),
		participantPanelOpen: ui.NewSignal(false),
		inviteNameInput:      ui.NewSignal(""),
		inviteModelInput:     ui.NewSignal(""),
		inviteProviderInput:  ui.NewSignal(""),
		inviteScopeInput:     ui.NewSignal(window.HistoryScopeFromJoin),
		inviteError:          ui.NewSignal(""),
		participantsRev:      ui.NewSignal(0),
		promptNotice:         ui.NewSignal(""),
		waiting:              ui.NewSignal[*interaction](nil),
		forms:                map[string]*formState{},
		pendingFollowups:     ui.NewSignalFunc([]string(nil), slices.Equal),
		alternate:            editor.NewBuffer(""),
		cwd:                  ui.NewSignal(dir),
		snapshot:             ui.NewSignal[*snapshot](nil),
		historical:           ui.NewSignal[*row](nil),
		rows:                 ui.NewSignalFunc([]*row{}, nil),
		draft:                editor.NewBuffer(""),
		run:                  ui.NewSignal[*execution](nil),
		generation:           ui.NewSignal(1),
		ended:                ui.NewSignal(st == stateClosed),
		lastActiveAt:         time.Now(),
		traceExpanded:        map[string]bool{},
		traceRev:             ui.NewSignal(0),
		focusedFailure:       ui.NewSignal(""),
		activeExecs:          map[string]*row{},
		fileDiffs:            ui.NewSignalFunc([]filediff.FileDiff(nil), nil),
		diffRev:              ui.NewSignal(0),
		diffTargets:          map[string]diffTargetInfo{},
		diffSelectedPath:     ui.NewSignal(""),
		diffUndoStatus:       ui.NewSignal(""),
		diffUndoErr:          ui.NewSignal(""),
		diffUndoing:          ui.NewSignal(false),
		projectCtxSummary:    ui.NewSignal(""),
		approvalSummary:      ui.NewSignal(""),
	}
}

func (s *sheet) turnCount() int {
	n := s.totalTurns
	if local := len(s.history) + len(s.otherHistory); local > n {
		n = local
	}
	if len(s.archivedHistory) > n {
		n = len(s.archivedHistory)
	}
	return n
}

func (s *sheet) captureArchiveRecord(rec *host.ArchiveRecord, history []host.TurnRecord) {
	if rec != nil {
		s.archivedAt = rec.ArchivedAt
		s.archiveReason = rec.Reason
		s.archivedBindings = sanitizeBindingSummaries(rec.Bindings, s.redact)
		s.filteredEnvKeys = slices.Clone(rec.FilteredEnvKeys)
	}
	if len(history) > 0 {
		redactedHist := make([]host.TurnRecord, len(history))
		for i, h := range history {
			h.Code = ""
			if s.redact != nil {
				h.ResultSummary = s.redact(h.ResultSummary)
				h.ErrorMessage = s.redact(h.ErrorMessage)
			}
			redactedHist[i] = h
		}
		s.archivedHistory = redactedHist
	}
}

func (s *sheet) captureSnapshotMetadata(snap host.SessionSnapshot) {
	if snap.VMGeneration > 0 {
		s.generation.Set(snap.VMGeneration)
	}
	if snap.CWD != "" {
		s.cwd.Set(snap.CWD)
	}
	s.captureArchiveRecord(snap.LastArchive, snap.History)
}

func (s *sheet) releaseLease() {
	if s.sessionLease != nil {
		s.sessionLease.Release()
		s.sessionLease = nil
	}
	if s.legacySessionLease != nil {
		s.legacySessionLease.Release()
		s.legacySessionLease = nil
	}
}

func (s *sheet) collectRedactedHistory(gen int, existing []host.TurnRecord) []host.TurnRecord {
	const maxArchivedHistory = 200
	if s.win == nil {
		return slices.Clone(existing)
	}
	turns := s.win.Record().History(maxArchivedHistory)
	if len(turns) == 0 {
		return slices.Clone(existing)
	}
	// window.New rehydrates persisted host history into PublicRecord using each
	// turn's original TurnSeq. Index prior records by Turn so re-archiving a
	// reopened window preserves original Turn numbers and VMGeneration values
	// without duplicating older turns.
	prevByTurn := make(map[int]host.TurnRecord, len(existing))
	for _, h := range existing {
		h.Code = ""
		if s.redact != nil {
			h.ResultSummary = s.redact(h.ResultSummary)
			h.ErrorMessage = s.redact(h.ErrorMessage)
		}
		prevByTurn[h.Turn] = h
	}
	out := make([]host.TurnRecord, 0, len(turns))
	for _, t := range turns {
		turnNum := int(t.TurnSeq)
		if old, ok := prevByTurn[turnNum]; ok {
			out = append(out, old)
			continue
		}
		res := t.FoldedResult
		if res == "" && t.IsCommentOnly {
			res = t.CommentText
		}
		if s.redact != nil {
			res = s.redact(res)
		}
		res = truncateTitleUTF8(sanitizeTitle(res, 0), 240)
		errMsg := t.ErrorMessage
		if s.redact != nil {
			errMsg = s.redact(errMsg)
		}
		errMsg = truncateTitleUTF8(sanitizeTitle(errMsg, 0), 240)
		out = append(out, host.TurnRecord{
			Turn:          turnNum,
			VMGeneration:  gen,
			Participant:   t.Actor,
			Timestamp:     t.Timestamp,
			Status:        t.Status,
			HasResult:     t.HasResult,
			ResultSummary: res,
			ErrorMessage:  errMsg,
		})
	}
	if len(out) > maxArchivedHistory {
		out = out[len(out)-maxArchivedHistory:]
	}
	return out
}

func (a *workspace) loadCompatibleArchive(newKey, legacyKey host.SessionKey) (persisted *host.PersistedSession, migratedOnDisk bool, err error) {
	if a.archiveStore == nil {
		return nil, false, nil
	}
	normNew := newKey.Normalize()
	normLegacy := legacyKey.Normalize()
	persisted, err = a.archiveStore.Load(context.Background(), normNew)
	if err != nil {
		return nil, false, err
	}
	if persisted != nil {
		return persisted, normLegacy.Name != "" && normLegacy != normNew, nil
	}
	if normLegacy.Name != "" && normLegacy != normNew {
		persisted, err = a.archiveStore.Load(context.Background(), normLegacy)
		return persisted, false, err
	}
	return nil, false, nil
}

func (s *sheet) matchesExpectedIdentity(curBoundary capabilityBoundary) bool {
	if s.identityCorrupt {
		return false
	}
	if s.sessionKey.Name == "" {
		return true
	}
	norm := s.sessionKey.Normalize()
	newKey := host.SessionKey{Namespace: curBoundary.normalize().namespace(), Name: s.id}
	if norm == newKey {
		return true
	}
	if s.legacyArchiveKey.Name != "" && norm == s.legacyArchiveKey.Normalize() {
		return true
	}
	return false
}

func (s *sheet) expectedArchiveKey() host.SessionKey {
	if s.legacyArchiveKey.Name != "" {
		return s.legacyArchiveKey.Normalize()
	}
	return host.SessionKey{Namespace: s.boundary.normalize().namespace(), Name: s.id}
}

func (s *sheet) archiveAndDetach(reason host.ArchiveReason) (bool, error) {
	if s.archiveHook != nil {
		archived, err := s.archiveHook(reason)
		if !archived {
			return false, err
		}
		if err == nil {
			s.legacyArchiveKey = host.SessionKey{}
			s.legacyPresets = nil
		}
		s.archiveHook = nil
		s.closeHook = nil
		s.backend = nil
		s.mgr = nil
		s.ctrl = nil
		s.releaseLease()
		return true, err
	}
	if s.release != nil {
		s.release()
	}
	s.backend = nil
	s.mgr = nil
	s.ctrl = nil
	s.releaseLease()
	return true, nil
}

func (s *sheet) archiveForShutdown() {
	if s.state.Peek() != stateHot || s.ended.Peek() {
		return
	}
	if e := s.run.Peek(); e != nil {
		e.cancel()
		<-e.done
	}
	if s.ended.Peek() {
		_ = s.closeAndPurge()
		s.state.Set(stateClosed)
		s.live.Set(false)
		return
	}
	archived, err := s.archiveAndDetach(host.ArchiveReasonHostShutdown)
	if !archived && s.release != nil {
		s.release()
	}
	s.releaseLease()
	s.archiveSaveFailed = err != nil
	s.state.Set(stateArchived)
	s.live.Set(false)
}

func (s *sheet) closeAndPurge() error {
	var err error
	if s.closeHook != nil {
		err = s.closeHook()
		s.closeHook = nil
		s.archiveHook = nil
	} else if s.release != nil {
		s.release()
	}
	s.backend = nil
	s.mgr = nil
	s.ctrl = nil
	if err == nil {
		s.legacyArchiveKey = host.SessionKey{}
		s.legacyPresets = nil
	}
	s.releaseLease()
	return err
}

type execution struct {
	cancel   context.CancelFunc
	done     chan struct{}
	stopping *ui.Signal[bool]
	escalate chan struct{}
}

func (a *workspace) addSheet() error {
	projID := a.selectedProject.Peek()
	if projID == "" {
		if cur := a.activeOrNil(); cur != nil {
			projID = cur.projectID
		}
	}
	if projID == "" {
		proj := a.ensureProject(a.dir, nil)
		projID = proj.ID
	}
	return a.addSheetInProject(projID)
}

func (a *workspace) addSheetInProject(projectID string) error {
	proj := a.projectByID(projectID)
	if proj == nil {
		proj = a.ensureProject(a.dir, nil)
	}
	a.next++
	id := newUniqueWindowID()
	for a.sheetByID(id) != nil {
		id = newUniqueWindowID()
	}
	name := fmt.Sprintf("窗口 %d", a.next)
	s := newSheetShell(id, proj, name, titleDefault, stateHot)
	s.ws = a
	s.sessionKey = host.SessionKey{Namespace: proj.Boundary.namespace(), Name: id}
	lease, err := tryAcquireSessionLease(archiveStoreDir(a.path), s.sessionKey)
	if err != nil {
		return err
	}
	if err := a.open(a, s); err != nil {
		lease.Release()
		return err
	}
	if resolvedKey := s.sessionKey.Normalize(); resolvedKey.Name != "" && resolvedKey != (host.SessionKey{Namespace: proj.Boundary.namespace(), Name: id}).Normalize() {
		lease.Release()
		lease, err = tryAcquireSessionLease(archiveStoreDir(a.path), resolvedKey)
		if err != nil {
			_ = s.closeAndPurge()
			return err
		}
	}
	s.sessionLease = lease
	if s.project == "" {
		s.project = proj.Dir
	}
	s.cwd.Set(s.project)
	s.win.Renderer().LockColorOff()
	s.snapshot.Set(takeSnapshot(context.Background(), s.win))
	s.setRedact(s.win.DisplayRedactor())
	s.syncParticipantsFromWindow()
	if s.ai.Peek() {
		s.alternate.SetLanguage(editorLanguageJS())
	} else {
		s.draft.SetLanguage(editorLanguageJS())
	}
	s.append("prompt", "", "")
	a.ownedWindows[s.id] = true
	delete(a.removedWindows, s.id)
	a.sheets.Set(append(slices.Clone(a.sheets.Peek()), s))
	a.selectedProject.Set(proj.ID)
	a.selectWindow(s.id)
	a.drawer.Set(false)
	a.persistState()
	return nil
}

func (a *workspace) sheetByID(id string) *sheet {
	for _, s := range a.sheets.Peek() {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (a *workspace) selectWindow(id string) {
	s := a.sheetByID(id)
	if s == nil {
		return
	}
	s.unread.Set(0)
	s.streamUnread = false
	if s.projectID != "" {
		a.selectedProject.Set(s.projectID)
	}
	if s.state.Peek() == stateArchived {
		if proj := a.projectByID(s.projectID); proj != nil {
			a.refreshArchiveBoundary(s, proj.Boundary)
		} else {
			s.recovery.Set(a.buildArchiveRecoveryState(s))
		}
	}
	a.current.Set(s.id)
	a.drawer.Set(false)
	a.persistState()
}

func (a *workspace) markUnreadIfInactive(s *sheet) {
	if s == nil || a.closed.Load() {
		return
	}
	if a.current.Peek() != s.id {
		s.unread.Update(func(n int) int { return n + 1 })
	}
}

func (a *workspace) activeOrNil() *sheet {
	id := a.current.Peek()
	for _, s := range a.sheets.Peek() {
		if s.id == id {
			return s
		}
	}
	if list := a.sheets.Peek(); len(list) > 0 {
		return list[0]
	}
	return nil
}

func (a *workspace) active() *sheet {
	id := a.current.Get()
	for _, s := range a.sheets.Get() {
		if s.id == id {
			return s
		}
	}
	if list := a.sheets.Get(); len(list) > 0 {
		return list[0]
	}
	panic("active window is missing")
}

func (a *workspace) close() {
	if !a.closed.CompareAndSwap(false, true) {
		return
	}
	a.cancelSearchRefresh()
	if a.closeCancel != nil {
		a.closeCancel()
	}
	a.closeOnboarding()
	for _, s := range a.sheets.Peek() {
		s.clearAllInteractions()
		a.revokePendingSubagentApprovals(s, "workspace closed")
		if s.state.Peek() != stateHot {
			cleanupSubagentsOnClose(s.id)
			continue
		}
		if e := s.run.Peek(); e != nil {
			e.cancel()
			<-e.done
		}
		snapshotSubagentsForArchive(s)
		if s.ended.Peek() {
			_ = s.closeAndPurge()
			cleanupSubagentsOnClose(s.id)
			s.state.Set(stateClosed)
			s.live.Set(false)
			a.ownedWindows[s.id] = true
			continue
		}
		// Archive live windows cleanly before closing so restart can offer
		// selective binding restoration without leaving missing/stale archives.
		archived, err := s.archiveAndDetach(host.ArchiveReasonHostShutdown)
		if !archived && s.release != nil {
			s.release()
		}
		s.releaseLease()
		s.archiveSaveFailed = err != nil
		s.state.Set(stateArchived)
		s.live.Set(false)
		a.ownedWindows[s.id] = true
	}
	a.persistState()
	cleanupWorkspaceSubagentPanel(a)
	l := layout{a.left.Peek(), a.right.Peek(), a.leftWidth.Peek(), a.rightWidth.Peek(), a.zoom.Peek(), a.font.Peek()}
	a.closePreview()
	a.closePlugins()
	if a.path != "" {
		if err := saveLayout(a.path, l); err != nil {
			log.Printf("save layout: %v", err)
		}
	}
}

const defaultSearchThrottleInterval = 150 * time.Millisecond

func (s *sheet) setRedact(fn func(string) string) {
	s.redact = fn
	s.redactRev++
	if s.ws != nil {
		s.ws.bumpSearchRevIfActive()
	}
}

func (a *workspace) searchThrottleDelay() time.Duration {
	if a.searchThrottleInterval > 0 {
		return a.searchThrottleInterval
	}
	return defaultSearchThrottleInterval
}

func (a *workspace) bumpSearchRevIfActive() {
	if a == nil || a.closed.Load() || a.searchQuery == nil || a.searchRev == nil {
		return
	}
	if strings.TrimSpace(a.searchQuery.Peek()) != "" {
		a.searchRev.Update(func(n int) int { return n + 1 })
	}
}

func (a *workspace) scheduleSearchRefresh() {
	if a == nil || a.closed.Load() || a.searchQuery == nil || a.searchRev == nil {
		return
	}
	if strings.TrimSpace(a.searchQuery.Peek()) == "" {
		return
	}
	a.searchThrottleMu.Lock()
	a.searchThrottlePending = true
	if a.searchThrottleTimer != nil {
		a.searchThrottleMu.Unlock()
		return
	}
	ctx := a.c
	if ctx == nil {
		a.searchThrottleMu.Unlock()
		return
	}
	delay := a.searchThrottleDelay()
	a.searchThrottleTimer = time.AfterFunc(delay, func() {
		a.searchThrottleMu.Lock()
		a.searchThrottleTimer = nil
		pending := a.searchThrottlePending
		a.searchThrottleMu.Unlock()
		if !pending || a.closed.Load() {
			return
		}
		ctx.Post(func() {
			if a.closed.Load() {
				return
			}
			a.searchThrottleMu.Lock()
			shouldBump := a.searchThrottlePending
			a.searchThrottlePending = false
			a.searchThrottleMu.Unlock()
			if shouldBump {
				a.bumpSearchRevIfActive()
			}
		})
	})
	a.searchThrottleMu.Unlock()
}

func (a *workspace) flushSearchRefresh(force bool) {
	if a == nil {
		return
	}
	a.searchThrottleMu.Lock()
	if a.searchThrottleTimer != nil {
		a.searchThrottleTimer.Stop()
		a.searchThrottleTimer = nil
	}
	pending := a.searchThrottlePending
	a.searchThrottlePending = false
	a.searchThrottleMu.Unlock()
	if (pending || force) && !a.closed.Load() {
		a.bumpSearchRevIfActive()
	}
}

func (a *workspace) cancelSearchRefresh() {
	if a == nil {
		return
	}
	a.searchThrottleMu.Lock()
	if a.searchThrottleTimer != nil {
		a.searchThrottleTimer.Stop()
		a.searchThrottleTimer = nil
	}
	a.searchThrottlePending = false
	a.searchThrottleMu.Unlock()
}

func (s *sheet) append(kind, caption, text string) {
	s.number++
	s.appendRow(&row{id: s.number, kind: kind, caption: caption, text: text})
	if kind != "prompt" && kind != "busy" && s.ws != nil {
		s.ws.bumpSearchRevIfActive()
	}
}

func (s *sheet) recall(delta int) {
	if s.pos < len(s.history) && s.draft.String() != s.history[s.pos] {
		s.pos = len(s.history)
		s.saved = s.draft.String()
		if delta > 0 {
			return
		}
	}
	if s.pos == len(s.history) {
		s.saved = s.draft.String()
	}
	s.pos = max(0, min(len(s.history), s.pos+delta))
	text := s.saved
	if s.pos < len(s.history) {
		text = s.history[s.pos]
	}
	s.draft.Set(text)
}

func (a *workspace) submit(s *sheet) {
	if st := s.editors[s.draft]; st != nil && st.Composing() {
		return
	}
	if a.closed.Load() || s.state.Peek() != stateHot || s.backend == nil || s.run.Peek() != nil || s.ended.Peek() {
		return
	}
	text := s.draft.String()
	code, cls := console.PrepareInput(text, s.ai.Peek())
	if cls.Kind == console.InputEmpty {
		return
	}
	runningRecipient := s.activeRecipient()
	if s.ai.Peek() {
		mention := console.ResolveAtMention(text, console.AtMentionLookup{
			IsKnownParticipant: func(name string) bool {
				if s.win != nil {
					_, isActive := s.win.Participant(name)
					if isActive || s.win.WasInvitedParticipant(name) {
						return true
					}
				}
				return false
			},
			HasInvitedParticipants: func() bool {
				return s.win != nil && s.win.HasInvitedParticipants()
			},
		})
		if mention.HasMention {
			mentionTarget, mentionBody := mention.Target, mention.Body
			if strings.TrimSpace(mentionBody) == "" {
				if s.promptNotice != nil {
					s.promptNotice.Set(fmt.Sprintf("@%s 需要附带提问内容，未自动改投其他收件人，草稿已保留。", mentionTarget))
				}
				return
			}
			if ok, reason := s.validateRecipient(mentionTarget); !ok {
				if s.promptNotice != nil {
					s.promptNotice.Set(fmt.Sprintf("收件人 %s 当前不可用（%s），未自动改投其他收件人，草稿已保留。", mentionTarget, reason))
				}
				return
			}
			runningRecipient = mentionTarget
		} else {
			if ok, reason := s.validateActiveRecipient(); !ok {
				if s.promptNotice != nil {
					s.promptNotice.Set(fmt.Sprintf("收件人 %s 当前不可用（%s），未自动改投其他收件人，草稿已保留。", s.activeRecipient(), reason))
				}
				return
			}
			if s.win != nil {
				if _, exists := s.win.Participant(runningRecipient); exists {
					_ = s.win.SetDefaultRecipient(runningRecipient)
				}
			}
		}
	}
	if s.promptNotice != nil {
		s.promptNotice.Set("")
	}
	s.runningAI = s.ai.Peek()
	s.runningRecipient = runningRecipient
	a.ownedWindows[s.id] = true
	s.totalTurns++
	a.applyAutoTitle(s, text, s.ai.Peek())
	s.lastActiveAt = time.Now()
	s.turnStartCWD = s.cwd.Peek()
	s.streamUnread = false
	s.lastEnd = nil
	s.suppressPromptAutoFocus = false
	s.comment = cls.Kind == console.InputCommentOnly
	s.answerDisplayed = false
	s.history = append(s.history, text)
	s.pos = len(s.history)
	s.saved = ""
	s.draft.Reset("")
	// Replace the live prompt with immutable input before starting the worker.
	s.popTailKind("prompt")
	if s.ai.Peek() {
		s.number++
		q := &row{id: s.number, kind: "question", caption: "user", text: text, actor: "user", actorKind: console.ActorHuman, floorDepth: 0}
		s.applyRowSpeakerSegment(q)
		s.appendRow(q)
		a.bumpSearchRevIfActive()
		s.activeQuestion = q
		s.activeQuestionToolReceipts = false
		s.activeHumanExec = nil
	} else {
		s.activeQuestion = nil
		s.activeQuestionToolReceipts = false
		s.number++
		r := &row{
			id:         s.number,
			kind:       "input",
			caption:    "user",
			text:       code,
			actor:      "user",
			actorKind:  console.ActorHuman,
			floorDepth: 0,
			eventID:    fmt.Sprintf("exec:%d", s.number),
			status:     traceStatusRunning,
			startedAt:  time.Now(),
		}
		s.applyRowSpeakerSegment(r)
		s.activeHumanExec = r
		s.appendRow(r)
		a.bumpSearchRevIfActive()
	}
	s.append("busy", "", "")
	ctx, cancel := context.WithCancel(context.Background())
	e := &execution{cancel: cancel, done: make(chan struct{}), stopping: ui.NewSignal(false), escalate: make(chan struct{}, 1)}
	s.run.Set(e)
	if s.list != nil && s.list.Valid() {
		s.list.ScrollToEnd()
	}
	post := a.c.Post
	previous := s.snapshot.Peek()
	go func() {
		defer close(e.done)
		var target atomic.Pointer[mode.Session]
		var resolved atomic.Bool
		var interrupts sync.WaitGroup
		interrupts.Add(1)
		finished := make(chan struct{})
		go func() {
			defer interrupts.Done()
			select {
			case <-finished:
				return
			case <-ctx.Done():
			}
			// Safe Human Takeover (#455): NEVER forcibly close/unlock a still-busy
			// VM on a short timer! Wait for cooperative safe floor release unless
			// the user explicitly requests hard-reset (second stop -> escalate) or
			// the workspace itself is shutting down.
			select {
			case <-finished:
				return
			case <-e.escalate:
			case <-a.closeCtx.Done():
			}
			if original := target.Load(); original != nil && resolved.CompareAndSwap(false, true) {
				_ = original.Close()
			}
		}()
		emit := func(ev console.WindowEvent) error {
			if a.closed.Load() {
				return context.Canceled
			}
			if ev.Type == console.EventInput && ev.FloorDepth == 0 {
				// Freeze the actual session before executing any user code.
				// A late escalation can only close this VM, never its replacement.
				target.Store(s.win.Session())
				identity, ok := s.win.LiveVM()
				redact := s.win.DisplayRedactor()
				post(func() {
					if a.closed.Load() || s.run.Peek() != e || !ok {
						return
					}
					s.setRedact(redact)
					if identity.Generation != s.generation.Peek() {
						s.noteRebuild(identity.Generation)
					}
					s.live.Set(true)
				})
				return nil
			}
			if ev.Type == console.EventThinkingDelta {
				return nil
			}
			post(func() {
				if !a.closed.Load() && s.state.Peek() == stateHot && s.run.Peek() == e {
					before := len(s.rows.Peek())
					prevStream := s.stream
					prevStreamText := ""
					if prevStream != nil && prevStream.live != nil {
						prevStreamText = prevStream.live.Peek()
					}
					s.consume(ev)
					if len(s.rows.Peek()) > before {
						if ev.Type == console.EventTextDelta && a.current.Peek() != s.id {
							s.streamUnread = true
						}
						a.markUnreadIfInactive(s)
					} else if ev.Type == console.EventTextDelta && ev.Text != "" {
						if a.current.Peek() != s.id && !s.streamUnread {
							s.streamUnread = true
							a.markUnreadIfInactive(s)
						}
					}
					if ev.Type == console.EventTextDelta && ev.Text != "" {
						a.scheduleSearchRefresh()
					} else if prevStream != nil && s.stream == nil {
						streamChanged := prevStream.live != nil && prevStream.live.Peek() != prevStreamText
						a.flushSearchRefresh(streamChanged)
					}
				}
			})
			return nil
		}
		out, err := s.backend.Submit(ctx, console.SubmitRequest{Code: code, Classification: cls}, emit)
		resolved.Store(true)
		close(finished)
		interrupts.Wait()
		var captured *snapshot
		if !out.SessionClosed && !out.ResetPending && !out.Exit && !a.closed.Load() {
			// A comment that never entered the VM must not wait for a
			// background callback, or revive a previous VM's references.
			if cls.Kind == console.InputCommentOnly && out.Execution.SessionID == "" {
				if previous != nil && previous.Current(s.win) {
					captured = previous
				}
			} else if ctx.Err() == nil {
				captured = takeSnapshot(ctx, s.win)
			} else if _, alive := s.win.LiveVM(); alive && !a.closed.Load() {
				// A soft interruption can leave a live, partially changed VM.
				// Capture it under a fresh bounded deadline, never reuse old data.
				captured = takeSnapshot(context.WithoutCancel(ctx), s.win)
			}
		}
		if !out.Exit {
			if _, ok := s.win.LiveVM(); !ok {
				out.SessionClosed = true
			}
		}
		cancel()
		if a.closed.Load() {
			return
		}
		post(func() {
			if a.closed.Load() || s.state.Peek() != stateHot || s.run.Peek() != e {
				return
			}
			if captured != nil && !captured.Current(s.win) {
				captured = nil
				if id, ok := s.win.LiveVM(); ok {
					out.SessionID, out.VMGeneration = id.SessionID, id.Generation
				} else {
					out.SessionClosed = true
				}
			}
			if out.SessionClosed || out.Exit || out.ResetPending {
				captured = nil
			}
			s.snapshot.Set(captured)
			s.finish(out, err)
			a.flushSearchRefresh(false)
			if s.unread.Peek() == 0 {
				a.markUnreadIfInactive(s)
			}
			if out.Exit {
				s.state.Set(stateClosed)
			} else {
				a.flushPendingFollowups(s)
			}
			a.persistState()
		})
	}()
}

func (s *sheet) stop() {
	if e := s.run.Peek(); e != nil {
		if !e.stopping.Peek() {
			e.stopping.Set(true)
			// Safe Human Takeover (#455/#457): immediately revoke any pending GUI
			// & cross-task approvals/interactions, stop subsequent Agent dispatches,
			// and unwind the floor cleanly without touching user drafts.
			s.clearAllInteractions()
			if s.ws != nil {
				s.ws.revokePendingSubagentApprovals(s, "revoked by human takeover")
			}
			if s.win != nil {
				s.win.RequestTakeover()
			}
			e.cancel()
			return
		}
		select {
		case e.escalate <- struct{}{}:
		default:
		}
	}
}

func (s *sheet) finish(out console.SubmitOutcome, err error) {
	stopping := s.run.Peek().stopping.Peek()
	if out.SessionClosed || out.ResetPending || out.Exit {
		s.live.Set(false)
	}
	s.run.Set(nil)
	s.runningAI = false
	s.clearAllInteractions()
	s.endStream()
	s.breakSpeakerSegment()
	if !out.Exit {
		s.refreshStatus()
		s.syncFileDiffsFromTracker()
	}
	s.popTailKind("busy")
	if err != nil && !errors.Is(err, context.Canceled) {
		safeErr := s.safeErrorMessage(err.Error())
		s.number++
		s.appendRow(&row{id: s.number, kind: "error", caption: "错误", text: safeErr, detached: true})
		if s.ws != nil {
			s.ws.bumpSearchRevIfActive()
		}
		if s.comment && s.modelError.Peek() == "" {
			s.modelError.Set(safeErr)
		}
	}
	s.suppressPromptAutoFocus = false
	// Finalize any still-running execution step metadata without mutating history.
	finalStatus := traceStatusDone
	if stopping || errors.Is(err, context.Canceled) {
		finalStatus = traceStatusCanceled
	} else if err != nil {
		finalStatus = traceStatusFailed
	}
	now := time.Now()
	for id, st := range s.activeExecs {
		if st.status == traceStatusRunning {
			st.status = finalStatus
			if st.duration == 0 && !st.startedAt.IsZero() {
				st.duration = max(time.Since(st.startedAt), time.Millisecond)
			}
		}
		delete(s.activeExecs, id)
	}
	if st := s.activeHumanExec; st != nil {
		if st.status == traceStatusRunning {
			st.status = finalStatus
			if st.duration == 0 && !st.startedAt.IsZero() {
				st.duration = max(now.Sub(st.startedAt), time.Millisecond)
			}
		}
		s.activeHumanExec = nil
	}
	s.activeQuestion = nil
	s.activeQuestionToolReceipts = false
	if s.traceRev != nil {
		s.traceRev.Update(func(n int) int { return n + 1 })
	}
	if !out.Exit {
		s.applyPendingModelSelection()
	}
	switch {
	case out.Exit:
		s.ended.Set(true)
		s.state.Set(stateClosed)
		s.archivedBindings = nil
		s.filteredEnvKeys = nil
		s.recovery.Set(nil)
		s.append("note", "结束", "窗口已关闭")
		// Events posted by the worker were consumed before finish. Purge any
		// prior archive and close the host session asynchronously without
		// mutating sheet pointers off the UI thread.
		closeHook, release, lease, legacyLease := s.closeHook, s.release, s.sessionLease, s.legacySessionLease
		s.closeHook = nil
		s.archiveHook = nil
		s.sessionLease = nil
		s.legacySessionLease = nil
		s.legacyArchiveKey = host.SessionKey{}
		s.legacyPresets = nil
		go func() {
			if closeHook != nil {
				_ = closeHook()
			} else if release != nil {
				release()
			}
			lease.Release()
			legacyLease.Release()
		}()
	case out.SessionClosed:
		s.append("note", "中断", "执行环境已关闭，下一次提交会创建新环境。")
	case out.ResetPending:
		s.append("note", "重置", "宿主已安排重置，请勿继续引用旧结果。")
	case out.VMGeneration > s.generation.Peek():
		s.append("note", "重置", "已切换到新的执行环境。")
	case stopping:
		msg := "已安全接管，执行环境与已有变量已保留。"
		if diffs := s.fileDiffs.Peek(); len(diffs) > 0 {
			var paths []string
			for _, d := range diffs {
				paths = append(paths, fmt.Sprintf("%s (%s)", d.Path, d.ChangeType))
			}
			msg += " 中断前已发生外部文件变更：" + strings.Join(paths, "、")
		}
		if s.win != nil {
			if wg := s.win.WriteGuard(); wg != nil {
				if muts := wg.RecentMutations(); len(muts) > 0 {
					var subPaths []string
					for _, m := range muts {
						if m.Owner != "" && m.Owner != "user" && m.Owner != "parent" {
							disp := m.DisplayPath
							if disp == "" {
								disp = m.Path
							}
							subPaths = append(subPaths, fmt.Sprintf("[%s] %s (%s)", m.Owner, disp, m.ChangeType))
						}
					}
					if len(subPaths) > 0 {
						msg += " 子任务已产生写入：" + strings.Join(subPaths, "、")
					}
				}
			}
		}
		if s.ws != nil {
			if running := s.ws.runningSubagentSummariesForSheet(s); len(running) > 0 {
				msg += " 仍在运行的后台子任务：" + strings.Join(running, "、")
			}
		}
		s.append("note", "停止", msg)
	}
	if out.VMGeneration > 0 {
		s.generation.Set(out.VMGeneration)
	}
	if !out.Exit {
		s.append("prompt", "", "")
	}
}

func (r *row) expired(p *sheet) bool {
	if r != nil && (r.archivedReplay || (r.card != nil && r.card.snapshotOnly)) {
		return true
	}
	return r.generation != 0 && (!p.live.Get() || p.generation.Get() != r.generation)
}

func (r *row) display(p *sheet) string {
	if r.closedText != "" && p.ended.Get() {
		return r.closedText
	}
	if r.archived != "" {
		if r.expired(p) {
			return r.archived
		}
		view := p.snapshot.Get()
		if view == nil || !slices.ContainsFunc(view.Results, func(ref window.ResultReference) bool { return ref.Turn == r.turn && ref.Name == r.caption }) {
			return r.archived
		}
	}
	return r.text
}

func (s *sheet) noteRebuild(generation int) {
	s.generation.Set(generation)
	rs := s.rows.Peek()
	if len(rs) == 0 {
		return
	}
	s.number++
	i := len(rs) - 1
	if i > 0 && rs[i].kind == "busy" {
		i--
	}
	note := &row{id: s.number, kind: "note", caption: "重建", text: "已创建新的执行环境。"}
	next := append(rs[:i:i], note)
	s.commitFullMutation(append(next, rs[i:]...))
	if s.ws != nil {
		s.ws.bumpSearchRevIfActive()
	}
}

func (s *sheet) refreshStatus() {
	if s.ended.Peek() || s.state.Peek() != stateHot || s.win == nil {
		return
	}
	if view := s.snapshot.Peek(); view != nil && s.run.Peek() == nil && !view.Current(s.win) {
		s.snapshot.Set(nil)
		id, ok := s.win.LiveVM()
		s.live.Set(ok)
		if ok {
			s.generation.Set(id.Generation)
		}
	}
	if dir := s.win.WorkDir(); dir != "" {
		s.cwd.Set(dir)
		s.win.RefreshProjectContext(dir)
	}
	if s.projectCtxSummary != nil {
		s.projectCtxSummary.Set(formatProjectContextSummary(s.win))
	}
	if s.approvalSummary != nil && s.approvalSummary.Peek() == "" {
		s.approvalSummary.Set(formatApprovalSummary(s.boundary, false))
	}
	if d := s.win.Doro(); d != nil {
		model := d.Status().Model
		if model != s.model.Peek() {
			s.model.Set(model)
			s.modelRevision.Update(func(n int) int { return n + 1 })
		}
	}
	s.syncParticipantsFromWindow()
}

func (s *sheet) endStream() {
	if s.stream != nil {
		r := s.stream
		r.done.Set(true)
		if r.searchCache.valid {
			if r.searchCache.redactRev == s.redactRev && r.live != nil && r.searchCache.liveSnap == r.live.Peek() {
				r.searchCache.frozen = true
			} else {
				r.searchCache = rowSearchCache{}
			}
		}
		s.stream = nil
	}
}

// Apply the originating VM's policy after formatting, before retaining
// any presentation string for the transcript, inspector or clipboard.
func (s *sheet) resultText(text string) string {
	text = strings.ReplaceAll(console.StripANSI(text), "\x1b", "\\x1b")
	if s.redact != nil {
		return s.redact(text)
	}
	return text
}

func (s *sheet) consume(ev console.WindowEvent) {
	if ev.Type == console.EventTextDelta && ev.Text != "" {
		vmGen := ev.VMGeneration
		defaultActor := ""
		if strings.TrimSpace(ev.Actor) == "" && ev.ActorKind == console.ActorUnknown && s.comment {
			defaultActor = s.activeRecipient()
		}
		actor := strings.TrimSpace(ev.Actor)
		if actor == "" {
			actor = defaultActor
		}
		late := s.isEventStale(ev, vmGen)
		detached := ev.Detached || late
		if s.stream != nil {
			sameStream := !detached && !s.stream.detached && !s.stream.late &&
				s.stream.actor == actor &&
				s.stream.floorDepth == ev.FloorDepth &&
				(s.stream.sessionID == "" || ev.SessionID == "" || s.stream.sessionID == ev.SessionID) &&
				(s.stream.vmGeneration == 0 || vmGen == 0 || s.stream.vmGeneration == vmGen)
			if !sameStream {
				s.endStream()
			}
		}
		if s.stream == nil {
			s.number++
			caption := actor
			if caption == "" {
				caption = console.DefaultAgentRecipient
			}
			st := &row{id: s.number, kind: "markdown", caption: caption, filter: s.redact, live: ui.NewSignal(""), done: ui.NewSignal(false)}
			s.stampRowAttribution(st, ev, defaultActor, console.ActorAgent, detached)
			s.stream = st
			s.beforeBusy(s.stream)
		}
		s.stream.live.Set(s.stream.live.Peek() + ev.Text)
		if detached {
			s.endStream()
		}
		return
	}
	renderer := s.win.Renderer()
	write := func(kind, label, text string, init ...func(*row)) *row {
		if text == "" {
			return nil
		}
		s.endStream()
		s.number++
		if kind != "tool" && kind != "reply" {
			text = console.StripANSI(text)
		}
		r := &row{id: s.number, kind: kind, caption: label, text: text}
		for _, fn := range init {
			if fn != nil {
				fn(r)
			}
		}
		s.beforeBusy(r)
		return r
	}
	switch ev.Type {
	case console.EventToolCallStart:
		s.endStream()
		s.number++
		actor := strings.TrimSpace(ev.Actor)
		caption := actor
		if caption == "" {
			caption = console.DefaultAgentRecipient
		}
		r := &row{
			id:        s.number,
			kind:      "tool",
			caption:   caption,
			text:      ev.Code,
			startedAt: ev.Timestamp,
			status:    traceStatusRunning,
			eventID:   fmt.Sprintf("exec:%d", s.number),
		}
		s.stampRowAttribution(r, ev, "", console.ActorAgent, false)
		if r.startedAt.IsZero() {
			r.startedAt = time.Now()
		}
		if ev.ToolCall != nil && ev.ToolCall.CallID != "" {
			r.callID = ev.ToolCall.CallID
			r.eventID = fmt.Sprintf("call:%d:%s", r.id, ev.ToolCall.CallID)
			if s.activeExecs == nil {
				s.activeExecs = map[string]*row{}
			}
			s.activeExecs[r.callID] = r
		}
		s.beforeBusy(r)
	case console.EventInput:
		if ev.FloorDepth > 0 {
			write("reply", "user", ev.Code, func(r *row) {
				s.stampRowAttribution(r, ev, "user", console.ActorHuman, false)
				if s.activeHumanExec != nil && len(s.activeExecs) == 0 {
					r.parentEventID = s.activeHumanExec.eventID
				}
			})
		}
	case console.EventStreamRetry:
		s.breakSpeakerSegment()
		if ev.StreamRetry != nil && ev.StreamRetry.HadPartialOutput {
			write("note", "重试", "上一段输出未完成，正在重试。", func(r *row) {
				r.detached = true
			})
		}
	case console.EventTurnEnd:
		if end := ev.TurnEnd; end != nil {
			s.lastEnd = end
			s.answerDisplayed = end.FinalText != "" && end.StopReason == agent.StopCompleted && end.Error == ""
			if s.stream != nil && s.answerDisplayed && s.stream.live.Peek() != end.FinalText {
				s.stream.live.Set(end.FinalText)
			}
			if s.stream == nil && end.FinalText != "" {
				defaultActor := ""
				if strings.TrimSpace(ev.Actor) == "" && ev.ActorKind == console.ActorUnknown && s.comment {
					defaultActor = s.activeRecipient()
				}
				caption := strings.TrimSpace(ev.Actor)
				if caption == "" {
					caption = defaultActor
				}
				if caption == "" {
					caption = console.DefaultAgentRecipient
				}
				if hasDeepFence(end.FinalText) {
					s.number++
					r := &row{id: s.number, kind: "markdown", caption: caption, filter: s.redact, live: ui.NewSignal(end.FinalText), done: ui.NewSignal(true)}
					s.stampRowAttribution(r, ev, defaultActor, console.ActorAgent, false)
					s.beforeBusy(r)
				} else {
					write("reply", caption, end.FinalText, func(r *row) {
						s.stampRowAttribution(r, ev, defaultActor, console.ActorAgent, false)
					})
				}
			}
			s.endStream()
			s.breakSpeakerSegment()
			if end.Error != "" {
				safeErr := s.safeErrorMessage(end.Error)
				write("error", "错误", safeErr, func(r *row) {
					r.detached = true
					r.canceled = end.StopReason == agent.StopCanceled
				})
				switch end.StopReason {
				case agent.StopCanceled, agent.StopMaxTurns, agent.StopBudgetExhausted, agent.StopPermissionDenied:
					// User cancellation, permission denial, or execution budgets are not model/network outages.
				default:
					s.modelError.Set(safeErr)
				}
			} else if end.StopReason == agent.StopCompleted {
				s.modelError.Set("")
			}
			write("note", "提示", end.Notice, func(r *row) {
				r.detached = true
			})
		} else {
			s.breakSpeakerSegment()
		}
	case console.EventAskPrompt:
		if ev.AskPrompt != nil {
			caption := "追问"
			if ev.AskPrompt.Secret {
				caption = "密文追问"
			}
			qText := ev.AskPrompt.Question
			if s.redact != nil {
				qText = s.redact(qText)
			}
			write("note", caption, qText, func(r *row) {
				s.stampRowAttribution(r, ev, strings.TrimSpace(ev.AskPrompt.FromActor), console.ActorAgent, false)
				if s.activeHumanExec != nil && len(s.activeExecs) == 0 {
					r.parentEventID = s.activeHumanExec.eventID
				}
			})
		}
	case console.EventActionApprovalReply:
		if ev.ActionApprovalReply != nil && ev.ActionApprovalReply.Decision == approval.DenyOnce {
			reason := strings.TrimSpace(ev.ActionApprovalReply.Reason)
			msg := "已拒绝该宿主操作。"
			if reason != "" {
				msg = fmt.Sprintf("已拒绝该宿主操作（%s）。", s.safeErrorMessage(reason))
			}
			write("note", "授权", msg, func(r *row) {
				if s.activeHumanExec != nil && len(s.activeExecs) == 0 {
					r.parentEventID = s.activeHumanExec.eventID
				}
			})
		}
	case console.EventPermissionReply:
		if ev.PermissionReply != nil && ev.PermissionReply.Decision == agent.PermissionDeny {
			canceledActiveExec := false
			write("note", "授权", "已拒绝这次执行。", func(r *row) {
				if ev.PermissionReply.CallID == "" {
					return
				}
				r.callID = ev.PermissionReply.CallID
				if st := s.activeExecs[r.callID]; st != nil {
					r.parentEventID = st.eventID
					st.status = traceStatusCanceled
					if st.duration == 0 && !st.startedAt.IsZero() {
						st.duration = max(time.Since(st.startedAt), time.Millisecond)
					}
					delete(s.activeExecs, r.callID)
					s.tailIncrementalOK = false
					canceledActiveExec = true
				}
			})
			if canceledActiveExec && s.traceRev != nil {
				s.traceRev.Update(func(n int) int { return n + 1 })
			}
		}
	case console.EventToolCallResult:
		t := ev.ToolResult
		if t == nil {
			return
		}
		var owner *row
		callID := t.CallID
		parentEventID := ""
		if callID != "" && s.activeExecs != nil {
			owner = s.activeExecs[callID]
			if owner != nil {
				parentEventID = owner.eventID
			}
			delete(s.activeExecs, callID)
		} else if ev.FloorDepth == 0 && ev.Actor == "user" && s.activeHumanExec != nil {
			owner = s.activeHumanExec
			parentEventID = owner.eventID
		}
		dur := ev.Duration
		if dur <= 0 && owner != nil && !owner.startedAt.IsZero() {
			if !ev.Timestamp.IsZero() && ev.Timestamp.After(owner.startedAt) {
				dur = ev.Timestamp.Sub(owner.startedAt)
			} else {
				dur = time.Since(owner.startedAt)
			}
		}
		isCanceled := t.Error != nil && (t.Error.Status == "interrupted" || t.Error.Status == "canceled")
		if owner != nil {
			if dur > 0 {
				owner.duration = dur
			}
			if isCanceled {
				owner.status = traceStatusCanceled
			} else if t.IsError || t.Error != nil {
				owner.status = traceStatusFailed
			} else if owner.status == traceStatusRunning {
				owner.status = traceStatusDone
			}
			if ev.TurnIndex > 0 {
				owner.turnLabel = fmt.Sprintf("_%d", ev.TurnIndex)
			}
			if ev.ShowIndex > 0 {
				owner.turn = int64(ev.ShowIndex)
			}
			if ev.Receipts != nil && ev.Receipts.Total > 0 {
				owner.receipts = ev.Receipts
				if callID != "" && s.activeQuestion != nil {
					s.activeQuestionToolReceipts = true
				}
			}
			if len(ev.FileDiffs) > 0 {
				owner.fileDiffs = slices.Clone(ev.FileDiffs)
			}
			if s.traceRev != nil {
				s.traceRev.Update(func(n int) int { return n + 1 })
			}
		} else if callID == "" && ev.FloorDepth == 0 && ev.Actor == "user" && s.activeQuestion != nil && ev.Receipts != nil && ev.Receipts.Total > 0 && !s.activeQuestionToolReceipts {
			s.activeQuestion.receipts = ev.Receipts
			if s.traceRev != nil {
				s.traceRev.Update(func(n int) int { return n + 1 })
			}
		}
		if len(ev.FileDiffs) > 0 {
			if !s.syncFileDiffsMetadataFromTracker() {
				s.mergeFileDiffs(ev.FileDiffs)
			}
		}
		attachMeta := func(r *row) {
			r.callID = callID
			r.parentEventID = parentEventID
			r.duration = dur
		}
		write("log", "日志", renderer.RenderLogs(0, t.Logs, t.LogsTruncated, t.LogsDropped, false), attachMeta)
		duplicate := s.comment && s.answerDisplayed && ev.FloorDepth == 0 && ev.Actor == "user" && s.lastEnd != nil && !t.IsError && t.Error == nil
		if t.HasResult && !duplicate {
			label := "结果"
			if ev.TurnIndex > 0 {
				label = fmt.Sprintf("_%d", ev.TurnIndex)
			}
			opts := console.ResultRenderOptions{IsUndefined: t.IsUndefined, IsNull: t.IsNull, TurnIndex: ev.TurnIndex, ShowIndex: ev.ShowIndex, Preview: t.Preview, Truncated: t.Truncated}
			text, hidden := renderer.RenderResult(t.Result, opts)
			write("result", label, s.resultText(text), attachMeta, func(r *row) {
				if !t.Preview && !t.Truncated && !t.IsError && t.Error == nil {
					r.card = s.resultCard(t.Result)
				}
				if ev.TurnIndex > 0 || ev.ShowIndex > 0 {
					r.turn = int64(ev.ShowIndex)
					if ev.TurnIndex > 0 {
						r.generation = s.generation.Peek()
					}
					if hidden > 0 {
						if ev.TurnIndex > 0 {
							opts.TurnIndex = 0
							archived, _ := renderer.RenderResult(t.Result, opts)
							r.archived = s.resultText(archived)
						}
						opts.ShowIndex = 0
						closed, _ := renderer.RenderResult(t.Result, opts)
						r.closedText = s.resultText(closed)
					}
				}
			})
		}
		if e := t.Error; e != nil {
			renderedErr := renderer.RenderError(console.ErrorInfo{Message: e.Message, Status: e.Status, Source: ev.SourceCode, Filename: e.Filename, Line: e.Line, Column: e.Column, Stack: e.Stack}, 0)
			write("error", "错误", s.safeErrorMessage(renderedErr), attachMeta, func(r *row) {
				r.canceled = isCanceled
			})
			if s.comment && ev.FloorDepth == 0 && s.modelError.Peek() == "" && (s.lastEnd == nil || s.lastEnd.StopReason != agent.StopCanceled) {
				s.modelError.Set(s.safeErrorMessage(e.Message))
			}
		}
		write("note", "提示", t.DisplayNotice(), attachMeta)
	case console.EventBackgroundLogs:
		if l := ev.BackgroundLogs; l != nil {
			// Detached background logs carry no causal CallID and must never be
			// folded into an unrelated execution step.
			write("log", "后台", renderer.RenderLogs(0, l.Entries, l.Truncated, l.Dropped, true), func(r *row) {
				r.detached = true
				s.stampRowAttribution(r, ev, "", console.ActorAgent, true)
			})
		}
	case console.EventSystemNotice:
		s.breakSpeakerSegment()
		write("note", "提示", strings.TrimSpace(ev.Notice), func(r *row) {
			r.detached = true
		})
	}
}
func (s *sheet) commitTailMutation(oldRows, nextRows []*row, dirtyIdx int) {
	if !sameSliceHeader(oldRows, s.lastManagedRows) {
		s.tailIncrementalOK = false
	}
	s.rowGen++
	s.lastManagedRows = nextRows
	if s.tailIncrementalOK {
		if dirtyIdx < s.tailDirtyFrom {
			s.tailDirtyFrom = dirtyIdx
		}
		if s.tailDirtyFrom < s.tailRowStart {
			s.tailIncrementalOK = false
		}
	}
	s.rows.Set(nextRows)
}

func (s *sheet) commitFullMutation(nextRows []*row) {
	s.rowGen++
	s.lastManagedRows = nextRows
	s.tailIncrementalOK = false
	s.rows.Set(nextRows)
}

func (s *sheet) appendRow(r *row) {
	oldRows := s.rows.Peek()
	next := append(oldRows, r)
	s.commitTailMutation(oldRows, next, len(oldRows))
}

func (s *sheet) popTailKind(kind string) {
	oldRows := s.rows.Peek()
	if len(oldRows) == 0 || oldRows[len(oldRows)-1] == nil || oldRows[len(oldRows)-1].kind != kind {
		return
	}
	oldRows[len(oldRows)-1] = nil
	next := oldRows[:len(oldRows)-1]
	s.commitTailMutation(oldRows, next, len(next))
}

func (s *sheet) beforeBusy(r *row) {
	oldRows := s.rows.Peek()
	if len(oldRows) > 0 && oldRows[len(oldRows)-1] != nil && oldRows[len(oldRows)-1].kind == "busy" {
		tail := oldRows[len(oldRows)-1]
		next := append(oldRows, tail)
		next[len(next)-2] = r
		s.commitTailMutation(oldRows, next, len(next)-2)
	} else {
		next := append(oldRows, r)
		s.commitTailMutation(oldRows, next, len(oldRows))
	}
	if r != nil && r != s.stream && r.kind != "prompt" && r.kind != "busy" && s.ws != nil {
		s.ws.bumpSearchRevIfActive()
	}
}

// beforeTail keeps trailing active rows (busy indicator or active prompt) at
// the end when asynchronous show_view or settled form rows arrive.
func (s *sheet) beforeTail(r *row) {
	oldRows := s.rows.Peek()
	if len(oldRows) > 0 && isTrailingIndicatorRow(oldRows[len(oldRows)-1]) {
		tail := oldRows[len(oldRows)-1]
		next := append(oldRows, tail)
		next[len(next)-2] = r
		s.commitTailMutation(oldRows, next, len(next)-2)
	} else {
		next := append(oldRows, r)
		s.commitTailMutation(oldRows, next, len(oldRows))
	}
	if r != nil && r.kind != "prompt" && r.kind != "busy" && s.ws != nil {
		s.ws.bumpSearchRevIfActive()
	}
}
