package npmpkg

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	cacheSchemaVersion = "v1"
	completeFileName   = ".complete.json"
	filesSubdirName    = "files"
)

// CacheDomainKey computes a credential-free isolation directory key for a registry.
// Private registries never share cache buckets with public registries or other
// private registries, and auth tokens are never included in the key.
func CacheDomainKey(reg *RegistryConfig) string {
	if reg == nil {
		return "pub_default"
	}
	normURL, err := reg.NormalizedURL()
	if err != nil {
		normURL = strings.TrimRight(strings.TrimSpace(reg.URL), "/")
	}
	if !reg.IsPrivate() {
		sum := sha256.Sum256([]byte("pub|" + strings.TrimSpace(reg.ID) + "|" + normURL))
		return "pub_" + hex.EncodeToString(sum[:8])
	}
	scopes := slices.Clone(reg.Scopes)
	slices.Sort(scopes)
	pats := slices.Clone(reg.PrivatePatterns)
	slices.Sort(pats)
	raw := fmt.Sprintf("priv|%s|%s|%s|%s",
		strings.TrimSpace(reg.ID),
		normURL,
		strings.Join(scopes, ","),
		strings.Join(pats, ","),
	)
	sum := sha256.Sum256([]byte(raw))
	return "priv_" + hex.EncodeToString(sum[:10])
}

// CacheEntryMetadata is persisted in `.complete.json` once a tarball has been
// SRI-verified and safely extracted. Contains zero credentials.
type CacheEntryMetadata struct {
	Schema         string            `json:"schema"`
	CacheDomain    string            `json:"cache_domain"`
	RegistryID     string            `json:"registry_id"`
	Name           string            `json:"name"`
	Version        string            `json:"version"`
	Integrity      string            `json:"integrity"`
	FileCount      int               `json:"file_count"`
	TotalBytes     int64             `json:"total_bytes"`
	HasPackageJSON bool              `json:"has_package_json"`
	FilesSubdir    string            `json:"files_subdir,omitempty"`
	FileHashes     map[string]string `json:"file_hashes"`
	ExtractedAt    string            `json:"extracted_at"`
}

func isValidCacheFilesSubdir(sub string) bool {
	if sub == "" || sub == filesSubdirName {
		return true
	}
	hexPart, ok := strings.CutPrefix(sub, "rev-")
	if !ok || len(hexPart) == 0 || len(hexPart) > 32 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func cloneCachedPackage(src *CachedPackage) *CachedPackage {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Meta.FileHashes = maps.Clone(src.Meta.FileHashes)
	return &cp
}

// CachedPackage points to a verified, immutable extracted package directory in the cache.
type CachedPackage struct {
	CacheDomain string
	Integrity   string
	FilesDir    string
	Meta        CacheEntryMetadata
	CacheHit    bool
}

// Cache implements a cross-window, content-addressed disk cache with in-process
// singleflight deduplication and cross-process advisory file locks.
// Shared immutable bytes carry zero credentials and never share per-window authorization.
type Cache struct {
	Root   string
	Limits UnpackLimits

	mu      sync.Mutex
	flights map[string]*downloadFlight
}

type downloadFlight struct {
	mu         sync.Mutex
	waiters    int
	canceled   bool
	flightCtx  context.Context
	cancelFunc context.CancelFunc
	done       chan struct{}
	result     *CachedPackage
	err        error
}

// NewCache creates a Cache rooted at dir.
func NewCache(dir string, limits UnpackLimits) *Cache {
	return &Cache{
		Root:    filepath.Clean(dir),
		Limits:  limits.withDefaults(),
		flights: make(map[string]*downloadFlight),
	}
}

func (c *Cache) entryDir(cacheDomain, integrity string) string {
	keyHash := sha256.Sum256([]byte(strings.TrimSpace(integrity)))
	return filepath.Join(c.Root, cacheSchemaVersion, sanitizeDomainDir(cacheDomain), hex.EncodeToString(keyHash[:16]))
}

func sanitizeDomainDir(domain string) string {
	var b strings.Builder
	for i := 0; i < len(domain); i++ {
		ch := domain[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

// LookupVerified checks whether (cacheDomain, integrity) exists in the local cache
// and verifies its sentinel manifest and per-file SHA-256 digests on disk.
func (c *Cache) LookupVerified(cacheDomain, integrity string) (*CachedPackage, error) {
	dir := c.entryDir(cacheDomain, integrity)
	completePath := filepath.Join(dir, completeFileName)
	raw, err := os.ReadFile(completePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, newPkgErr(CodeCacheMissing, ErrCacheMissing, "", "", "", "package not present in local cache")
		}
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", fmt.Sprintf("read cache metadata: %v", err))
	}
	var meta CacheEntryMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, "", "", "", "corrupted cache metadata JSON")
	}
	if meta.Schema != cacheSchemaVersion || meta.CacheDomain != cacheDomain || meta.Integrity != integrity {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, meta.Name, meta.Version, meta.RegistryID, "cache metadata domain or integrity mismatch")
	}
	if !isValidCacheFilesSubdir(meta.FilesSubdir) {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, meta.Name, meta.Version, meta.RegistryID, "invalid cache files subdirectory")
	}
	filesSub := meta.FilesSubdir
	if filesSub == "" {
		filesSub = filesSubdirName
	}
	filesDir := filepath.Join(dir, filesSub)
	if err := verifyExtractedFiles(filesDir, meta.FileHashes); err != nil {
		return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, meta.Name, meta.Version, meta.RegistryID, err.Error())
	}
	return &CachedPackage{
		CacheDomain: cacheDomain,
		Integrity:   integrity,
		FilesDir:    filesDir,
		Meta:        meta,
		CacheHit:    true,
	}, nil
}

func verifyExtractedFiles(filesDir string, expectedHashes map[string]string) error {
	fi, err := os.Lstat(filesDir)
	if err != nil || !fi.IsDir() || fi.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		return errors.New("cached files directory missing or unsafe")
	}
	seen := make(map[string]bool, len(expectedHashes))
	walkErr := filepath.WalkDir(filesDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == filesDir {
			return nil
		}
		lfi, lErr := os.Lstat(p)
		if lErr != nil {
			return lErr
		}
		if lfi.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
			return fmt.Errorf("unexpected symlink or irregular entry %q inside cached package", p)
		}
		if lfi.IsDir() {
			return nil
		}
		if !lfi.Mode().IsRegular() {
			return fmt.Errorf("unexpected non-regular entry %q inside cached package", p)
		}
		relOS, relErr := filepath.Rel(filesDir, p)
		if relErr != nil {
			return relErr
		}
		rel := filepath.ToSlash(relOS)
		wantHash, expected := expectedHashes[rel]
		if !expected {
			return fmt.Errorf("unexpected unrecorded file %q inside cached package (tampered)", rel)
		}
		data, rErr := os.ReadFile(p)
		if rErr != nil {
			return fmt.Errorf("read cached file %q: %v", rel, rErr)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != wantHash {
			return fmt.Errorf("cached file %q failed SHA-256 verification (tampered/corrupted)", rel)
		}
		seen[rel] = true
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	for rel := range expectedHashes {
		if !seen[rel] {
			return fmt.Errorf("cached file %q missing from files directory", rel)
		}
	}
	return nil
}

// FetchStreamFunc opens the compressed tarball stream for a cache miss.
type FetchStreamFunc func(ctx context.Context) (io.ReadCloser, error)

// PublishCheckFunc optionally runs right before atomic cache publication (e.g., to
// verify authorization has not been revoked mid-download). Returning an error
// aborts publication, deletes staging, and fails all waiters with zero leakage.
type PublishCheckFunc func(ctx context.Context) error

// Ensure returns the verified CachedPackage for (cacheDomain, integrity), using
// singleflight deduplication across concurrent callers and cross-process file locks.
// Failed, canceled, or revoked downloads leave zero partial artifacts on disk.
func (c *Cache) Ensure(
	ctx context.Context,
	cacheDomain, regID, pkgName, ver, integrity string,
	fetch FetchStreamFunc,
	prePublish PublishCheckFunc,
) (*CachedPackage, error) {
	if err := ctx.Err(); err != nil {
		return nil, newPkgErr(CodeCanceled, err, pkgName, ver, regID, "cache ensure canceled")
	}
	if _, _, err := ParseSRI(integrity); err != nil {
		return nil, newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, pkgName, ver, regID, err.Error())
	}

	// Fast path: already verified on disk (still enforce caller's prePublish/revocation check!).
	if hit, err := c.LookupVerified(cacheDomain, integrity); err == nil {
		if prePublish != nil {
			if pErr := prePublish(ctx); pErr != nil {
				return nil, newPkgErr(CodeRevoked, ErrRevoked, pkgName, ver, regID, pErr.Error())
			}
		}
		return hit, nil
	}

	flightKey := cacheDomain + "|" + integrity

	c.mu.Lock()
	if f, ok := c.flights[flightKey]; ok {
		f.mu.Lock()
		if !f.canceled {
			f.waiters++
			f.mu.Unlock()
			c.mu.Unlock()
			return c.waitFlight(ctx, f, pkgName, ver, regID, prePublish, false)
		}
		f.mu.Unlock()
	}
	// Preserve leader's context values (e.g. window identity / auth principal for
	// PrePublish) while decoupling cancellation so the shared flight cancels ONLY
	// once all waiters have canceled.
	flightCtx, cancelFlight := context.WithCancel(context.WithoutCancel(ctx))
	f := &downloadFlight{
		waiters:    1,
		flightCtx:  flightCtx,
		cancelFunc: cancelFlight,
		done:       make(chan struct{}),
	}
	c.flights[flightKey] = f
	c.mu.Unlock()

	go func() {
		res, err := c.populateLocked(flightCtx, cacheDomain, regID, pkgName, ver, integrity, fetch, prePublish)
		f.mu.Lock()
		f.result = res
		f.err = err
		close(f.done)
		f.mu.Unlock()

		c.mu.Lock()
		if c.flights[flightKey] == f {
			delete(c.flights, flightKey)
		}
		c.mu.Unlock()
		cancelFlight()
	}()

	return c.waitFlight(ctx, f, pkgName, ver, regID, prePublish, true)
}

func (c *Cache) waitFlight(
	ctx context.Context,
	f *downloadFlight,
	pkgName, ver, regID string,
	prePublish PublishCheckFunc,
	isLeader bool,
) (*CachedPackage, error) {
	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		if f.result == nil {
			return nil, newPkgErr(CodeLockCorrupt, ErrLockCorrupt, pkgName, ver, regID, "empty cache result")
		}
		// Followers must enforce their own prePublish / revocation check independently
		// of the flight leader so a revoked window never receives the cached package.
		if !isLeader && prePublish != nil {
			if err := prePublish(ctx); err != nil {
				return nil, newPkgErr(CodeRevoked, ErrRevoked, pkgName, ver, regID, err.Error())
			}
		}
		return cloneCachedPackage(f.result), nil
	case <-ctx.Done():
		// Decrement waiter count; only cancel the shared download if NO active waiters remain.
		f.mu.Lock()
		f.waiters--
		if f.waiters <= 0 {
			f.canceled = true
			f.cancelFunc()
		}
		f.mu.Unlock()
		return nil, newPkgErr(CodeCanceled, ctx.Err(), pkgName, ver, regID, "canceled while waiting for package cache")
	}
}

func (c *Cache) populateLocked(
	ctx context.Context,
	cacheDomain, regID, pkgName, ver, integrity string,
	fetch FetchStreamFunc,
	prePublish PublishCheckFunc,
) (*CachedPackage, error) {
	dir := c.entryDir(cacheDomain, integrity)
	lockPath := dir + ".lock"
	fl, err := acquireFileLock(ctx, lockPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, newPkgErr(CodeCanceled, ctx.Err(), pkgName, ver, regID, "canceled acquiring cache lock")
		}
		return nil, err
	}
	defer func() { _ = fl.Release() }()

	// Re-check disk after acquiring cross-process lock (another process may have completed it).
	if hit, err := c.LookupVerified(cacheDomain, integrity); err == nil {
		if prePublish != nil {
			if pErr := prePublish(ctx); pErr != nil {
				return nil, newPkgErr(CodeRevoked, ErrRevoked, pkgName, ver, regID, pErr.Error())
			}
		}
		return hit, nil
	}

	if fetch == nil {
		return nil, newPkgErr(CodeCacheMissing, ErrCacheMissing, pkgName, ver, regID, "package missing from cache and no fetcher available")
	}
	rc, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	// Stage into a unique sibling temp directory so partial files are never visible.
	parentDir := filepath.Dir(dir)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return nil, err
	}
	stageDir := filepath.Join(parentDir, ".staging-"+randomHex8())
	defer func() { _ = os.RemoveAll(stageDir) }()

	stageFilesDir := filepath.Join(stageDir, filesSubdirName)
	stats, err := VerifyAndExtractTarball(ctx, rc, integrity, pkgName, ver, stageFilesDir, c.Limits)
	if err != nil {
		return nil, err
	}

	if prePublish != nil {
		if err := prePublish(ctx); err != nil {
			return nil, newPkgErr(CodeRevoked, ErrRevoked, pkgName, ver, regID, err.Error())
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, newPkgErr(CodeCanceled, err, pkgName, ver, regID, "canceled before cache publish")
	}

	meta := CacheEntryMetadata{
		Schema:         cacheSchemaVersion,
		CacheDomain:    cacheDomain,
		RegistryID:     regID,
		Name:           pkgName,
		Version:        ver,
		Integrity:      integrity,
		FileCount:      stats.FileCount,
		TotalBytes:     stats.TotalBytes,
		HasPackageJSON: stats.HasPackageJSON,
		FileHashes:     stats.FileHashes,
		ExtractedAt:    time.Now().UTC().Format(time.RFC3339),
	}

	// Publish atomically without destroying an existing entry directory that
	// concurrent readers may still be reading from.
	fi, statErr := os.Lstat(dir)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		metaBytes, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(stageDir, completeFileName), append(metaBytes, '\n'), 0o644); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, newPkgErr(CodeCanceled, err, pkgName, ver, regID, "canceled before cache publish")
		}
		if err := os.Rename(stageDir, dir); err != nil {
			return nil, err
		}
		return &CachedPackage{
			CacheDomain: cacheDomain,
			Integrity:   integrity,
			FilesDir:    filepath.Join(dir, filesSubdirName),
			Meta:        meta,
			CacheHit:    false,
		}, nil

	case statErr == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0:
		// Repair existing entry in place by publishing an immutable revision
		// subdirectory and atomically swapping `.complete.json` so concurrent
		// readers of older healthy files never observe a missing directory.
		revSubdir := "rev-" + randomHex8()
		revDir := filepath.Join(dir, revSubdir)
		if err := os.Rename(stageFilesDir, revDir); err != nil {
			return nil, err
		}
		meta.FilesSubdir = revSubdir
		metaBytes, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			_ = os.RemoveAll(revDir)
			return nil, err
		}
		tmpMeta := filepath.Join(dir, ".complete-"+randomHex8()+".tmp")
		if err := os.WriteFile(tmpMeta, append(metaBytes, '\n'), 0o644); err != nil {
			_ = os.RemoveAll(revDir)
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			_ = os.Remove(tmpMeta)
			_ = os.RemoveAll(revDir)
			return nil, newPkgErr(CodeCanceled, err, pkgName, ver, regID, "canceled before cache publish")
		}
		if err := os.Rename(tmpMeta, filepath.Join(dir, completeFileName)); err != nil {
			_ = os.Remove(tmpMeta)
			_ = os.RemoveAll(revDir)
			return nil, err
		}
		return &CachedPackage{
			CacheDomain: cacheDomain,
			Integrity:   integrity,
			FilesDir:    revDir,
			Meta:        meta,
			CacheHit:    false,
		}, nil

	default:
		// Existing non-directory (e.g. stray file or symlink) or unexpected stat
		// error: stage complete metadata and perform a rollback-safe backup swap.
		metaBytes, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(stageDir, completeFileName), append(metaBytes, '\n'), 0o644); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, newPkgErr(CodeCanceled, err, pkgName, ver, regID, "canceled before cache publish")
		}
		backupPath := filepath.Join(parentDir, ".backup-"+randomHex8())
		backedUp := false
		if statErr == nil {
			if err := os.Rename(dir, backupPath); err != nil {
				return nil, err
			}
			backedUp = true
		}
		if err := ctx.Err(); err != nil {
			if backedUp {
				_ = os.Rename(backupPath, dir)
			}
			return nil, newPkgErr(CodeCanceled, err, pkgName, ver, regID, "canceled before cache publish")
		}
		if err := os.Rename(stageDir, dir); err != nil {
			if backedUp {
				_ = os.Rename(backupPath, dir)
			}
			return nil, err
		}
		if backedUp {
			_ = os.RemoveAll(backupPath)
		}
		return &CachedPackage{
			CacheDomain: cacheDomain,
			Integrity:   integrity,
			FilesDir:    filepath.Join(dir, filesSubdirName),
			Meta:        meta,
			CacheHit:    false,
		}, nil
	}
}

func randomHex8() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
