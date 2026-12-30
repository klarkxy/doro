package npmpkg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// UnpackLimits bounds tarball download and extraction to defend against zip-bombs
// and oversized archives.
type UnpackLimits struct {
	MaxTarballBytes int64
	MaxFiles        int
	MaxPathLen      int
	MaxPathDepth    int
	MaxFileBytes    int64
	MaxTotalBytes   int64
}

// DefaultUnpackLimits returns safe defaults for npm package extraction.
func DefaultUnpackLimits() UnpackLimits {
	return UnpackLimits{
		MaxTarballBytes: 32 << 20, // 32 MiB compressed
		MaxFiles:        4096,
		MaxPathLen:      240,
		MaxPathDepth:    32,
		MaxFileBytes:    16 << 20, // 16 MiB per file
		MaxTotalBytes:   64 << 20, // 64 MiB uncompressed total
	}
}

func (l UnpackLimits) withDefaults() UnpackLimits {
	d := DefaultUnpackLimits()
	if l.MaxTarballBytes <= 0 {
		l.MaxTarballBytes = d.MaxTarballBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = d.MaxFiles
	}
	if l.MaxPathLen <= 0 {
		l.MaxPathLen = d.MaxPathLen
	}
	if l.MaxPathDepth <= 0 {
		l.MaxPathDepth = d.MaxPathDepth
	}
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = d.MaxFileBytes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = d.MaxTotalBytes
	}
	return l
}

// ExtractStats summarizes a verified extraction along with per-file SHA-256 digests
// used for tamper detection during offline replay.
type ExtractStats struct {
	FileCount      int               `json:"file_count"`
	TotalBytes     int64             `json:"total_bytes"`
	HasPackageJSON bool              `json:"has_package_json"`
	FileHashes     map[string]string `json:"file_hashes"` // rel slash path -> hex sha256
}

// ComputeSRI512 computes the standard `sha512-<base64>` SRI string for raw bytes.
func ComputeSRI512(data []byte) string {
	sum := sha512.Sum512(data)
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

func hexSHA1ToSRI(hexDigest string) (string, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexDigest))
	if err != nil || len(raw) != sha1.Size {
		return "", newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", "invalid sha1 shasum")
	}
	return "sha1-" + base64.StdEncoding.EncodeToString(raw), nil
}

// ParseSRI parses an SRI token (`sha512-<b64>`, `sha256-<b64>`, or `sha1-<b64>`),
// choosing the strongest supported algorithm when multiple space-separated tokens appear.
func ParseSRI(sri string) (algo string, expected []byte, err error) {
	tokens := strings.Fields(strings.TrimSpace(sri))
	if len(tokens) == 0 {
		return "", nil, newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", "empty SRI integrity string")
	}
	rank := func(a string) int {
		switch a {
		case "sha512":
			return 3
		case "sha256":
			return 2
		case "sha1":
			return 1
		default:
			return 0
		}
	}
	bestRank := 0
	for _, tok := range tokens {
		parts := strings.SplitN(tok, "-", 2)
		if len(parts) != 2 {
			continue
		}
		a := strings.ToLower(strings.TrimSpace(parts[0]))
		r := rank(a)
		if r == 0 || r <= bestRank {
			continue
		}
		dec, dErr := base64.StdEncoding.DecodeString(parts[1])
		if dErr != nil {
			return "", nil, newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", fmt.Sprintf("invalid base64 in SRI %q", a))
		}
		wantLen := 0
		switch a {
		case "sha512":
			wantLen = sha512.Size
		case "sha256":
			wantLen = sha256.Size
		case "sha1":
			wantLen = sha1.Size
		}
		if len(dec) != wantLen {
			return "", nil, newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", fmt.Sprintf("unexpected %s digest length", a))
		}
		algo = a
		expected = dec
		bestRank = r
	}
	if bestRank == 0 {
		return "", nil, newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", fmt.Sprintf("unsupported SRI algorithm in %q", sri))
	}
	return algo, expected, nil
}

// VerifySRI verifies data against expectedSRI using constant-time digest comparison.
func VerifySRI(expectedSRI string, data []byte) error {
	algo, want, err := ParseSRI(expectedSRI)
	if err != nil {
		return err
	}
	var h hash.Hash
	switch algo {
	case "sha512":
		h = sha512.New()
	case "sha256":
		h = sha256.New()
	case "sha1":
		h = sha1.New()
	default:
		return newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", "unsupported SRI algorithm")
	}
	_, _ = h.Write(data)
	got := h.Sum(nil)
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", fmt.Sprintf("%s digest mismatch", algo))
	}
	return nil
}

// SRIPrefix returns a deterministic 12-character hex prefix derived from the SRI string
// for use in canonical virtual roots (`/pkg/<reg>/<name>@<ver>-<sri-prefix>`).
func SRIPrefix(sri string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(sri)))
	return hex.EncodeToString(sum[:6])
}

// VerifyAndExtractTarball streams a compressed npm tarball from r, verifies its
// mandatory SRI digest BEFORE decompressing or creating any files, and safely
// extracts regular files into destDir under strict anti-traversal/zip-bomb guards.
func VerifyAndExtractTarball(ctx context.Context, r io.Reader, expectedSRI, pkgName, ver, destDir string, limits UnpackLimits) (*ExtractStats, error) {
	lim := limits.withDefaults()
	algo, expectedDigest, err := ParseSRI(expectedSRI)
	if err != nil {
		return nil, newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, pkgName, ver, "", err.Error())
	}

	var h hash.Hash
	switch algo {
	case "sha512":
		h = sha512.New()
	case "sha256":
		h = sha256.New()
	case "sha1":
		h = sha1.New()
	}

	// Read tarball with strict size cap and context cancellation BEFORE extraction.
	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	var totalRead int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, newPkgErr(CodeCanceled, err, pkgName, ver, "", "tarball read canceled")
		}
		n, rErr := r.Read(chunk)
		if n > 0 {
			totalRead += int64(n)
			if totalRead > lim.MaxTarballBytes {
				return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", fmt.Sprintf("tarball exceeds %d byte limit", lim.MaxTarballBytes))
			}
			_, _ = h.Write(chunk[:n])
			_, _ = buf.Write(chunk[:n])
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			return nil, newPkgErr(CodeRegistryHTTP, rErr, pkgName, ver, "", "reading tarball stream failed")
		}
	}

	if subtle.ConstantTimeCompare(h.Sum(nil), expectedDigest) != 1 {
		return nil, newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, pkgName, ver, "", fmt.Sprintf("tarball %s integrity mismatch", algo))
	}

	gzr, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid gzip stream: %v", err))
	}
	defer gzr.Close()

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}

	tr := tar.NewReader(gzr)
	stats := &ExtractStats{
		FileHashes: make(map[string]string),
	}
	entryCount := 0
	seenLower := make(map[string]string)
	var rootPkgJSON []byte

	for {
		if err := ctx.Err(); err != nil {
			return nil, newPkgErr(CodeCanceled, err, pkgName, ver, "", "tarball extraction canceled")
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid tar header: %v", err))
		}

		// Ignore PAX metadata headers (handled transparently by archive/tar in most cases).
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}

		// Strictly reject symlinks, hardlinks, devices, FIFOs, and unknown special nodes.
		switch hdr.Typeflag {
		case tar.TypeDir:
			if rel, ok, sErr := sanitizeTarEntryPath(hdr.Name, lim); sErr != nil {
				return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", sErr.Error())
			} else if ok {
				entryCount++
				if entryCount > lim.MaxFiles {
					return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", fmt.Sprintf("tarball exceeds max entry count (%d)", lim.MaxFiles))
				}
				dirPath := filepath.Join(destDir, filepath.FromSlash(rel))
				if !isPathWithinDir(destDir, dirPath) {
					return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("tarball directory %q escapes extraction root", hdr.Name))
				}
				if err := os.MkdirAll(dirPath, 0o755); err != nil {
					return nil, err
				}
			}
			continue
		case tar.TypeReg, tar.TypeRegA:
			// Allowed regular file; validated below.
		case tar.TypeSymlink, tar.TypeLink:
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("tarball contains forbidden link entry %q", hdr.Name))
		default:
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("tarball contains unsupported entry type %q for %q", string(hdr.Typeflag), hdr.Name))
		}

		rel, ok, sErr := sanitizeTarEntryPath(hdr.Name, lim)
		if sErr != nil {
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", sErr.Error())
		}
		if !ok {
			continue
		}
		if strings.HasSuffix(strings.ToLower(rel), ".node") {
			return nil, newPkgErr(CodeUnsupportedNative, ErrUnsupportedNative, pkgName, ver, "", fmt.Sprintf("tarball contains native addon %q", rel))
		}
		lowerRel := strings.ToLower(rel)
		if prev, dup := seenLower[lowerRel]; dup {
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("tarball contains duplicate/case-conflicting entry %q (conflicts with %q)", rel, prev))
		}
		seenLower[lowerRel] = rel

		entryCount++
		stats.FileCount++
		if entryCount > lim.MaxFiles || stats.FileCount > lim.MaxFiles {
			return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", fmt.Sprintf("tarball exceeds max file count (%d)", lim.MaxFiles))
		}

		remaining := lim.MaxTotalBytes - stats.TotalBytes
		perFileCap := min(lim.MaxFileBytes, remaining)
		if perFileCap < 0 {
			perFileCap = 0
		}
		fileBytes, rErr := readBounded(tr, perFileCap)
		if rErr != nil {
			if errors.Is(rErr, ErrBudgetExceeded) {
				return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", fmt.Sprintf("tarball file %q exceeds size budget", rel))
			}
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("read tar entry %q: %v", rel, rErr))
		}
		stats.TotalBytes += int64(len(fileBytes))
		if stats.TotalBytes > lim.MaxTotalBytes {
			return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", fmt.Sprintf("tarball uncompressed size exceeds %d byte budget", lim.MaxTotalBytes))
		}

		targetPath := filepath.Join(destDir, filepath.FromSlash(rel))
		if !isPathWithinDir(destDir, targetPath) {
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("tarball entry %q escapes extraction root", hdr.Name))
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(targetPath, fileBytes, 0o644); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(fileBytes)
		stats.FileHashes[rel] = hex.EncodeToString(sum[:])

		if strings.EqualFold(rel, "package.json") {
			stats.HasPackageJSON = true
			rootPkgJSON = fileBytes
		}
	}

	// Defense-in-depth: inspect extracted root package.json for lifecycle scripts / gypfile
	// in case registry metadata omitted them. Uses a minimal struct so unrelated manifest
	// fields cannot bypass the policy check, strips UTF-8 BOM, and fails closed on invalid JSON.
	if len(rootPkgJSON) > 0 {
		cleanPkgJSON := bytes.TrimPrefix(rootPkgJSON, []byte{0xEF, 0xBB, 0xBF})
		var pkgMeta struct {
			Version          string         `json:"version"`
			Scripts          map[string]any `json:"scripts"`
			HasInstallScript bool           `json:"hasInstallScript"`
			Gypfile          bool           `json:"gypfile"`
		}
		if err := json.Unmarshal(cleanPkgJSON, &pkgMeta); err != nil {
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid root package.json: %v", err))
		}
		scripts := make(map[string]string, len(pkgMeta.Scripts))
		for k, rawVal := range pkgMeta.Scripts {
			if s, ok := rawVal.(string); ok {
				scripts[k] = s
			} else if rawVal != nil {
				scripts[k] = fmt.Sprint(rawVal)
			}
		}
		v := pkgMeta.Version
		if v == "" {
			v = ver
		}
		if sErr := CheckVersionSupported(pkgName, &PackumentVersion{
			Name:             pkgName,
			Version:          v,
			Scripts:          scripts,
			HasInstallScript: pkgMeta.HasInstallScript,
			Gypfile:          pkgMeta.Gypfile,
		}); sErr != nil {
			return nil, sErr
		}
	}

	return stats, nil
}

// sanitizeTarEntryPath strips the standard npm top-level directory segment (e.g. "package/")
// and rejects absolute paths, Windows drive letters, backslashes, NUL bytes, `..` traversal,
// excessive path length, and excessive nesting depth.
func sanitizeTarEntryPath(raw string, lim UnpackLimits) (rel string, keep bool, err error) {
	if raw == "" {
		return "", false, nil
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", false, fmt.Errorf("entry %q contains NUL byte", raw)
	}
	if strings.ContainsRune(raw, '\\') {
		return "", false, fmt.Errorf("entry %q contains backslash", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", false, fmt.Errorf("entry %q is an absolute path", raw)
	}
	if len(raw) >= 2 && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) && raw[1] == ':' {
		return "", false, fmt.Errorf("entry %q contains Windows drive prefix", raw)
	}

	// Inspect raw segments BEFORE cleaning so hidden `..` segments are always rejected.
	rawParts := strings.Split(raw, "/")
	cleanedParts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", false, fmt.Errorf("entry %q contains path traversal segment '..'", raw)
		}
		cleanedParts = append(cleanedParts, seg)
	}
	if len(cleanedParts) == 0 {
		return "", false, nil
	}
	// Strip the single leading npm package root folder (e.g. "package/index.js" -> "index.js").
	if len(cleanedParts) == 1 {
		// Directory-only root entry (e.g. "package/").
		return "", false, nil
	}
	cleanedParts = cleanedParts[1:]
	if len(cleanedParts) > lim.MaxPathDepth {
		return "", false, fmt.Errorf("entry %q exceeds max depth %d", raw, lim.MaxPathDepth)
	}
	rel = path.Join(cleanedParts...)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false, fmt.Errorf("entry %q resolves outside root", raw)
	}
	if len(rel) > lim.MaxPathLen {
		return "", false, fmt.Errorf("entry %q exceeds max path length %d", rel, lim.MaxPathLen)
	}
	return rel, true, nil
}

func isPathWithinDir(rootDir, targetPath string) bool {
	absRoot, err1 := filepath.Abs(rootDir)
	absTarget, err2 := filepath.Abs(targetPath)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
