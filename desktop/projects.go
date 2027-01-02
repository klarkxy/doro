package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/host"
)

func newUniqueWindowID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return fmt.Sprintf("win_%x_%s", time.Now().UnixNano(), hex.EncodeToString(buf[:]))
	}
	return fmt.Sprintf("win_%x", time.Now().UnixNano())
}

const (
	desktopStateVersion = 1
	archiveScopeVersion = 2
)

// capabilityBoundary captures the security and resource boundary governing a
// project's session archives (aligned with #326). Changes to workspace roots,
// primary workdir, host_caps, capabilities, trust mode, workdir confinement,
// guardrails, local modules dir, or MCP targets produce a distinct namespace so
// narrower/different scopes never load or overwrite another boundary's archive.
type capabilityBoundary struct {
	Version        int      `json:"version"`
	PrimaryWorkDir string   `json:"primary_workdir"`
	WorkDirs       []string `json:"workdirs,omitempty"`
	HostCaps       []string `json:"host_caps,omitempty"`
	LegacyPresets  []string `json:"presets,omitempty"`
	Capabilities   []string `json:"capabilities,omitempty"`
	TrustMode      bool     `json:"trust_mode"`
	ConfineWorkDir bool     `json:"confine_workdir"`
	GuardrailsHash string   `json:"guardrails_hash,omitempty"`
	ModulesDir     string   `json:"modules_dir,omitempty"`
	MCPDigest      string   `json:"mcp_digest,omitempty"`
}

// mapLegacyPresetsToHostCaps maps known pre-v0.1 desktop preset names to their
// exact normalized HostCaps equivalents without widening privileges. Unknown
// presets return ok=false so they stay isolated.
func mapLegacyPresetsToHostCaps(presets []string) ([]string, bool) {
	norm := normalizeUniqueList(presets)
	if len(norm) == 0 {
		return nil, false
	}
	var hasCoding, hasReadOnly bool
	for _, p := range norm {
		switch p {
		case "coding":
			hasCoding = true
		case "readonly":
			hasReadOnly = true
		default:
			return nil, false
		}
	}
	if hasCoding && hasReadOnly {
		return nil, false
	}
	if hasCoding {
		return normalizeUniqueList([]string{"fs", "exec", "env"}), true
	}
	if hasReadOnly {
		return []string{"fs:read"}, true
	}
	return nil, false
}

func defaultBoundaryForDir(dir string) capabilityBoundary {
	canon := canonicalProjectDir(dir)
	b := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: canon,
		WorkDirs:       []string{canon},
	}
	return b.normalize()
}

func canonicalProjectDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	return host.ResolveWorkspaceDir(dir)
}

func foldPathKey(p string) string {
	s := filepath.ToSlash(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(s)
	}
	return s
}

func normalizedPathKey(dir string) string {
	return foldPathKey(canonicalProjectDir(dir))
}

func projectIDForDir(dir string) string {
	key := normalizedPathKey(dir)
	sum := sha256.Sum256([]byte(key))
	return "proj_" + hex.EncodeToString(sum[:8])
}

func (b capabilityBoundary) normalize() capabilityBoundary {
	out := b
	if out.Version == 0 {
		out.Version = archiveScopeVersion
	}
	out.PrimaryWorkDir = canonicalProjectDir(out.PrimaryWorkDir)
	seenDirs := map[string]struct{}{}
	var dirs []string
	addDir := func(raw string) {
		c := canonicalProjectDir(raw)
		if c == "" {
			return
		}
		k := normalizedPathKey(c)
		if _, dup := seenDirs[k]; dup {
			return
		}
		seenDirs[k] = struct{}{}
		dirs = append(dirs, c)
	}
	if out.PrimaryWorkDir != "" {
		addDir(out.PrimaryWorkDir)
	}
	for _, d := range out.WorkDirs {
		addDir(d)
	}
	if len(dirs) > 1 {
		rest := dirs[1:]
		slices.SortFunc(rest, func(a, b string) int {
			return strings.Compare(normalizedPathKey(a), normalizedPathKey(b))
		})
	}
	out.WorkDirs = dirs
	if out.PrimaryWorkDir == "" && len(dirs) > 0 {
		out.PrimaryWorkDir = dirs[0]
	}
	out.HostCaps = normalizeUniqueList(out.HostCaps)
	out.LegacyPresets = normalizeUniqueList(out.LegacyPresets)
	out.Capabilities = normalizeUniqueList(out.Capabilities)
	out.GuardrailsHash = strings.TrimSpace(out.GuardrailsHash)
	if out.ModulesDir != "" {
		out.ModulesDir = canonicalProjectDir(out.ModulesDir)
	}
	out.MCPDigest = strings.TrimSpace(out.MCPDigest)
	return out
}

func normalizeUniqueList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	slices.Sort(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func (b capabilityBoundary) fingerprint() string {
	n := b.normalize()
	type canonical struct {
		Version        int      `json:"v"`
		PrimaryWorkDir string   `json:"p"`
		WorkDirs       []string `json:"w,omitempty"`
		HostCaps       []string `json:"hc,omitempty"`
		LegacyPresets  []string `json:"pr,omitempty"`
		Capabilities   []string `json:"c,omitempty"`
		TrustMode      bool     `json:"t"`
		ConfineWorkDir bool     `json:"cf"`
		GuardrailsHash string   `json:"g,omitempty"`
		ModulesDir     string   `json:"m,omitempty"`
		MCPDigest      string   `json:"mcp,omitempty"`
	}
	c := canonical{
		Version:        n.Version,
		PrimaryWorkDir: normalizedPathKey(n.PrimaryWorkDir),
		HostCaps:       n.HostCaps,
		LegacyPresets:  n.LegacyPresets,
		Capabilities:   n.Capabilities,
		TrustMode:      n.TrustMode,
		ConfineWorkDir: n.ConfineWorkDir,
		GuardrailsHash: n.GuardrailsHash,
		ModulesDir:     normalizedPathKey(n.ModulesDir),
		MCPDigest:      n.MCPDigest,
	}
	if len(n.WorkDirs) > 0 {
		c.WorkDirs = make([]string, len(n.WorkDirs))
		for i, d := range n.WorkDirs {
			c.WorkDirs[i] = normalizedPathKey(d)
		}
	}
	raw, _ := json.Marshal(c)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

func (b capabilityBoundary) namespace() string {
	return fmt.Sprintf("desk_v%d_%s", archiveScopeVersion, b.fingerprint())
}

func (b capabilityBoundary) summary() string {
	n := b.normalize()
	var parts []string
	if n.TrustMode {
		parts = append(parts, "信任模式")
	} else {
		parts = append(parts, "标准模式")
	}
	if n.ConfineWorkDir {
		parts = append(parts, "限定工作区")
	}
	if len(n.HostCaps) > 0 {
		parts = append(parts, "宿主能力:"+strings.Join(n.HostCaps, ","))
	} else if len(n.LegacyPresets) > 0 {
		parts = append(parts, "旧版预设:"+strings.Join(n.LegacyPresets, ","))
	} else if len(n.Capabilities) > 0 {
		parts = append(parts, "能力:"+strings.Join(n.Capabilities, ","))
	} else {
		parts = append(parts, "纯JS")
	}
	if n.ModulesDir != "" {
		parts = append(parts, "模块目录")
	}
	if n.GuardrailsHash != "" {
		parts = append(parts, "自定义防护")
	}
	if n.MCPDigest != "" {
		parts = append(parts, "MCP")
	}
	return strings.Join(parts, " · ")
}

func describeBoundaryDiff(prev, cur capabilityBoundary) []string {
	a, b := prev.normalize(), cur.normalize()
	var diffs []string
	if normalizedPathKey(a.PrimaryWorkDir) != normalizedPathKey(b.PrimaryWorkDir) {
		diffs = append(diffs, fmt.Sprintf("主工作区变更：%s -> %s", filepath.ToSlash(a.PrimaryWorkDir), filepath.ToSlash(b.PrimaryWorkDir)))
	}
	if !equalNormalizedPaths(a.WorkDirs, b.WorkDirs) {
		diffs = append(diffs, "授权工作区集合变更")
	}
	if a.TrustMode != b.TrustMode {
		diffs = append(diffs, fmt.Sprintf("信任模式变更：%t -> %t", a.TrustMode, b.TrustMode))
	}
	if a.ConfineWorkDir != b.ConfineWorkDir {
		diffs = append(diffs, fmt.Sprintf("工作区路径限制变更：%t -> %t", a.ConfineWorkDir, b.ConfineWorkDir))
	}
	if !slices.Equal(a.Capabilities, b.Capabilities) {
		diffs = append(diffs, fmt.Sprintf("能力集合变更：[%s] -> [%s]", strings.Join(a.Capabilities, ", "), strings.Join(b.Capabilities, ", ")))
	}
	if !slices.Equal(a.HostCaps, b.HostCaps) {
		diffs = append(diffs, fmt.Sprintf("宿主能力变更：[%s] -> [%s]", strings.Join(a.HostCaps, ", "), strings.Join(b.HostCaps, ", ")))
	}
	if !slices.Equal(a.LegacyPresets, b.LegacyPresets) {
		diffs = append(diffs, fmt.Sprintf("旧版预设变更：[%s] -> [%s]", strings.Join(a.LegacyPresets, ", "), strings.Join(b.LegacyPresets, ", ")))
	}
	if a.GuardrailsHash != b.GuardrailsHash {
		diffs = append(diffs, "路径防护规则变更")
	}
	if normalizedPathKey(a.ModulesDir) != normalizedPathKey(b.ModulesDir) {
		diffs = append(diffs, "本地模块目录变更")
	}
	if a.MCPDigest != b.MCPDigest {
		diffs = append(diffs, "下游 MCP 服务配置变更")
	}
	if len(diffs) == 0 && a.fingerprint() != b.fingerprint() {
		diffs = append(diffs, "归档作用域版本或边界指纹变更")
	}
	return diffs
}

func equalNormalizedPaths(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if normalizedPathKey(a[i]) != normalizedPathKey(b[i]) {
			return false
		}
	}
	return true
}

type projectRecord struct {
	ID        string
	Dir       string
	Boundary  capabilityBoundary
	Collapsed *ui.Signal[bool]
}

// disambiguateProjectLabels assigns concise human labels to projects.
// Unique directory basenames show as their basename (e.g. "doro"); colliding
// basenames (e.g. "/a/app" and "/b/app") expand with the shortest unique
// trailing path segments ("a/app" vs "b/app") so users can always tell them apart.
func disambiguateProjectLabels(projects []*projectRecord) map[string]string {
	labels := make(map[string]string, len(projects))
	byBase := make(map[string][]*projectRecord, len(projects))
	for _, p := range projects {
		base := filepath.Base(p.Dir)
		if base == "" || base == "." || base == string(filepath.Separator) {
			base = filepath.ToSlash(p.Dir)
		}
		byBase[strings.ToLower(base)] = append(byBase[strings.ToLower(base)], p)
	}
	for _, group := range byBase {
		if len(group) == 1 {
			p := group[0]
			base := filepath.Base(p.Dir)
			if base == "" || base == "." || base == string(filepath.Separator) {
				base = filepath.ToSlash(p.Dir)
			}
			labels[p.ID] = base
			continue
		}
		partsByID := make(map[string][]string, len(group))
		maxDepth := 0
		for _, p := range group {
			slash := strings.Trim(filepath.ToSlash(p.Dir), "/")
			parts := strings.Split(slash, "/")
			partsByID[p.ID] = parts
			if len(parts) > maxDepth {
				maxDepth = len(parts)
			}
		}
		for _, p := range group {
			parts := partsByID[p.ID]
			chosen := filepath.ToSlash(p.Dir)
			for depth := 2; depth <= maxDepth; depth++ {
				cand := tailPath(parts, depth)
				unique := true
				for _, other := range group {
					if other.ID == p.ID {
						continue
					}
					if strings.EqualFold(tailPath(partsByID[other.ID], depth), cand) {
						unique = false
						break
					}
				}
				if unique {
					chosen = cand
					break
				}
			}
			labels[p.ID] = chosen
		}
	}
	return labels
}

func tailPath(parts []string, depth int) string {
	if depth >= len(parts) {
		return strings.Join(parts, "/")
	}
	return strings.Join(parts[len(parts)-depth:], "/")
}

type persistedProject struct {
	ID       string             `json:"id"`
	Dir      string             `json:"dir"`
	Boundary capabilityBoundary `json:"boundary"`
}

type persistedWindow struct {
	ID                  string                `json:"id"`
	ProjectID           string                `json:"project_id"`
	Title               string                `json:"title"`
	TitleSource         titleSource           `json:"title_source"`
	State               windowState           `json:"state"`
	SessionKey          host.SessionKey       `json:"session_key"`
	Boundary            capabilityBoundary    `json:"boundary"`
	BoundaryFingerprint string                `json:"boundary_fingerprint"`
	CWD                 string                `json:"cwd,omitempty"`
	VMGeneration        int                   `json:"vm_generation"`
	TurnCount           int                   `json:"turn_count"`
	LastActiveAt        time.Time             `json:"last_active_at,omitempty"`
	ArchivedAt          time.Time             `json:"archived_at,omitempty"`
	ArchiveReason       host.ArchiveReason    `json:"archive_reason,omitempty"`
	ArchiveSaveFailed   bool                  `json:"archive_save_failed,omitempty"`
	Bindings            []host.BindingSummary `json:"bindings,omitempty"`
	FilteredEnvKeys     []string              `json:"filtered_env_keys,omitempty"`
}

type persistedWorkspaceState struct {
	Version         int                `json:"version"`
	Revision        uint64             `json:"revision,omitempty"`
	NextSeq         int                `json:"next_seq"`
	SelectedProject string             `json:"selected_project,omitempty"`
	ActiveWindowID  string             `json:"active_window_id,omitempty"`
	Projects        []persistedProject `json:"projects,omitempty"`
	Windows         []persistedWindow  `json:"windows,omitempty"`
}

func workspaceStatePath(layoutPath string) string {
	if strings.TrimSpace(layoutPath) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(layoutPath), "workspace.json")
}

func archiveStoreDir(layoutPath string) string {
	if strings.TrimSpace(layoutPath) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(layoutPath), "archives")
}

var (
	errCorruptWorkspaceState     = errors.New("workspace state JSON is corrupt")
	errUnsupportedWorkspaceState = errors.New("unsupported workspace state version")
	errSessionLocked             = errors.New("该窗口已在另一个 doro 实例中打开，请勿同时操作同一会话")
)

func sessionLeasePath(lockDir string, key host.SessionKey) string {
	if strings.TrimSpace(lockDir) == "" {
		return ""
	}
	k := key.Normalize()
	if k.Name == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(k.Namespace + "\x00" + k.Name))
	return filepath.Join(lockDir, ".leases", hex.EncodeToString(sum[:16])+".lock")
}

// loadWorkspaceState performs a strictly read-only parse of workspace.json.
// Returns (nil, nil) only when the file does not exist.
func loadWorkspaceState(path string) (*persistedWorkspaceState, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var st persistedWorkspaceState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("%w: %v", errCorruptWorkspaceState, err)
	}
	if st.Version != desktopStateVersion {
		return nil, fmt.Errorf("%w: %d", errUnsupportedWorkspaceState, st.Version)
	}
	return &st, nil
}

func saveWorkspaceState(path string, st persistedWorkspaceState) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".workspace-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	err = enc.Encode(st)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (a *workspace) ensureProject(dir string, boundary *capabilityBoundary) *projectRecord {
	canon := canonicalProjectDir(dir)
	if canon == "" {
		canon = canonicalProjectDir(a.dir)
	}
	id := projectIDForDir(canon)
	for _, p := range a.projects.Peek() {
		if p.ID == id {
			if boundary != nil {
				p.Boundary = boundary.normalize()
			}
			return p
		}
	}
	b := defaultBoundaryForDir(canon)
	if boundary != nil {
		b = boundary.normalize()
	}
	rec := &projectRecord{
		ID:        id,
		Dir:       canon,
		Boundary:  b,
		Collapsed: ui.NewSignal(false),
	}
	a.projects.Set(append(slices.Clone(a.projects.Peek()), rec))
	return rec
}

func (a *workspace) projectByID(id string) *projectRecord {
	for _, p := range a.projects.Peek() {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (a *workspace) projectLabel(id string) string {
	return projectLabelFromList(a.projects.Peek(), id)
}

func (a *workspace) projectLabelReactive(id string) string {
	return projectLabelFromList(a.projects.Get(), id)
}

func projectLabelFromList(projects []*projectRecord, id string) string {
	labels := disambiguateProjectLabels(projects)
	if label, ok := labels[id]; ok {
		return label
	}
	for _, p := range projects {
		if p.ID == id {
			return filepath.ToSlash(p.Dir)
		}
	}
	return id
}

func (a *workspace) authorizedProjectSet() map[string]*projectRecord {
	list := a.projects.Peek()
	out := make(map[string]*projectRecord, len(list))
	for _, p := range list {
		out[p.ID] = p
	}
	return out
}

// addProject validates that dir exists as a directory, authorizes it in the
// workspace sidebar (deduping canonical paths/symlinks), selects it, and
// persists workspace state.
func (a *workspace) addProject(rawDir string) (*projectRecord, error) {
	trimmed := strings.TrimSpace(rawDir)
	if trimmed == "" {
		return nil, errors.New("请输入项目目录路径")
	}
	canon := canonicalProjectDir(trimmed)
	info, err := os.Stat(canon)
	if err != nil {
		return nil, fmt.Errorf("无法访问目录 %s：%w", trimmed, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s 不是一个目录", trimmed)
	}
	rec := a.ensureProject(canon, nil)
	delete(a.removedProjects, rec.ID)
	a.selectedProject.Set(rec.ID)
	if probed, ok := a.probeProjectBoundary(canon); ok {
		a.updateProjectBoundary(rec.ID, probed)
	} else {
		a.persistState()
	}
	return rec, nil
}

func (a *workspace) selectProject(projectID string) {
	if p := a.projectByID(projectID); p != nil {
		a.selectedProject.Set(p.ID)
		a.persistState()
	}
}

// removeProject revokes a project from the authorized project list and detaches
// its windows. It refuses to remove the final remaining project or a project
// that still has an actively running background execution.
func (a *workspace) removeProject(projectID string) error {
	projects := a.projects.Peek()
	if len(projects) <= 1 {
		return errors.New("至少保留一个项目")
	}
	idx := slices.IndexFunc(projects, func(p *projectRecord) bool { return p.ID == projectID })
	if idx < 0 {
		return errors.New("未找到目标项目")
	}
	for _, s := range a.sheets.Peek() {
		if s.projectID == projectID && s.run.Peek() != nil {
			return errors.New("该项目下仍有窗口正在运行，请先停止后再移除")
		}
	}
	var kept []*sheet
	for _, s := range a.sheets.Peek() {
		if s.projectID != projectID {
			kept = append(kept, s)
			continue
		}
		a.revokePendingSubagentApprovals(s, "project removed")
		if s.state.Peek() == stateHot {
			snapshotSubagentsForArchive(s)
			s.archiveForShutdown()
		}
		cleanupSubagentsOnClose(s.id)
		clearArchivedReplayRows(s.id)
		s.releaseDraftCitations()
		a.removedWindows[s.id] = true
	}
	a.removedProjects[projectID] = true
	nextProjects := slices.Delete(slices.Clone(projects), idx, idx+1)
	a.projects.Set(nextProjects)
	if len(kept) == 0 {
		a.sheets.Set(nil)
		a.selectedProject.Set(nextProjects[0].ID)
		if err := a.addSheetInProject(nextProjects[0].ID); err != nil {
			return err
		}
	} else {
		a.sheets.Set(kept)
		if a.selectedProject.Peek() == projectID {
			a.selectedProject.Set(nextProjects[0].ID)
		}
		if a.sheetByID(a.current.Peek()) == nil {
			a.selectWindow(kept[0].id)
		}
	}
	a.persistState()
	return nil
}

// updateProjectBoundary updates a project's effective capability boundary and
// re-evaluates boundary compatibility for its archived windows.
func (a *workspace) updateProjectBoundary(projectID string, boundary capabilityBoundary) {
	p := a.projectByID(projectID)
	if p == nil {
		return
	}
	p.Boundary = boundary.normalize()
	for _, s := range a.sheets.Peek() {
		if s.projectID == projectID && s.state.Peek() == stateArchived && !s.reopening {
			a.refreshArchiveBoundary(s, p.Boundary)
		}
	}
	a.bumpSearchRevIfActive()
	a.persistState()
}

func (a *workspace) refreshArchiveBoundary(s *sheet, currentBoundary capabilityBoundary) {
	prevBoundary := s.boundary.normalize()
	curBoundary := currentBoundary.normalize()
	identityMismatch := !s.matchesExpectedIdentity(curBoundary)
	prevFP := prevBoundary.fingerprint()
	curFP := curBoundary.fingerprint()
	if prevFP != curFP || identityMismatch {
		s.boundaryChanged.Set(true)
		s.boundaryDiff = describeBoundaryDiff(prevBoundary, curBoundary)
		if identityMismatch {
			s.boundaryDiff = append(s.boundaryDiff, "归档会话键或指纹与窗口身份不一致，已隔离")
		}
		s.recovery.Set(a.buildArchiveRecoveryState(s))
		return
	}
	s.boundaryChanged.Set(false)
	s.boundaryDiff = nil
	s.recovery.Set(a.buildArchiveRecoveryState(s))
}

func (a *workspace) persistState() {
	if a.statePath == "" || a.restoringState || a.stateReadOnly {
		return
	}
	err := withWorkspaceLock(a.statePath, func() error {
		disk, loadErr := loadWorkspaceState(a.statePath)
		if loadErr != nil {
			// Never overwrite an unreadable, unsupported-version, or unbacked-up
			// workspace.json with a partial in-memory state.
			return loadErr
		}

		var nextRev uint64 = 1
		nextSeq := a.next
		if disk != nil {
			nextRev = disk.Revision + 1
			if disk.NextSeq > nextSeq {
				nextSeq = disk.NextSeq
			}
		}

		// Merge projects: preserve projects added by concurrent desktop instances
		// unless explicitly removed by this instance.
		projOrder := make([]string, 0)
		projMap := make(map[string]persistedProject)
		if disk != nil {
			for _, pp := range disk.Projects {
				if a.removedProjects[pp.ID] {
					continue
				}
				projOrder = append(projOrder, pp.ID)
				projMap[pp.ID] = pp
			}
		}
		for _, p := range a.projects.Peek() {
			if _, exists := projMap[p.ID]; !exists {
				projOrder = append(projOrder, p.ID)
			}
			projMap[p.ID] = persistedProject{
				ID:       p.ID,
				Dir:      p.Dir,
				Boundary: p.Boundary.normalize(),
			}
		}
		mergedProjects := make([]persistedProject, 0, len(projOrder))
		for _, id := range projOrder {
			mergedProjects = append(mergedProjects, projMap[id])
		}

		// Merge windows: preserve windows created/updated by concurrent instances
		// while writing all windows owned or modified by this instance.
		winOrder := make([]string, 0)
		winMap := make(map[string]persistedWindow)
		if disk != nil {
			for _, pw := range disk.Windows {
				if a.removedWindows[pw.ID] || a.removedProjects[pw.ProjectID] {
					continue
				}
				winOrder = append(winOrder, pw.ID)
				winMap[pw.ID] = pw
			}
		}
		for _, s := range a.sheets.Peek() {
			if _, exists := winMap[s.id]; !exists {
				winOrder = append(winOrder, s.id)
			} else if !a.ownedWindows[s.id] {
				// Keep newer updates from another instance if this instance never modified s.
				continue
			}
			state := s.state.Peek()
			b := s.boundary.normalize()
			fp := b.fingerprint()
			sessionKey := s.sessionKey
			if s.identityCorrupt {
				fp = "corrupt"
			} else if len(s.legacyPresets) > 0 && s.legacyArchiveKey.Name != "" {
				// Preserve the verified legacy presets/pr identity until the archive
				// is re-saved under the upgraded host_caps namespace.
				legacyB := b
				legacyB.HostCaps = nil
				legacyB.LegacyPresets = slices.Clone(s.legacyPresets)
				b = legacyB.normalize()
				fp = b.fingerprint()
				sessionKey = s.legacyArchiveKey
			}
			winMap[s.id] = persistedWindow{
				ID:                  s.id,
				ProjectID:           s.projectID,
				Title:               s.title.Peek(),
				TitleSource:         s.titleSource,
				State:               state,
				SessionKey:          sessionKey,
				Boundary:            b,
				BoundaryFingerprint: fp,
				CWD:                 s.cwd.Peek(),
				VMGeneration:        s.generation.Peek(),
				TurnCount:           s.turnCount(),
				LastActiveAt:        s.lastActiveAt,
				ArchivedAt:          s.archivedAt,
				ArchiveReason:       s.archiveReason,
				ArchiveSaveFailed:   s.archiveSaveFailed,
				Bindings:            sanitizeBindingSummaries(s.archivedBindings, s.redact),
				FilteredEnvKeys:     slices.Clone(s.filteredEnvKeys),
			}
		}
		mergedWindows := make([]persistedWindow, 0, len(winOrder))
		for _, id := range winOrder {
			mergedWindows = append(mergedWindows, winMap[id])
		}

		st := persistedWorkspaceState{
			Version:         desktopStateVersion,
			Revision:        nextRev,
			NextSeq:         nextSeq,
			SelectedProject: a.selectedProject.Peek(),
			ActiveWindowID:  a.current.Peek(),
			Projects:        mergedProjects,
			Windows:         mergedWindows,
		}
		if err := saveWorkspaceState(a.statePath, st); err != nil {
			return err
		}
		// Clear one-shot deletion tombstones after committing them so another
		// instance re-adding the same project later won't be re-deleted by us.
		clear(a.removedProjects)
		clear(a.removedWindows)
		return nil
	})
	if err != nil {
		log.Printf("save workspace state: %v", err)
	}
}

// sanitizeBindingSummaries strips free-form value summaries and hides any
// binding name that matches the window's display redactor so sensitive text
// never leaks into workspace.json, search, or recovery UI.
func sanitizeBindingSummaries(in []host.BindingSummary, redact func(string) string) []host.BindingSummary {
	if len(in) == 0 {
		return nil
	}
	out := make([]host.BindingSummary, 0, len(in))
	for _, b := range in {
		if redact != nil && redact(b.Name) != b.Name {
			continue
		}
		b.Summary = ""
		if redact != nil && b.DroppedReason != "" {
			b.DroppedReason = redact(b.DroppedReason)
		}
		out = append(out, b)
	}
	return out
}
