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
	MaxPreviewBytes = 512 * 1024 // 512 KiB
	MaxTableRows    = 200
	MaxTableCols    = 24
	MaxDirEntries   = 200
	MaxHexBytes     = 32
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
	Unauthorized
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
	ID         string
	Kind       Kind
	Title      string
	RelPath    string
	FullPath   string
	Language   string
	Size       int64
	ModTime    time.Time
	Text       string
	Notice     string
	ParseError string
	Table      *TableData
	Binary     *BinaryMeta
	Generation int   // non-zero for KindResult tied to a VM generation
	Turn       int64 // non-zero for KindResult
}

// DirListing holds one bounded directory listing inside the authorized workspace.
type DirListing struct {
	RelDir    string
	Entries   []DirEntry
	Truncated bool
}

// ListDir enumerates entries inside relDir under rootDir while strictly filtering out
// any symlink or junction target that escapes the authorized workspace root.
func ListDir(rootDir, relDir string) (*DirListing, error) {
	resolved, relSlash, err := ResolveWithinWorkspace(rootDir, relDir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &Error{Kind: ErrNotFound, Path: relDir, Cause: err, Message: "目录不存在。"}
		}
		return nil, &Error{Kind: ErrInvalidRoot, Path: relDir, Cause: err, Message: "无法读取目录：" + err.Error()}
	}
	if !info.IsDir() {
		return nil, &Error{Kind: ErrInvalidRoot, Path: relDir, Message: "指定路径不是目录。"}
	}
	rawEntries, err := os.ReadDir(resolved)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidRoot, Path: relDir, Cause: err, Message: "读取目录失败：" + err.Error()}
	}

	out := &DirListing{RelDir: relSlash}
	for _, de := range rawEntries {
		name := de.Name()
		if name == ".git" {
			continue
		}
		childRel := name
		if relSlash != "." && relSlash != "" {
			childRel = path.Join(relSlash, name)
		}
		childResolved, _, err := ResolveWithinWorkspace(rootDir, childRel)
		if err != nil {
			// Hide symlink/junction targets that escape workspace root.
			continue
		}
		st, err := os.Stat(childResolved)
		if err != nil {
			continue
		}
		if !st.IsDir() && !st.Mode().IsRegular() {
			continue
		}
		out.Entries = append(out.Entries, DirEntry{
			Name:     name,
			RelPath:  childRel,
			Dir:      st.IsDir(),
			Size:     st.Size(),
			Modified: st.ModTime(),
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
// All displayed text fields are filtered through redact when provided.
func LoadFile(rootDir, target string, redact func(string) string) (*Document, error) {
	resolved, relSlash, err := ResolveWithinWorkspace(rootDir, target)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &Error{Kind: ErrNotFound, Path: relSlash, Cause: err, Message: fmt.Sprintf("找不到文件：%s", applyRedact(redact, relSlash))}
		}
		return nil, &Error{Kind: ErrNotFound, Path: relSlash, Cause: err, Message: "无法访问文件：" + applyRedact(redact, err.Error())}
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
		return nil, &Error{Kind: ErrNotFound, Path: relSlash, Cause: err, Message: "无法打开文件：" + applyRedact(redact, err.Error())}
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, MaxPreviewBytes+1))
	if err != nil {
		return nil, &Error{Kind: ErrNotFound, Path: relSlash, Cause: err, Message: "读取文件失败：" + applyRedact(redact, err.Error())}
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
		ID:       "file:" + relSlash,
		Title:    applyRedact(redact, filepath.Base(relSlash)),
		RelPath:  applyRedact(redact, relSlash),
		FullPath: resolved,
		Size:     int64(len(data)),
		ModTime:  info.ModTime(),
	}

	if isBinary(data) {
		sum := sha256.Sum256(data)
		headLen := min(len(data), MaxHexBytes)
		doc.Kind = KindBinary
		doc.Notice = "检测到二进制文件：仅展示安全元信息，不渲染原始内容。"
		doc.Binary = &BinaryMeta{
			MIME:       http.DetectContentType(data[:min(len(data), 512)]),
			SHA256Head: hex.EncodeToString(sum[:8]),
			HexPrefix:  formatHexPreview(data[:headLen]),
		}
		return doc, nil
	}

	rawText := normalizeLineEndings(string(data))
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
		doc.Text = redactedText
		doc.Notice = "安全边界：v0.1 不启用 WebView2 且不执行 HTML/SVG 脚本，仅展示只读源码（隔离画布在后续阶段验收）。"
	case ".csv", ".tsv":
		doc.Kind = KindTable
		doc.Language = strings.TrimPrefix(ext, ".")
		doc.Text = redactedText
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
		var parsed any
		if err := json.Unmarshal([]byte(rawText), &parsed); err != nil {
			doc.Kind = KindCode
			doc.Text = redactedText
			doc.ParseError = applyRedact(redact, "JSON 解析失败："+err.Error())
		} else {
			if pretty, err := json.MarshalIndent(parsed, "", "  "); err == nil {
				doc.Text = applyRedact(redact, string(pretty))
			} else {
				doc.Text = redactedText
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
		doc.Text = redactedText
	default:
		if lang := languageForExt(ext); lang != "" {
			doc.Kind = KindCode
			doc.Language = lang
		} else {
			doc.Kind = KindText
			doc.Language = "text"
		}
		doc.Text = redactedText
	}

	return doc, nil
}

// FromResult constructs a read-only preview document for a pinned execution result (_n).
func FromResult(name, text string, generation int, turn int64, redact func(string) string) *Document {
	clean := applyRedact(redact, normalizeLineEndings(text))
	return &Document{
		ID:         fmt.Sprintf("result:%d:%d:%s", generation, turn, name),
		Kind:       KindResult,
		Title:      "执行结果 " + name,
		RelPath:    name,
		Language:   "text",
		Size:       int64(len(clean)),
		Text:       clean,
		Generation: generation,
		Turn:       turn,
	}
}

// CheckFreshness inspects whether the source file behind doc has changed or disappeared on disk.
func CheckFreshness(rootDir string, doc *Document) Freshness {
	if doc == nil || doc.Kind == KindResult || doc.FullPath == "" {
		return Fresh
	}
	resolved, _, err := ResolveWithinWorkspace(rootDir, doc.FullPath)
	if err != nil {
		return Unauthorized
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return Deleted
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
func FormatErrorDraft(path, errMsg string, redact func(string) string) string {
	p := applyRedact(redact, strings.TrimSpace(path))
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

	rawCols := records[0]
	truncCols := false
	if len(rawCols) > MaxTableCols {
		rawCols = rawCols[:MaxTableCols]
		truncCols = true
	}
	cols := make([]string, len(rawCols))
	for i, c := range rawCols {
		title := strings.TrimSpace(applyRedact(redact, c))
		if title == "" {
			title = fmt.Sprintf("列 %d", i+1)
		}
		cols[i] = title
	}
	if len(cols) == 0 {
		return nil, errors.New("表格缺少列标题。")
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
	// Convert JSON array of objects into a bounded table.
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
	sample := data[:min(len(data), 8192)]
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	return !utf8.Valid(sample)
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

func normalizeLineEndings(s string) string {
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
