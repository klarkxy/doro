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
	for _, src := range []string{`{"view":{"type":"metric","label":"a","value":42},"view":{"type":"metric","label":"b"}}`, `{"view":{"type":"metric","label":"A","value":2,"Value":99}}`, `root=Metric("X",12,{Value:99})`} {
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
		`{"view":{"type":"text","text":"summary","rows":[[42]]}}`,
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
