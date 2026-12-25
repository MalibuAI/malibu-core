package router

import (
	"go/ast"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Regression guard for buyer-facing error copy: messages written by the
// router never name internal routing concepts (containsInternalRoutingTerm).
// The targeted scan follows the error writers; the sweep catches messages
// that reach the buyer through return values or variables.

// Files whose errors are addressed to sellers or operators, where those words
// are the subject of the error.
var internalTermExemptFileRE = regexp.MustCompile(`^(seller_|admin)`)

// Buyer-facing messages where a matched word is part of the public contract,
// not a routing detail: an enum value or endpoint the buyer names, the
// caller's own seller role, or the published privacy-directory model.
var internalTermExemptMessages = map[string]bool{
	"Seller keys (ml_seller_) can only use /v1/seller/* routes; use an account API key here":                               true,
	"X-MacProvider-Privacy-Mode must be exactly one of pool, relay_blind_required, owned_provider":                         true,
	"owned_provider needs a Trusted Pool selection":                                                                        true,
	"The privacy identity directory requires API-key authentication; wallet sessions pin the provider with --identity-pin": true,
}

// Messages the sanitizer allows on purpose (isAllowedCanonicalErrorMessage):
// the `provider` request-field refusal and the coordinator's model_not_found
// copy with its /v1/models hint.
var internalTermCanonicalAllowed = map[string]bool{
	providerFieldUnsupportedMessage:                                              true,
	coordinatorGenericModelNotFoundMsg:                                           true,
	strings.TrimSuffix(coordinatorGenericModelNotFoundMsg, ".") + ", including ": true,
}

// Public request header names (X-MacProvider-*) contain the product name,
// which the routing-term check matches as a substring.
var publicHeaderNameRE = regexp.MustCompile(`X-MacProvider-[A-Za-z-]+`)

// routerMessageNamesInternalTerm is containsInternalRoutingTerm minus the
// sanctioned exceptions above.
func routerMessageNamesInternalTerm(s string) bool {
	if internalTermExemptMessages[s] || internalTermCanonicalAllowed[s] {
		return false
	}
	return containsInternalRoutingTerm(publicHeaderNameRE.ReplaceAllString(s, "header"))
}

// Error writers and the 0-based index of their message argument. Writers that
// are package functions are resolved from their signature (parameter named
// "message"); closures and helpers are listed with a fixed index.
var publicErrorMessageWriters = map[string]bool{
	"writeError":                  true,
	"writeSSEError":               true,
	"writeSSEErrorWithReason":     true,
	"writeAnthropicMessagesError": true,
	"writeSpec019PreflightError":  true,
}
var publicErrorFixedMessageIndex = map[string]int{"writeRoutedError": 3, "writeTEEError": 3, "buyerBalanceRefusal": 1, "emitInvalidProviderResponse": 0}

// Struct fields and map keys that carry a buyer-facing error message.
var publicErrorMessageKeys = map[string]bool{"msg": true, "message": true, "Message": true}

// Error structs built with positional fields; the message is the last field.
var publicErrorPositionalTypes = map[string]bool{"routedLaneRefusal": true, "realtimeEnd": true}

// Variables that hold the message of the routed error written later, and
// package maps from error code to message.
var publicErrorMessageVars = map[string]bool{"lastErrMsg": true}
var publicErrorMessageMaps = map[string]bool{"videoErrorMessages": true}

func deriveMessageArgIndices(files []*ast.File) map[string]int {
	idx := map[string]int{}
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !publicErrorMessageWriters[fn.Name.Name] || fn.Type.Params == nil {
				continue
			}
			pos := 0
			for _, field := range fn.Type.Params.List {
				for _, name := range field.Names {
					if name.Name == "message" {
						idx[fn.Name.Name] = pos
					}
					pos++
				}
			}
		}
	}
	return idx
}

// packageStringConsts maps each package-level string constant to its literal
// value, so a message passed by name is checked too.
func packageStringConsts(files []*ast.File) map[string]string {
	out := map[string]string{}
	for _, file := range files {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if v, err := strconv.Unquote(lit.Value); err == nil {
								out[name.Name] = v
							}
						}
					}
				}
			}
		}
	}
	return out
}

// messageParts returns the literal text an expression contributes to a
// message: literals, named constants, both sides of a concatenation and the
// format of fmt.Sprintf. Dynamic parts contribute nothing.
func messageParts(e ast.Expr, consts map[string]string) []string {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if v, err := strconv.Unquote(e.Value); err == nil {
				return []string{v}
			}
		}
	case *ast.Ident:
		if v, ok := consts[e.Name]; ok {
			return []string{v}
		}
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			return append(messageParts(e.X, consts), messageParts(e.Y, consts)...)
		}
	case *ast.ParenExpr:
		return messageParts(e.X, consts)
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Sprintf" && len(e.Args) > 0 {
			return messageParts(e.Args[0], consts)
		}
	}
	return nil
}

func compositeTypeName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return t.Sel.Name
	}
	return ""
}

func TestPublicErrorMessagesNameNoInternalTerms(t *testing.T) {
	fset, files := parsePackageFiles(t)
	consts := packageStringConsts(files)
	msgIdx := deriveMessageArgIndices(files)
	for name := range publicErrorMessageWriters {
		if _, ok := msgIdx[name]; !ok {
			t.Fatalf("writer %s has no `message` parameter; the guard would skip it", name)
		}
	}
	for name, i := range publicErrorFixedMessageIndex {
		msgIdx[name] = i
	}

	var problems []string
	checked := 0
	check := func(e ast.Expr) {
		parts := messageParts(e, consts)
		if len(parts) == 0 {
			return
		}
		checked++
		whole := strings.Join(parts, "")
		if !routerMessageNamesInternalTerm(whole) {
			return
		}
		for _, p := range parts {
			if routerMessageNamesInternalTerm(p) {
				problems = append(problems, fset.Position(e.Pos()).String()+": "+strconv.Quote(p))
				return
			}
		}
	}
	for _, file := range files {
		name := fset.Position(file.Pos()).Filename
		if internalTermExemptFileRE.MatchString(name) {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				var callee string
				switch fn := n.Fun.(type) {
				case *ast.Ident:
					callee = fn.Name
				case *ast.SelectorExpr:
					callee = fn.Sel.Name
				}
				if i, ok := msgIdx[callee]; ok && i < len(n.Args) {
					check(n.Args[i])
				}
			case *ast.CompositeLit:
				if publicErrorPositionalTypes[compositeTypeName(n.Type)] && len(n.Elts) > 0 {
					if _, keyed := n.Elts[0].(*ast.KeyValueExpr); !keyed {
						check(n.Elts[len(n.Elts)-1])
					}
				}
			case *ast.KeyValueExpr:
				key := ""
				switch k := n.Key.(type) {
				case *ast.Ident:
					key = k.Name
				case *ast.BasicLit:
					key, _ = strconv.Unquote(k.Value)
				}
				if publicErrorMessageKeys[key] {
					check(n.Value)
				}
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && publicErrorMessageVars[id.Name] && i < len(n.Rhs) {
						check(n.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if publicErrorMessageMaps[id.Name] && i < len(n.Values) {
						if cl, ok := n.Values[i].(*ast.CompositeLit); ok {
							for _, elt := range cl.Elts {
								if kv, ok := elt.(*ast.KeyValueExpr); ok {
									check(kv.Value)
								}
							}
						}
					}
				}
			}
			return true
		})
	}
	if checked < 200 {
		t.Fatalf("only %d error messages checked; the AST scan has drifted", checked)
	}
	if len(problems) > 0 {
		t.Fatalf("buyer-facing error messages name internal routing terms:\n%s", strings.Join(problems, "\n"))
	}
}

// Files whose prose literals are public documentation or protocol text, not
// error messages: the published privacy/settlement disclosures and the CORS
// header list (which names the public X-MacProvider-* headers).
var internalTermSweepExemptFileRE = regexp.MustCompile(`^(seller_|admin|disclosure\.go|cors\.go)`)

// Sentence-like literals outside error paths where a matched word is not a
// routing detail.
var internalTermSweepAllowed = map[string]bool{
	"Unknown OAuth provider": true, // the buyer's sign-in provider (Google, GitHub)
	"Routed offline admit decisions after a coordinator admit outage, by outcome (admitted or refused_<reason>).": true, // metrics help
	"Routed late-admit replays from the settlement journal, by disposition.":                                      true, // metrics help
	"Original task:\n%s\n\nUpstream stage outputs:\n%s":                                                           true, // swarm prompt to the model
	"Relay-blind request encryption is available only for models with fresh capable-provider evidence. Providers read decrypted requests; relays see responses, including echoed request content.": true, // public disclosure
}

// A sweep over every capitalised, sentence-like string literal outside log
// calls and Go errors. It catches messages that reach the buyer through a
// return value or variable the targeted scan above cannot follow.
func TestSentenceLiteralsNameNoInternalTerms(t *testing.T) {
	fset, files := parsePackageFiles(t)
	var problems []string
	for _, file := range files {
		name := fset.Position(file.Pos()).Filename
		if internalTermSweepExemptFileRE.MatchString(name) {
			continue
		}
		internal := map[ast.Node]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				// Log lines and Go errors never reach the buyer.
				callee := ""
				switch fn := n.Fun.(type) {
				case *ast.SelectorExpr:
					if x, ok := fn.X.(*ast.Ident); ok && (x.Name == "slog" || x.Name == "log" || x.Name == "errors" || (x.Name == "fmt" && fn.Sel.Name == "Errorf")) {
						callee = "internal"
					}
				}
				if callee != "" {
					for _, a := range n.Args {
						internal[a] = true
					}
				}
			case *ast.KeyValueExpr:
				// Keys of the coordinator-message rewrite map are inputs, not output.
				internal[n.Key] = true
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if strings.HasPrefix(id.Name, "coordinator") && i < len(n.Values) {
						internal[n.Values[i]] = true
					}
				}
			case *ast.BasicLit:
				if n.Kind != token.STRING || internal[n] {
					return true
				}
				s, err := strconv.Unquote(n.Value)
				if err != nil || len(s) < 8 || !strings.Contains(s, " ") || s[0] < 'A' || s[0] > 'Z' {
					return true
				}
				if routerMessageNamesInternalTerm(s) && !internalTermSweepAllowed[s] {
					problems = append(problems, fset.Position(n.Pos()).String()+": "+strconv.Quote(s))
				}
			}
			return true
		})
	}
	if len(problems) > 0 {
		t.Fatalf("sentence literals name internal routing terms:\n%s", strings.Join(problems, "\n"))
	}
}
