package router

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-relayblind"
)

// SPEC-049-R020 v0.5.0: the code-bound strings are pinned and the pool
// variant drops only pool_scoped_requests.
func TestPrivacyCodeBoundStringsArePinned(t *testing.T) {
	if privacyAssuranceCodeBound != relayblind.PrivacyAssuranceCodeBound {
		t.Fatal("code-bound label differs from the shared constant")
	}
	if len(privacyCodeBoundProtects) != 12 || len(privacyCodeBoundDoesNotProtect) != 7 || len(privacyCodeBoundResidualRisks) != 16 {
		t.Fatalf("list lengths protects=%d does_not=%d residual=%d", len(privacyCodeBoundProtects), len(privacyCodeBoundDoesNotProtect), len(privacyCodeBoundResidualRisks))
	}
	if !reflect.DeepEqual(privacyCodeBoundProtects[:9], privacyProtects) {
		t.Fatal("the code-bound label must keep every device-bound protection")
	}
	global := privacyUsageMetadataFor(privacyAssuranceCodeBound, 7, "")
	if global.Assurance != privacyAssuranceCodeBound || global.Scope != privacyCodeBoundScope ||
		global.DoesNotProtect[len(global.DoesNotProtect)-1] != "pool_scoped_requests" {
		t.Fatalf("global code-bound object %+v", global)
	}
	pooled := privacyUsageMetadataFor(privacyAssuranceCodeBound, 7, "pool-a")
	if !reflect.DeepEqual(pooled.DoesNotProtect, privacyCodeBoundDoesNotProtect[:6]) || pooled.Pool == nil {
		t.Fatalf("pooled code-bound object %+v", pooled)
	}
	if device := privacyUsageMetadataFor(privacyAssuranceV1, 7, ""); !reflect.DeepEqual(device, privacyUsageMetadata(7, "")) {
		t.Fatal("device-bound object changed")
	}
	pooled.Protects[0] = "mutated"
	if privacyCodeBoundProtects[0] == "mutated" {
		t.Fatal("usage object aliases the pinned list")
	}
}

// SPEC-049-R020 v0.11.0: the split-engine strings differ from v0.5.0 only
// where the spec says, and the gateway emits them only when configured.
func TestPrivacyCodeBoundStringsV011ArePinned(t *testing.T) {
	if len(privacyCodeBoundProtectsV011) != 12 || len(privacyCodeBoundResidualRisksV011) != 19 {
		t.Fatalf("list lengths protects=%d residual=%d", len(privacyCodeBoundProtectsV011), len(privacyCodeBoundResidualRisksV011))
	}
	oldScope := strings.Split(privacyCodeBoundScope, "; ")
	wantScope := append(append(append([]string(nil), oldScope[:2]...), "split_engine_mode_passes_plaintext_to_a_second_signed_process_over_a_local_socket"), oldScope[2:]...)
	if privacyCodeBoundScopeV011 != strings.Join(wantScope, "; ") {
		t.Fatalf("v0.11.0 scope %q", privacyCodeBoundScopeV011)
	}
	for i := range privacyCodeBoundProtects {
		if (i == 6) == (privacyCodeBoundProtectsV011[i] == privacyCodeBoundProtects[i]) {
			t.Fatalf("protects item %d: v0.5.0 %q v0.11.0 %q", i+1, privacyCodeBoundProtects[i], privacyCodeBoundProtectsV011[i])
		}
	}
	if privacyCodeBoundProtectsV011[6] != "plaintext_hop_to_any_program_other_than_the_signed_provider_and_engine" {
		t.Fatalf("protects item 7 %q", privacyCodeBoundProtectsV011[6])
	}
	wantRisks := append(append(append([]string(nil), privacyCodeBoundResidualRisks[:13]...),
		"split_engine_plaintext_in_two_processes_across_a_local_socket",
		"split_engine_library_copies_not_locked_or_zeroized",
		"split_engine_engine_code_identity_checked_by_provider_only"), privacyCodeBoundResidualRisks[13:]...)
	if !reflect.DeepEqual(privacyCodeBoundResidualRisksV011, wantRisks) {
		t.Fatalf("v0.11.0 residual risks %v", privacyCodeBoundResidualRisksV011)
	}

	if got := privacyUsageMetadataWith(privacyAssuranceCodeBound, "", 7, ""); !reflect.DeepEqual(got, privacyUsageMetadataFor(privacyAssuranceCodeBound, 7, "")) {
		t.Fatal("an empty selection must keep the v0.5.0 strings")
	}
	if got := privacyUsageMetadataWith(privacyAssuranceCodeBound, config.PrivacyDisclosureStringsV050, 7, ""); got.Scope != privacyCodeBoundScope {
		t.Fatal("0.5.0 selection changed the strings")
	}
	v011 := privacyUsageMetadataWith(privacyAssuranceCodeBound, config.PrivacyDisclosureStringsV0110, 7, "")
	if v011.Scope != privacyCodeBoundScopeV011 || !reflect.DeepEqual(v011.Protects, privacyCodeBoundProtectsV011) ||
		!reflect.DeepEqual(v011.DoesNotProtect, privacyCodeBoundDoesNotProtect) || !reflect.DeepEqual(v011.ResidualRisks, privacyCodeBoundResidualRisksV011) || v011.Pool != nil {
		t.Fatalf("v0.11.0 object %+v", v011)
	}
	pooled := privacyUsageMetadataWith(privacyAssuranceCodeBound, config.PrivacyDisclosureStringsV0110, 7, "pool-a")
	if pooled.Scope != privacyCodeBoundScopeV011 || !reflect.DeepEqual(pooled.DoesNotProtect, privacyCodeBoundDoesNotProtect[:6]) || pooled.Pool == nil {
		t.Fatalf("pooled v0.11.0 object %+v", pooled)
	}
	if device := privacyUsageMetadataWith(privacyAssuranceV1, config.PrivacyDisclosureStringsV0110, 7, ""); !reflect.DeepEqual(device, privacyUsageMetadata(7, "")) {
		t.Fatal("the retired device-bound label must not change with the selection")
	}
	v011.Protects[0], v011.ResidualRisks[0] = "mutated", "mutated"
	if privacyCodeBoundProtectsV011[0] == "mutated" || privacyCodeBoundResidualRisksV011[0] == "mutated" {
		t.Fatal("usage object aliases the pinned v0.11.0 lists")
	}
}

// SPEC-049-R020 v0.11.0: a configured gateway sends the v0.11.0 strings on a
// code-bound chat response, and the default gateway keeps v0.5.0.
func TestPrivacyChatDisclosureFollowsTheConfiguredStringSet(t *testing.T) {
	for _, selection := range []string{"", config.PrivacyDisclosureStringsV050, config.PrivacyDisclosureStringsV0110} {
		t.Run("strings="+selection, func(t *testing.T) {
			res := privacyReservationFixture(t, false)
			raw := pilotEnvelopeFixture(t, res)
			upstream, _ := assuranceCoordinator(t, res, raw, []string{privacyAssuranceCodeBound})
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				enablePrivacy(c)
				c.Coordinator.BuyerURL = upstream.URL
				c.Features.PrivacyClass.CodeBoundDisclosureStrings = selection
			})
			key := createAccountAndKey(t, store, cfg, "privacy-code-bound-strings")
			chat := postPrivacy(h, key, "/v1/chat/completions", raw, privacyChatHeaders())
			if chat.Code != http.StatusOK {
				t.Fatalf("status %d %s", chat.Code, chat.Body.String())
			}
			var parsed struct {
				Usage struct {
					Macprovider struct {
						Privacy privacyUsageObject `json:"privacy"`
					} `json:"macprovider"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(chat.Body.Bytes(), &parsed); err != nil {
				t.Fatal(err)
			}
			want := privacyUsageMetadataWith(privacyAssuranceCodeBound, selection, privacyCoordinatorVerifiedAt, "")
			if !reflect.DeepEqual(parsed.Usage.Macprovider.Privacy, want) {
				t.Fatalf("privacy usage %+v want %+v", parsed.Usage.Macprovider.Privacy, want)
			}
			if wantScope := map[bool]string{false: privacyCodeBoundScope, true: privacyCodeBoundScopeV011}[selection == config.PrivacyDisclosureStringsV0110]; parsed.Usage.Macprovider.Privacy.Scope != wantScope {
				t.Fatalf("scope %q", parsed.Usage.Macprovider.Privacy.Scope)
			}
		})
		t.Run("stream/strings="+selection, func(t *testing.T) {
			res := privacyReservationFixture(t, true)
			raw := pilotEnvelopeFixture(t, res)
			digest := sha256.Sum256(raw)
			digestText := base64.RawURLEncoding.EncodeToString(digest[:])
			frame, err := json.Marshal(map[string]any{"object": relayblind.PrivacyFrameObject, "version": "privacy-response-v1", "seq": 0, "final": true, "ciphertext": strings.Repeat("A", 400)})
			if err != nil {
				t.Fatal(err)
			}
			upstream, _ := privacyCoordinator(t, res, raw, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(relayBlindValidatedHeader, digestText)
				setPrivacyChatEcho(w, privacyCoordinatorVerifiedAt)
				w.Header().Set(settlementModeHeader, "observe")
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: "+string(frame)+"\n\ndata: {\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\ndata: [DONE]\n\n")
			})
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				enablePrivacy(c)
				c.Coordinator.BuyerURL = upstream.URL
				c.Features.PrivacyClass.CodeBoundDisclosureStrings = selection
			})
			key := createAccountAndKey(t, store, cfg, "privacy-code-bound-strings-stream")
			if reserve := postPrivacy(h, key, "/v1/relay-blind/route-reservations", privacyReservationBody(t, res), map[string]string{privacyClassHeader: privacyClassV1}); reserve.Code != http.StatusOK {
				t.Fatalf("reserve %d %s", reserve.Code, reserve.Body.String())
			}
			chat := postPrivacy(h, key, "/v1/chat/completions", raw, privacyChatHeaders())
			if chat.Code != http.StatusOK {
				t.Fatalf("status %d %s", chat.Code, chat.Body.String())
			}
			var usageChunk struct {
				Usage struct {
					Macprovider struct {
						Privacy privacyUsageObject `json:"privacy"`
					} `json:"macprovider"`
				} `json:"usage"`
			}
			found := false
			for _, line := range strings.Split(chat.Body.String(), "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok || !strings.Contains(data, "chat.completion.chunk") {
					continue
				}
				if err := json.Unmarshal([]byte(data), &usageChunk); err != nil {
					t.Fatal(err)
				}
				found = true
			}
			want := privacyUsageMetadataWith(privacyAssuranceCodeBound, selection, privacyCoordinatorVerifiedAt, "")
			if !found || !reflect.DeepEqual(usageChunk.Usage.Macprovider.Privacy, want) {
				t.Fatalf("found=%v stream privacy usage %+v want %+v", found, usageChunk.Usage.Macprovider.Privacy, want)
			}
		})
	}
}

// specCodeBoundStrings reads one "Strings for code_bound_attested" block of
// SPEC-049-R020: the scope code block and the numbered lists, up to the next
// heading.
func specCodeBoundStrings(t *testing.T, spec, heading string) (string, map[string][]string) {
	t.Helper()
	start := strings.Index(spec, heading+"\n")
	if start < 0 {
		t.Fatalf("spec heading %q missing", heading)
	}
	scope, lists, current, inCode := "", map[string][]string{}, "", false
	for _, line := range strings.Split(spec[start+len(heading)+1:], "\n") {
		switch {
		case strings.HasPrefix(line, "#"):
			return scope, lists
		case strings.HasPrefix(line, "```"):
			inCode = !inCode
		case inCode:
			scope = line
		case strings.HasPrefix(line, "`") && strings.HasSuffix(line, "`:"):
			current = strings.TrimSuffix(strings.TrimPrefix(line, "`"), "`:")
		case current != "":
			number, item, ok := strings.Cut(line, ". `")
			if _, err := strconv.Atoi(number); ok && err == nil && strings.HasSuffix(item, "`") {
				lists[current] = append(lists[current], strings.TrimSuffix(item, "`"))
			}
		}
	}
	return scope, lists
}

// The gateway's code-bound string sets equal the SPEC-049-R020 text, so the
// spec, the gateway and (through its own test) the reference client agree.
func TestPrivacyCodeBoundStringsMatchSpec(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "specs", "SPEC-049-operator-constrained-privacy-class.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		heading, selection string
	}{
		{"#### Strings for `code_bound_attested` (v0.5.0)", config.PrivacyDisclosureStringsV050},
		{"#### Strings for `code_bound_attested` (v0.11.0)", config.PrivacyDisclosureStringsV0110},
	} {
		scope, lists := specCodeBoundStrings(t, string(raw), tc.heading)
		want := privacyUsageMetadataWith(privacyAssuranceCodeBound, tc.selection, 1, "")
		if scope != want.Scope || !reflect.DeepEqual(lists["protects"], want.Protects) ||
			!reflect.DeepEqual(lists["does_not_protect"], want.DoesNotProtect) || !reflect.DeepEqual(lists["residual_risks"], want.ResidualRisks) {
			t.Fatalf("%s: spec scope=%q lists=%v, gateway %+v", tc.heading, scope, lists, want)
		}
	}
}

// The /v1/models listing follows the configured set too.
func TestPrivacyModelsDisclosureFollowsTheConfiguredStringSet(t *testing.T) {
	for _, selection := range []string{"", config.PrivacyDisclosureStringsV0110} {
		got := newOperatorConstrainedPrivacyDisclosure(nil, nil, selection)
		want := privacyUsageMetadataWith(privacyAssuranceCodeBound, selection, 0, "")
		if got.Scope != want.Scope || !reflect.DeepEqual(got.Protects, want.Protects) || !reflect.DeepEqual(got.ResidualRisks, want.ResidualRisks) || !reflect.DeepEqual(got.DoesNotProtect, want.DoesNotProtect) {
			t.Fatalf("selection %q: %+v", selection, got)
		}
	}
}

type assuranceHop struct {
	path     string
	required []string
}

// assuranceCoordinator is a coordinator stub that records the requirement
// header per hop and answers chat with echo.
func assuranceCoordinator(t *testing.T, res relayblind.ReservationResponse, raw []byte, echo []string) (*httptest.Server, func() []assuranceHop) {
	t.Helper()
	digest := sha256.Sum256(raw)
	digestText := base64.RawURLEncoding.EncodeToString(digest[:])
	var mu sync.Mutex
	var hops []assuranceHop
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hops = append(hops, assuranceHop{path: r.URL.Path, required: append([]string(nil), r.Header.Values(relayblind.PrivacyAssuranceRequiredHeader)...)})
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/relay-blind/route-reservations":
			json.NewEncoder(w).Encode(res)
		case "/v1/relay-blind/consume":
			json.NewEncoder(w).Encode(relayblind.ConsumeResponse{
				Version: relayblind.ConsumeVersion, ProviderBinding: res.ProviderBinding, BuyerBinding: res.BuyerBinding,
				EnvelopeDigest: digestText, ExecutionAuthorization: "internal-execution-authorization",
				ConsumedAtUnix: fixedNow().Unix(), ExpiresAtUnix: res.ExpiresAtUnix,
			})
		case "/v1/chat/completions":
			w.Header().Set(relayBlindValidatedHeader, digestText)
			setPrivacyChatEcho(w, privacyCoordinatorVerifiedAt)
			w.Header().Del(privacyAssuranceHeader)
			for _, value := range echo {
				w.Header().Add(privacyAssuranceHeader, value)
			}
			w.Header().Set(settlementModeHeader, "observe")
			io.WriteString(w, privacyClosedResponseBody(t))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []assuranceHop {
		mu.Lock()
		defer mu.Unlock()
		return append([]assuranceHop(nil), hops...)
	}
}

// SPEC-049-R034 item 1: the requirement crosses to the coordinator once, on
// the reservation only, and only with the privacy-class marker.
func TestPrivacyAssuranceRequirementForwardedOnReservationOnly(t *testing.T) {
	res := privacyReservationFixture(t, false)
	res.PrivacyAssurance = relayblind.PrivacyAssuranceCodeBound
	raw := pilotEnvelopeFixture(t, res)
	upstream, hops := assuranceCoordinator(t, res, raw, []string{privacyAssuranceCodeBound})
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		enablePrivacy(c)
		c.Coordinator.BuyerURL = upstream.URL
	})
	key := createAccountAndKey(t, store, cfg, "privacy-code-bound-forward")

	for name, headers := range map[string]map[string]string{
		"without the privacy marker": {relayblind.PrivacyAssuranceRequiredHeader: privacyAssuranceCodeBound},
		"other value":                {privacyClassHeader: privacyClassV1, relayblind.PrivacyAssuranceRequiredHeader: privacyAssuranceV1},
		"list value":                 {privacyClassHeader: privacyClassV1, relayblind.PrivacyAssuranceRequiredHeader: privacyAssuranceCodeBound + "," + privacyAssuranceCodeBound},
	} {
		t.Run(name, func(t *testing.T) {
			reserve := postPrivacy(h, key, "/v1/relay-blind/route-reservations", privacyReservationBody(t, res), headers)
			if reserve.Code != http.StatusBadRequest {
				t.Fatalf("status %d %s", reserve.Code, reserve.Body.String())
			}
			assertPrivacyError(t, reserve.Body.String(), http.StatusBadRequest, privacyClassDowngrade, "none", "")
		})
	}
	if got := hops(); len(got) != 0 {
		t.Fatalf("refused requirements reached the coordinator: %+v", got)
	}

	reserve := postPrivacy(h, key, "/v1/relay-blind/route-reservations", privacyReservationBody(t, res), map[string]string{
		privacyClassHeader: privacyClassV1, relayblind.PrivacyAssuranceRequiredHeader: privacyAssuranceCodeBound,
	})
	if reserve.Code != http.StatusOK {
		t.Fatalf("reserve %d %s", reserve.Code, reserve.Body.String())
	}
	chatHeaders := privacyChatHeaders()
	chatHeaders[relayblind.PrivacyAssuranceRequiredHeader] = privacyAssuranceCodeBound
	chat := postPrivacy(h, key, "/v1/chat/completions", raw, chatHeaders)
	if chat.Code != http.StatusOK {
		t.Fatalf("chat %d %s", chat.Code, chat.Body.String())
	}
	for _, hop := range hops() {
		want := 0
		if hop.path == "/v1/relay-blind/route-reservations" {
			want = 1
		}
		if len(hop.required) != want || (want == 1 && hop.required[0] != privacyAssuranceCodeBound) {
			t.Fatalf("hop %s carried requirement %v", hop.path, hop.required)
		}
	}
}

// SPEC-049-R034 item 4: the buyer-facing label and disclosure follow the
// coordinator's echo; a repeated or unknown echo is unconfirmed, and an
// absent one (a coordinator before v0.5.0) is device-bound.
func TestPrivacyChatDisclosureFollowsTheEchoedLabel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		echo  []string
		label string
	}{
		{name: "code-bound", echo: []string{privacyAssuranceCodeBound}, label: privacyAssuranceCodeBound},
		{name: "device-bound", echo: []string{privacyAssuranceV1}},
		{name: "older coordinator"},
		{name: "unknown", echo: []string{"tee_attested"}},
		{name: "repeated", echo: []string{privacyAssuranceCodeBound, privacyAssuranceCodeBound}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := privacyReservationFixture(t, false)
			raw := pilotEnvelopeFixture(t, res)
			upstream, _ := assuranceCoordinator(t, res, raw, tc.echo)
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				enablePrivacy(c)
				c.Coordinator.BuyerURL = upstream.URL
			})
			key := createAccountAndKey(t, store, cfg, "privacy-code-bound-echo")
			chat := postPrivacy(h, key, "/v1/chat/completions", raw, privacyChatHeaders())
			if tc.label == "" {
				if chat.Code != http.StatusInternalServerError {
					t.Fatalf("status %d %s", chat.Code, chat.Body.String())
				}
				assertPrivacyError(t, chat.Body.String(), http.StatusInternalServerError, privacyClassUnconfirmed, "do_not_resubmit", "")
				return
			}
			if chat.Code != http.StatusOK || len(chat.Header().Values(privacyAssuranceHeader)) != 1 || chat.Header().Get(privacyAssuranceHeader) != tc.label {
				t.Fatalf("status %d assurance %v body %s", chat.Code, chat.Header().Values(privacyAssuranceHeader), chat.Body.String())
			}
			var parsed struct {
				Usage struct {
					Macprovider struct {
						Privacy privacyUsageObject `json:"privacy"`
					} `json:"macprovider"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(chat.Body.Bytes(), &parsed); err != nil {
				t.Fatal(err)
			}
			if want := privacyUsageMetadataFor(tc.label, privacyCoordinatorVerifiedAt, ""); !reflect.DeepEqual(parsed.Usage.Macprovider.Privacy, want) {
				t.Fatalf("privacy usage %+v want %+v", parsed.Usage.Macprovider.Privacy, want)
			}
		})
	}
}
