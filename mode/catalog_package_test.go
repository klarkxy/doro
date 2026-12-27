package mode_test

import (
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogPackageHelpFollowsTopLevelRequireOnly(t *testing.T) {
	for _, first := range []string{`require("book/extra")`, `require("parent")`} {
		t.Run(first, func(t *testing.T) {
			reg := mode.NewStaticRegistry(nil)
			if err := reg.RegisterPackage("book", map[string]string{
				"index.js": `exports.publicRoot = "book"`,
				"extra.js": `exports.otherEntry = "subpath"`,
			}); err != nil {
				t.Fatal(err)
			}
			if err := reg.RegisterPackage("parent", map[string]string{
				"index.js":                   `module.exports = require("book")`,
				"node_modules/book/index.js": `exports.otherEntry = "dependency"`,
			}); err != nil {
				t.Fatal(err)
			}
			s := catalogSession(t, reg)
			if got := catalogEval(t, s, first+`.otherEntry !== undefined`); got != true {
				t.Fatal("fixture did not load another entry")
			}
			if got := catalogEval(t, s, `
				help("book").includes("not yet loaded") && !help("book").includes("otherEntry") &&
				!help().includes("book (package) [loaded]")
			`); got != true {
				t.Error("advertised another entry as the top-level package")
			}
			if got := catalogEval(t, s, `
				require("book").publicRoot==="book" && help("book").includes("publicRoot") &&
				!help("book").includes("otherEntry") && help().includes("book (package) [loaded]")
			`); got != true {
				t.Error("top-level help still describes another entry")
			}
		})
	}
}
