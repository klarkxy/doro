package console

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	deepViewFallbackMaxDepth    = 8
	deepViewFallbackMaxNodes    = 64
	deepViewFallbackMaxChildren = 64
	deepViewFallbackMaxRows     = 50
	deepViewFallbackMaxBar      = 18
)

// DeepViewFallbackResult holds the formatted terminal representation of a
// Deep View payload along with structured capability metadata.
type DeepViewFallbackResult struct {
	Text             string
	UnsupportedTypes []string
	HasInteractive   bool
}

// ExtractDeepView checks whether val uses the explicit Deep View result
// envelope `{ "deepui": { "title"?: string, "view": { ... } } }`.
// Plain objects and coincidentally chart-shaped objects return ok=false so
// normal JS inspect rendering is never hijacked.
func ExtractDeepView(val any) (title string, payload map[string]any, ok bool) {
	obj, isMap := val.(map[string]any)
	if !isMap || len(obj) != 1 {
		return "", nil, false
	}
	raw, exists := obj["deepui"]
	if !exists || raw == nil {
		return "", nil, false
	}
	inner, isInnerMap := raw.(map[string]any)
	if !isInnerMap || len(inner) == 0 {
		return "", nil, false
	}
	t, _ := inner["title"].(string)
	t = strings.TrimSpace(t)
	if v, hasView := inner["view"].(map[string]any); hasView && len(v) > 0 {
		return t, v, true
	}
	if _, hasType := inner["type"].(string); hasType {
		return t, inner, true
	}
	return "", nil, false
}

// RenderDeepViewFallback formats any Deep View display or interactive form
// payload into a readable, bounded terminal summary with equivalent numbered
// text choices. Rich visual types that cannot be faithfully drawn in a
// terminal (such as diagrams, flowcharts, maps, canvases, or unknown types)
// emit an explicit notice instead of silent omission or raw JSON dumps.
func RenderDeepViewFallback(title string, payload any, theme Theme) DeepViewFallbackResult {
	title = strings.TrimSpace(title)
	if payload == nil {
		msg := "[Deep View] 视图内容为空，无法在终端展示。"
		if title != "" {
			msg = fmt.Sprintf("[Deep View · %s] 视图内容为空，无法在终端展示。", title)
		}
		return DeepViewFallbackResult{Text: theme.wrap(theme.FoldNotice, msg)}
	}

	var node map[string]any
	switch v := payload.(type) {
	case map[string]any:
		if inner, ok := v["view"].(map[string]any); ok {
			if title == "" {
				if t, ok := v["title"].(string); ok {
					title = strings.TrimSpace(t)
				}
			}
			node = inner
		} else {
			node = v
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return DeepViewFallbackResult{Text: theme.wrap(theme.FoldNotice, "[Deep View] 空视图定义，无法在终端展示。")}
		}
		if strings.HasPrefix(trimmed, "{") {
			var decoded map[string]any
			if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
				if t, ok := decoded["title"].(string); ok && title == "" {
					title = strings.TrimSpace(t)
				}
				if inner, ok := decoded["view"].(map[string]any); ok {
					node = inner
				} else if _, hasType := decoded["type"].(string); hasType {
					node = decoded
				}
			}
		}
		if node == nil {
			// deepui-lang or non-JSON string in terminal fallback: inform clearly without raw code spam.
			header := "[Deep View · 终端降级提示]"
			if title != "" {
				header = fmt.Sprintf("[Deep View · %s · 终端降级提示]", title)
			}
			lines := []string{
				theme.wrap(theme.FoldNotice, header),
				theme.wrap(theme.Dim, "  当前终端无法直接渲染该声明式 Deep View 表达式，请在桌面端查看完整图形视图。"),
			}
			return DeepViewFallbackResult{
				Text:             strings.Join(lines, "\n"),
				UnsupportedTypes: []string{"deepui-lang"},
			}
		}
	default:
		header := "[Deep View · 不支持的视图格式]"
		if title != "" {
			header = fmt.Sprintf("[Deep View · %s · 不支持的视图格式]", title)
		}
		return DeepViewFallbackResult{
			Text:             theme.wrap(theme.FoldNotice, header) + "\n" + theme.wrap(theme.Dim, "  终端无法解析该富视图载荷，请在桌面端查看。"),
			UnsupportedTypes: []string{"unknown"},
		}
	}

	st := &deepViewFallbackState{
		theme:      theme,
		nodesLeft:  deepViewFallbackMaxNodes,
		seenUnsupp: map[string]bool{},
	}
	var lines []string
	if title != "" {
		lines = append(lines, theme.wrap(theme.Keyword, fmt.Sprintf("[Deep View · %s]", title)))
	}
	st.renderNode(node, 0, title != "", &lines)
	if st.omittedNodes > 0 {
		lines = append(lines, theme.wrap(theme.FoldNotice, fmt.Sprintf("  …已省略其余 %d 个视图节点", st.omittedNodes)))
	}
	if len(lines) == 0 {
		lines = append(lines, theme.wrap(theme.FoldNotice, "[Deep View] 终端无法渲染该视图，请在桌面端查看。"))
	}
	return DeepViewFallbackResult{
		Text:             strings.Join(lines, "\n"),
		UnsupportedTypes: st.unsupported,
		HasInteractive:   st.hasInteractive,
	}
}

// RenderDeepView formats a Deep View payload at floorDepth using the Renderer's theme.
func (r *Renderer) RenderDeepView(title string, payload any, floorDepth int) DeepViewFallbackResult {
	theme, _, _, _, _, _, _ := r.snapshot()
	res := RenderDeepViewFallback(title, payload, theme)
	if floorDepth > 0 && res.Text != "" {
		indent := FloorIndent(floorDepth)
		rawLines := strings.Split(res.Text, "\n")
		for i, line := range rawLines {
			rawLines[i] = indent + line
		}
		res.Text = strings.Join(rawLines, "\n")
	}
	return res
}

// RenderViewEvent formats a structured console.ViewEvent (show_view, ask_view,
// result_card, or read-only settled form) for TUI / plain-terminal scrollback.
func (r *Renderer) RenderViewEvent(ev *ViewEvent, floorDepth int) string {
	if ev == nil {
		return ""
	}
	theme, _, _, _, _, _, _ := r.snapshot()
	indent := FloorIndent(floorDepth)

	var lines []string
	if ev.View != nil {
		res := RenderDeepViewFallback(ev.Title, ev.View, theme)
		if res.Text != "" {
			for _, line := range strings.Split(res.Text, "\n") {
				lines = append(lines, indent+line)
			}
		}
	} else {
		title := strings.TrimSpace(ev.Title)
		if title == "" {
			title = "数据视图"
		}
		kindLabel := "视图"
		if ev.Kind == "form" || ev.Blocking {
			kindLabel = "表单"
		}
		lines = append(lines, indent+theme.wrap(theme.Keyword, fmt.Sprintf("[Deep View · %s] %s", kindLabel, title)))
	}

	if badge := formatViewStatusBadge(ev.Status); badge != "" {
		line := fmt.Sprintf("状态: %s", badge)
		if s := strings.TrimSpace(ev.Summary); s != "" {
			line += " · " + s
		}
		lines = append(lines, indent+theme.wrap(theme.FoldNotice, line))
	} else if s := strings.TrimSpace(ev.Summary); s != "" {
		lines = append(lines, indent+theme.wrap(theme.Dim, s))
	}
	return strings.Join(lines, "\n")
}

func formatViewStatusBadge(status string) string {
	switch strings.TrimSpace(status) {
	case "submitted":
		return "已提交（只读）"
	case "cancelled":
		return "已取消（只读）"
	case "timed_out":
		return "已超时（只读）"
	case "readonly":
		return "历史只读"
	case "waiting":
		return "等待输入"
	default:
		return ""
	}
}

type deepViewFallbackState struct {
	theme          Theme
	nodesLeft      int
	omittedNodes   int
	unsupported    []string
	seenUnsupp     map[string]bool
	hasInteractive bool
}

func (st *deepViewFallbackState) markUnsupported(kind string) {
	k := strings.TrimSpace(kind)
	if k == "" {
		k = "unknown"
	}
	if !st.seenUnsupp[k] {
		st.seenUnsupp[k] = true
		st.unsupported = append(st.unsupported, k)
	}
}

func (st *deepViewFallbackState) renderNode(n map[string]any, depth int, hasOuterHeader bool, lines *[]string) {
	if n == nil {
		return
	}
	if depth > deepViewFallbackMaxDepth || st.nodesLeft <= 0 {
		st.omittedNodes++
		return
	}
	st.nodesLeft--

	nodeType := strings.ToLower(strings.TrimSpace(dvString(n["type"])))
	pad := strings.Repeat("  ", min(depth, 3))

	switch nodeType {
	case "stack", "row":
		children := dvSliceOfMaps(n["children"])
		for i, child := range children {
			if st.nodesLeft <= 0 || i >= deepViewFallbackMaxChildren {
				st.omittedNodes += len(children) - i
				break
			}
			st.renderNode(child, depth+1, true, lines)
		}

	case "tabs":
		children := dvSliceOfMaps(n["children"])
		for i, child := range children {
			if st.nodesLeft <= 0 || i >= deepViewFallbackMaxChildren {
				st.omittedNodes += len(children) - i
				break
			}
			lbl := strings.TrimSpace(dvString(child["label"]))
			if lbl == "" {
				lbl = fmt.Sprintf("标签 %d", i+1)
			}
			*lines = append(*lines, pad+st.theme.wrap(st.theme.Keyword, fmt.Sprintf("[标签: %s]", lbl)))
			st.renderNode(child, depth+1, true, lines)
		}

	case "text", "callout", "badge":
		text := dvScalarText(n["text"])
		if text == "" {
			return
		}
		tone := strings.ToLower(strings.TrimSpace(dvString(n["tone"])))
		switch nodeType {
		case "callout":
			prefix := "[提示] "
			seq := st.theme.CommentAgent
			switch tone {
			case "good":
				prefix = "[成功] "
			case "warn":
				prefix = "[警告] "
				seq = st.theme.LogWarn
			case "bad":
				prefix = "[错误] "
				seq = st.theme.LogError
			}
			*lines = append(*lines, pad+st.theme.wrap(seq, prefix+text))
		case "badge":
			*lines = append(*lines, pad+st.theme.wrap(st.theme.FoldNotice, "["+text+"]"))
		default:
			if tone == "muted" {
				*lines = append(*lines, pad+st.theme.wrap(st.theme.Dim, text))
			} else {
				*lines = append(*lines, pad+text)
			}
		}

	case "metric":
		label := strings.TrimSpace(dvString(n["label"]))
		if label == "" {
			label = "指标"
		}
		val := dvFormatValueUnit(n["value"], dvString(n["unit"]))
		line := fmt.Sprintf("%s%s: %s", pad, label, st.theme.wrap(st.theme.ResultPrimitive, val))
		*lines = append(*lines, line)
		if capText := strings.TrimSpace(dvString(n["caption"])); capText != "" {
			*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, capText))
		}

	case "progress":
		label := strings.TrimSpace(dvString(n["label"]))
		if label == "" {
			label = "进度"
		}
		pct := 0.0
		if p, ok := dvFloat(n["percent"]); ok {
			pct = p
		} else if v, okV := dvFloat(n["value"]); okV {
			if mx, okM := dvFloat(n["max"]); okM && mx > 0 {
				pct = (v / mx) * 100
			}
		}
		pct = math.Max(0, math.Min(100, pct))
		filled := int(math.Round(pct / 10))
		bar := strings.Repeat("█", filled) + strings.Repeat("░", 10-filled)
		*lines = append(*lines, fmt.Sprintf("%s%s: [%s] %.0f%%", pad, label, bar, pct))
		if capText := strings.TrimSpace(dvString(n["caption"])); capText != "" {
			*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, capText))
		}

	case "chart":
		st.renderChart(n, pad, hasOuterHeader, lines)

	case "table":
		st.renderTable(n, pad, hasOuterHeader, lines)

	case "choice", "options":
		st.hasInteractive = true
		st.renderChoices(n, nodeType, pad, lines)

	case "input", "number", "slider", "toggle":
		st.hasInteractive = true
		st.renderFormField(n, nodeType, pad, lines)

	case "submit":
		st.hasInteractive = true
		lbl := strings.TrimSpace(dvString(n["label"]))
		if lbl == "" {
			lbl = "提交"
		}
		cancelLbl := strings.TrimSpace(dvString(n["cancelLabel"]))
		if cancelLbl == "" {
			cancelLbl = "取消"
		}
		*lines = append(*lines, pad+st.theme.wrap(st.theme.FoldNotice, fmt.Sprintf("[操作] 确认: %s / 取消: %s", lbl, cancelLbl)))

	default:
		// Rich visual types not faithfully renderable in terminal (e.g. diagram,
		// flowchart, mermaid, map, canvas, svg, image, or future visual kinds):
		// NEVER silently omit and NEVER dump raw JSON. Explicitly inform the user!
		st.renderUnsupportedVisual(n, nodeType, pad, lines)
	}
}

func (st *deepViewFallbackState) renderChart(n map[string]any, pad string, hasOuterHeader bool, lines *[]string) {
	kind := strings.ToLower(strings.TrimSpace(dvString(n["kind"])))
	if kind == "" {
		kind = "bar"
	}
	label := strings.TrimSpace(dvString(n["label"]))
	unit := strings.TrimSpace(dvString(n["unit"]))
	cats := dvStrings(n["categories"])
	seriesMaps := dvSliceOfMaps(n["series"])

	header := fmt.Sprintf("[Deep View · 图表(%s)]", kind)
	if label != "" {
		header += " " + label
	} else if !hasOuterHeader {
		header += " 数据摘要"
	}
	header += fmt.Sprintf("（%d 个分类 · %d 组数据）", len(cats), len(seriesMaps))
	*lines = append(*lines, pad+st.theme.wrap(st.theme.Keyword, header))

	if len(cats) == 0 || len(seriesMaps) == 0 {
		*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, "（无图表数据）"))
		return
	}

	// Single-series: render aligned category + value + monochrome-safe proportional bar.
	if len(seriesMaps) == 1 {
		sName := strings.TrimSpace(dvString(seriesMaps[0]["name"]))
		if sName == "" {
			sName = "数值"
		}
		vals := dvFloats(seriesMaps[0]["values"])
		count := min(len(cats), len(vals))
		if count > deepViewFallbackMaxRows {
			count = deepViewFallbackMaxRows
		}
		maxAbs := 0.0
		maxCatW := 0
		valTexts := make([]string, count)
		maxValW := 0
		for i := 0; i < count; i++ {
			if a := math.Abs(vals[i]); a > maxAbs {
				maxAbs = a
			}
			if w := DisplayWidth(cats[i]); w > maxCatW {
				maxCatW = w
			}
			vt := dvFormatValueUnit(vals[i], unit)
			valTexts[i] = vt
			if w := DisplayWidth(vt); w > maxValW {
				maxValW = w
			}
		}
		if sName != "" {
			*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, "系列: "+sName))
		}
		for i := 0; i < count; i++ {
			barLen := 0
			if maxAbs > 0 {
				barLen = int(math.Round((math.Abs(vals[i]) / maxAbs) * deepViewFallbackMaxBar))
				if barLen == 0 && vals[i] != 0 {
					barLen = 1
				}
			}
			bar := strings.Repeat("█", barLen)
			catPadded := padDisplayRight(cats[i], maxCatW)
			valPadded := padDisplayLeft(valTexts[i], maxValW)
			if bar != "" {
				*lines = append(*lines, fmt.Sprintf("%s  %s | %s  %s", pad, catPadded, valPadded, st.theme.wrap(st.theme.ResultPrimitive, bar)))
			} else {
				*lines = append(*lines, fmt.Sprintf("%s  %s | %s", pad, catPadded, valPadded))
			}
		}
		if len(cats) > count {
			*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.FoldNotice, fmt.Sprintf("…已省略其余 %d 个分类", len(cats)-count)))
		}
	} else {
		// Multi-series: render compact aligned table of categories × series.
		cols := make([]string, 0, len(seriesMaps)+1)
		cols = append(cols, "分类")
		seriesVals := make([][]float64, len(seriesMaps))
		for j, sm := range seriesMaps {
			name := strings.TrimSpace(dvString(sm["name"]))
			if name == "" {
				name = fmt.Sprintf("系列 %d", j+1)
			}
			cols = append(cols, name)
			seriesVals[j] = dvFloats(sm["values"])
		}
		count := len(cats)
		if count > deepViewFallbackMaxRows {
			count = deepViewFallbackMaxRows
		}
		rows := make([][]string, 0, count)
		for i := 0; i < count; i++ {
			row := make([]string, len(cols))
			row[0] = cats[i]
			for j := range seriesMaps {
				if i < len(seriesVals[j]) {
					row[j+1] = dvFormatValueUnit(seriesVals[j][i], unit)
				} else {
					row[j+1] = "-"
				}
			}
			rows = append(rows, row)
		}
		renderAlignedTextTable(pad+"  ", cols, rows, lines)
		if len(cats) > count {
			*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.FoldNotice, fmt.Sprintf("…已省略其余 %d 个分类", len(cats)-count)))
		}
	}

	if capText := strings.TrimSpace(dvString(n["caption"])); capText != "" {
		*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, capText))
	}
	*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, "（终端以数据摘要展示，交互式缩放与图形视图请在桌面端查看）"))
}

func (st *deepViewFallbackState) renderTable(n map[string]any, pad string, hasOuterHeader bool, lines *[]string) {
	label := strings.TrimSpace(dvString(n["label"]))
	colMaps := dvSliceOfMaps(n["columns"])
	rawRows := dvSlice(n["rows"])

	header := "[Deep View · 表格]"
	if label != "" {
		header += " " + label
	} else if !hasOuterHeader {
		header += " 数据表"
	}
	header += fmt.Sprintf("（%d 行 × %d 列）", len(rawRows), len(colMaps))
	*lines = append(*lines, pad+st.theme.wrap(st.theme.Keyword, header))

	if len(colMaps) == 0 {
		*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, "（无表格列定义）"))
		return
	}
	headers := make([]string, len(colMaps))
	for i, cm := range colMaps {
		lbl := strings.TrimSpace(dvString(cm["label"]))
		if lbl == "" {
			lbl = strings.TrimSpace(dvString(cm["key"]))
		}
		headers[i] = lbl
	}

	limit := len(rawRows)
	if limit > deepViewFallbackMaxRows {
		limit = deepViewFallbackMaxRows
	}
	rows := make([][]string, 0, limit)
	for i := 0; i < limit; i++ {
		cells := dvSlice(rawRows[i])
		row := make([]string, len(headers))
		for j := range headers {
			if j < len(cells) {
				row[j] = dvScalarText(cells[j])
			}
		}
		rows = append(rows, row)
	}
	renderAlignedTextTable(pad+"  ", headers, rows, lines)
	if len(rawRows) > limit {
		*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.FoldNotice, fmt.Sprintf("…已省略其余 %d 行", len(rawRows)-limit)))
	}
	if capText := strings.TrimSpace(dvString(n["caption"])); capText != "" {
		*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, capText))
	}
}

func (st *deepViewFallbackState) renderChoices(n map[string]any, nodeType, pad string, lines *[]string) {
	heading := strings.TrimSpace(dvString(n["label"]))
	if heading == "" {
		heading = strings.TrimSpace(dvString(n["id"]))
	}
	if heading == "" {
		heading = "选项"
	}
	var flags []string
	if dvBool(n["required"]) {
		flags = append(flags, "必填")
	}
	if dvBool(n["multi"]) {
		flags = append(flags, "可多选")
	}
	if dvBool(n["allowCustom"]) {
		flags = append(flags, "支持自定义输入")
	}
	title := heading
	if len(flags) > 0 {
		title += "（" + strings.Join(flags, " · ") + "）"
	}
	if nodeType == "options" {
		*lines = append(*lines, pad+st.theme.wrap(st.theme.Keyword, "[选择] "+title))
	} else {
		*lines = append(*lines, pad+title+":")
	}
	if capText := strings.TrimSpace(dvString(n["caption"])); capText != "" {
		*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, capText))
	}
	opts := dvSliceOfMaps(n["options"])
	for i, opt := range opts {
		lbl := strings.TrimSpace(dvString(opt["label"]))
		desc := strings.TrimSpace(dvString(opt["description"]))
		entry := fmt.Sprintf("%s  %d. %s", pad, i+1, lbl)
		if desc != "" {
			entry += " — " + st.theme.wrap(st.theme.Dim, desc)
		}
		*lines = append(*lines, entry)
	}
	if dvBool(n["allowCustom"]) {
		ph := strings.TrimSpace(dvString(n["customPlaceholder"]))
		if ph == "" {
			ph = "直接输入自定义文本"
		}
		*lines = append(*lines, fmt.Sprintf("%s  %d. 其他（%s）", pad, len(opts)+1, ph))
	}
}

func (st *deepViewFallbackState) renderFormField(n map[string]any, nodeType, pad string, lines *[]string) {
	label := strings.TrimSpace(dvString(n["label"]))
	if label == "" {
		label = strings.TrimSpace(dvString(n["id"]))
	}
	if dvBool(n["required"]) {
		label += " *"
	}
	var meta []string
	switch nodeType {
	case "input":
		if dvBool(n["multiline"]) {
			meta = append(meta, "多行文本")
		} else {
			meta = append(meta, "文本")
		}
		if ph := strings.TrimSpace(dvString(n["placeholder"])); ph != "" {
			meta = append(meta, "提示: "+ph)
		}
		if val := strings.TrimSpace(dvScalarText(n["value"])); val != "" {
			meta = append(meta, "默认: "+val)
		}
	case "number", "slider":
		meta = append(meta, "数字")
		unit := strings.TrimSpace(dvString(n["unit"]))
		minV, hasMin := dvFloat(n["min"])
		maxV, hasMax := dvFloat(n["max"])
		if hasMin && hasMax {
			meta = append(meta, fmt.Sprintf("范围 %s..%s", dvFormatValueUnit(minV, unit), dvFormatValueUnit(maxV, unit)))
		} else if hasMin {
			meta = append(meta, "最小值 "+dvFormatValueUnit(minV, unit))
		} else if hasMax {
			meta = append(meta, "最大值 "+dvFormatValueUnit(maxV, unit))
		}
		if val, ok := dvFloat(n["value"]); ok {
			meta = append(meta, "默认: "+dvFormatValueUnit(val, unit))
		}
	case "toggle":
		meta = append(meta, "开关 y/n")
		if dvBool(n["value"]) {
			meta = append(meta, "默认: 是")
		} else {
			meta = append(meta, "默认: 否")
		}
	}
	*lines = append(*lines, fmt.Sprintf("%s%s（%s）", pad, label, strings.Join(meta, " · ")))
	if capText := strings.TrimSpace(dvString(n["caption"])); capText != "" {
		*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, capText))
	}
}

func (st *deepViewFallbackState) renderUnsupportedVisual(n map[string]any, nodeType, pad string, lines *[]string) {
	st.markUnsupported(nodeType)
	displayType := nodeType
	if displayType == "" {
		displayType = "unknown"
	}
	label := strings.TrimSpace(dvString(n["label"]))
	if label == "" {
		label = strings.TrimSpace(dvString(n["title"]))
	}
	header := fmt.Sprintf("[Deep View · 终端不支持的视觉类型: %s]", displayType)
	if label != "" {
		header += " " + label
	}
	*lines = append(*lines, pad+st.theme.wrap(st.theme.LogWarn, header))
	*lines = append(*lines, pad+"  "+st.theme.wrap(st.theme.Dim, "终端无法忠实渲染该富视觉视图（不会以原始 JSON 倾倒或静默省略），请在桌面端查看完整视图。"))

	// Extract concise safe readable summary metadata when present.
	var summaryParts []string
	if nodes := dvSlice(n["nodes"]); len(nodes) > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d 个节点", len(nodes)))
	}
	if edges := dvSlice(n["edges"]); len(edges) > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d 条连线", len(edges)))
	}
	if pts := dvSlice(n["points"]); len(pts) > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d 个坐标点", len(pts)))
	}
	if items := dvSlice(n["items"]); len(items) > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d 项元素", len(items)))
	}
	if len(summaryParts) > 0 {
		*lines = append(*lines, pad+"  摘要: "+strings.Join(summaryParts, " · "))
	}
	for _, key := range []string{"summary", "description", "caption", "text"} {
		if s := strings.TrimSpace(dvScalarText(n[key])); s != "" {
			if len(s) > 240 {
				s = s[:240] + "…"
			}
			*lines = append(*lines, pad+"  说明: "+s)
			break
		}
	}
}

func renderAlignedTextTable(prefix string, headers []string, rows [][]string, lines *[]string) {
	widths := make([]int, len(headers))
	for j, h := range headers {
		widths[j] = DisplayWidth(h)
	}
	for _, row := range rows {
		for j := 0; j < len(headers) && j < len(row); j++ {
			if w := DisplayWidth(row[j]); w > widths[j] {
				widths[j] = w
			}
		}
	}
	formatRow := func(cells []string) string {
		var b strings.Builder
		b.WriteString(prefix)
		for j := range headers {
			if j > 0 {
				b.WriteString(" | ")
			}
			cell := ""
			if j < len(cells) {
				cell = cells[j]
			}
			b.WriteString(padDisplayRight(cell, widths[j]))
		}
		return b.String()
	}
	*lines = append(*lines, formatRow(headers))
	var sep strings.Builder
	sep.WriteString(prefix)
	for j, w := range widths {
		if j > 0 {
			sep.WriteString("-+-")
		}
		if w < 1 {
			w = 1
		}
		sep.WriteString(strings.Repeat("-", w))
	}
	*lines = append(*lines, sep.String())
	for _, row := range rows {
		*lines = append(*lines, formatRow(row))
	}
}

func padDisplayRight(s string, width int) string {
	w := DisplayWidth(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func padDisplayLeft(s string, width int) string {
	w := DisplayWidth(s)
	if w >= width {
		return s
	}
	return strings.Repeat(" ", width-w) + s
}

func dvString(v any) string {
	s, _ := v.(string)
	return s
}

func dvBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func dvFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		f := float64(x)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func dvScalarText(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(strings.ReplaceAll(x, "\r\n", " "), "\n", " ")
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return x.String()
	default:
		return fmt.Sprint(v)
	}
}

func dvFormatValueUnit(v any, unit string) string {
	s := dvScalarText(v)
	unit = strings.TrimSpace(unit)
	if unit == "" || s == "" {
		return s
	}
	return s + " " + unit
}

func dvSlice(v any) []any {
	switch xs := v.(type) {
	case []any:
		return xs
	case []string:
		out := make([]any, len(xs))
		for i, s := range xs {
			out[i] = s
		}
		return out
	case []float64:
		out := make([]any, len(xs))
		for i, f := range xs {
			out[i] = f
		}
		return out
	case []map[string]any:
		out := make([]any, len(xs))
		for i, m := range xs {
			out[i] = m
		}
		return out
	default:
		return nil
	}
}

func dvSliceOfMaps(v any) []map[string]any {
	if ms, ok := v.([]map[string]any); ok {
		return ms
	}
	raw := dvSlice(v)
	if len(raw) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func dvStrings(v any) []string {
	if ss, ok := v.([]string); ok {
		return ss
	}
	raw := dvSlice(v)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		out = append(out, dvScalarText(item))
	}
	return out
}

func dvFloats(v any) []float64 {
	if fs, ok := v.([]float64); ok {
		return fs
	}
	raw := dvSlice(v)
	out := make([]float64, 0, len(raw))
	for _, item := range raw {
		if f, ok := dvFloat(item); ok {
			out = append(out, f)
		} else {
			out = append(out, 0)
		}
	}
	return out
}
