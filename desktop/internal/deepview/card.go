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
	"unicode/utf8"
)

// Limits include all nodes expanded from references in a single fence.
const (
	MaxBytes      = 32 << 10
	maxNodes      = 40
	maxDepth      = 6
	maxRows       = 50
	maxColumns    = 8
	maxSeries     = 6
	maxCategories = 48
)

var errUnsupported = errors.New("cannot render Deep View card")

type Card struct {
	Title string
	View  Node
}
type Node struct {
	Type                       string
	ID                         string
	Children                   []Node
	Label, Unit, Caption, Tone string
	Value, Text                any
	Kind                       string
	Categories                 []string
	Series                     []Series
	Columns                    []Column
	Rows                       [][]any
	Sortable                   bool
}
type Column struct{ Key, Label, Format string }
type Series struct {
	Name   string
	Values []float64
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
	left := maxNodes
	if !card.View.check(0, &left) {
		return nil, errUnsupported
	}
	if card.Title == "" {
		card.Title = "数据视图"
	}
	return &card, nil
}

func short(s string, n int) bool {
	return len(s) <= n && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\x1b\r\n")
}
func name(s string) bool { return short(s, 144) && strings.TrimSpace(s) != "" }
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

func (n *Node) check(depth int, left *int) bool {
	if *left <= 0 || depth > maxDepth || !short(n.Label, 256) || !short(n.Unit, 64) || !short(n.Caption, 512) || !short(n.ID, 144) {
		return false
	}
	*left--
	if n.Type != "chart" && (n.Kind != "" || n.Categories != nil || n.Series != nil) {
		return false
	}
	if n.Type != "table" && (n.Columns != nil || n.Rows != nil || n.Sortable) {
		return false
	}
	if n.Type != "metric" && n.Value != nil {
		return false
	}
	if n.Text != nil && n.Type != "text" && n.Type != "badge" && n.Type != "callout" {
		return false
	}
	if n.Type != "row" && n.Type != "stack" && len(n.Children) > 0 {
		return false
	}
	switch n.Type {
	case "row", "stack":
		if len(n.Children) < 1 || len(n.Children) > 16 {
			return false
		}
		for j := range n.Children {
			if !n.Children[j].check(depth+1, left) {
				return false
			}
		}
		return true
	case "text", "callout", "badge":
		return scalar(n.Text)
	case "metric":
		return name(n.Label) && scalar(n.Value)
	case "chart":
		return n.checkChart()
	case "table":
		return n.checkTable()
	}
	return false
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
	return fmt.Sprint(v)
}

// Markdown is a readable, copyable alternative to the visual table.
func (n Node) Markdown() string {
	var b strings.Builder
	escape := strings.NewReplacer("\\", "\\\\", "|", "\\|", "*", "\\*", "_", "\\_", "`", "\\`", "~", "\\~", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "&", "&amp;")
	cell := func(v string) {
		b.WriteString(" ")
		b.WriteString(escape.Replace(v))
		b.WriteString(" |")
	}
	b.WriteString("|")
	for _, c := range n.Columns {
		cell(c.Label)
	}
	b.WriteString("\n|")
	for range n.Columns {
		cell("---")
	}
	for _, row := range n.Rows {
		b.WriteString("\n|")
		for _, v := range row {
			cell(Text(v))
		}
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
