package deepview

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrInvalidAnswer indicates a structured form submission failed validation.
var ErrInvalidAnswer = errors.New("invalid form answer")

// AnswerResult is the validated, JS-safe structured object returned by ask_view.
type AnswerResult struct {
	ID       string         `json:"id,omitempty"`
	Action   string         `json:"action"`
	Values   map[string]any `json:"values"`
	Selected []string       `json:"selected,omitempty"`
}

// ToMap returns a plain Go map suitable for direct delivery into MoeJS.
func (a *AnswerResult) ToMap() map[string]any {
	if a == nil {
		return nil
	}
	vals := make(map[string]any, len(a.Values))
	for k, v := range a.Values {
		vals[k] = v
	}
	out := map[string]any{
		"id":     a.ID,
		"action": a.Action,
		"values": vals,
	}
	if len(a.Selected) > 0 {
		sel := make([]any, len(a.Selected))
		for i, s := range a.Selected {
			sel[i] = s
		}
		out["selected"] = sel
		if len(a.Selected) == 1 {
			out["value"] = a.Selected[0]
		}
	}
	return out
}

// IsInput reports whether a node is a form input field.
func (n *Node) IsInput() bool {
	switch n.Type {
	case "choice", "input", "number", "slider", "toggle":
		return true
	}
	return false
}

// IsAnswerControl reports whether a node can settle an ask_view prompt.
func (n *Node) IsAnswerControl() bool {
	return n.Type == "options" || n.Type == "submit"
}

// Walk traverses n and all descendant nodes in pre-order.
func (n *Node) Walk(fn func(*Node)) {
	if n == nil {
		return
	}
	fn(n)
	for i := range n.Children {
		n.Children[i].Walk(fn)
	}
}

// InputNodes returns all form input nodes in document order.
func (c *Card) InputNodes() []*Node {
	var out []*Node
	c.View.Walk(func(n *Node) {
		if n.IsInput() {
			out = append(out, n)
		}
	})
	return out
}

// AnswerNodes returns all answer control nodes (options / submit) in document order.
func (c *Card) AnswerNodes() []*Node {
	var out []*Node
	c.View.Walk(func(n *Node) {
		if n.IsAnswerControl() {
			out = append(out, n)
		}
	})
	return out
}

// DefaultValue returns the initial typed value for an input node.
func (n *Node) DefaultValue() any {
	switch n.Type {
	case "toggle":
		b, _ := n.Value.(bool)
		return b
	case "input":
		s, _ := n.Value.(string)
		return s
	case "number", "slider":
		if v, ok := n.Value.(float64); ok {
			return v
		}
		if n.Min != nil {
			return *n.Min
		}
		return float64(0)
	case "choice":
		if n.Multi {
			if arr, ok := n.Value.([]any); ok {
				cp := make([]any, len(arr))
				copy(cp, arr)
				return cp
			}
			return []any{}
		}
		if n.Value != nil {
			return n.Value
		}
		if len(n.Options) > 0 {
			return n.Options[0].EffectiveValue()
		}
		return ""
	}
	return nil
}

// ValidateAnswer validates submitted form values and option selection against
// the card's declared controls. Returns the validated AnswerResult on success,
// or per-field error messages and ErrInvalidAnswer on failure.
func (c *Card) ValidateAnswer(requestID, actionID string, rawInputs map[string]any, selected []string) (*AnswerResult, map[string]string, error) {
	if c == nil || !c.Interactive {
		return nil, nil, fmt.Errorf("%w: card is not interactive", ErrInvalidAnswer)
	}
	answers := c.AnswerNodes()
	var target *Node
	for _, a := range answers {
		if a.ID == actionID {
			target = a
			break
		}
	}
	if target == nil {
		return nil, nil, fmt.Errorf("%w: unknown action %q", ErrInvalidAnswer, actionID)
	}

	inputs := c.InputNodes()
	known := make(map[string]*Node, len(inputs))
	for _, in := range inputs {
		known[in.ID] = in
	}
	for k := range rawInputs {
		if known[k] == nil {
			return nil, nil, fmt.Errorf("%w: unknown input %q", ErrInvalidAnswer, k)
		}
	}

	fieldErrs := map[string]string{}
	validated := make(map[string]any, len(inputs))

	for _, in := range inputs {
		val, provided := rawInputs[in.ID]
		if !provided {
			val = in.DefaultValue()
		}
		switch in.Type {
		case "input":
			if in.ReadOnly {
				s, _ := in.Value.(string)
				validated[in.ID] = s
				continue
			}
			s, ok := val.(string)
			if !ok {
				fieldErrs[in.ID] = "请输入文本"
				continue
			}
			if strings.ContainsAny(s, "\x00\x1b") || (!in.Multiline && strings.ContainsAny(s, "\r\n")) {
				fieldErrs[in.ID] = "包含不支持的控制字符"
				continue
			}
			if in.Required && strings.TrimSpace(s) == "" {
				fieldErrs[in.ID] = "此项为必填"
				continue
			}
			if len(s) > maxText {
				fieldErrs[in.ID] = fmt.Sprintf("最多输入 %d 字节", maxText)
				continue
			}
			if in.MaxLength > 0 && utf8.RuneCountInString(s) > in.MaxLength {
				fieldErrs[in.ID] = fmt.Sprintf("最多输入 %d 个字符", in.MaxLength)
				continue
			}
			validated[in.ID] = s

		case "number", "slider":
			if in.Type == "number" && !in.Required {
				if (!provided && in.Value == nil) || val == nil {
					validated[in.ID] = nil
					continue
				}
				if s, ok := val.(string); ok && strings.TrimSpace(s) == "" {
					validated[in.ID] = nil
					continue
				}
			}
			num, ok := parseNumberInput(val)
			if !ok {
				fieldErrs[in.ID] = "请输入有效数字"
				continue
			}
			if in.Min != nil && num < *in.Min {
				fieldErrs[in.ID] = fmt.Sprintf("不能小于 %s", Text(*in.Min))
				continue
			}
			if in.Max != nil && num > *in.Max {
				fieldErrs[in.ID] = fmt.Sprintf("不能大于 %s", Text(*in.Max))
				continue
			}
			validated[in.ID] = num

		case "toggle":
			b, ok := val.(bool)
			if !ok {
				fieldErrs[in.ID] = "请选择是或否"
				continue
			}
			if in.Required && !b {
				fieldErrs[in.ID] = "请先确认此项"
				continue
			}
			validated[in.ID] = b

		case "choice":
			cv, msg := validateChoiceValue(in, val)
			if msg != "" {
				fieldErrs[in.ID] = msg
				continue
			}
			validated[in.ID] = cv
		}
	}

	var validSelected []string
	if target.Type == "options" {
		sel, msg := validateOptionSelection(target, selected)
		if msg != "" {
			fieldErrs[target.ID] = msg
		} else {
			validSelected = sel
		}
	}

	if len(fieldErrs) > 0 {
		return nil, fieldErrs, fmt.Errorf("%w: validation failed", ErrInvalidAnswer)
	}
	return &AnswerResult{
		ID:       requestID,
		Action:   target.ID,
		Values:   validated,
		Selected: validSelected,
	}, nil, nil
}

func parseNumberInput(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, finite(x)
	case int:
		f := float64(x)
		return f, finite(f)
	case int64:
		f := float64(x)
		return f, finite(f)
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || !finite(f) {
			return 0, false
		}
		mantissa, _, _ := strings.Cut(strings.ToLower(trimmed), "e")
		if f == 0 && strings.ContainsAny(mantissa, "123456789") {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

func validateChoiceValue(n *Node, val any) (any, string) {
	declared := make(map[string]any, len(n.Options))
	for _, opt := range n.Options {
		ev := opt.EffectiveValue()
		declared[scalarKey(ev)] = ev
	}
	if n.Multi {
		var items []any
		switch raw := val.(type) {
		case []any:
			items = raw
		case []string:
			items = make([]any, len(raw))
			for i, s := range raw {
				items[i] = s
			}
		default:
			return nil, "请选择选项"
		}
		out := make([]any, 0, len(items))
		seen := map[string]bool{}
		customCount := 0
		for _, item := range items {
			if !scalar(item) {
				return nil, "包含无效选项"
			}
			k := scalarKey(item)
			if ev, ok := declared[k]; ok {
				if !seen[k] {
					seen[k] = true
					out = append(out, ev)
				}
				continue
			}
			if s, ok := item.(string); ok && n.AllowCustom {
				trimmed := strings.TrimSpace(s)
				if trimmed == "" {
					continue
				}
				if !short(trimmed, maxText) {
					return nil, "自定义内容过长或包含非法字符"
				}
				tk := scalarKey(trimmed)
				if ev, ok := declared[tk]; ok {
					if !seen[tk] {
						seen[tk] = true
						out = append(out, ev)
					}
					continue
				}
				customCount++
				if customCount > 1 {
					return nil, "最多填写一项自定义内容"
				}
				if !seen[tk] {
					seen[tk] = true
					out = append(out, trimmed)
				}
				continue
			}
			return nil, "包含未声明的选项"
		}
		if n.Required && len(out) == 0 {
			return nil, "请至少选择一项"
		}
		return out, ""
	}
	if val == nil || val == "" {
		if n.Required {
			return nil, "请选择一项"
		}
		if len(n.Options) > 0 {
			return n.Options[0].EffectiveValue(), ""
		}
		return "", ""
	}
	if !scalar(val) {
		return nil, "请选择有效选项"
	}
	if ev, ok := declared[scalarKey(val)]; ok {
		return ev, ""
	}
	if s, ok := val.(string); ok && n.AllowCustom {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			if n.Required {
				return nil, "请输入自定义内容或选择选项"
			}
			return "", ""
		}
		if !short(trimmed, maxText) {
			return nil, "自定义内容过长或包含非法字符"
		}
		return trimmed, ""
	}
	return nil, "请选择声明的选项"
}

func validateOptionSelection(n *Node, selected []string) ([]string, string) {
	labels := make(map[string]bool, len(n.Options))
	for _, opt := range n.Options {
		labels[opt.Label] = true
	}
	var picked []string
	customCount := 0
	for _, raw := range selected {
		if labels[raw] {
			if !slices.Contains(picked, raw) {
				picked = append(picked, raw)
			}
			continue
		}
		if n.AllowCustom {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			if !short(trimmed, maxText) {
				return nil, "自定义回答过长或包含非法字符"
			}
			if labels[trimmed] {
				if !slices.Contains(picked, trimmed) {
					picked = append(picked, trimmed)
				}
				continue
			}
			customCount++
			if customCount > 1 {
				return nil, "最多填写一项自定义回答"
			}
			if !slices.Contains(picked, trimmed) {
				picked = append(picked, trimmed)
			}
			continue
		}
	}
	if !n.Multi && len(picked) > 1 {
		picked = picked[:1]
	}
	if len(picked) == 0 {
		return nil, "请至少选择一项"
	}
	return picked, ""
}

// AnswerSummary formats a concise readable summary of a settled answer.
func (c *Card) AnswerSummary(ans *AnswerResult) string {
	if c == nil || ans == nil {
		return ""
	}
	var parts []string
	if len(ans.Selected) > 0 {
		parts = append(parts, "选择: "+strings.Join(ans.Selected, "、"))
	}
	for _, in := range c.InputNodes() {
		v, ok := ans.Values[in.ID]
		if !ok {
			continue
		}
		parts = append(parts, in.Label+": "+formatAnswerValue(in, v))
	}
	return strings.Join(parts, " · ")
}

func formatAnswerValue(n *Node, v any) string {
	switch n.Type {
	case "toggle":
		if b, _ := v.(bool); b {
			return "是"
		}
		return "否"
	case "choice":
		labelOf := func(item any) string {
			k := scalarKey(item)
			for _, opt := range n.Options {
				if scalarKey(opt.EffectiveValue()) == k {
					return opt.Label
				}
			}
			return Text(item)
		}
		if n.Multi {
			arr, _ := v.([]any)
			if len(arr) == 0 {
				return "未选择"
			}
			labels := make([]string, len(arr))
			for i, item := range arr {
				labels[i] = labelOf(item)
			}
			return strings.Join(labels, "、")
		}
		return labelOf(v)
	case "number", "slider":
		if v == nil {
			return "（未填写）"
		}
		return FormatValueUnit(v, n.Unit)
	default:
		s := strings.TrimSpace(Text(v))
		if s == "" {
			return "（空）"
		}
		return strings.ReplaceAll(s, "\n", " ")
	}
}

// AccessibleText builds a plain-text fallback describing the card for screen
// readers, keyboard review, or non-visual consumers.
func (c *Card) AccessibleText() string {
	if c == nil {
		return ""
	}
	var lines []string
	if c.Title != "" {
		lines = append(lines, c.Title)
	}
	c.View.appendAccessible(&lines)
	return strings.Join(lines, "\n")
}

func (n *Node) appendAccessible(lines *[]string) {
	switch n.Type {
	case "row", "stack", "tabs":
		for i := range n.Children {
			if n.Type == "tabs" && n.Children[i].Label != "" {
				*lines = append(*lines, "["+n.Children[i].Label+"]")
			}
			n.Children[i].appendAccessible(lines)
		}
	case "text", "callout", "badge":
		*lines = append(*lines, Text(n.Text))
	case "metric":
		*lines = append(*lines, n.Label+": "+FormatValueUnit(n.Value, n.Unit))
	case "progress":
		pct := 0.0
		if n.Percent != nil {
			pct = *n.Percent
		} else if v, ok := n.Value.(float64); ok && n.Max != nil && *n.Max > 0 {
			pct = (v / *n.Max) * 100
		}
		label := n.Label
		if label == "" {
			label = "进度"
		}
		*lines = append(*lines, fmt.Sprintf("%s: %.0f%%", label, pct))
	case "chart":
		title := n.Label
		if title == "" {
			title = "图表"
		}
		var pts []string
		for i, cat := range n.Categories {
			var vals []string
			for _, s := range n.Series {
				vals = append(vals, s.Name+" "+FormatValueUnit(s.Values[i], n.Unit))
			}
			pts = append(pts, cat+"("+strings.Join(vals, ", ")+")")
		}
		*lines = append(*lines, title+": "+strings.Join(pts, "; "))
	case "table":
		*lines = append(*lines, n.Markdown())
	case "choice", "options":
		labels := make([]string, len(n.Options))
		for i, o := range n.Options {
			labels[i] = o.Label
		}
		heading := n.Label
		if heading == "" {
			heading = n.ID
		}
		*lines = append(*lines, heading+": "+strings.Join(labels, " / "))
	case "input", "number", "slider", "toggle":
		*lines = append(*lines, n.Label+" ("+n.Type+")")
	case "submit":
		label := n.Label
		if label == "" {
			label = "提交"
		}
		*lines = append(*lines, "["+label+"]")
	}
}
