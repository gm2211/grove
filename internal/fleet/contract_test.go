package fleet

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The shutdown script counts `.Allocations` in what `nomad node status -self -json` prints, which
// is the node and has no such key (#325): the count is always zero and the script never waits.
// Nothing may rely on it waiting; the control plane waits before deleting a VM instead. If this
// fails because the script now reads something Nomad does print, it may start to wait: check
// Orchard's sync loop can bear that (see pollAllocsScript) before updating this test.
func TestContract_ShutdownScriptReadsNoFieldNomadOmits(t *testing.T) {
	m := regexp.MustCompile(`\(\.(\w+) // \[\]\)`).FindAllStringSubmatch(pollAllocsScript, -1)
	if len(m) != 1 || m[0][1] != "Allocations" {
		t.Fatalf("pollAllocsScript's jq filter reads %q, want just .Allocations", m)
	}

	b, err := os.ReadFile("../nomad/testdata/contract/node-read.json")
	if err != nil {
		t.Fatal(err)
	}
	var node map[string]any
	if err := json.Unmarshal(b, &node); err != nil {
		t.Fatal(err)
	}
	if _, ok := node[m[0][1]]; ok {
		t.Fatalf("node status output has %s: the shutdown script would wait", m[0][1])
	}
	// The grep fallback, for images without jq, must find nothing either.
	if strings.Contains(string(b), `"ClientStatus"`) {
		t.Fatal("node status output has ClientStatus: the script's grep fallback would count it")
	}

	if doc := pollAllocsDoc(t); !strings.Contains(doc, "It never counts a job") {
		t.Fatalf("pollAllocsScript must be documented as waiting for nothing; its comment is:\n%s", doc)
	}
}

// pollAllocsDoc is the doc comment of pollAllocsScript.
func pollAllocsDoc(t *testing.T) string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "scripts.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, s := range g.Specs {
			if v, ok := s.(*ast.ValueSpec); ok && v.Names[0].Name == "pollAllocsScript" {
				return g.Doc.Text()
			}
		}
	}
	t.Fatal("scripts.go declares no pollAllocsScript")
	return ""
}
