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
	"math"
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
	algo, digests, err := parseSRICandidates(sri)
	if err != nil {
		return "", nil, err
	}
	return algo, digests[0], nil
}

// parseSRICandidates collects all valid digests for the strongest supported
// algorithm in sri so multi-digest SRI strings match if any equal-rank digest matches.
func parseSRICandidates(sri string) (algo string, digests [][]byte, err error) {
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
		if r == 0 || r < bestRank {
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
		if r > bestRank {
			algo = a
			digests = [][]byte{dec}
			bestRank = r
		} else {
			digests = append(digests, dec)
		}
	}
	if bestRank == 0 {
		return "", nil, newPkgErr(CodeIntegrityMismatch, ErrIntegrityMismatch, "", "", "", fmt.Sprintf("unsupported SRI algorithm in %q", sri))
	}
	return algo, digests, nil
}

func matchesAnyDigest(got []byte, candidates [][]byte) bool {
	matched := false
	for _, want := range candidates {
		if subtle.ConstantTimeCompare(got, want) == 1 {
			matched = true
		}
	}
	return matched
}

// VerifySRI verifies data against expectedSRI using constant-time digest comparison.
func VerifySRI(expectedSRI string, data []byte) error {
	algo, candidates, err := parseSRICandidates(expectedSRI)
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
	if !matchesAnyDigest(got, candidates) {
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

type ctxBoundedReader struct {
	ctx   context.Context
	r     io.Reader
	limit int64
	read  int64
}

func (b *ctxBoundedReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if b.read >= b.limit {
		var one [1]byte
		n, err := b.r.Read(one[:])
		if n > 0 {
			b.read += int64(n)
			return 0, ErrBudgetExceeded
		}
		if err != nil {
			return 0, err
		}
		return 0, ErrBudgetExceeded
	}
	rem := b.limit - b.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	if err != nil {
		return n, err
	}
	if err := b.ctx.Err(); err != nil {
		return n, err
	}
	return n, nil
}

func decompressedTarStreamLimit(lim UnpackLimits) int64 {
	// Bound total decompressed tar stream bytes (file payloads + tar headers +
	// 512-byte block padding + PAX metadata + end-of-archive blocks) so skipped
	// entries or metadata padding cannot bypass MaxTotalBytes.
	files := int64(lim.MaxFiles)
	if files < 1 {
		files = 1
	}
	const perEntryOverhead int64 = 2048
	var headerOverhead int64
	if files > (math.MaxInt64/perEntryOverhead)-4 {
		headerOverhead = math.MaxInt64 / 2
	} else {
		headerOverhead = (files + 4) * perEntryOverhead
	}
	if lim.MaxTotalBytes > math.MaxInt64-headerOverhead {
		return math.MaxInt64
	}
	return lim.MaxTotalBytes + headerOverhead
}

// VerifyAndExtractTarball streams a compressed npm tarball from r, verifies its
// mandatory SRI digest BEFORE decompressing or creating any files, and safely
// extracts regular files into destDir under strict anti-traversal/zip-bomb guards.
func VerifyAndExtractTarball(ctx context.Context, r io.Reader, expectedSRI, pkgName, ver, destDir string, limits UnpackLimits) (*ExtractStats, error) {
	lim := limits.withDefaults()
	algo, expectedDigests, err := parseSRICandidates(expectedSRI)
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
			if errors.Is(rErr, ErrBudgetExceeded) {
				return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", fmt.Sprintf("tarball exceeds %d byte limit", lim.MaxTarballBytes))
			}
			if ctx.Err() != nil {
				return nil, newPkgErr(CodeCanceled, ctx.Err(), pkgName, ver, "", "tarball read canceled")
			}
			return nil, newPkgErr(CodeRegistryHTTP, rErr, pkgName, ver, "", "reading tarball stream failed")
		}
	}

	if !matchesAnyDigest(h.Sum(nil), expectedDigests) {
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

	boundedDecomp := &ctxBoundedReader{
		ctx:   ctx,
		r:     gzr,
		limit: decompressedTarStreamLimit(lim),
	}
	tr := tar.NewReader(boundedDecomp)
	stats := &ExtractStats{
		FileHashes: make(map[string]string),
	}
	entryCount := 0
	metaHeaderCount := 0
	skippedRootDirs := 0
	maxMetaHeaders := lim.MaxFiles*2 + 16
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
			if errors.Is(err, ErrBudgetExceeded) {
				return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", "tarball decompressed stream exceeds size budget")
			}
			if ctx.Err() != nil {
				return nil, newPkgErr(CodeCanceled, ctx.Err(), pkgName, ver, "", "tarball extraction canceled")
			}
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid tar header: %v", err))
		}

		// Bound PAX/GNU extended metadata headers so metadata floods cannot bypass budgets.
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			metaHeaderCount++
			if metaHeaderCount > maxMetaHeaders {
				return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", "tarball exceeds extended header budget")
			}
			continue
		}

		// Strictly reject symlinks, hardlinks, devices, FIFOs, and unknown special nodes.
		switch hdr.Typeflag {
		case tar.TypeDir:
			rel, ok, sErr := sanitizeTarEntryPath(hdr.Name, lim)
			if sErr != nil {
				return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", sErr.Error())
			}
			if !ok {
				skippedRootDirs++
				if entryCount+skippedRootDirs > lim.MaxFiles+1 {
					return nil, newPkgErr(CodeBudgetExceeded, ErrBudgetExceeded, pkgName, ver, "", fmt.Sprintf("tarball exceeds max entry count (%d)", lim.MaxFiles))
				}
				continue
			}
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
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("tarball regular file %q must reside under top-level package directory", hdr.Name))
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
			if ctx.Err() != nil {
				return nil, newPkgErr(CodeCanceled, ctx.Err(), pkgName, ver, "", "tarball extraction canceled")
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
	// in case registry metadata omitted them. Decode into raw map keys so case-variant
	// fields (e.g. "SCRIPTS", "GYPFILE") can never mask exact-case policy fields, strip
	// UTF-8 BOM, and fail closed on empty, non-object, or invalid JSON.
	if stats.HasPackageJSON {
		cleanPkgJSON := bytes.TrimPrefix(rootPkgJSON, []byte{0xEF, 0xBB, 0xBF})
		var rawObj map[string]json.RawMessage
		if err := json.Unmarshal(cleanPkgJSON, &rawObj); err != nil || rawObj == nil {
			return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid root package.json: %v", err))
		}
		var (
			manifestVer      string
			rawScripts       map[string]any
			hasInstallScript bool
			gypfile          bool
		)
		if rawV, ok := rawObj["version"]; ok && string(bytes.TrimSpace(rawV)) != "null" {
			if err := json.Unmarshal(rawV, &manifestVer); err != nil {
				return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid root package.json version: %v", err))
			}
		}
		if rawS, ok := rawObj["scripts"]; ok && string(bytes.TrimSpace(rawS)) != "null" {
			if err := json.Unmarshal(rawS, &rawScripts); err != nil {
				return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid root package.json scripts: %v", err))
			}
		}
		if rawH, ok := rawObj["hasInstallScript"]; ok && string(bytes.TrimSpace(rawH)) != "null" {
			if err := json.Unmarshal(rawH, &hasInstallScript); err != nil {
				return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid root package.json hasInstallScript: %v", err))
			}
		}
		if rawG, ok := rawObj["gypfile"]; ok && string(bytes.TrimSpace(rawG)) != "null" {
			if err := json.Unmarshal(rawG, &gypfile); err != nil {
				return nil, newPkgErr(CodeTarballUnsafe, ErrTarballUnsafe, pkgName, ver, "", fmt.Sprintf("invalid root package.json gypfile: %v", err))
			}
		}
		scripts := make(map[string]string, len(rawScripts))
		for k, rawVal := range rawScripts {
			if s, ok := rawVal.(string); ok {
				scripts[k] = s
			} else if rawVal != nil {
				scripts[k] = fmt.Sprint(rawVal)
			}
		}
		v := manifestVer
		if v == "" {
			v = ver
		}
		if sErr := CheckVersionSupported(pkgName, &PackumentVersion{
			Name:             pkgName,
			Version:          v,
			Scripts:          scripts,
			HasInstallScript: hasInstallScript,
			Gypfile:          gypfile,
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
