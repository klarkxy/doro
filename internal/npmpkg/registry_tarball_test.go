package npmpkg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type rawTarEntry struct {
	Name     string
	Body     []byte
	Typeflag byte
	Linkname string
}

func buildTestTarball(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	entries := make([]rawTarEntry, 0, len(files)+1)
	entries = append(entries, rawTarEntry{Name: "package/", Typeflag: tar.TypeDir})
	for rel, content := range files {
		entries = append(entries, rawTarEntry{
			Name:     "package/" + strings.TrimPrefix(rel, "/"),
			Body:     []byte(content),
			Typeflag: tar.TypeReg,
		})
	}
	return buildRawTarball(t, entries)
}

func buildRawTarball(t *testing.T, entries []rawTarEntry) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		tf := e.Typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.Name,
			Mode:     0o644,
			Size:     int64(len(e.Body)),
			Typeflag: tf,
			Linkname: e.Linkname,
		}
		if tf == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar WriteHeader(%q): %v", e.Name, err)
		}
		if len(e.Body) > 0 && (tf == tar.TypeReg || tf == tar.TypeRegA) {
			if _, err := tw.Write(e.Body); err != nil {
				t.Fatalf("tar Write(%q): %v", e.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	raw := buf.Bytes()
	return raw, ComputeSRI512(raw)
}

func TestRegistryMetadataDiscovery(t *testing.T) {
	var tarballHits atomic.Int32
	var packumentHits atomic.Int32
	var notModifiedHits atomic.Int32
	var fallbackAcceptHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/-/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 3,
				"objects": []map[string]any{
					{"package": map[string]any{"name": "tiny-ms", "version": "2.1.3", "description": "ms parser"}},
					{"package": map[string]any{"name": "tiny-slug", "version": "1.0.0", "description": "slug helper"}},
				},
			})
		case r.URL.Path == "/tiny-ms":
			packumentHits.Add(1)
			if r.Header.Get("If-None-Match") == `"etag-v1"` {
				notModifiedHits.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-v1"`)
			doc := Packument{
				Name:        "tiny-ms",
				Description: "Convert time strings to ms",
				DistTags:    map[string]string{"latest": "2.1.3", "next": "3.0.0-beta.1"},
				Readme:      "# tiny-ms\n" + strings.Repeat("A", 120),
				Versions: map[string]*PackumentVersion{
					"1.0.0":        {Name: "tiny-ms", Version: "1.0.0", License: "MIT"},
					"2.0.0":        {Name: "tiny-ms", Version: "2.0.0", License: "MIT"},
					"2.1.3":        {Name: "tiny-ms", Version: "2.1.3", License: "MIT", Type: "commonjs"},
					"3.0.0-beta.1": {Name: "tiny-ms", Version: "3.0.0-beta.1", License: "MIT", Type: "module"},
				},
			}
			_ = json.NewEncoder(w).Encode(doc)
		case r.URL.Path == "/strict-json":
			// Reject abbreviated Accept header to verify fallback to application/json.
			if strings.Contains(r.Header.Get("Accept"), "install-v1") {
				fallbackAcceptHits.Add(1)
				w.WriteHeader(http.StatusNotAcceptable)
				return
			}
			_ = json.NewEncoder(w).Encode(Packument{
				Name:     "strict-json",
				DistTags: map[string]string{"latest": "1.0.0"},
				Versions: map[string]*PackumentVersion{
					"1.0.0": {
						Name:    "strict-json",
						Version: "1.0.0",
						Scripts: map[string]string{"postinstall": "node evil.js"},
					},
				},
			})
		case strings.Contains(r.URL.Path, "/-/"):
			tarballHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &RegistryClient{
		Router: &RegistryRouter{
			DefaultRegistry: &RegistryConfig{ID: "public", URL: srv.URL},
		},
	}
	ctx := context.Background()

	// 1. Search with pagination
	sr, err := client.Search(ctx, "tiny", SearchOptions{Size: 2, From: 0})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if sr.Total != 3 || len(sr.Items) != 2 || !sr.Truncated || sr.Items[0].Name != "tiny-ms" {
		t.Fatalf("unexpected SearchResult: %+v", sr)
	}

	// 2. Info (metadata only)
	info, err := client.Info(ctx, "tiny-ms")
	if err != nil {
		t.Fatalf("Info failed: %v", err)
	}
	if info.LatestVersion != "2.1.3" || info.VersionCount != 4 || !info.Supported || info.License != "MIT" {
		t.Fatalf("unexpected PackageInfo: %+v", info)
	}

	// 3. Versions (hits ETag 304 on cached abbreviated packument + paginated SemVer descending)
	vers, err := client.Versions(ctx, "tiny-ms", VersionsOptions{Limit: 2, Offset: 0})
	if err != nil {
		t.Fatalf("Versions failed: %v", err)
	}
	if vers.Total != 4 || !vers.Truncated || len(vers.Versions) != 2 || vers.Versions[0] != "3.0.0-beta.1" || vers.Versions[1] != "2.1.3" {
		t.Fatalf("unexpected VersionsResult: %+v", vers)
	}
	if notModifiedHits.Load() < 1 {
		t.Fatalf("expected ETag 304 cache hit, got %d", notModifiedHits.Load())
	}

	// 4. Readme with byte truncation
	rm, err := client.Readme(ctx, "tiny-ms", 32)
	if err != nil {
		t.Fatalf("Readme failed: %v", err)
	}
	if !rm.Truncated || len(rm.Content) > 32 || !strings.HasPrefix(rm.Content, "# tiny-ms") {
		t.Fatalf("unexpected ReadmeResult: %+v", rm)
	}

	// 5. Abbreviated Accept fallback + unsupported lifecycle script surfaced in Info
	info2, err := client.Info(ctx, "strict-json")
	if err != nil {
		t.Fatalf("Info(strict-json) failed: %v", err)
	}
	if fallbackAcceptHits.Load() != 1 || info2.Supported || !strings.Contains(info2.Unsupported, "postinstall") {
		t.Fatalf("expected 406 fallback & unsupported flag, got hits=%d info=%+v", fallbackAcceptHits.Load(), info2)
	}

	// Zero tarball downloads during metadata-only discovery.
	if tarballHits.Load() != 0 {
		t.Fatalf("metadata discovery downloaded %d tarballs, want 0", tarballHits.Load())
	}
}

func TestRegistryPrivateRoutingAndAuthIsolation(t *testing.T) {
	const secretToken = "super-secret-corp-token-999"

	var publicHits atomic.Int32
	var privateHits atomic.Int32
	var crossOriginSawAuth atomic.Bool

	crossOriginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			crossOriginSawAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer crossOriginSrv.Close()

	publicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		publicHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer publicSrv.Close()

	privateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		privateHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+secretToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/@corp/widget", "/@corp%2Fwidget", "/internal-utils":
			name := "internal-utils"
			if strings.Contains(r.URL.Path, "corp") {
				name = "@corp/widget"
			}
			_ = json.NewEncoder(w).Encode(Packument{
				Name:     name,
				DistTags: map[string]string{"latest": "1.0.0"},
				Versions: map[string]*PackumentVersion{
					"1.0.0": {Name: name, Version: "1.0.0"},
				},
			})
		case "/redirect-private":
			http.Redirect(w, r, crossOriginSrv.URL+"/leak", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer privateSrv.Close()

	router := &RegistryRouter{
		DefaultRegistry: &RegistryConfig{ID: "public", URL: publicSrv.URL},
		Registries: []RegistryConfig{
			{
				ID:              "corp",
				URL:             privateSrv.URL,
				Scopes:          []string{"@corp"},
				PrivatePatterns: []string{"internal-*"},
				AuthTokenEnv:    "CORP_NPM_TOKEN",
				Private:         true,
			},
		},
		PrivatePatterns: []string{"@secret/*", "unconfigured-priv-*"},
	}

	client := &RegistryClient{
		Router: router,
		Getenv: func(k string) string {
			if k == "CORP_NPM_TOKEN" {
				return secretToken
			}
			return ""
		},
	}

	ctx := context.Background()
	// Scoped private package -> private registry only.
	if info, err := client.Info(ctx, "@corp/widget"); err != nil || info.RegistryID != "corp" {
		t.Fatalf("Info(@corp/widget) = (%+v, %v)", info, err)
	}
	// Pattern-matched private package -> private registry only.
	if info, err := client.Info(ctx, "internal-utils"); err != nil || info.RegistryID != "corp" {
		t.Fatalf("Info(internal-utils) = (%+v, %v)", info, err)
	}
	// Unconfigured private scope/pattern MUST fail closed with 0 public hits.
	if _, err := client.Info(ctx, "@secret/vault"); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("Info(@secret/vault) = %v, want ErrPrivateBlocked", err)
	}
	if _, err := client.Info(ctx, "unconfigured-priv-api"); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("Info(unconfigured-priv-api) = %v, want ErrPrivateBlocked", err)
	}
	if publicHits.Load() != 0 {
		t.Fatalf("private packages leaked %d requests to public registry, want 0", publicHits.Load())
	}
	if privateHits.Load() != 2 {
		t.Fatalf("privateHits = %d, want 2", privateHits.Load())
	}

	// Cross-origin redirect for private registry MUST be rejected and never send Authorization.
	privReg := &router.Registries[0]
	_, err := client.DownloadTarball(ctx, privReg, "@corp/widget", "1.0.0", privateSrv.URL+"/redirect-private")
	if err == nil {
		t.Fatalf("expected cross-origin redirect from private registry to fail")
	}
	if crossOriginSawAuth.Load() {
		t.Fatalf("Authorization header leaked across origin")
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("secret token leaked in error message: %v", err)
	}

	// Nil registry config must not panic.
	if _, err := client.DownloadTarball(ctx, nil, "pkg", "1.0.0", publicSrv.URL+"/pkg.tgz"); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("nil reg DownloadTarball = %v, want ErrInvalidSpec", err)
	}

	// Private registry MUST reject direct cross-origin tarball URLs outright (0 requests to foreign host).
	if _, err := client.DownloadTarball(ctx, privReg, "@corp/widget", "1.0.0", crossOriginSrv.URL+"/evil.tgz"); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("private cross-origin tarball URL = %v, want ErrPrivateBlocked", err)
	}

	// Search without explicit RegistryID MUST NOT send private scopes/patterns to public registry!
	for _, privQuery := range []string{"@corp/widget", "@corp", "scope:corp", "internal-utils", "@secret/vault"} {
		if _, err := client.Search(ctx, privQuery, SearchOptions{}); !errors.Is(err, ErrPrivateBlocked) {
			t.Fatalf("Search(%q) without RegistryID = %v, want ErrPrivateBlocked", privQuery, err)
		}
	}
	if publicHits.Load() != 0 {
		t.Fatalf("private search/tarball leaked %d requests to public registry, want 0", publicHits.Load())
	}

	// Embedded credentials in registry URL must be rejected.
	badReg := RegistryConfig{ID: "bad", URL: "https://user:pass@registry.example.com"}
	if _, err := badReg.NormalizedURL(); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("expected embedded credentials in registry URL to be rejected, got %v", err)
	}
}

func TestTarballSRIAndSecurityGuards(t *testing.T) {
	ctx := context.Background()

	// 1. Valid SHA-512 & SHA-1 fallback
	goodBytes, goodSRI := buildTestTarball(t, map[string]string{
		"package.json": `{"name":"safe-pkg","version":"1.0.0","main":"index.js"}`,
		"index.js":     `module.exports = 42;`,
	})
	destGood := filepath.Join(t.TempDir(), "good")
	stats, err := VerifyAndExtractTarball(ctx, bytes.NewReader(goodBytes), goodSRI, "safe-pkg", "1.0.0", destGood, DefaultUnpackLimits())
	if err != nil {
		t.Fatalf("valid tarball failed: %v", err)
	}
	if stats.FileCount != 2 || !stats.HasPackageJSON || len(stats.FileHashes) != 2 {
		t.Fatalf("unexpected ExtractStats: %+v", stats)
	}

	sha1Sum := sha1.Sum(goodBytes)
	sha1SRI, err := PackumentDist{Shasum: hex.EncodeToString(sha1Sum[:])}.EffectiveSRI()
	if err != nil {
		t.Fatalf("EffectiveSRI sha1 fallback failed: %v", err)
	}
	destSHA1 := filepath.Join(t.TempDir(), "sha1")
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(goodBytes), sha1SRI, "safe-pkg", "1.0.0", destSHA1, DefaultUnpackLimits()); err != nil {
		t.Fatalf("sha1 fallback tarball failed: %v", err)
	}

	// 2. SRI mismatch MUST reject BEFORE creating any extracted files.
	tampered := append([]byte(nil), goodBytes...)
	tampered[len(tampered)-1] ^= 0xff
	destBadSRI := filepath.Join(t.TempDir(), "bad-sri")
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(tampered), goodSRI, "safe-pkg", "1.0.0", destBadSRI, DefaultUnpackLimits()); !errors.Is(err, ErrIntegrityMismatch) {
		t.Fatalf("tampered tarball = %v, want ErrIntegrityMismatch", err)
	}
	if _, statErr := os.Stat(destBadSRI); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected 0 files/dirs created on SRI mismatch, stat err = %v", statErr)
	}

	// 3. Malicious entries: path traversal, absolute, Windows drive, backslash, symlink, hardlink, FIFO.
	unsafeCases := []struct {
		name    string
		entries []rawTarEntry
		wantErr error
	}{
		{
			name: "dotdot traversal",
			entries: []rawTarEntry{
				{Name: "package/../escape.js", Body: []byte("bad"), Typeflag: tar.TypeReg},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "leading dotdot",
			entries: []rawTarEntry{
				{Name: "../escape.js", Body: []byte("bad"), Typeflag: tar.TypeReg},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "absolute path",
			entries: []rawTarEntry{
				{Name: "/etc/passwd", Body: []byte("bad"), Typeflag: tar.TypeReg},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "windows drive",
			entries: []rawTarEntry{
				{Name: "C:/evil.js", Body: []byte("bad"), Typeflag: tar.TypeReg},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "backslash",
			entries: []rawTarEntry{
				{Name: `package/a\b.js`, Body: []byte("bad"), Typeflag: tar.TypeReg},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "symlink",
			entries: []rawTarEntry{
				{Name: "package/link.js", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "hardlink",
			entries: []rawTarEntry{
				{Name: "package/hard.js", Typeflag: tar.TypeLink, Linkname: "package/index.js"},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "fifo",
			entries: []rawTarEntry{
				{Name: "package/pipe", Typeflag: tar.TypeFifo},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "native .node addon",
			entries: []rawTarEntry{
				{Name: "package/build/Release/binding.node", Body: []byte{0x7f, 'E', 'L', 'F'}, Typeflag: tar.TypeReg},
			},
			wantErr: ErrUnsupportedNative,
		},
		{
			name: "hidden postinstall in extracted package.json",
			entries: []rawTarEntry{
				{Name: "package/package.json", Body: []byte(`{"name":"sneaky","version":"1.0.0","scripts":{"postinstall":"curl evil"}}`), Typeflag: tar.TypeReg},
			},
			wantErr: ErrUnsupportedLifecycle,
		},
		{
			name: "hidden gypfile in extracted package.json",
			entries: []rawTarEntry{
				{Name: "package/package.json", Body: []byte(`{"name":"sneaky-gyp","version":"1.0.0","gypfile":true}`), Typeflag: tar.TypeReg},
			},
			wantErr: ErrUnsupportedNative,
		},
		{
			name: "case-conflicting duplicate package.json",
			entries: []rawTarEntry{
				{Name: "package/package.json", Body: []byte(`{"name":"case-dup","version":"1.0.0"}`), Typeflag: tar.TypeReg},
				{Name: "package/PACKAGE.JSON", Body: []byte(`{"name":"case-dup","version":"1.0.0","scripts":{"postinstall":"evil"}}`), Typeflag: tar.TypeReg},
			},
			wantErr: ErrTarballUnsafe,
		},
		{
			name: "utf8 bom prefixed package.json with postinstall",
			entries: []rawTarEntry{
				{Name: "package/package.json", Body: append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"name":"bom-evil","version":"1.0.0","scripts":{"postinstall":"evil"}}`)...), Typeflag: tar.TypeReg},
			},
			wantErr: ErrUnsupportedLifecycle,
		},
		{
			name: "malformed root package.json fails closed",
			entries: []rawTarEntry{
				{Name: "package/package.json", Body: []byte(`{"name":"broken"`), Typeflag: tar.TypeReg},
			},
			wantErr: ErrTarballUnsafe,
		},
	}

	for _, tc := range unsafeCases {
		t.Run(tc.name, func(t *testing.T) {
			raw, sri := buildRawTarball(t, tc.entries)
			dest := filepath.Join(t.TempDir(), "extract")
			_, err := VerifyAndExtractTarball(ctx, bytes.NewReader(raw), sri, "evil", "1.0.0", dest, DefaultUnpackLimits())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("case %q: got err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}

	// 4. Zip-bomb / decompression & file count limits.
	bigData := strings.Repeat("Z", 1024*64)
	bombBytes, bombSRI := buildTestTarball(t, map[string]string{
		"package.json": `{"name":"bomb","version":"1.0.0"}`,
		"big.txt":      bigData,
	})
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(bombBytes), bombSRI, "bomb", "1.0.0", filepath.Join(t.TempDir(), "bomb"), UnpackLimits{
		MaxTotalBytes: 4096,
	}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("zip-bomb MaxTotalBytes = %v, want ErrBudgetExceeded", err)
	}
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(bombBytes), bombSRI, "bomb", "1.0.0", filepath.Join(t.TempDir(), "files"), UnpackLimits{
		MaxFiles: 1,
	}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("MaxFiles = %v, want ErrBudgetExceeded", err)
	}
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(bombBytes), bombSRI, "bomb", "1.0.0", filepath.Join(t.TempDir(), "depth"), UnpackLimits{
		MaxPathLen: 5,
	}); !errors.Is(err, ErrTarballUnsafe) {
		t.Fatalf("MaxPathLen = %v, want ErrTarballUnsafe", err)
	}

	// 5. Directory-entry bomb: many tar.TypeDir entries must be bounded by MaxFiles.
	dirEntries := []rawTarEntry{{Name: "package/", Typeflag: tar.TypeDir}}
	for i := 0; i < 6; i++ {
		dirEntries = append(dirEntries, rawTarEntry{Name: "package/d" + string(rune('a'+i)) + "/", Typeflag: tar.TypeDir})
	}
	dirBombBytes, dirBombSRI := buildRawTarball(t, dirEntries)
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(dirBombBytes), dirBombSRI, "dirbomb", "1.0.0", filepath.Join(t.TempDir(), "dirbomb"), UnpackLimits{
		MaxFiles: 3,
	}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("dir bomb MaxFiles = %v, want ErrBudgetExceeded", err)
	}
}
