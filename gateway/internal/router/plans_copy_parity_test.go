package router

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func extractPlanCatalogPricesFromAST(t *testing.T, plansGoPath string) map[string]int64 {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, plansGoPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", plansGoPath, err)
	}

	prices := map[string]int64{}
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name == nil || fn.Name.Name != "PlanCatalog" || fn.Body == nil {
			return true
		}
		var sliceLit *ast.CompositeLit
		ast.Inspect(fn.Body, func(sub ast.Node) bool {
			cl, ok := sub.(*ast.CompositeLit)
			if !ok {
				return true
			}
			arr, ok := cl.Type.(*ast.ArrayType)
			if !ok {
				return true
			}
			eltIdent, ok := arr.Elt.(*ast.Ident)
			if ok && eltIdent.Name == "PlanSpec" {
				sliceLit = cl
				return false
			}
			return true
		})
		if sliceLit == nil {
			t.Fatalf("PlanCatalog in %s has no []PlanSpec composite literal", plansGoPath)
		}
		for _, elt := range sliceLit.Elts {
			specLit, ok := elt.(*ast.CompositeLit)
			if !ok {
				t.Fatalf("PlanCatalog element in %s is not a PlanSpec composite literal", plansGoPath)
			}
			var tier string
			var credits int64
			var hasTier, hasCredits bool
			for _, kvNode := range specLit.Elts {
				kv, ok := kvNode.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				keyIdent, ok := kv.Key.(*ast.Ident)
				if !ok {
					continue
				}
				switch keyIdent.Name {
				case "Tier":
					lit, ok := kv.Value.(*ast.BasicLit)
					if !ok {
						t.Fatalf("PlanSpec Tier in %s is non-literal %T", plansGoPath, kv.Value)
					}
					unquoted, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("unquote Tier literal %q: %v", lit.Value, err)
					}
					tier = unquoted
					hasTier = true
				case "PriceCredits":
					lit, ok := kv.Value.(*ast.BasicLit)
					if !ok {
						t.Fatalf("PlanSpec PriceCredits in %s is non-literal %T", plansGoPath, kv.Value)
					}
					cleaned := strings.ReplaceAll(lit.Value, "_", "")
					v, err := strconv.ParseInt(cleaned, 10, 64)
					if err != nil {
						t.Fatalf("parse PriceCredits %q: %v", lit.Value, err)
					}
					credits = v
					hasCredits = true
				}
			}
			if !hasTier || !hasCredits {
				t.Fatalf("PlanSpec entry in %s missing Tier (%v) or PriceCredits (%v)", plansGoPath, hasTier, hasCredits)
			}
			prices[tier] = credits
		}
		return false
	})
	if len(prices) == 0 {
		t.Fatalf("no PlanSpec entries parsed from PlanCatalog in %s", plansGoPath)
	}
	return prices
}

func extractStringConstFromAST(t *testing.T, goPath, constName string) string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, goPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", goPath, err)
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if ident.Name != constName || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					t.Fatalf("const %s in %s is non-literal %T", constName, goPath, vs.Values[i])
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote const %s in %s: %v", constName, goPath, err)
				}
				return val
			}
		}
	}
	t.Fatalf("const %s not found in %s", constName, goPath)
	return ""
}

// TestMalibuPlansOfferParityWithPlanCatalogAndModels is an intentional
// monorepo drift guard (executed from gateway/internal/router in CI) that binds
// malibuPlansOffer and coordinatorGenericModelNotFoundMsg directly to
// coordinator's PlanCatalog()/modelNotFoundResponseMessage via go/ast and the
// published public model ID manifest.
func TestMalibuPlansOfferParityWithPlanCatalogAndModels(t *testing.T) {
	if strings.Contains(strings.ToLower(malibuPlansOffer), "wholesale pass") {
		t.Fatalf("malibuPlansOffer must not reference legacy plan naming: %q", malibuPlansOffer)
	}
	if !strings.Contains(malibuPlansOffer, "https://malibu.tech/plans") {
		t.Fatalf("malibuPlansOffer missing plans URL: %q", malibuPlansOffer)
	}

	plansPath := filepath.Join("..", "..", "..", "coordinator", "internal", "billing", "plans.go")
	buyerServerPath := filepath.Join("..", "..", "..", "coordinator", "internal", "buyer", "server.go")
	lockPath := filepath.Join("..", "..", "..", "catalog", "public-model-ids.lock.json")
	distPath := filepath.Join("..", "..", "..", "catalog", "dist", "public-model-ids.json")
	for _, p := range []string{plansPath, buyerServerPath, lockPath, distPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("missing monorepo parity target %s: %v", p, err)
		}
	}

	buyerNotFoundMsg := extractStringConstFromAST(t, buyerServerPath, "modelNotFoundResponseMessage")
	if buyerNotFoundMsg != coordinatorGenericModelNotFoundMsg {
		t.Fatalf("coordinatorGenericModelNotFoundMsg drifted from coordinator modelNotFoundResponseMessage:\n got: %q\nwant: %q", coordinatorGenericModelNotFoundMsg, buyerNotFoundMsg)
	}
	for _, id := range []string{"glm-5.3-flash-uncensored", "zai-org/glm-5.3-flash-uncensored"} {
		if got := config.NormalizeModelKey(id); got != notFoundHintModelCatalogKey {
			t.Fatalf("config.NormalizeModelKey(%q) = %q, want %q", id, got, notFoundHintModelCatalogKey)
		}
	}

	planPrices := extractPlanCatalogPricesFromAST(t, plansPath)
	tierLabels := []struct {
		tier  string
		title string
	}{
		{"starter", "Starter Plan"},
		{"builder", "Builder Plan"},
		{"pro", "Pro Plan"},
		{"max", "Max Plan"},
	}
	for _, tl := range tierLabels {
		credits, ok := planPrices[tl.tier]
		if !ok || credits <= 0 || credits%1_000_000 != 0 {
			t.Fatalf("invalid or missing PriceCredits for tier %q in %s: %v", tl.tier, plansPath, planPrices)
		}
		wantText := fmt.Sprintf("%s $%d", tl.title, credits/1_000_000)
		if !strings.Contains(malibuPlansOffer, wantText) {
			t.Fatalf("malibuPlansOffer missing canonical tier price %q: %q", wantText, malibuPlansOffer)
		}
	}

	lockRaw, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read public-model-ids.lock.json: %v", err)
	}
	var lockDoc struct {
		PublicIDs map[string]string `json:"public_ids"`
	}
	if err := json.Unmarshal(lockRaw, &lockDoc); err != nil {
		t.Fatalf("decode public-model-ids.lock.json: %v", err)
	}

	distRaw, err := os.ReadFile(distPath)
	if err != nil {
		t.Fatalf("read catalog/dist/public-model-ids.json: %v", err)
	}
	var distDoc struct {
		Models []struct {
			PublicID   string `json:"public_id"`
			CatalogKey string `json:"catalog_key"`
			Retired    bool   `json:"retired"`
		} `json:"models"`
	}
	if err := json.Unmarshal(distRaw, &distDoc); err != nil {
		t.Fatalf("decode catalog/dist/public-model-ids.json: %v", err)
	}
	activeCatalogKeys := map[string]string{}
	for _, m := range distDoc.Models {
		if !m.Retired {
			activeCatalogKeys[m.PublicID] = m.CatalogKey
		}
	}

	requiredModels := []struct {
		publicID    string
		catalogKey  string
		displayName string
	}{
		{"glm-5.3-flash-uncensored", "zai-org/glm-5.3-flash-uncensored", "GLM 5.3 Flash Uncensored"},
		{"deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash", "DeepSeek V4.1 Flash"},
	}
	for _, rm := range requiredModels {
		if !strings.Contains(malibuPlansOffer, rm.displayName) {
			t.Fatalf("malibuPlansOffer missing %q: %q", rm.displayName, malibuPlansOffer)
		}
		if gotKey, ok := lockDoc.PublicIDs[rm.publicID]; !ok || gotKey != rm.catalogKey {
			t.Fatalf("public-model-ids.lock.json[%q] = %q (ok=%v), want %q", rm.publicID, gotKey, ok, rm.catalogKey)
		}
		if gotKey, ok := activeCatalogKeys[rm.publicID]; !ok || gotKey != rm.catalogKey {
			t.Fatalf("active unretired catalog/dist/public-model-ids.json entry for (%q, %q) missing (got %q, ok=%v)", rm.publicID, rm.catalogKey, gotKey, ok)
		}
	}
}

func TestGatewayModelNotFound404EnrichmentMatchesPublicModels(t *testing.T) {
	runCase := func(t *testing.T, publicIDsEnabled bool, glmAvailable bool, coordinatorModelID string, extraHeaders map[string]string, wantHint string) {
		t.Helper()
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/poolz":
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"pool":[]}`), nil
			case "/v1/models":
				data := []any{}
				if coordinatorModelID != "" {
					data = append(data, map[string]any{
						"id":        coordinatorModelID,
						"object":    "model",
						"owned_by":  "macprovider",
						"available": glmAvailable,
					})
				}
				raw, _ := json.Marshal(map[string]any{"object": "list", "data": data})
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, string(raw)), nil
			case "/v1/chat/completions":
				raw, _ := json.Marshal(map[string]any{
					"error": map[string]any{
						"message": coordinatorGenericModelNotFoundMsg,
						"type":    "invalid_request_error",
						"code":    "model_not_found",
					},
				})
				return responseWithBody(http.StatusNotFound, http.Header{"Content-Type": []string{"application/json"}}, string(raw)), nil
			default:
				return responseWithBody(http.StatusNotFound, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
			}
		})}

		flagVal := publicIDsEnabled
		h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
			c.Coordinator.BuyerURL = "http://coordinator.test"
			c.Features.PublicModelIDsEnabled = &flagVal
		}, WithHTTPClient(client))
		key := createAccountAndKey(t, store, cfg, "acct-notfound-hint")

		// Warm global /v1/models cache (matching what buyers see on GET /v1/models).
		modelsRec := httptest.NewRecorder()
		h.ServeHTTP(modelsRec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		if modelsRec.Code != http.StatusOK {
			t.Fatalf("GET /v1/models status=%d body=%s", modelsRec.Code, modelsRec.Body.String())
		}

		resp := postChat(t, h, key, `{"model":"missing-model","messages":[{"role":"user","content":"hi"}]}`, extraHeaders)
		if resp.Code != http.StatusNotFound {
			t.Fatalf("POST /v1/chat/completions status=%d body=%s", resp.Code, resp.Body.String())
		}
		var errEnv struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &errEnv); err != nil {
			t.Fatalf("decode 404 body=%s err=%v", resp.Body.String(), err)
		}
		if errEnv.Error.Code != "model_not_found" {
			t.Fatalf("code=%q, want model_not_found", errEnv.Error.Code)
		}
		if wantHint == "" {
			if errEnv.Error.Message != coordinatorGenericModelNotFoundMsg {
				t.Fatalf("message=%q, want generic %q", errEnv.Error.Message, coordinatorGenericModelNotFoundMsg)
			}
			return
		}
		wantMsg := "No provider has advertised the requested model. Call GET /v1/models to list currently available models, including " + wantHint + "."
		if errEnv.Error.Message != wantMsg {
			t.Fatalf("message=%q, want %q", errEnv.Error.Message, wantMsg)
		}
		if !strings.Contains(modelsRec.Body.String(), `"`+wantHint+`"`) {
			t.Fatalf("/v1/models missing hinted id %q: %s", wantHint, modelsRec.Body.String())
		}
	}

	t.Run("public_ids_on_live_available", func(t *testing.T) {
		runCase(t, true, true, "zai-org/glm-5.3-flash-uncensored", nil, "glm-5.3-flash-uncensored")
	})
	t.Run("public_ids_off_matches_legacy_id", func(t *testing.T) {
		runCase(t, false, true, "zai-org/glm-5.3-flash-uncensored", nil, "zai-org/glm-5.3-flash-uncensored")
	})
	t.Run("model_unavailable_in_v1_models", func(t *testing.T) {
		runCase(t, true, false, "zai-org/glm-5.3-flash-uncensored", nil, "")
	})
	t.Run("model_absent_from_v1_models", func(t *testing.T) {
		runCase(t, true, false, "", nil, "")
	})
	t.Run("pool_header_keeps_generic_hint", func(t *testing.T) {
		runCase(t, true, true, "zai-org/glm-5.3-flash-uncensored", map[string]string{"X-Malibu-Pool": "pool/custom"}, "")
	})
}
