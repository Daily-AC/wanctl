package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// dpLayerTable assigns every production Go package in this module to its exact
// DP (Design Parameter) architectural layer.
//
// Invariant (Axiomatic Design — strictly lower-triangular + all-layer diagonal):
//   - Cross-layer matrix M[from][to] == 0 for every to > from (no upward deps).
//   - Same-layer diagonal M[k][k] == 0 for every layer k in 0..5 (no lateral
//     coupling between sibling DP modules in the same functional layer).
//   - Every non-test Go package in the repo must be mapped explicitly.
const numArchLayers = 6

var archLayerNames = [numArchLayers]string{
	"L0-Primitives",
	"L1-InfraAndCarriers",
	"L2-CapabilitiesAndClient",
	"L3-DaemonsAndAdapters",
	"L4-Portal",
	"L5-Entrypoints",
}

var archPackageLayers = map[string]int{
	// L0: Pure primitives, wire schemas, constants, and stateless codecs (0 internal deps)
	"internal/adb":            0,
	"internal/admission":      0,
	"internal/androiddns":     0,
	"internal/apppaths":       0,
	"internal/catalog":        0,
	"internal/clientip":       0,
	"internal/delegation":     0,
	"internal/filecodec":      0,
	"internal/httpstream":     0,
	"internal/limits":         0,
	"internal/localuser":      0,
	"internal/mcpauth":        0,
	"internal/metrics":        0,
	"internal/protocol":       0,
	"internal/relay/httpkit":  0,
	"internal/relay/pgutil":   0,
	"internal/relay/slabpool": 0,
	"internal/relayhttp":      0,
	"internal/release":        0,
	"internal/script":         0,
	"internal/serverlog":      0,
	"internal/sessionauth":    0,
	"internal/termsafe":       0,
	"internal/versionmeta":    0,
	"internal/adb/adbtest":    0,
	"internal/opencu/ocutest": 0,

	// L1: Independent infrastructure, carriers, and device primitives (depend ONLY on L0; diagonal)
	"internal/config":         1,
	"internal/elevate":        1,
	"internal/eventlog":       1,
	"internal/httpconn":       1,
	"internal/opencu":         1,
	"internal/policy":         1,
	"internal/relay/contact":  1,
	"internal/relay/dist":     1,
	"internal/relay/docstore": 1,
	"internal/relay/migrate":  1,
	"internal/relay/upstream": 1,
	"internal/relayprobe":     1,
	"internal/server":         1,
	"internal/transport":      1,
	"internal/wsconn":         1,

	// L2: Capabilities, control services, and core controller client (depend ONLY on L0..L1; diagonal)
	"internal/androidverb": 2,
	"internal/client":      2,
	"internal/console":     2,
	"internal/desktop":     2,
	"internal/notify":      2,
	"internal/pluginhost":  2,

	// L3: Runtime daemons and channel adapters (depend ONLY on L0..L2; diagonal)
	"internal/agent":    3,
	"internal/clientd":  3,
	"internal/mcp":      3,
	"internal/relay":    3,
	"internal/webfetch": 3,

	// L4: Portal orchestration layer (depends ONLY on L0..L3)
	"internal/portal": 4,

	// L5: Binary entrypoints and composition roots (depend ONLY on L0..L4; diagonal)
	".":                    5,
	"cmd/release-manifest": 5,
	"tools/phonestack":     5,
	"tools/portalpreview":  5,
	"tools/webfetch-demo":  5,

	// Standalone module, still covered by the repository-wide import gate.
	"plugins/remote-desktop":         5,
	"plugins/remote-desktop/capture": 2,
	"plugins/remote-desktop/input":   2,
}

type archEdge struct {
	From string
	To   string
	File string
}

func scanProductionGraph(root string) ([]string, []archEdge, error) {
	fset := token.NewFileSet()
	pkgSet := map[string]struct{}{}
	edgeSet := map[string]archEdge{}

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "android" || name == "site" || name == "docs" || name == "artifacts" || name == "tmp" || name == "web-articles") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		relDir, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		pkg := filepath.ToSlash(relDir)
		if pkg == "" {
			pkg = "."
		}
		pkgSet[pkg] = struct{}{}

		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		relFile, _ := filepath.Rel(root, path)
		for _, spec := range f.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			if imp != "wanctl" && !strings.HasPrefix(imp, "wanctl/") {
				continue
			}
			target := strings.TrimPrefix(imp, "wanctl/")
			if imp == "wanctl" {
				target = "."
			}
			key := pkg + "->" + target
			if _, exists := edgeSet[key]; !exists {
				edgeSet[key] = archEdge{From: pkg, To: target, File: filepath.ToSlash(relFile)}
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	pkgs := make([]string, 0, len(pkgSet))
	for p := range pkgSet {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)

	edges := make([]archEdge, 0, len(edgeSet))
	for _, e := range edgeSet {
		edges = append(edges, e)
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	return pkgs, edges, nil
}

func inspectArchGraph(pkgs []string, edges []archEdge, layerMap map[string]int) ([numArchLayers][numArchLayers]int, []string) {
	var matrix [numArchLayers][numArchLayers]int
	var violations []string

	for _, p := range pkgs {
		if _, ok := layerMap[p]; !ok {
			violations = append(violations, fmt.Sprintf(
				"unmapped package %q: assign it to an L0..L5 layer in archPackageLayers (architecture_test.go)", p,
			))
		}
	}

	adj := map[string][]string{}
	for _, e := range edges {
		a, okA := layerMap[e.From]
		b, okB := layerMap[e.To]
		if !okA || !okB {
			continue
		}
		matrix[a][b]++
		adj[e.From] = append(adj[e.From], e.To)
		switch {
		case b > a:
			violations = append(violations, fmt.Sprintf(
				"upward dependency %s (%s) -> %s (%s) in %s: extract shared wire/primitive to L0 or invert via interface injected from a higher layer",
				e.From, archLayerNames[a], e.To, archLayerNames[b], e.File,
			))
		case b == a:
			violations = append(violations, fmt.Sprintf(
				"same-layer lateral coupling %s (%s) -> %s (%s) in %s: sibling DP modules in the same layer must stay diagonal (move shared primitives to a lower layer or compose from a higher layer)",
				e.From, archLayerNames[a], e.To, archLayerNames[b], e.File,
			))
		}
	}

	// Cycle detection (independent of layer numbering).
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := map[string]int{}
	var stack []string
	var visit func(string)
	visit = func(n string) {
		state[n] = visiting
		stack = append(stack, n)
		for _, nxt := range adj[n] {
			switch state[nxt] {
			case visiting:
				idx := slices.Index(stack, nxt)
				cycle := append(append([]string(nil), stack[idx:]...), nxt)
				violations = append(violations, fmt.Sprintf("dependency cycle: %s", strings.Join(cycle, " -> ")))
			case unvisited:
				visit(nxt)
			}
		}
		stack = stack[:len(stack)-1]
		state[n] = done
	}
	for _, p := range pkgs {
		if state[p] == unvisited {
			visit(p)
		}
	}

	return matrix, violations
}

func TestArchitectureMatrix(t *testing.T) {
	pkgs, edges, err := scanProductionGraph(".")
	if err != nil {
		t.Fatalf("scanProductionGraph: %v", err)
	}
	// Ensure no stale entries linger in archPackageLayers.
	present := map[string]bool{}
	for _, p := range pkgs {
		present[p] = true
	}
	for mapped := range archPackageLayers {
		if !present[mapped] {
			t.Errorf("stale entry %q in archPackageLayers: package no longer has production Go files", mapped)
		}
	}

	matrix, violations := inspectArchGraph(pkgs, edges, archPackageLayers)
	for _, v := range violations {
		t.Error(v)
	}
	for a := 0; a < numArchLayers; a++ {
		for b := a; b < numArchLayers; b++ {
			if matrix[a][b] != 0 {
				t.Errorf("matrix[%d][%d] (%s -> %s) = %d, want 0 (strictly lower-triangular + diagonal)", a, b, archLayerNames[a], archLayerNames[b], matrix[a][b])
			}
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "packages=%d edges=%d\n", len(pkgs), len(edges))
	for a := 0; a < numArchLayers; a++ {
		fmt.Fprintf(&b, "  %-24s %v\n", archLayerNames[a], matrix[a])
	}
	t.Log("\n" + b.String())
}

func TestArchitectureGateDetectsViolations(t *testing.T) {
	cases := []struct {
		name  string
		pkgs  []string
		edges []archEdge
		want  string
	}{
		{
			name:  "upward dependency",
			pkgs:  []string{"internal/protocol", "internal/client"},
			edges: []archEdge{{From: "internal/protocol", To: "internal/client", File: "bad.go"}},
			want:  "upward dependency",
		},
		{
			name:  "same-layer lateral coupling",
			pkgs:  []string{"internal/httpconn", "internal/config"},
			edges: []archEdge{{From: "internal/httpconn", To: "internal/config", File: "bad.go"}},
			want:  "same-layer lateral coupling",
		},
		{
			name:  "dependency cycle",
			pkgs:  []string{"internal/client", "internal/desktop"},
			edges: []archEdge{{From: "internal/client", To: "internal/desktop", File: "a.go"}, {From: "internal/desktop", To: "internal/client", File: "b.go"}},
			want:  "dependency cycle",
		},
		{
			name: "unmapped package",
			pkgs: []string{"internal/forgotten"},
			want: "unmapped package",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, violations := inspectArchGraph(tc.pkgs, tc.edges, archPackageLayers)
			found := false
			for _, v := range violations {
				if strings.Contains(v, tc.want) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected violation containing %q, got %v", tc.want, violations)
			}
		})
	}
}
