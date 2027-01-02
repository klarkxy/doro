package preview

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Explicit v0.1 safety limits for read-only right-sidebar previews.
const (
	MaxPreviewBytes  = 512 * 1024 // 512 KiB file read limit
	MaxRenderLines   = 400        // bounded UI line widgets for code/text previews
	MaxRenderBytes   = 32 * 1024  // bounded UI characters for code/text previews
	MaxTableRows     = 200
	MaxTableCols     = 24
	MaxDirEntries    = 200
	MaxDirScanWindow = 600 // bound raw readdir entries scanned per refresh to stay UI-responsive
	MaxHexBytes      = 32
)

// Kind identifies how the desktop host renders a validated read-only preview.
type Kind string

const (
	KindText      Kind = "text"
	KindCode      Kind = "code"
	KindMarkdown  Kind = "markdown"
	KindTable     Kind = "table"
	KindStaticWeb Kind = "static_web" // .html/.htm/.svg: static read-only source ONLY in v0.1 (no WebView2, no scripts)
	KindBinary    Kind = "binary"
	KindResult    Kind = "result"
)

// Freshness describes whether the underlying file on disk matches the loaded preview snapshot.
type Freshness int

const (
	Fresh Freshness = iota
	Changed
	Deleted
	PermissionDenied
	Unauthorized
	Unreadable
)

// TableData holds bounded tabular data extracted from CSV, TSV, or JSON arrays.
type TableData struct {
	Columns       []string
	Rows          [][]string
	TotalRows     int
	TruncatedRows bool
	TruncatedCols bool
}

// BinaryMeta holds safe metadata for binary files without dumping raw binary content.
type BinaryMeta struct {
	MIME       string
	SHA256Head string
	HexPrefix  string
	Redacted   bool
}

// DirEntry describes one authorized child file or folder inside the workspace.
type DirEntry struct {
	Name     string
	RelPath  string
	Dir      bool
	Size     int64
	Modified time.Time
}

// Document is an immutable, redacted read-only preview snapshot of a workspace file or execution result.
type Document struct {
	ID            string
	Kind          Kind
	Title         string
	RelPath       string // redacted display path
	RawRelPath    string // original relative path for authorized refresh
	RootDir       string // canonical authorized workspace root bound at load time
	FullPath      string // canonical resolved path bound at load time
	Language      string
	Size          int64
	ModTime       time.Time
	Text          string // bounded & redacted text ready for UI rendering
	TotalLines    int
	TruncatedText bool
	Notice        string
	ParseError    string
	Table         *TableData
	Binary        *BinaryMeta
	Generation    int   // non-zero for KindResult tied to a VM generation
	Turn          int64 // non-zero for KindResult
}

// DirListing holds one bounded directory listing inside the authorized workspace.
type DirListing struct {
	RelDir        string
	Entries       []DirEntry
	Truncated     bool
	ScanTruncated bool
}

func isInvalidDirEntryName(name string) bool {
	return name == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\`) ||
		strings.ContainsRune(name, '\x00')
}

// ListDir enumerates entries inside relDir under rootDir while strictly filtering out
// any symlink or junction target that escapes the authorized workspace root and bounding
// scan volume so very large directories never block the UI.
func ListDir(rootDir, relDir string) (*DirListing, error) {
	realRoot, err := ResolveWorkspaceRoot(rootDir)
	if err != nil {
		return nil, err
	}
	resolved, relSlash, err := resolveWithinResolvedRoot(realRoot, relDir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, mapFSError(err, relDir)
	}
	if !info.IsDir() {
		return nil, &Error{Kind: ErrInvalidRoot, Path: relDir, Message: "指定路径不是目录。"}
	}
	dirFile, err := os.Open(resolved)
	if err != nil {
		return nil, mapFSError(err, relDir)
	}
	defer dirFile.Close()

	rawEntries, readErr := dirFile.ReadDir(MaxDirScanWindow + 1)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, mapFSError(readErr, relDir)
	}

	out := &DirListing{RelDir: relSlash}
	if len(rawEntries) > MaxDirScanWindow {
		rawEntries = rawEntries[:MaxDirScanWindow]
		out.ScanTruncated = true
	}

	for _, de := range rawEntries {
		name := de.Name()
		if name == ".git" || isInvalidDirEntryName(name) {
			continue
		}
		entryInfo, err := de.Info()
		if err != nil {
			continue
		}
		childRel := name
		if relSlash != "." && relSlash != "" {
			childRel = path.Join(relSlash, name)
		}
		if entryInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			childResolved, _, err := resolveWithinResolvedRoot(realRoot, childRel)
			if err != nil {
				// Hide symlink/junction targets that escape workspace root.
				continue
			}
			st, err := os.Stat(childResolved)
			if err != nil {
				continue
			}
			entryInfo = st
		}
		if !entryInfo.IsDir() && !entryInfo.Mode().IsRegular() {
			continue
		}
		out.Entries = append(out.Entries, DirEntry{
			Name:     name,
			RelPath:  childRel,
			Dir:      entryInfo.IsDir(),
			Size:     entryInfo.Size(),
			Modified: entryInfo.ModTime(),
		})
	}

	slices.SortFunc(out.Entries, func(a, b DirEntry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	if len(out.Entries) > MaxDirEntries {
		out.Entries = out.Entries[:MaxDirEntries]
		out.Truncated = true
	}
	return out, nil
}

// LoadFile reads and formats a workspace-contained file safely without executing scripts or commands.
// All displayed text fields (including binary hex summaries) are guarded by redact when provided.
func LoadFile(rootDir, target string, redact func(string) string) (*Document, error) {
	realRoot, err := ResolveWorkspaceRoot(rootDir)
	if err != nil {
		return nil, err
	}
	resolved, relSlash, err := ResolveWithinWorkspace(realRoot, target)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, mapFSErrorRedacted(err, relSlash, redact)
	}
	if info.IsDir() {
		return nil, &Error{Kind: ErrIsDirectory, Path: relSlash, Message: fmt.Sprintf("%s 是目录，请选择目录内的具体文件。", applyRedact(redact, relSlash))}
	}
	if !info.Mode().IsRegular() {
		return nil, &Error{Kind: ErrNotRegularFile, Path: relSlash, Message: fmt.Sprintf("%s 不是普通文件，已拒绝预览。", applyRedact(redact, relSlash))}
	}
	if info.Size() > MaxPreviewBytes {
		return nil, &Error{
			Kind:    ErrOversized,
			Path:    relSlash,
			Size:    info.Size(),
			Limit:   MaxPreviewBytes,
			Message: fmt.Sprintf("文件 %s 大小为 %s，超过首版只读预览上限（%s）。", applyRedact(redact, filepath.Base(relSlash)), FormatBytes(info.Size()), FormatBytes(MaxPreviewBytes)),
		}
	}

	f, err := os.Open(resolved)
	if err != nil {
		return nil, mapFSErrorRedacted(err, relSlash, redact)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, MaxPreviewBytes+1))
	if err != nil {
		return nil, mapFSErrorRedacted(err, relSlash, redact)
	}
	if int64(len(data)) > MaxPreviewBytes {
		return nil, &Error{
			Kind:    ErrOversized,
			Path:    relSlash,
			Size:    int64(len(data)),
			Limit:   MaxPreviewBytes,
			Message: fmt.Sprintf("文件 %s 超过首版只读预览上限（%s）。", applyRedact(redact, filepath.Base(relSlash)), FormatBytes(MaxPreviewBytes)),
		}
	}

	doc := &Document{
		ID:         "file:" + realRoot + "::" + relSlash,
		Title:      applyRedact(redact, filepath.Base(relSlash)),
		RelPath:    applyRedact(redact, relSlash),
		RawRelPath: relSlash,
		RootDir:    realRoot,
		FullPath:   resolved,
		Size:       int64(len(data)),
		ModTime:    info.ModTime(),
	}

	if isBinary(data) {
		sum := sha256.Sum256(data)
		doc.Kind = KindBinary
		doc.Notice = "检测到二进制文件：仅展示安全元信息，不渲染原始内容。"
		hexSummary := formatHexPreview(data[:min(len(data), MaxHexBytes)])
		redactedBinary := false
		// Never expose reversible hex bytes if the file content matches any registered secret.
		if redact != nil && redact(string(data)) != string(data) {
			hexSummary = "（包含受保护内容，已隐藏字节摘要）"
			redactedBinary = true
		}
		doc.Binary = &BinaryMeta{
			MIME:       http.DetectContentType(data[:min(len(data), 512)]),
			SHA256Head: hex.EncodeToString(sum[:8]),
			HexPrefix:  hexSummary,
			Redacted:   redactedBinary,
		}
		return doc, nil
	}

	rawText := NormalizeLineEndings(string(data))
	redactedText := applyRedact(redact, rawText)
	ext := strings.ToLower(filepath.Ext(relSlash))

	switch ext {
	case ".html", ".htm", ".svg":
		// v0.1 strict boundary: NEVER launch WebView2 or run HTML/SVG scripts.
		doc.Kind = KindStaticWeb
		doc.Language = strings.TrimPrefix(ext, ".")
		if doc.Language == "htm" {
			doc.Language = "html"
		}
		setClippedText(doc, redactedText)
		doc.Notice = "安全边界：v0.1 不启用 WebView2 且不执行 HTML/SVG 脚本，仅展示只读源码（隔离画布在后续阶段验收）。"
	case ".csv", ".tsv":
		doc.Kind = KindTable
		doc.Language = strings.TrimPrefix(ext, ".")
		setClippedText(doc, redactedText)
		delim := ','
		if ext == ".tsv" {
			delim = '\t'
		}
		tbl, parseErr := parseDelimitedTable(rawText, delim, redact)
		if parseErr != nil {
			doc.ParseError = applyRedact(redact, parseErr.Error())
		} else {
			doc.Table = tbl
		}
	case ".json":
		doc.Language = "json"
		parsed, err := decodeJSONStrict(rawText)
		if err != nil {
			doc.Kind = KindCode
			setClippedText(doc, redactedText)
			doc.ParseError = applyRedact(redact, "JSON 解析失败："+err.Error())
		} else {
			// Guard against deeply nested JSON causing huge indent expansion before clipping.
			if len(rawText) <= MaxRenderBytes*4 && jsonNestingDepth(rawText) <= 64 {
				var pretty bytes.Buffer
				if err := json.Indent(&pretty, []byte(rawText), "", "  "); err == nil {
					setClippedText(doc, applyRedact(redact, pretty.String()))
				} else {
					setClippedText(doc, redactedText)
				}
			} else {
				setClippedText(doc, redactedText)
			}
			if tbl := jsonToTable(parsed, redact); tbl != nil {
				doc.Kind = KindTable
				doc.Table = tbl
			} else {
				doc.Kind = KindCode
			}
		}
	case ".md", ".markdown":
		doc.Kind = KindMarkdown
		doc.Language = "markdown"
		setClippedText(doc, redactedText)
	default:
		if lang := languageForExt(ext); lang != "" {
			doc.Kind = KindCode
			doc.Language = lang
		} else {
			doc.Kind = KindText
			doc.Language = "text"
		}
		setClippedText(doc, redactedText)
	}

	return doc, nil
}

// FromResult constructs a read-only preview document for a pinned execution result (_n).
func FromResult(name, text string, generation int, turn int64, redact func(string) string) *Document {
	clean := applyRedact(redact, NormalizeLineEndings(text))
	doc := &Document{
		ID:         fmt.Sprintf("result:%d:%d:%s", generation, turn, name),
		Kind:       KindResult,
		Title:      "执行结果 " + name,
		RelPath:    name,
		Language:   "text",
		Size:       int64(len(clean)),
		Generation: generation,
		Turn:       turn,
	}
	setClippedText(doc, clean)
	return doc
}

// CheckFreshness inspects whether the source file behind doc has changed, lost permission, or disappeared on disk.
func CheckFreshness(rootDir string, doc *Document) Freshness {
	if doc == nil || doc.Kind == KindResult || doc.FullPath == "" {
		return Fresh
	}
	checkRoot := doc.RootDir
	if checkRoot == "" {
		checkRoot = rootDir
	}
	resolved, _, err := ResolveWithinWorkspace(checkRoot, doc.FullPath)
	if err != nil {
		return Unauthorized
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Deleted
		}
		if errors.Is(err, os.ErrPermission) {
			return PermissionDenied
		}
		return Unreadable
	}
	if !info.Mode().IsRegular() {
		return Unauthorized
	}
	if info.Size() != doc.Size || !info.ModTime().Equal(doc.ModTime) {
		return Changed
	}
	return Fresh
}

// FormatErrorDraft builds a safe, editable AI draft prompt describing a preview or parse error.
// It never submits automatically and always redacts sensitive tokens.
func FormatErrorDraft(targetPath, errMsg string, redact func(string) string) string {
	p := applyRedact(redact, strings.TrimSpace(targetPath))
	msg := applyRedact(redact, strings.TrimSpace(errMsg))
	if p != "" {
		return fmt.Sprintf("预览文件 `%s` 时遇到问题：%s\n请帮我排查原因并给出修改建议。", p, msg)
	}
	return fmt.Sprintf("预览内容时遇到问题：%s\n请帮我排查原因并给出修改建议。", msg)
}

// FormatBytes renders a human-readable byte size string.
func FormatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	}
}

func setClippedText(doc *Document, text string) {
	if text == "" {
		doc.Text = ""
		doc.TotalLines = 0
		doc.TruncatedText = false
		return
	}
	hasTrailingLF := strings.HasSuffix(text, "\n")
	trimmed := strings.TrimSuffix(text, "\n")
	lines := strings.Split(trimmed, "\n")
	doc.TotalLines = len(lines)
	truncated := false
	if len(lines) > MaxRenderLines {
		lines = lines[:MaxRenderLines]
		truncated = true
	}
	clipped := strings.Join(lines, "\n")
	if hasTrailingLF && !truncated {
		clipped += "\n"
	}
	if len(clipped) > MaxRenderBytes {
		clipped = clipUTF8Bytes(clipped, MaxRenderBytes)
		truncated = true
	}
	doc.Text = clipped
	doc.TruncatedText = truncated
}

func jsonNestingDepth(s string) int {
	depth, maxDepth := 0, 0
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				maxDepth = depth
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return maxDepth
}

func clipUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func decodeJSONStrict(rawText string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(rawText))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("JSON 内容末尾存在多余数据")
	}
	return parsed, nil
}

func parseDelimitedTable(text string, delim rune, redact func(string) string) (*TableData, error) {
	r := csv.NewReader(strings.NewReader(text))
	r.Comma = delim
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("表格解析失败：%w", err)
	}
	if len(records) == 0 {
		return nil, errors.New("表格为空，未检测到数据行。")
	}

	// Determine full column width across header and data rows so wide data rows never silently vanish.
	maxCols := len(records[0])
	for _, rec := range records[1:] {
		if len(rec) > maxCols {
			maxCols = len(rec)
		}
	}
	if maxCols == 0 {
		return nil, errors.New("表格缺少列标题。")
	}
	truncCols := false
	if maxCols > MaxTableCols {
		maxCols = MaxTableCols
		truncCols = true
	}

	cols := make([]string, maxCols)
	for i := range maxCols {
		var title string
		if i < len(records[0]) {
			title = strings.TrimSpace(applyRedact(redact, records[0][i]))
		}
		if title == "" {
			title = fmt.Sprintf("列 %d", i+1)
		}
		cols[i] = title
	}

	dataRows := records[1:]
	total := len(dataRows)
	truncRows := false
	if len(dataRows) > MaxTableRows {
		dataRows = dataRows[:MaxTableRows]
		truncRows = true
	}
	rows := make([][]string, len(dataRows))
	for i, rec := range dataRows {
		row := make([]string, len(cols))
		for j := range cols {
			if j < len(rec) {
				row[j] = applyRedact(redact, rec[j])
			}
		}
		rows[i] = row
	}
	return &TableData{
		Columns:       cols,
		Rows:          rows,
		TotalRows:     total,
		TruncatedRows: truncRows,
		TruncatedCols: truncCols,
	}, nil
}

func jsonToTable(v any, redact func(string) string) *TableData {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	colSet := map[string]bool{}
	var cols []string
	for _, elem := range arr[:min(len(arr), MaxTableRows)] {
		obj, ok := elem.(map[string]any)
		if !ok {
			return nil
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if !colSet[k] {
				colSet[k] = true
				cols = append(cols, k)
			}
		}
	}
	if len(cols) == 0 {
		return nil
	}
	truncCols := false
	if len(cols) > MaxTableCols {
		cols = cols[:MaxTableCols]
		truncCols = true
	}
	displayCols := make([]string, len(cols))
	for i, k := range cols {
		title := strings.TrimSpace(applyRedact(redact, k))
		if title == "" {
			title = fmt.Sprintf("列 %d", i+1)
		}
		displayCols[i] = title
	}

	total := len(arr)
	truncRows := false
	limit := len(arr)
	if limit > MaxTableRows {
		limit = MaxTableRows
		truncRows = true
	}
	rows := make([][]string, limit)
	for i := range limit {
		obj, _ := arr[i].(map[string]any)
		row := make([]string, len(cols))
		for j, k := range cols {
			val, exists := obj[k]
			if !exists || val == nil {
				continue
			}
			switch tv := val.(type) {
			case string:
				row[j] = applyRedact(redact, tv)
			case json.Number:
				row[j] = applyRedact(redact, tv.String())
			case float64, bool:
				row[j] = applyRedact(redact, fmt.Sprint(tv))
			default:
				b, _ := json.Marshal(tv)
				row[j] = applyRedact(redact, string(b))
			}
		}
		rows[i] = row
	}
	return &TableData{
		Columns:       displayCols,
		Rows:          rows,
		TotalRows:     total,
		TruncatedRows: truncRows,
		TruncatedCols: truncCols,
	}
}

func isBinary(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	// data is bounded to MaxPreviewBytes (512 KiB), so checking the full slice avoids
	// splitting multi-byte UTF-8 sequences at an arbitrary sample boundary.
	return !utf8.Valid(data)
}

func formatHexPreview(data []byte) string {
	if len(data) == 0 {
		return "(空)"
	}
	parts := make([]string, len(data))
	for i, b := range data {
		parts[i] = fmt.Sprintf("%02x", b)
	}
	return strings.Join(parts, " ")
}

// NormalizeLineEndings converts CRLF and bare CR line endings to LF.
func NormalizeLineEndings(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func applyRedact(redact func(string) string, s string) string {
	if redact == nil {
		return s
	}
	return redact(s)
}

func mapFSError(err error, target string) error {
	return mapFSErrorRedacted(err, target, nil)
}

func mapFSErrorRedacted(err error, target string, redact func(string) string) error {
	safeTarget := applyRedact(redact, target)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return &Error{Kind: ErrNotFound, Path: safeTarget, Cause: err, Message: fmt.Sprintf("找不到文件或目录：%s", safeTarget)}
	case errors.Is(err, os.ErrPermission):
		return &Error{Kind: ErrPermissionDenied, Path: safeTarget, Cause: err, Message: fmt.Sprintf("无权读取 %s：操作系统拒绝访问。", safeTarget)}
	default:
		return &Error{Kind: ErrIO, Path: safeTarget, Cause: err, Message: "读取失败：" + applyRedact(redact, err.Error())}
	}
}

func languageForExt(ext string) string {
	switch ext {
	case ".go":
		return "go"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".ts", ".mts":
		return "typescript"
	case ".jsx":
		return "jsx"
	case ".tsx":
		return "tsx"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	case ".sql":
		return "sql"
	case ".sh", ".bash":
		return "bash"
	case ".ps1":
		return "powershell"
	case ".css":
		return "css"
	case ".xml":
		return "xml"
	case ".c", ".h":
		return "c"
	case ".cpp", ".hpp":
		return "cpp"
	case ".java":
		return "java"
	default:
		return ""
	}
}
