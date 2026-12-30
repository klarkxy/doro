package console

import (
	"bytes"
	"strings"
	"testing"
)

func TestDeepViewTUIFallbackChartAndTableAndForms(t *testing.T) {
	r := NewRenderer(&bytes.Buffer{}, RenderConfig{Color: false})

	// 1. Chart result via explicit {deepui: ...} envelope renders readable bar/data summary (NOT raw JSON).
	chartVal := map[string]any{
		"deepui": map[string]any{
			"title": "本周访问量",
			"view": map[string]any{
				"type":       "chart",
				"kind":       "bar",
				"categories": []any{"周一", "周二", "周三"},
				"series": []any{
					map[string]any{"name": "访问", "values": []any{12.0, 30.0, 18.0}},
				},
				"unit": "次",
			},
		},
	}
	got, _ := r.RenderResult(chartVal, ResultRenderOptions{})
	for _, want := range []string{"[Deep View · 本周访问量]", "图表(bar)", "周一", "12 次", "周二", "30 次", "█", "终端以数据摘要展示"} {
		if !strings.Contains(got, want) {
			t.Fatalf("chart fallback missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"deepui"`) || strings.Contains(got, `categories:`) {
		t.Fatalf("chart fallback leaked raw JSON/object dump:\n%s", got)
	}

	// 2. Multi-series line chart renders aligned table summary.
	multiChart := map[string]any{
		"type":       "chart",
		"kind":       "line",
		"label":      "收支对比",
		"categories": []any{"Q1", "Q2"},
		"series": []any{
			map[string]any{"name": "收入", "values": []any{100.0, 140.0}},
			map[string]any{"name": "支出", "values": []any{70.0, 90.0}},
		},
		"unit": "万",
	}
	multiRes := r.RenderDeepView("财务趋势", multiChart, 0)
	for _, want := range []string{"财务趋势", "收支对比", "分类", "收入", "支出", "100 万", "90 万"} {
		if !strings.Contains(multiRes.Text, want) {
			t.Fatalf("multi-series chart missing %q:\n%s", want, multiRes.Text)
		}
	}

	// 3. Table renders CJK-aligned readable text table.
	tableVal := map[string]any{
		"deepui": map[string]any{
			"title": "模块统计",
			"view": map[string]any{
				"type": "table",
				"columns": []any{
					map[string]any{"key": "mod", "label": "模块"},
					map[string]any{"key": "loc", "label": "行数"},
				},
				"rows": []any{
					[]any{"runtime", 8251},
					[]any{"desktop", 6420},
				},
			},
		},
	}
	tableOut, _ := r.RenderResult(tableVal, ResultRenderOptions{})
	for _, want := range []string{"模块统计", "2 行 × 2 列", "runtime", "8251", "desktop", "6420"} {
		if !strings.Contains(tableOut, want) {
			t.Fatalf("table fallback missing %q:\n%s", want, tableOut)
		}
	}

	// 4. Form / options renders equivalent numbered text choices.
	formPayload := map[string]any{
		"type": "stack",
		"children": []any{
			map[string]any{
				"type":        "choice",
				"id":          "env",
				"label":       "部署环境",
				"required":    true,
				"allowCustom": true,
				"options": []any{
					map[string]any{"label": "测试环境", "value": "staging", "description": "预发布验证"},
					map[string]any{"label": "生产环境", "value": "prod"},
				},
			},
			map[string]any{
				"type":  "number",
				"id":    "replicas",
				"label": "副本数",
				"min":   1.0,
				"max":   10.0,
				"value": 2.0,
				"unit":  "个",
			},
			map[string]any{
				"type":  "submit",
				"id":    "go",
				"label": "确认提交",
			},
		},
	}
	formRes := r.RenderDeepView("发布参数", formPayload, 0)
	if !formRes.HasInteractive {
		t.Fatal("expected HasInteractive=true for form payload")
	}
	for _, want := range []string{"部署环境", "1. 测试环境", "预发布验证", "2. 生产环境", "3. 其他", "副本数", "1 个..10 个", "确认提交"} {
		if !strings.Contains(formRes.Text, want) {
			t.Fatalf("form fallback missing %q:\n%s", want, formRes.Text)
		}
	}
}

func TestDeepViewTUIFallbackUnsupportedVisualExplicitNotice(t *testing.T) {
	r := NewRenderer(&bytes.Buffer{}, RenderConfig{Color: false})

	// Diagrams / maps / flowcharts that cannot be faithfully drawn in terminal
	// MUST explicitly inform the user instead of silent omission or raw JSON dump.
	diagramVal := map[string]any{
		"deepui": map[string]any{
			"title": "服务拓扑",
			"view": map[string]any{
				"type":        "flowchart",
				"label":       "订单调用链",
				"description": "API -> Queue -> Worker",
				"nodes":       []any{"API", "Queue", "Worker"},
				"edges":       []any{"API->Queue", "Queue->Worker"},
			},
		},
	}
	got, _ := r.RenderResult(diagramVal, ResultRenderOptions{})
	for _, want := range []string{"终端不支持的视觉类型: flowchart", "订单调用链", "终端无法忠实渲染该富视觉视图", "3 个节点", "2 条连线", "API -> Queue -> Worker"} {
		if !strings.Contains(got, want) {
			t.Fatalf("unsupported visual notice missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"flowchart"`) || strings.Contains(got, `edges:`) {
		t.Fatalf("unsupported visual leaked raw JSON/object dump:\n%s", got)
	}

	res := r.RenderDeepView("地理热力图", map[string]any{"type": "map", "points": []any{1, 2}}, 0)
	if len(res.UnsupportedTypes) != 1 || res.UnsupportedTypes[0] != "map" {
		t.Fatalf("expected unsupported=[map], got %v", res.UnsupportedTypes)
	}
}

func TestDeepViewExtractIgnoresPlainObjects(t *testing.T) {
	r := NewRenderer(&bytes.Buffer{}, RenderConfig{Color: false})

	// Plain object that coincidentally looks like a chart MUST NOT be hijacked.
	plain := map[string]any{"type": "chart", "categories": []any{"A"}, "series": []any{1}}
	if _, _, ok := ExtractDeepView(plain); ok {
		t.Fatal("ExtractDeepView matched unmarked plain object")
	}
	out, _ := r.RenderResult(plain, ResultRenderOptions{})
	if strings.Contains(out, "[Deep View") {
		t.Fatalf("plain object unexpectedly rendered as Deep View:\n%s", out)
	}

	// RenderViewEvent formats read-only historical view status cleanly.
	evOut := r.RenderViewEvent(&ViewEvent{
		Title:   "历史表单",
		Kind:    "form",
		Status:  "readonly",
		Summary: "部署环境: 测试环境",
	}, 0)
	if !strings.Contains(evOut, "历史表单") || !strings.Contains(evOut, "历史只读") || !strings.Contains(evOut, "测试环境") {
		t.Fatalf("unexpected RenderViewEvent output:\n%s", evOut)
	}
}
