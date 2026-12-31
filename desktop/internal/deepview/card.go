// Package deepview implements a bounded native subset of the Deep View
// wire format, adapted from dsh-deep-view. See desktop/NOTICES.md.
package deepview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits include all nodes expanded from references in a single fence.
const (
	MaxBytes      = 32 << 10
	maxNodes      = 64
	maxDepth      = 8
	maxRows       = 50
	maxColumns    = 8
	maxSeries     = 6
	maxCategories = 48
	maxOptions    = 12
	maxTabs       = 8
	maxText       = 2000
)

var errUnsupported = errors.New("cannot render Deep View card")

// Card is a validated Deep View presentation or interactive form card.
type Card struct {
	Title       string `json:"title,omitempty"`
	View        Node   `json:"view"`
	Interactive bool   `json:"-"`
}

// Clone returns an independent deep copy of c so historical or archived
// snapshots are completely detached from any live state or subsequent edits.
func (c *Card) Clone() *Card {
	if c == nil {
		return nil
	}
	raw, err := json.Marshal(c)
	if err != nil {
		cp := *c
		return &cp
	}
	var out Card
	if err := json.Unmarshal(raw, &out); err != nil {
		cp := *c
		return &cp
	}
	out.Interactive = c.Interactive
	return &out
}

// Option is one selectable choice or quick-reply option.
type Option struct {
	Label       string `json:"label"`
	Value       any    `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
}

// EffectiveValue returns the option's explicit value when set, or its label.
func (o Option) EffectiveValue() any {
	if o.Value != nil {
		return o.Value
	}
	return o.Label
}

// Node represents one bounded display, layout, form input, or answer control.
type Node struct {
	Type       string   `json:"type"`
	ID         string   `json:"id,omitempty"`
	Children   []Node   `json:"children,omitempty"`
	Label      string   `json:"label,omitempty"`
	Unit       string   `json:"unit,omitempty"`
	Caption    string   `json:"caption,omitempty"`
	Tone       string   `json:"tone,omitempty"`
	Value      any      `json:"value,omitempty"`
	Text       any      `json:"text,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Categories []string `json:"categories,omitempty"`
	Series     []Series `json:"series,omitempty"`
	Columns    []Column `json:"columns,omitempty"`
	Rows       [][]any  `json:"rows,omitempty"`
	Sortable   bool     `json:"sortable,omitempty"`
	PageSize   int      `json:"pageSize,omitempty"`

	// Progress fields.
	Percent *float64 `json:"percent,omitempty"`

	// Interactive form / answer fields.
	Options           []Option `json:"options,omitempty"`
	Multi             bool     `json:"multi,omitempty"`
	AllowCustom       bool     `json:"allowCustom,omitempty"`
	CustomPlaceholder string   `json:"customPlaceholder,omitempty"`
	Placeholder       string   `json:"placeholder,omitempty"`
	Multiline         bool     `json:"multiline,omitempty"`
	ReadOnly          bool     `json:"readOnly,omitempty"`
	MaxLength         int      `json:"maxLength,omitempty"`
	Required          bool     `json:"required,omitempty"`
	Min               *float64 `json:"min,omitempty"`
	Max               *float64 `json:"max,omitempty"`
	Step              *float64 `json:"step,omitempty"`
	CancelLabel       string   `json:"cancelLabel,omitempty"`
}

type Column struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Format string `json:"format,omitempty"`
}

type Series struct {
	Name   string    `json:"name,omitempty"`
	Values []float64 `json:"values"`
}

type fieldMask uint32

const (
	fID fieldMask = 1 << iota
	fChildren
	fLabel
	fUnit
	fCaption
	fTone
	fValue
	fText
	fKind
	fCategories
	fSeries
	fColumns
	fRows
	fSortable
	fPageSize
	fPercent
	fOptions
	fMulti
	fAllowCustom
	fCustomPlaceholder
	fPlaceholder
	fMultiline
	fReadOnly
	fMaxLength
	fRequired
	fMin
	fMax
	fStep
	fCancelLabel
)

func (n *Node) presentFields() fieldMask {
	var m fieldMask
	if n.ID != "" {
		m |= fID
	}
	if n.Children != nil {
		m |= fChildren
	}
	if n.Label != "" {
		m |= fLabel
	}
	if n.Unit != "" {
		m |= fUnit
	}
	if n.Caption != "" {
		m |= fCaption
	}
	if n.Tone != "" {
		m |= fTone
	}
	if n.Value != nil {
		m |= fValue
	}
	if n.Text != nil {
		m |= fText
	}
	if n.Kind != "" {
		m |= fKind
	}
	if n.Categories != nil {
		m |= fCategories
	}
	if n.Series != nil {
		m |= fSeries
	}
	if n.Columns != nil {
		m |= fColumns
	}
	if n.Rows != nil {
		m |= fRows
	}
	if n.Sortable {
		m |= fSortable
	}
	if n.PageSize != 0 {
		m |= fPageSize
	}
	if n.Percent != nil {
		m |= fPercent
	}
	if n.Options != nil {
		m |= fOptions
	}
	if n.Multi {
		m |= fMulti
	}
	if n.AllowCustom {
		m |= fAllowCustom
	}
	if n.CustomPlaceholder != "" {
		m |= fCustomPlaceholder
	}
	if n.Placeholder != "" {
		m |= fPlaceholder
	}
	if n.Multiline {
		m |= fMultiline
	}
	if n.ReadOnly {
		m |= fReadOnly
	}
	if n.MaxLength != 0 {
		m |= fMaxLength
	}
	if n.Required {
		m |= fRequired
	}
	if n.Min != nil {
		m |= fMin
	}
	if n.Max != nil {
		m |= fMax
	}
	if n.Step != nil {
		m |= fStep
	}
	if n.CancelLabel != "" {
		m |= fCancelLabel
	}
	return m
}

// Parse recognizes either {title,view} JSON or a deepui-lang assignment
// document. Never run a script, resolve a module or read the shared VM.
func Parse(src string) (*Card, error) {
	if len(src) > MaxBytes || !utf8.ValidString(src) {
		return nil, errUnsupported
	}
	src = strings.TrimSpace(src)
	if src == "" {
		return nil, errUnsupported
	}
	if src[0] == '{' {
		return decode([]byte(src))
	}
	data, err := compile(src)
	if err != nil {
		return nil, err
	}
	return decode(data)
}

// ParseValue parses a structured view passed from JS `show_view` or `ask_view`.
// `view` may be either a ViewNode object (map[string]any) or a deepui-lang/JSON string.
func ParseValue(title string, view any) (*Card, error) {
	if title != "" && !short(title, 256) {
		return nil, errUnsupported
	}
	if s, ok := view.(string); ok {
		card, err := Parse(s)
		if err != nil {
			return nil, err
		}
		if title != "" {
			card.Title = title
		}
		return card, nil
	}
	obj, ok := view.(map[string]any)
	if !ok || obj == nil {
		return nil, errUnsupported
	}
	doc := map[string]any{"view": obj}
	if title != "" {
		doc["title"] = title
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, errUnsupported
	}
	return decode(raw)
}

// FromResult requires an explicit envelope. Plain data, previews, printed
// JSON and coincidentally chart-shaped objects keep their original renderer.
func FromResult(value any) (*Card, error) {
	obj, ok := value.(map[string]any)
	if !ok || len(obj) != 1 || obj["deepui"] == nil {
		return nil, errUnsupported
	}
	raw, err := json.Marshal(obj["deepui"])
	if err != nil {
		return nil, errUnsupported
	}
	return decode(raw)
}

func decode(raw []byte) (*Card, error) {
	if len(raw) > MaxBytes || !json.Valid(raw) {
		return nil, errUnsupported
	}
	// Bound nesting before decoding into a recursive Go type. In particular,
	// do not let an invalid stream make the JSON decoder allocate deep trees.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type frame struct {
		keys    map[string]bool
		wantKey bool
	}
	var stack []frame
	for {
		t, err := dec.Token()
		if err == io.EOF {
			break
		}
		if t == nil {
			return nil, errUnsupported
		}
		if err != nil {
			return nil, errUnsupported
		}
		if lit, ok := t.(json.Number); ok {
			x, err := lit.Float64()
			mantissa, _, _ := strings.Cut(strings.ToLower(string(lit)), "e")
			if err != nil || !finite(x) || (x == 0 && strings.ContainsAny(mantissa, "123456789")) {
				return nil, errUnsupported
			}
		}
		p, _ := t.(json.Delim)
		if p == '}' || p == ']' {
			stack = stack[:len(stack)-1]
			continue
		}
		if len(stack) > 0 {
			parent := &stack[len(stack)-1]
			if parent.keys != nil {
				if parent.wantKey {
					key, ok := t.(string)
					canonical := strings.ToLower(key)
					// encoding/json folds case and merges repeated objects.
					// Reject aliases before decoding into typed fields.
					if !ok || parent.keys[canonical] || strings.IndexFunc(key, func(r rune) bool { return r > 127 }) >= 0 {
						return nil, errUnsupported
					}
					parent.keys[canonical] = true
				}
				parent.wantKey = !parent.wantKey
			}
		}
		switch p {
		case '{':
			stack = append(stack, frame{keys: map[string]bool{}, wantKey: true})
		case '[':
			stack = append(stack, frame{})
		}
		if len(stack) > 24 {
			return nil, errUnsupported
		}
	}
	var card Card
	dec = json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&card) != nil || !short(card.Title, 256) {
		return nil, errUnsupported
	}
	ctx := checkCtx{left: maxNodes, ids: map[string]bool{}}
	if !card.View.check(0, "", &ctx) {
		return nil, errUnsupported
	}
	card.Interactive = ctx.interactive
	if card.Title == "" {
		if card.Interactive {
			card.Title = "交互表单"
		} else {
			card.Title = "数据视图"
		}
	}
	return &card, nil
}

type checkCtx struct {
	left        int
	ids         map[string]bool
	interactive bool
}

func short(s string, n int) bool {
	return len(s) <= n && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\x1b\r\n")
}

func multilineSafe(s string, n int) bool {
	return len(s) <= n && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\x1b")
}

func name(s string) bool { return short(s, 144) && strings.TrimSpace(s) != "" }

func isSafeID(s string) bool {
	if len(s) == 0 || len(s) > 80 {
		return false
	}
	switch s {
	case "true", "false", "__proto__", "constructor", "prototype":
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_') {
				return false
			}
		} else {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
				return false
			}
		}
	}
	return true
}

func finite(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0) && math.Abs(x) <= 1e15 && (x == 0 || math.Abs(x) >= 1e-12)
}

func scalar(v any) bool {
	switch val := v.(type) {
	case float64:
		return finite(val)
	case string:
		return short(val, 1024)
	case bool:
		return true
	}
	return false
}

func ScalarKey(v any) string {
	return scalarKey(v)
}

func scalarKey(v any) string {
	switch val := v.(type) {
	case string:
		return "s:" + val
	case float64:
		return "n:" + strconv.FormatFloat(val, 'g', -1, 64)
	case bool:
		if val {
			return "b:1"
		}
		return "b:0"
	default:
		return ""
	}
}

func (n *Node) claimID(ctx *checkCtx, required bool) bool {
	if n.ID == "" {
		return !required
	}
	if !isSafeID(n.ID) || ctx.ids[n.ID] {
		return false
	}
	ctx.ids[n.ID] = true
	return true
}

func (n *Node) check(depth int, parentType string, ctx *checkCtx) bool {
	if ctx.left <= 0 || depth > maxDepth || !short(n.Label, 256) || !short(n.Unit, 64) || !short(n.Caption, 512) || !short(n.ID, 144) {
		return false
	}
	ctx.left--
	present := n.presentFields()
	switch n.Type {
	case "row", "stack":
		allowed := fID | fChildren
		if parentType == "tabs" {
			allowed |= fLabel
		}
		if present&^allowed != 0 {
			return false
		}
		if !n.claimID(ctx, false) {
			return false
		}
		if len(n.Children) < 1 || len(n.Children) > 16 {
			return false
		}
		for j := range n.Children {
			if !n.Children[j].check(depth+1, n.Type, ctx) {
				return false
			}
		}
		return true

	case "tabs":
		if present&^(fID|fLabel|fChildren) != 0 {
			return false
		}
		if !n.claimID(ctx, false) {
			return false
		}
		if len(n.Children) < 2 || len(n.Children) > maxTabs {
			return false
		}
		seenLabels := map[string]bool{}
		for j := range n.Children {
			child := &n.Children[j]
			if (child.Type != "stack" && child.Type != "row") || !name(child.Label) || seenLabels[child.Label] {
				return false
			}
			seenLabels[child.Label] = true
			if !child.check(depth+1, "tabs", ctx) {
				return false
			}
		}
		return true

	case "text", "callout", "badge":
		if present&^(fID|fText|fTone) != 0 {
			return false
		}
		if !n.claimID(ctx, false) {
			return false
		}
		if n.Tone != "" && !validTone(n.Type, n.Tone) {
			return false
		}
		return scalar(n.Text)

	case "metric":
		if present&^(fID|fLabel|fValue|fUnit|fTone|fCaption) != 0 {
			return false
		}
		if !n.claimID(ctx, false) {
			return false
		}
		if n.Tone != "" && !validTone("metric", n.Tone) {
			return false
		}
		return name(n.Label) && scalar(n.Value)

	case "progress":
		if present&^(fID|fLabel|fValue|fMax|fPercent|fTone|fCaption) != 0 {
			return false
		}
		if !n.claimID(ctx, false) {
			return false
		}
		if n.Tone != "" && !validTone("progress", n.Tone) {
			return false
		}
		return n.checkProgress()

	case "chart":
		if present&^(fID|fLabel|fKind|fCategories|fSeries|fUnit|fCaption) != 0 {
			return false
		}
		if !n.claimID(ctx, false) {
			return false
		}
		return n.checkChart()

	case "table":
		if present&^(fID|fLabel|fColumns|fRows|fSortable|fPageSize|fCaption) != 0 {
			return false
		}
		if !n.claimID(ctx, false) {
			return false
		}
		return n.checkTable()

	case "choice":
		if present&^(fID|fLabel|fCaption|fOptions|fMulti|fAllowCustom|fCustomPlaceholder|fValue|fRequired) != 0 {
			return false
		}
		return n.checkChoice(ctx)

	case "input":
		if present&^(fID|fLabel|fCaption|fPlaceholder|fValue|fMultiline|fReadOnly|fMaxLength|fRequired) != 0 {
			return false
		}
		return n.checkInput(ctx)

	case "number", "slider":
		allowed := fID | fLabel | fCaption | fValue | fMin | fMax | fStep | fUnit
		if n.Type == "number" {
			allowed |= fRequired
		}
		if present&^allowed != 0 {
			return false
		}
		return n.checkNumber(ctx)

	case "toggle":
		if present&^(fID|fLabel|fCaption|fValue|fRequired) != 0 {
			return false
		}
		return n.checkToggle(ctx)

	case "options":
		if present&^(fID|fLabel|fCaption|fOptions|fMulti|fAllowCustom|fCustomPlaceholder) != 0 {
			return false
		}
		ctx.interactive = true
		return n.checkOptions(ctx)

	case "submit":
		if present&^(fID|fLabel|fCancelLabel) != 0 {
			return false
		}
		ctx.interactive = true
		return n.checkSubmit(ctx)
	}
	return false
}

func validTone(nodeType, tone string) bool {
	switch nodeType {
	case "text":
		return tone == "muted"
	case "callout":
		return tone == "info" || tone == "good" || tone == "warn" || tone == "bad"
	case "badge":
		return tone == "neutral" || tone == "good" || tone == "warn" || tone == "bad" || tone == "accent"
	case "metric", "progress":
		return tone == "good" || tone == "warn" || tone == "bad" || tone == "accent"
	}
	return false
}

func (n *Node) checkProgress() bool {
	hasPct := n.Percent != nil
	hasVal := n.Value != nil
	hasMax := n.Max != nil
	if hasPct == (hasVal || hasMax) {
		return false
	}
	if hasPct {
		return finite(*n.Percent) && *n.Percent >= 0 && *n.Percent <= 100
	}
	if !hasVal || !hasMax {
		return false
	}
	v, ok := n.Value.(float64)
	if !ok || !finite(v) || v < 0 || !finite(*n.Max) || *n.Max <= 0 {
		return false
	}
	return true
}

func (n *Node) checkChart() bool {
	if n.Kind == "" {
		n.Kind = "bar"
	}
	switch n.Kind {
	case "line", "area", "bar":
	default:
		return false
	}
	if len(n.Categories) < 1 || len(n.Categories) > maxCategories || len(n.Series) < 1 || len(n.Series) > maxSeries {
		return false
	}
	seen := map[string]bool{}
	for _, label := range n.Categories {
		if !name(label) || seen[label] {
			return false
		}
		seen[label] = true
	}
	clear(seen)
	for j := range n.Series {
		s := &n.Series[j]
		if s.Name == "" {
			s.Name = "Value"
			if len(n.Series) > 1 {
				s.Name += " " + strconv.Itoa(j+1)
			}
		}
		if !name(s.Name) || seen[s.Name] || len(s.Values) != len(n.Categories) {
			return false
		}
		seen[s.Name] = true
		for _, v := range s.Values {
			if !finite(v) {
				return false
			}
		}
	}
	return true
}

func (n *Node) checkTable() bool {
	if len(n.Columns) == 0 || len(n.Columns) > maxColumns || len(n.Rows) > maxRows {
		return false
	}
	if n.PageSize < 0 || n.PageSize > maxRows {
		return false
	}
	seen := map[string]bool{}
	for _, c := range n.Columns {
		if !name(c.Key) || !name(c.Label) || seen[c.Key] {
			return false
		}
		if c.Format != "" && c.Format != "number" {
			return false
		}
		seen[c.Key] = true
	}
	for _, row := range n.Rows {
		if len(row) != len(n.Columns) {
			return false
		}
		for _, v := range row {
			if !scalar(v) {
				return false
			}
		}
	}
	return true
}

func (n *Node) checkChoice(ctx *checkCtx) bool {
	if !n.claimID(ctx, true) {
		return false
	}
	if n.Label == "" {
		n.Label = n.ID
	}
	if !name(n.Label) || !short(n.CustomPlaceholder, 256) {
		return false
	}
	if len(n.Options) == 0 || len(n.Options) > maxOptions {
		return false
	}
	labels := map[string]bool{}
	values := map[string]bool{}
	for _, opt := range n.Options {
		if !name(opt.Label) || !short(opt.Description, 256) || labels[opt.Label] {
			return false
		}
		labels[opt.Label] = true
		ev := opt.EffectiveValue()
		if !scalar(ev) {
			return false
		}
		k := scalarKey(ev)
		if values[k] {
			return false
		}
		values[k] = true
	}
	if n.Multi {
		if n.Value == nil {
			return true
		}
		arr, ok := n.Value.([]any)
		if !ok {
			return false
		}
		seen := map[string]bool{}
		customCount := 0
		for _, item := range arr {
			if !scalar(item) {
				return false
			}
			k := scalarKey(item)
			if seen[k] {
				return false
			}
			seen[k] = true
			if !values[k] {
				if s, ok := item.(string); ok && n.AllowCustom && strings.TrimSpace(s) != "" && len(s) <= maxText && customCount == 0 {
					customCount++
				} else {
					return false
				}
			}
		}
		return true
	}
	if n.Value == nil {
		return true
	}
	if !scalar(n.Value) {
		return false
	}
	if values[scalarKey(n.Value)] {
		return true
	}
	if s, ok := n.Value.(string); ok && n.AllowCustom && strings.TrimSpace(s) != "" && len(s) <= maxText {
		return true
	}
	return false
}

func (n *Node) checkInput(ctx *checkCtx) bool {
	if !n.claimID(ctx, true) {
		return false
	}
	if n.Label == "" {
		n.Label = n.ID
	}
	if !name(n.Label) || !short(n.Placeholder, 256) {
		return false
	}
	if n.MaxLength < 0 || n.MaxLength > maxText {
		return false
	}
	if n.Value != nil {
		s, ok := n.Value.(string)
		if !ok {
			return false
		}
		if n.Multiline {
			if !multilineSafe(s, maxText) {
				return false
			}
		} else if !short(s, maxText) {
			return false
		}
		if n.MaxLength > 0 && utf8.RuneCountInString(s) > n.MaxLength {
			return false
		}
	}
	if n.ReadOnly && n.Required {
		s, ok := n.Value.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return false
		}
	}
	return true
}

func (n *Node) checkNumber(ctx *checkCtx) bool {
	if !n.claimID(ctx, true) {
		return false
	}
	if n.Label == "" {
		n.Label = n.ID
	}
	if !name(n.Label) {
		return false
	}
	if n.Min != nil && !finite(*n.Min) {
		return false
	}
	if n.Max != nil && !finite(*n.Max) {
		return false
	}
	if n.Step != nil && (!finite(*n.Step) || *n.Step <= 0) {
		return false
	}
	if n.Type == "slider" && (n.Min == nil || n.Max == nil) {
		return false
	}
	if n.Min != nil && n.Max != nil && *n.Max <= *n.Min {
		return false
	}
	if n.Value != nil {
		v, ok := n.Value.(float64)
		if !ok || !finite(v) {
			return false
		}
		if (n.Min != nil && v < *n.Min) || (n.Max != nil && v > *n.Max) {
			return false
		}
	} else if n.Type == "slider" {
		return false
	}
	return true
}

func (n *Node) checkToggle(ctx *checkCtx) bool {
	if !n.claimID(ctx, true) {
		return false
	}
	if n.Label == "" {
		n.Label = n.ID
	}
	if !name(n.Label) {
		return false
	}
	if n.Value != nil {
		if _, ok := n.Value.(bool); !ok {
			return false
		}
	}
	return true
}

func (n *Node) checkOptions(ctx *checkCtx) bool {
	if !n.claimID(ctx, true) {
		return false
	}
	if !short(n.CustomPlaceholder, 256) {
		return false
	}
	if len(n.Options) == 0 || len(n.Options) > maxOptions {
		return false
	}
	labels := map[string]bool{}
	for _, opt := range n.Options {
		if !name(opt.Label) || !short(opt.Description, 256) || labels[opt.Label] {
			return false
		}
		if opt.Value != nil && !scalar(opt.Value) {
			return false
		}
		labels[opt.Label] = true
	}
	return true
}

func (n *Node) checkSubmit(ctx *checkCtx) bool {
	if !n.claimID(ctx, true) {
		return false
	}
	if !short(n.CancelLabel, 128) {
		return false
	}
	return true
}

// Table returns the data represented by a chart, in category order.
func (n *Node) Table() Node {
	if n.Type != "chart" {
		return *n
	}
	out := Node{Type: "table", Sortable: true, Columns: []Column{{Key: "category", Label: "分类"}}}
	for i, s := range n.Series {
		out.Columns = append(out.Columns, Column{Key: strconv.Itoa(i), Label: s.Name})
	}
	for i, k := range n.Categories {
		row := []any{k}
		for _, s := range n.Series {
			row = append(row, s.Values[i])
		}
		out.Rows = append(out.Rows, row)
	}
	return out
}

func Text(v any) string {
	if x, ok := v.(float64); ok {
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// FormatValueUnit formats a value with its unit, matching tooltip spacing so
// digit-leading units like "100股" never merge into the number ("2 100股").
func FormatValueUnit(v any, unit string) string {
	s := Text(v)
	if unit == "" {
		return s
	}
	return s + " " + unit
}

// Markdown is a readable, copyable alternative to the visual table.
// Escapes brackets as HTML entities so MyGo's LaTeX math extension does not
// strip them on re-render, and preserves meaningful leading/trailing spaces.
func (n Node) Markdown() string {
	var b strings.Builder
	escape := strings.NewReplacer(
		"&", "&amp;",
		"\\", "\\\\",
		"|", "\\|",
		"*", "\\*",
		"_", "\\_",
		"`", "\\`",
		"~", "\\~",
		"[", "&#91;",
		"]", "&#93;",
		"<", "&lt;",
		">", "&gt;",
	)
	cell := func(v string) {
		escaped := escape.Replace(v)
		escaped = preserveEdgeSpaces(escaped)
		b.WriteString(" ")
		b.WriteString(escaped)
		b.WriteString(" |")
	}
	b.WriteString("|")
	for _, c := range n.Columns {
		cell(c.Label)
	}
	b.WriteString("\n|")
	for range n.Columns {
		b.WriteString(" --- |")
	}
	for _, row := range n.Rows {
		b.WriteString("\n|")
		for _, v := range row {
			cell(Text(v))
		}
	}
	return b.String()
}

func preserveEdgeSpaces(s string) string {
	if s == "" {
		return s
	}
	runes := []rune(s)
	lead := 0
	for lead < len(runes) && unicode.IsSpace(runes[lead]) {
		lead++
	}
	trail := 0
	for trail < len(runes)-lead && unicode.IsSpace(runes[len(runes)-1-trail]) {
		trail++
	}
	if lead == 0 && trail == 0 {
		return s
	}
	var b strings.Builder
	for range lead {
		b.WriteString("&nbsp;")
	}
	b.WriteString(string(runes[lead : len(runes)-trail]))
	for range trail {
		b.WriteString("&nbsp;")
	}
	return b.String()
}

// Visible checks the decoded payload too. Escapes and formulas may produce
// display text that wasn't present literally in the original code block.
func (c *Card) Visible(redact func(string) string) bool {
	if redact == nil {
		return true
	}
	if !c.View.visibleLabels(redact) {
		return false
	}
	body, err := json.Marshal(c)
	if err != nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	for {
		t, err := d.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
		switch v := t.(type) {
		case string:
			if redact(v) != v {
				return false
			}
		case float64:
			for _, f := range []byte{'f', 'g'} {
				s := strconv.FormatFloat(v, f, -1, 64)
				if redact(s) != s {
					return false
				}
			}
		}
	}
}

// CrychicUI exposes formatted points in both tooltips and accessibility
// labels. Check the final strings, including the joins between fields.
func (n *Node) visibleLabels(redact func(string) string) bool {
	ok := func(text string) bool { return redact(text) == text }
	for i := range n.Children {
		if !n.Children[i].visibleLabels(redact) {
			return false
		}
	}
	if (n.Type == "metric" || n.Type == "slider" || n.Type == "number") && n.Unit != "" && n.Value != nil {
		if !ok(FormatValueUnit(n.Value, n.Unit)) {
			return false
		}
	}
	if n.Type != "chart" {
		return true
	}
	for j, label := range n.Categories {
		var parts []string
		for _, series := range n.Series {
			value := strconv.FormatFloat(series.Values[j], 'g', -1, 64)
			if n.Unit != "" {
				value += " " + n.Unit
			}
			if !ok(value) || !ok(label+", "+series.Name+": "+value) {
				return false
			}
			parts = append(parts, series.Name+" "+value)
		}
		if !ok(label + ": " + strings.Join(parts, ", ")) {
			return false
		}
	}
	return true
}
