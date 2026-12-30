package npmcompat

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	maxExtractFiles     = 10000
	maxExtractPathDepth = 64
	maxExtractBytes     = 64 << 20 // 64 MiB anti-zip-bomb ceiling
)

// Manifest describes the pinned, offline-reproducible npm fixture corpus.
type Manifest struct {
	SchemaVersion        int                    `json:"schema_version"`
	ReferenceNodeVersion string                 `json:"reference_node_version"`
	ReferenceNPMVersion  string                 `json:"reference_npm_version"`
	GeneratedAt          string                 `json:"generated_at"`
	Fixtures             map[string]FixtureSpec `json:"fixtures"`
}

// FixtureSpec describes one compressed fixture archive and its transitive dependency graph.
type FixtureSpec struct {
	ID           string          `json:"id"`
	Category     string          `json:"category"`
	Description  string          `json:"description"`
	Archive      string          `json:"archive"`
	ArchiveSRI   string          `json:"archive_sri"`
	ArchiveBytes int64           `json:"archive_bytes"`
	FileCount    int             `json:"file_count"`
	PackageCount int             `json:"package_count"`
	RootPackages []string        `json:"root_packages"`
	Packages     []PackageRecord `json:"packages"`
}

// PackageRecord records exact metadata and upstream npm SRI for one installed package.
type PackageRecord struct {
	Path         string            `json:"path"`
	Name         string            `json:"name"`
	Version      string            `json:"version"`
	Format       string            `json:"format"`
	Type         string            `json:"type"`
	License      string            `json:"license"`
	Resolved     string            `json:"resolved"`
	Integrity    string            `json:"integrity"`
	Dependencies map[string]string `json:"dependencies,omitempty"`
}

// GoldenFile holds recorded reference Node.js outcomes so tests stay 100%
// reproducible offline even when node is absent from PATH.
type GoldenFile struct {
	SchemaVersion        int                     `json:"schema_version"`
	ReferenceNodeVersion string                  `json:"reference_node_version"`
	Cases                map[string]GoldenResult `json:"cases"`
}

// GoldenResult is the recorded reference outcome for one CompatCase.
type GoldenResult struct {
	Turn1JSON   string            `json:"turn1_json,omitempty"`
	Turn2JSON   string            `json:"turn2_json,omitempty"`
	Error       string            `json:"error,omitempty"`
	InitCount   int               `json:"init_count"`
	SideEffects map[string]string `json:"side_effects,omitempty"`
}

// LoadManifest reads and parses testdata/manifest.json.
func LoadManifest(testdataDir string) (*Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(testdataDir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if m.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported manifest schema_version %d", m.SchemaVersion)
	}
	if len(m.Fixtures) == 0 {
		return nil, errors.New("manifest contains no fixtures")
	}
	return &m, nil
}

// LoadGolden reads testdata/golden.json.
func LoadGolden(testdataDir string) (*GoldenFile, error) {
	raw, err := os.ReadFile(filepath.Join(testdataDir, "golden.json"))
	if err != nil {
		return nil, fmt.Errorf("read golden.json: %w", err)
	}
	var g GoldenFile
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, fmt.Errorf("parse golden.json: %w", err)
	}
	return &g, nil
}

// ValidateGolden verifies that g matches the manifest's pinned schema and
// reference Node.js version.
func ValidateGolden(g *GoldenFile, m *Manifest) error {
	if g == nil {
		return errors.New("golden.json is nil")
	}
	if g.SchemaVersion != 1 {
		return fmt.Errorf("unsupported golden schema_version %d", g.SchemaVersion)
	}
	if m != nil && strings.TrimSpace(g.ReferenceNodeVersion) != strings.TrimSpace(m.ReferenceNodeVersion) {
		return fmt.Errorf("golden.json reference_node_version=%q does not match manifest %q", g.ReferenceNodeVersion, m.ReferenceNodeVersion)
	}
	return nil
}

// WriteGolden writes testdata/golden.json deterministically via atomic temp-file
// replacement so interrupted or failed runs never leave a truncated golden file.
func WriteGolden(testdataDir string, g *GoldenFile) error {
	raw, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal golden.json: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(testdataDir, ".golden-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp golden.json: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp golden.json: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp golden.json: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp golden.json: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(testdataDir, "golden.json")); err != nil {
		return fmt.Errorf("replace golden.json: %w", err)
	}
	cleanup = false
	return nil
}

// VerifySRI validates raw bytes against a Subresource Integrity sha512 token
// (e.g. "sha512-<base64>") using constant-time comparison.
func VerifySRI(data []byte, expectedSRI string) error {
	alg, b64, ok := strings.Cut(strings.TrimSpace(expectedSRI), "-")
	if !ok || alg != "sha512" || b64 == "" {
		return fmt.Errorf("unsupported SRI format %q (require sha512-<base64>)", expectedSRI)
	}
	want, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("decode SRI base64: %w", err)
	}
	sum := sha512.Sum512(data)
	if len(want) != len(sum) || subtle.ConstantTimeCompare(sum[:], want) != 1 {
		got := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
		return fmt.Errorf("SRI mismatch: got %s, want %s", got, expectedSRI)
	}
	return nil
}

// ExtractFixture verifies spec.ArchiveSRI against the raw archive bytes and
// extracts all regular files into destNodeModules, rejecting path traversal,
// symlinks, hardlinks, special nodes, and oversized archives.
func ExtractFixture(testdataDir string, spec FixtureSpec, destNodeModules string) error {
	archivePath := filepath.Join(testdataDir, filepath.FromSlash(spec.Archive))
	raw, err := os.ReadFile(archivePath)
	if err != nil {
		return fmt.Errorf("fetch fixture %s: %w", spec.ID, err)
	}
	if err := VerifySRI(raw, spec.ArchiveSRI); err != nil {
		return fmt.Errorf("fetch fixture %s: %w", spec.ID, err)
	}
	if err := os.MkdirAll(destNodeModules, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", destNodeModules, err)
	}
	return extractTarGzBytes(raw, destNodeModules)
}

func extractTarGzBytes(raw []byte, destDir string) error {
	gzr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("gzip open: %w", err)
	}
	defer gzr.Close()

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return fmt.Errorf("abs dest: %w", err)
	}
	tr := tar.NewReader(gzr)
	var totalBytes int64
	entryCount := 0

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("tar read: %w", err)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			cleanRel, err := validateTarRelPath(hdr.Name)
			if err != nil {
				return err
			}
			if cleanRel == "." {
				continue
			}
			entryCount++
			if entryCount > maxExtractFiles {
				return fmt.Errorf("tar archive exceeded max entry count %d", maxExtractFiles)
			}
			if strings.Count(cleanRel, "/")+1 > maxExtractPathDepth {
				return fmt.Errorf("tar archive path depth exceeded limit %d: %q", maxExtractPathDepth, cleanRel)
			}
			targetDir := filepath.Join(absDest, filepath.FromSlash(cleanRel))
			if !isWithinDir(absDest, targetDir) {
				return fmt.Errorf("tar path %q escapes destination %q", hdr.Name, absDest)
			}
			if err := os.MkdirAll(targetDir, 0o755); err != nil {
				return fmt.Errorf("mkdir %s: %w", cleanRel, err)
			}
		case tar.TypeReg, tar.TypeRegA:
			entryCount++
			if entryCount > maxExtractFiles {
				return fmt.Errorf("tar archive exceeded max entry count %d", maxExtractFiles)
			}
			cleanRel, err := validateTarRelPath(hdr.Name)
			if err != nil {
				return err
			}
			if strings.Count(cleanRel, "/")+1 > maxExtractPathDepth {
				return fmt.Errorf("tar archive path depth exceeded limit %d: %q", maxExtractPathDepth, cleanRel)
			}
			if hdr.Size < 0 || totalBytes+hdr.Size > maxExtractBytes {
				return fmt.Errorf("tar archive exceeded max extracted bytes %d", maxExtractBytes)
			}
			target := filepath.Join(absDest, filepath.FromSlash(cleanRel))
			if !isWithinDir(absDest, target) {
				return fmt.Errorf("tar path %q escapes destination %q", hdr.Name, absDest)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("mkdir parent %s: %w", cleanRel, err)
			}
			limited := io.LimitReader(tr, maxExtractBytes-totalBytes+1)
			data, err := io.ReadAll(limited)
			if err != nil {
				return fmt.Errorf("read tar entry %s: %w", cleanRel, err)
			}
			totalBytes += int64(len(data))
			if totalBytes > maxExtractBytes {
				return fmt.Errorf("tar archive exceeded max extracted bytes %d", maxExtractBytes)
			}
			if err := os.WriteFile(target, data, 0o644); err != nil {
				return fmt.Errorf("write %s: %w", cleanRel, err)
			}
		default:
			return fmt.Errorf("disallowed tar entry type %q for %q (symlinks/hardlinks/special nodes rejected)", hdr.Typeflag, hdr.Name)
		}
	}
	return nil
}

func validateTarRelPath(rawName string) (string, error) {
	if rawName == "" || strings.ContainsRune(rawName, '\x00') {
		return "", fmt.Errorf("invalid tar path %q", rawName)
	}
	if strings.Contains(rawName, `\`) {
		return "", fmt.Errorf("tar path contains backslash: %q", rawName)
	}
	if strings.HasPrefix(rawName, "/") || (len(rawName) >= 2 && rawName[1] == ':') {
		return "", fmt.Errorf("tar path must be relative: %q", rawName)
	}
	clean := path.Clean(rawName)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("tar path traversal rejected: %q", rawName)
	}
	return clean, nil
}

func isWithinDir(baseAbs, targetAbs string) bool {
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
