package fsbackend

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestHelpSubpathsAndHelperArgTypeSignatures(t *testing.T) {
	wsDir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{
		FSAccess: capstate.FSReadWrite,
		Guard:    guard,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := mode.NewStaticRegistry(nil)
	if err := RegisterNodeFSModules(reg, b); err != nil {
		t.Fatal(err)
	}
	if err := RegisterDoroHelperModules(reg, b); err != nil {
		t.Fatal(err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const { edit } = require("doro/edit");
			const { grep } = require("doro/grep");
			let editArgErr = "", grepArgErr = "";
			try { await edit("only-path"); } catch (e) { editArgErr = String(e.message || e); }
			try { await grep(123); } catch (e) { grepArgErr = String(e.message || e); }
			({
				helpEdit: help("doro/edit"),
				helpGrep: help("doro/grep"),
				helpNodeFS: help("node:fs"),
				helpNodeFSP: help("node:fs/promises"),
				editArgErr,
				grepArgErr,
			})
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Submit failed: err=%v res=%+v", err, res)
	}
	m := res.Value.(map[string]any)
	checks := map[string][]string{
		"helpEdit":    {`module "doro/edit"`, "await edit(path, { target, replacement", "ERR_DORO_EDIT_NO_MATCH"},
		"helpGrep":    {`module "doro/grep"`, "await grep(pattern, { path?, glob?"},
		"helpNodeFS":  {`module "node:fs"`, "fs.promises.{readFile", "readFileSync"},
		"helpNodeFSP": {`module "node:fs/promises"`, "await fsp.readFile(path"},
		"editArgErr":  {"ERR_INVALID_ARG_TYPE", "await edit(path, { target, replacement"},
		"grepArgErr":  {"ERR_INVALID_ARG_TYPE", "await grep(pattern, { path?, glob?"},
	}
	for k, wants := range checks {
		got, _ := m[k].(string)
		for _, w := range wants {
			if !strings.Contains(got, w) {
				t.Errorf("%s missing %q:\n%s", k, w, got)
			}
		}
	}
}
