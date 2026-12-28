package deepview

import (
	"strings"
	"testing"
)

const example = `title = "访问概况"
root = Stack([total, plot, records])
total = Metric("总访问", sum(points), "次")
points = [2, 3, 5]
plot = Chart("line", ["周一","周二","周三"], [Series("访问",points)])
records = Table([Col("site","来源"),Col("count","次数","number")], [["主页",2],["其他",3+5]], {sortable:true})`

func TestDeepUILang(t *testing.T) {
	card, err := Parse(example)
	if err != nil {
		t.Fatal(err)
	}
	list := card.View.Children
	if len(list) != 3 || list[0].Value != float64(10) || list[1].Series[0].Values[2] != 5 || list[2].Rows[1][1] != float64(8) || !list[2].Sortable {
		t.Fatalf("%#v", list)
	}
	if !strings.Contains(list[1].Table().Markdown(), "| 周一 | 2 |") {
		t.Fatal(list[1].Table().Markdown())
	}
}

func TestJSONAndJSData(t *testing.T) {
	src := `{"title":"Report","view":{"type":"metric","label":"Revenue","value":42}}`
	card, err := Parse(src)
	if err != nil || card.View.Value != float64(42) {
		t.Fatal(card, err)
	}
	card, err = FromResult(map[string]any{"deepui": map[string]any{"title": "Report", "view": map[string]any{"type": "metric", "label": "Revenue", "value": 42}}})
	if err != nil || card.View.Value != float64(42) {
		t.Fatal(card, err)
	}
	c, err := Parse(`root = Chart("bar",["A|B","C"],[Series("N",[1,2])])`)
	if err != nil || !strings.Contains(c.View.Table().Markdown(), `A\|B`) {
		t.Fatal(c, err)
	}
}

func TestNoScriptNoUnboundedExpansion(t *testing.T) {
	for _, src := range []string{
		"", "root = ", "root = root", "root = Stack([a])\na = root",
		"root = Text(require('fs').read('test'))", "root = Text(globalThis.value)", "root = () => 1",
		"root = Text(1/0)", "root = Text(2**1024)", "root = Text(1);root = Text(2)",
		"root = Chart('line',['a','a'],[Series('N',[1,2])])",
		"root = Chart('area',['a'],[Series('N',[1,2])])",
		"root = Table([Col('a','A')], [[1,2]])",
		"root = Stack([{get type(){return 'text'}}])",
		`{"view":{"type":"chart","categories":["a"],"series":[{"values":[null]}]}}`,
		`{"view":{"type":"image","src":"https://example.invalid"}}`,
		`{"view":{"type":"text","text":"ok","when":false}}`,
		strings.Repeat("x", MaxBytes+1),
		"root = " + strings.Repeat("Stack([", 12) + "Text(1)" + strings.Repeat("])", 12),
		"root = Stack([a,a,a,a,a,a,a,a])\na = Stack([b,b,b,b,b,b,b,b])\nb=Text(3)",
	} {
		if _, err := Parse(src); err == nil {
			t.Errorf("accepted %.80q", src)
		}
	}
}

func TestDeepViewAmbiguousFieldsAndRounding(t *testing.T) {
	for _, src := range []string{
		`{"view":{"type":"metric","label":"a","value":42},"view":{"type":"metric","label":"b"}}`,
		`{"view":{"type":"metric","label":"A","value":2,"Value":99}}`,
		`root=Metric("X",12,{Value:99})`,
	} {
		if _, err := Parse(src); err == nil {
			t.Fatal("ambiguous keys", src)
		}
	}
	card, err := Parse("root = Metric('结果',round(0.49999999999999994))")
	if err != nil || card.View.Value != float64(0) {
		t.Fatal("rounding", card, err)
	}
}

func TestInvalidViewFallsBackAsAWhole(t *testing.T) {
	for _, src := range []string{
		`{"view":{"type":"metric","label":"x","value":1e-999}}`,
		`root = Metric("x", 1e-999)`,
		`{"view":{"type":"text","text":"summary","rows":[[42]]}}`,
		`{"view":{"type":"text","text":"summary","unit":"ms"}}`,
		`{"view":{"type":"text","text":"summary","label":"ignored"}}`,
		`{"view":{"type":"badge","text":"ok","caption":"dropped"}}`,
		`{"view":{"type":"callout","text":"hi","tone":"invalid"}}`,
		`{"view":{"type":"stack","label":"outside-tabs","children":[{"type":"text","text":"a"}]}}`,
		`{"view":{"type":"choice","id":"__proto__","options":[{"label":"A"}]}}`,
		`{"view":{"type":"input","id":"1bad","label":"Bad"}}`,
		"root=Text(42)\nunseen=UnknownWidget('detail')",
	} {
		if _, err := Parse(src); err == nil {
			t.Errorf("misleading card from %s", src)
		}
	}
	card, err := Parse(`root=Chart("bar",["A"],[Series("N",[1234])],"5678")`)
	if err != nil || card.Visible(strings.NewReplacer("1234 5678", "***").Replace) {
		t.Fatal("protected tooltip")
	}
}

func TestMarkdownTableBracketAndSpaceEscaping(t *testing.T) {
	n := Node{
		Type:    "table",
		Columns: []Column{{Key: "k", Label: "[Key]"}, {Key: "v", Label: "Value"}},
		Rows: [][]any{
			{"[alpha]", "  padded  "},
			{"a & b", "**bold**"},
		},
	}
	md := n.Markdown()
	if strings.Contains(md, `\[`) || strings.Contains(md, `\]`) {
		t.Fatalf("backslash brackets trigger LaTeX math: %s", md)
	}
	if !strings.Contains(md, "&#91;Key&#93;") || !strings.Contains(md, "&#91;alpha&#93;") {
		t.Fatalf("missing entity brackets: %s", md)
	}
	if !strings.Contains(md, "&nbsp;&nbsp;padded&nbsp;&nbsp;") {
		t.Fatalf("lost edge spaces: %s", md)
	}
	if !strings.Contains(md, "a &amp; b") {
		t.Fatalf("broken ampersand escaping: %s", md)
	}
}

func TestFormatValueUnit(t *testing.T) {
	if got := FormatValueUnit(float64(2), "100股"); got != "2 100股" {
		t.Fatalf("digit-leading unit merged: %q", got)
	}
	if got := FormatValueUnit(float64(12), "次"); got != "12 次" {
		t.Fatalf("unexpected spacing: %q", got)
	}
	if got := FormatValueUnit(float64(42), ""); got != "42" {
		t.Fatalf("unexpected bare number: %q", got)
	}
}

func TestTabsAndProgressAndAccessibleText(t *testing.T) {
	src := `title = "系统状态"
root = Tabs([overview, detail])
overview = Stack([Metric("内存", 64, "GB"), Progress("任务进度", 75, "good")], {label: "概览"})
detail = Stack([Text("详细日志正常")], {label: "详情"})`
	card, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	if card.Interactive {
		t.Fatal("display card should not be interactive")
	}
	txt := card.AccessibleText()
	for _, want := range []string{"系统状态", "[概览]", "内存: 64 GB", "任务进度: 75%", "[详情]", "详细日志正常"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("accessible text missing %q:\n%s", want, txt)
		}
	}
}

func TestStructuredFormParsingAndValidation(t *testing.T) {
	spec := map[string]any{
		"type": "stack",
		"children": []any{
			map[string]any{
				"type": "choice", "id": "env", "label": "部署环境", "required": true,
				"options": []any{
					map[string]any{"label": "测试环境", "value": "staging"},
					map[string]any{"label": "生产环境", "value": "prod"},
				},
				"value": "staging",
			},
			map[string]any{
				"type": "choice", "id": "tags", "label": "特性开关", "multi": true, "allowCustom": true, "required": true,
				"options": []any{
					map[string]any{"label": "缓存", "value": "cache"},
					map[string]any{"label": "限流", "value": "ratelimit"},
				},
			},
			map[string]any{
				"type": "number", "id": "replicas", "label": "副本数", "value": 2, "min": 1, "max": 10, "step": 1, "unit": "个",
			},
			map[string]any{
				"type": "toggle", "id": "confirm", "label": "确认执行", "required": true, "value": false,
			},
			map[string]any{
				"type": "input", "id": "reason", "label": "变更说明", "multiline": true, "required": true, "maxLength": 20,
			},
			map[string]any{
				"type": "input", "id": "locked", "label": "只读字段", "readOnly": true, "value": "fixed",
			},
			map[string]any{
				"type": "submit", "id": "go", "label": "提交部署",
			},
		},
	}

	card, err := ParseValue("发布配置", spec)
	if err != nil {
		t.Fatal(err)
	}
	if !card.Interactive {
		t.Fatal("form card must be interactive")
	}

	// Invalid submission reports per-field errors.
	_, errs, err := card.ValidateAnswer("req-1", "go", map[string]any{
		"env":      "prod",
		"tags":     []any{},
		"replicas": "99",
		"confirm":  false,
		"reason":   "   ",
	}, nil)
	if err == nil {
		t.Fatal("expected validation errors")
	}
	for _, field := range []string{"tags", "replicas", "confirm", "reason"} {
		if errs[field] == "" {
			t.Errorf("expected error for field %q, got %#v", field, errs)
		}
	}

	// Valid submission returns typed validated object and enforces readOnly field.
	ans, errs, err := card.ValidateAnswer("req-1", "go", map[string]any{
		"env":      "prod",
		"tags":     []any{"cache", "canary"},
		"replicas": "4",
		"confirm":  true,
		"reason":   "修复线上问题",
		"locked":   "tampered",
	}, nil)
	if err != nil || len(errs) > 0 {
		t.Fatalf("unexpected validation failure: errs=%#v err=%v", errs, err)
	}
	m := ans.ToMap()
	vals := m["values"].(map[string]any)
	if m["id"] != "req-1" || m["action"] != "go" || vals["env"] != "prod" || vals["replicas"] != float64(4) || vals["confirm"] != true || vals["reason"] != "修复线上问题" || vals["locked"] != "fixed" {
		t.Fatalf("unexpected validated answer: %#v", m)
	}
	summary := card.AnswerSummary(ans)
	for _, want := range []string{"部署环境: 生产环境", "副本数: 4 个", "确认执行: 是", "变更说明: 修复线上问题"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q: %s", want, summary)
		}
	}
}

func TestDeepUILangInteractiveOptionsAndSubmit(t *testing.T) {
	src := `title = "选择方案"
root = Stack([Choice("mode", "模式", [Opt("快速", "fast"), Opt("精确", "accurate")]), Options("pick", [Opt("立即执行", "now", "使用当前配置"), Opt("稍后")], {allowCustom: true})])`
	card, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	if !card.Interactive {
		t.Fatal("expected interactive card")
	}
	ans, errs, err := card.ValidateAnswer("req-2", "pick", map[string]any{"mode": "accurate"}, []string{"立即执行"})
	if err != nil || len(errs) > 0 {
		t.Fatalf("errs=%#v err=%v", errs, err)
	}
	if len(ans.Selected) != 1 || ans.Selected[0] != "立即执行" || ans.Values["mode"] != "accurate" {
		t.Fatalf("unexpected answer: %#v", ans)
	}
}

func TestOptionalBlankNumberValidation(t *testing.T) {
	spec := map[string]any{
		"type": "stack",
		"children": []any{
			map[string]any{"type": "number", "id": "limit", "label": "可选上限", "min": 1, "max": 100},
			map[string]any{"type": "submit", "id": "ok", "label": "提交"},
		},
	}
	card, err := ParseValue("可选数字", spec)
	if err != nil {
		t.Fatal(err)
	}
	// Blank string or nil must succeed for an optional number without default.
	for _, raw := range []any{"", "   ", nil} {
		ans, errs, err := card.ValidateAnswer("req-opt", "ok", map[string]any{"limit": raw}, nil)
		if err != nil || len(errs) > 0 {
			t.Fatalf("optional blank %#v failed: errs=%#v err=%v", raw, errs, err)
		}
		if ans.Values["limit"] != nil {
			t.Fatalf("expected nil for blank optional number, got %#v", ans.Values["limit"])
		}
	}
	// Invalid non-blank string must still fail.
	if _, errs, err := card.ValidateAnswer("req-opt", "ok", map[string]any{"limit": "abc"}, nil); err == nil || errs["limit"] == "" {
		t.Fatalf("expected invalid non-blank number error, got errs=%#v err=%v", errs, err)
	}
}
