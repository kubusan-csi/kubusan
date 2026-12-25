// SPDX-License-Identifier: Apache-2.0

// Issue #557 (OLM-07): the operand generators classify the same render
// twice — the Python side (hack/generate_operands.py) reports which
// operand kinds the reconciler gates on API presence, and the Go side
// (internal/operator/operands/reconciler.go) actually gates them.  The
// Python list was a report table with no check against Go's discovery
// behaviour: grow either side alone and the generator's summary — the
// only documentation of the gate set at generate time — drifts silently.
//
// This test is the checked inventory enforcing parity.  The reconciler
// package must not be edited from here (it runs its own release wave),
// so the inventory reads its source facts: the gatedResources map keys
// and the sccKind constant via go/ast, the Python GATED_KINDS literal
// via regex.  SecurityContextConstraints is the one Python-listed kind
// absent from gatedResources on purpose — the generic apply loop skips
// it and ensureNodeSCC's grant step creates it behind the same kind of
// API-presence check ("no SecurityContextConstraints API (not
// OpenShift?); skipping SCC grants") — so it joins the Go set through
// its sccKind constant, which keeps that coupling named rather than
// coincidental.

package csvpolicy_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	operandsDir    = "../../../internal/operator/operands"
	operandsPyPath = "../../../hack/generate_operands.py"
	sccKindConst   = "sccKind"
	gatedResources = "gatedResources"
	gatedKindsVar  = "GATED_KINDS"
)

// goFiles parses every non-test Go file of dir.  The inventory reads
// the reconciler package as DATA (go/ast), not as an import - operands
// runs its own release wave and this check must not couple builds.
// (parser.ParseDir is deprecated; a plain file walk is exactly what
// this inventory needs: same-package, build-tag-free source facts.)
func goFiles(t *testing.T, dir string) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	var files []*ast.File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") ||
			strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), dir+"/"+e.Name(), nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", e.Name(), err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatalf("no Go files under %s", dir)
	}
	return files
}

// valueSpecs visits every package-level var/const ValueSpec of dir.
func valueSpecs(t *testing.T, dir string, fn func(*ast.ValueSpec)) {
	t.Helper()
	for _, file := range goFiles(t, dir) {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					fn(vs)
				}
			}
		}
	}
}

// stringIdents maps package-level `name = "literal"` identifiers (const
// and var) to their values, so map keys written as identifiers resolve.
func stringIdents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	valueSpecs(t, dir, func(vs *ast.ValueSpec) {
		if len(vs.Values) != 1 || len(vs.Names) != 1 {
			return
		}
		if lit, ok := vs.Values[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if v, err := strconv.Unquote(lit.Value); err == nil {
				out[vs.Names[0].Name] = v
			}
		}
	})
	return out
}

// mapLiteralKeys returns the keys of the package-level composite-literal
// map named `name`, resolved through idents.
func mapLiteralKeys(t *testing.T, dir, name string) []string {
	t.Helper()
	idents := stringIdents(t, dir)
	var keys []string
	found := false
	valueSpecs(t, dir, func(vs *ast.ValueSpec) {
		if len(vs.Names) != 1 || vs.Names[0].Name != name || len(vs.Values) != 1 {
			return
		}
		lit, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			t.Fatalf("%s is not a composite literal", name)
		}
		found = true
		for _, el := range lit.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				t.Fatalf("%s entry not a key/value pair", name)
			}
			switch k := kv.Key.(type) {
			case *ast.Ident:
				v, ok := idents[k.Name]
				if !ok {
					t.Fatalf("%s key %s is not a string-literal package "+
						"identifier; the inventory cannot resolve it — update "+
						"this test with the key", name, k.Name)
				}
				keys = append(keys, v)
			case *ast.BasicLit:
				v, err := strconv.Unquote(k.Value)
				if err != nil {
					t.Fatalf("unquoting key: %v", err)
				}
				keys = append(keys, v)
			default:
				t.Fatalf("%s key is %T, want identifier or string", name, kv.Key)
			}
		}
	})
	if !found {
		t.Fatalf("%s not found under %s — the reconciler's gate set moved; "+
			"update this inventory (issue #557)", name, dir)
	}
	return keys
}

func pythonGatedKinds(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // fixed repo path
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	re := regexp.MustCompile(`(?s)` + gatedKindsVar + `\s*=\s*\{(.*?)\}`)
	m := re.FindSubmatch(data)
	if m == nil {
		t.Fatalf("%s not found in %s — the generator's gate list moved; "+
			"update this inventory (issue #557)", gatedKindsVar, path)
	}
	// Strip comments line-by-line first (the list carries per-kind
	// rationale across lines), then split on commas.
	var cleaned strings.Builder
	for _, line := range strings.Split(string(m[1]), "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		cleaned.WriteString(line)
	}
	var kinds []string
	for _, part := range strings.Split(cleaned.String(), ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			kinds = append(kinds, strings.Trim(part, `"'`))
		}
	}
	return kinds
}

// TestGatedKindsInventory pins: the Python generator's GATED_KINDS
// report table equals the reconciler's gatedResources kinds plus the
// SCC kind handled by ensureNodeSCC's grant step.
func TestGatedKindsInventory(t *testing.T) {
	idents := stringIdents(t, operandsDir)
	scc, ok := idents[sccKindConst]
	if !ok {
		t.Fatalf("%s not found under %s — the SCC operand's kind constant "+
			"renamed; update this inventory (issue #557)", sccKindConst, operandsDir)
	}
	goSet := append(mapLiteralKeys(t, operandsDir, gatedResources), scc)
	pySet := pythonGatedKinds(t, operandsPyPath)

	normalize := func(set []string) []string {
		out := append([]string(nil), set...)
		sort.Strings(out)
		seen := map[string]bool{}
		deduped := out[:0]
		for _, s := range out {
			if !seen[s] {
				seen[s] = true
				deduped = append(deduped, s)
			}
		}
		return deduped
	}
	goSet, pySet = normalize(goSet), normalize(pySet)

	if strings.Join(goSet, ",") != strings.Join(pySet, ",") {
		t.Errorf("gate sets drifted (issue #557): reconciler gates %v, but %s in %s reports %v. "+
			"When a kind starts or stops being API-gated, fix BOTH sides: the reconciler's "+
			"gatedResources (or the ensureNodeSCC grant gate for %s) and the generator's list.",
			goSet, gatedKindsVar, operandsPyPath, pySet, sccKindConst)
	}
}
