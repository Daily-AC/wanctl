package portal

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// TestMutationPaths_CSRFAndMethodEnforcement table-drives EVERY route listed
// in mutationPaths through Server.Handler(), verifying:
//   - Missing or same-length mismatched X-CSRF-Token -> 403 (before reaching relay)
//   - Cross-origin Origin header (or missing Origin+Referer) -> 403 (before reaching relay)
//   - Disallowed HTTP methods (PUT, DELETE, PATCH) -> 405 with Allow header
//   - POST-only routes reject GET with 405; read-write routes allow GET through middleware
func TestMutationPaths_CSRFAndMethodEnforcement(t *testing.T) {
	if len(mutationPaths) == 0 {
		t.Fatal("mutationPaths is empty")
	}

	var relayHits atomic.Int64
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(relaySrv.Close)

	s := New(Config{
		RelayAdminURL: relaySrv.URL,
		AdminSecret:   contractAdminSecret,
		UserHeader:    "X-User",
		PublicOrigin:  "https://portal.example",
	})
	h := s.Handler()

	paths := make([]string, 0, len(mutationPaths))
	for p, ok := range mutationPaths {
		if ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)

	validToken := newCSRFToken()
	// Flip a single character while preserving exact token length (strong
	// check against weak length-only or prefix checks).
	mismatchedToken := flipLastChar(validToken)

	for _, path := range paths {
		path := path
		t.Run(path, func(t *testing.T) {
			beforeHits := relayHits.Load()

			// 1. Missing X-CSRF-Token header -> 403.
			rec := serveMutationReq(h, http.MethodPost, path, "https://portal.example", validToken, "")
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s missing X-CSRF-Token = %d, want 403", path, rec.Code)
			}

			// 2. Mismatched X-CSRF-Token (same length, 1 byte different) -> 403.
			rec = serveMutationReq(h, http.MethodPost, path, "https://portal.example", validToken, mismatchedToken)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s mismatched X-CSRF-Token = %d, want 403", path, rec.Code)
			}

			// 3. Missing CSRF cookie with valid-shaped header -> 403.
			rec = serveMutationReq(h, http.MethodPost, path, "https://portal.example", "", validToken)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s missing CSRF cookie = %d, want 403", path, rec.Code)
			}

			// 4. Cross-origin Origin header with matching double-submit CSRF -> 403.
			rec = serveMutationReq(h, http.MethodPost, path, "https://evil.example", validToken, validToken)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s cross-origin Origin = %d, want 403", path, rec.Code)
			}

			// 5. Missing both Origin and Referer with matching double-submit CSRF -> 403.
			rec = serveMutationReq(h, http.MethodPost, path, "", validToken, validToken)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s missing Origin/Referer = %d, want 403", path, rec.Code)
			}

			// 6. Disallowed HTTP methods (PUT, DELETE, PATCH) -> 405 with exact Allow header.
			wantAllow := "POST"
			if readWritePaths[path] {
				wantAllow = "GET, POST"
			}
			for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch} {
				rec = serveMutationReq(h, method, path, "https://portal.example", validToken, validToken)
				if rec.Code != http.StatusMethodNotAllowed {
					t.Errorf("%s %s = %d, want 405", method, path, rec.Code)
				}
				if gotAllow := rec.Header().Get("Allow"); gotAllow != wantAllow {
					t.Errorf("%s %s Allow = %q, want %q", method, path, gotAllow, wantAllow)
				}
			}

			// 7. GET on POST-only mutation path -> 405 (must never reach relay).
			if !readWritePaths[path] {
				rec = serveMutationReq(h, http.MethodGet, path, "https://portal.example", validToken, validToken)
				if rec.Code != http.StatusMethodNotAllowed {
					t.Errorf("GET %s (POST-only) = %d, want 405", path, rec.Code)
				}
				if gotAllow := rec.Header().Get("Allow"); gotAllow != "POST" {
					t.Errorf("GET %s Allow = %q, want POST", path, gotAllow)
				}
			}

			if after := relayHits.Load(); after != beforeHits {
				t.Errorf("rejected requests on %s reached relay (%d calls)", path, after-beforeHits)
			}

			// For readWritePaths, GET must pass the method middleware (not 405).
			if readWritePaths[path] {
				req := httptest.NewRequest(http.MethodGet, "https://portal.example"+path, nil)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code == http.StatusMethodNotAllowed {
					t.Errorf("GET %s (readWritePath) unexpectedly returned 405", path)
				}
			}
		})
	}
}

func serveMutationReq(h http.Handler, method, path, origin, cookieTok, headerTok string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://portal.example"+path, strings.NewReader(`{}`))
	req.Header.Set("X-User", "alice@example.com")
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if cookieTok != "" {
		req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: cookieTok})
	}
	if headerTok != "" {
		req.Header.Set(csrfHeaderName, headerTok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func flipLastChar(tok string) string {
	b := []byte(tok)
	last := len(b) - 1
	if b[last] == 'A' {
		b[last] = 'B'
	} else {
		b[last] = 'A'
	}
	return string(b)
}

type registeredRoute struct {
	path        string
	handlerName string // method name on *Server if s.handleX, else ""
	expr        ast.Expr
}

// TestMutationPaths_StructuralCoverageOfHandler parses the portal production
// source files and verifies:
//  1. Every route in mutationPaths and readWritePaths is registered in Handler().
//  2. Every route in readWritePaths is also in mutationPaths.
//  3. Every handler registered in Handler() whose AST accepts POST or reads
//     r.Body is present in mutationPaths (or the explicit documented allowlist).
//  4. Every registered route NOT in mutationPaths refuses POST with 405 at runtime.
func TestMutationPaths_StructuralCoverageOfHandler(t *testing.T) {
	// Explicit allowlist of POST-capable routes intentionally excluded from
	// mutationPaths (e.g. unauthenticated browser/OAuth callbacks if ever added).
	// Currently empty because /auth/login and /auth/callback are GET-only.
	explicitNonCSRFPostAllowlist := map[string]bool{}

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir internal/portal: %v", err)
	}
	serverMethods := map[string]*ast.FuncDecl{}
	var handlerDecl *ast.FuncDecl

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 {
				continue
			}
			if !isServerReceiver(fn.Recv.List[0].Type) {
				continue
			}
			serverMethods[fn.Name.Name] = fn
			if fn.Name.Name == "Handler" {
				handlerDecl = fn
			}
		}
	}
	if handlerDecl == nil {
		t.Fatal("could not locate func (s *Server) Handler() in internal/portal")
	}

	routes := extractRegisteredRoutes(t, handlerDecl)
	if len(routes) == 0 {
		t.Fatal("no mux.HandleFunc routes found in Handler()")
	}
	registered := map[string]registeredRoute{}
	for _, rt := range routes {
		registered[rt.path] = rt
	}

	// 1. Every entry in mutationPaths and readWritePaths must exist in Handler().
	for p, ok := range mutationPaths {
		if ok {
			if _, exists := registered[p]; !exists {
				t.Errorf("mutationPaths contains unregistered route %q", p)
			}
		}
	}
	for p, ok := range readWritePaths {
		if ok {
			if _, exists := registered[p]; !exists {
				t.Errorf("readWritePaths contains unregistered route %q", p)
			}
			if !mutationPaths[p] {
				t.Errorf("readWritePaths route %q is missing from mutationPaths", p)
			}
		}
	}

	// 2. AST structural audit: any handler that reads r.Body or handles POST
	//    must be listed in mutationPaths (or explicitNonCSRFPostAllowlist).
	for _, rt := range routes {
		mutates := handlerAcceptsPostOrBody(rt, serverMethods)
		if mutates && !mutationPaths[rt.path] && !explicitNonCSRFPostAllowlist[rt.path] {
			t.Errorf("mutating/POST route %q (%s) registered in Handler() is NOT in mutationPaths", rt.path, rt.handlerName)
		}
	}

	// 3. Runtime fail-closed verification: every registered route NOT in
	//    mutationPaths must reject POST with 405 even with valid Origin + CSRF.
	s := New(Config{PublicOrigin: "https://portal.example"})
	h := s.Handler()
	tok := newCSRFToken()
	for _, rt := range routes {
		if mutationPaths[rt.path] || explicitNonCSRFPostAllowlist[rt.path] {
			continue
		}
		probePath := rt.path
		if strings.HasSuffix(probePath, "/") && probePath != "/" {
			probePath += "probe"
		}
		rec := serveMutationReq(h, http.MethodPost, probePath, "https://portal.example", tok, tok)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("non-mutation route POST %s = %d, want 405 Method Not Allowed", probePath, rec.Code)
		}
	}
}

func isServerReceiver(expr ast.Expr) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == "Server"
}

func extractRegisteredRoutes(t *testing.T, handlerDecl *ast.FuncDecl) []registeredRoute {
	t.Helper()
	var routes []registeredRoute
	ast.Inspect(handlerDecl.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		path, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Fatalf("unquote route %s: %v", lit.Value, err)
		}
		rt := registeredRoute{path: path, expr: call.Args[1]}
		switch h := call.Args[1].(type) {
		case *ast.SelectorExpr:
			rt.handlerName = h.Sel.Name
		case *ast.CallExpr:
			if hs, ok := h.Fun.(*ast.SelectorExpr); ok {
				rt.handlerName = hs.Sel.Name
			}
		}
		routes = append(routes, rt)
		return true
	})
	return routes
}

func handlerAcceptsPostOrBody(rt registeredRoute, methods map[string]*ast.FuncDecl) bool {
	if rt.handlerName == "friendAction" {
		return true
	}
	fn := methods[rt.handlerName]
	if fn == nil || fn.Body == nil {
		return false
	}
	return blockAcceptsPostOrBody(fn.Body, methods, 0, map[string]bool{rt.handlerName: true})
}

func blockAcceptsPostOrBody(body *ast.BlockStmt, methods map[string]*ast.FuncDecl, depth int, visited map[string]bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.SelectorExpr:
			// Reading r.Body directly indicates a request-body mutation handler.
			if id, ok := node.X.(*ast.Ident); ok && (id.Name == "r" || id.Name == "req") && node.Sel.Name == "Body" {
				found = true
				return false
			}
		case *ast.BinaryExpr:
			if isMethodPostComparison(node) {
				found = true
				return false
			}
		case *ast.CaseClause:
			for _, expr := range node.List {
				if isPostExpr(expr) {
					found = true
					return false
				}
			}
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "proxyPost", "docsForwardAdmin":
				found = true
				return false
			}
			// Follow direct local *Server helper methods (e.g. handleApprovalPhoneWrite, confirmEmail).
			if depth < 2 {
				if recv, ok := sel.X.(*ast.Ident); ok && recv.Name == "s" {
					if target := methods[sel.Sel.Name]; target != nil && target.Body != nil && !visited[sel.Sel.Name] {
						visited[sel.Sel.Name] = true
						if blockAcceptsPostOrBody(target.Body, methods, depth+1, visited) {
							found = true
							return false
						}
					}
				}
			}
		}
		return true
	})
	return found
}

func isMethodPostComparison(b *ast.BinaryExpr) bool {
	if b.Op != token.EQL && b.Op != token.NEQ {
		return false
	}
	return (isReqMethodExpr(b.X) && isPostExpr(b.Y)) || (isReqMethodExpr(b.Y) && isPostExpr(b.X))
}

func isReqMethodExpr(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Method" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && (id.Name == "r" || id.Name == "req")
}

func isPostExpr(e ast.Expr) bool {
	switch v := e.(type) {
	case *ast.BasicLit:
		return v.Kind == token.STRING && v.Value == `"POST"`
	case *ast.SelectorExpr:
		id, ok := v.X.(*ast.Ident)
		return ok && id.Name == "http" && v.Sel.Name == "MethodPost"
	}
	return false
}
