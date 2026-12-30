package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestOnlyThePressSendsAReport: a failure report leaves the house because somebody read it and
// pressed Send, and for no other reason. Every name on the way out is listed with each function that
// may say it, from the presses (the dashboard's Send, `briard report send`, Briard Setup's Send) to
// the POST, so a timer, a loop or an alert that grew a call to any of them fails here.
func TestOnlyThePressSendsAReport(t *testing.T) {
	want := map[string][]string{
		"FailureReportPath": {"agent/cloud/report.go SendReport", "shared/api/api.go"},
		"SendReport": {"agent/cloud/report.go SendReport", "agent/cmd/briard-setup/window_windows.go send",
			"agent/host/failure.go SendFailure"},
		"SendFailure": {"agent/cli/report.go runReport", "agent/host/failure.go SendFailure",
			"agent/host/failure.go applyReportSend"},
		"applyReportSend": {"agent/host/failure.go applyReportSend", "agent/host/host.go dispatch"},
		"DirectiveReportSend": {"agent/host/acts.go", "agent/host/adminport.go guestMayAsk", "agent/host/host.go",
			"agent/host/host.go dispatch", "dashboard/report.go sendReport", "shared/api/api.go"},
		"sendReport": {"dashboard/report.go report", "dashboard/report.go sendReport"},
	}
	root := moduleRoot(t)
	got := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, decl := range f.Decls {
			where := filepath.ToSlash(rel)
			if fn, ok := decl.(*ast.FuncDecl); ok {
				where += " " + fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && want[id.Name] != nil && !slices.Contains(got[id.Name], where) {
					got[id.Name] = append(got[id.Name], where)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, places := range want {
		for _, p := range got[name] {
			if !slices.Contains(places, p) {
				t.Errorf("%s says %s: only a person's press may send a report", p, name)
			}
		}
		for _, p := range places {
			if !slices.Contains(got[name], p) {
				t.Errorf("%s no longer says %s: take it off this list", p, name)
			}
		}
	}
}
