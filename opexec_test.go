package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	connectop "github.com/1Password/connect-sdk-go/onepassword"
)

// TestGetSecretFromConnect_Timeout proves H2 is fixed: even though the Connect
// SDK has no timeout/cancel of its own, a hung Connect server cannot block the
// caller past the supplied context deadline.
func TestGetSecretFromConnect_Timeout(t *testing.T) {
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-hang // block forever until released in the deferred cleanup
	}))
	// Release the handler BEFORE closing the server, otherwise httptest.Server.Close
	// would block waiting for the outstanding request to complete.
	defer func() {
		close(hang)
		srv.Close()
	}()

	t.Setenv("OP_CONNECT_HOST", srv.URL)
	t.Setenv("OP_CONNECT_TOKEN", "dummy-token")

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := GetSecretFromConnect(ctx, []string{"op://Vault/Item/field"})
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("returned too slowly (%v); the deadline is not being enforced", elapsed)
	}
}

// TestGetSecretFromConnect_Cancelled verifies the per-reference ctx.Err() guard:
// an already-cancelled context returns promptly without any network attempt.
func TestGetSecretFromConnect_Cancelled(t *testing.T) {
	t.Setenv("OP_CONNECT_HOST", "http://127.0.0.1:1") // never dialled; just needs to be set
	t.Setenv("OP_CONNECT_TOKEN", "dummy-token")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := GetSecretFromConnect(ctx, []string{"op://Vault/Item/field"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("returned too slowly; should bail immediately on a cancelled context")
	}
}

// TestGetSecretFromOP_ContextCancelled is a light regression guard for H1: a
// pre-cancelled context must not hang the Service Account path. It is gated
// behind OP_EXEC_TEST_OP because it exercises the Extism/WASM core (and, with a
// real token, the live 1Password API). Run with OP_EXEC_TEST_OP=1 to enable.
func TestGetSecretFromOP_ContextCancelled(t *testing.T) {
	if os.Getenv("OP_EXEC_TEST_OP") == "" {
		t.Skip("set OP_EXEC_TEST_OP=1 to run the Service Account context test")
	}
	t.Setenv("OP_SERVICE_ACCOUNT_TOKEN", "ops_dummy_token_not_real")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := GetSecretFromOP(ctx, []string{"op://Vault/Item/field"})
	if err == nil {
		t.Fatal("expected an error with a cancelled context")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("returned too slowly (%v); context does not appear to be honored", time.Since(start))
	}
}

// TestShouldFallbackToServiceAccount pins the M1 fallback policy: which Connect
// failures are retried against the Service Account and which are surfaced.
func TestShouldFallbackToServiceAccount(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"reference invalid", errReferenceInvalid, false},
		{"reference invalid wrapped", fmt.Errorf("ctx: %w", errReferenceInvalid), false},
		{"field not found (ours)", errFieldNotFound, true},
		{"field ambiguous (ours)", errFieldAmbiguous, true},
		{"field not found wrapped", fmt.Errorf("OP Connect ...: %w", errFieldNotFound), true},
		{"vault not found (ours)", errVaultNotFound, true},
		{"item not found (ours)", errItemNotFound, true},
		{"vault ambiguous (ours)", errVaultAmbiguous, false},
		{"item ambiguous (ours)", errItemAmbiguous, false},
		{"item ambiguous wrapped", fmt.Errorf("OP Connect ...: %w", errItemAmbiguous), false},
		{"connect 401", &connectop.Error{StatusCode: http.StatusUnauthorized, Message: "bad token"}, true},
		{"connect 403", &connectop.Error{StatusCode: http.StatusForbidden, Message: "forbidden"}, true},
		{"connect 500", &connectop.Error{StatusCode: http.StatusInternalServerError, Message: "boom"}, true},
		{"connect 404", &connectop.Error{StatusCode: http.StatusNotFound, Message: "no item"}, true},
		{"connect 400", &connectop.Error{StatusCode: http.StatusBadRequest, Message: "bad request"}, false},
		{"connect 404 wrapped", fmt.Errorf("could not retrieve: %w", &connectop.Error{StatusCode: http.StatusNotFound, Message: "x"}), true},
		{"deadline exceeded", context.DeadlineExceeded, true},
		{"canceled", context.Canceled, true},
		{"transport url error", &url.Error{Op: "Get", URL: "http://connect", Err: errors.New("connection refused")}, true},
		{"unknown error defaults to fallback", errors.New("some brand new failure"), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldFallbackToServiceAccount(tc.err); got != tc.want {
				t.Fatalf("shouldFallbackToServiceAccount(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestConnectResolutionClassification proves the M2+E1 wiring against a stub
// Connect server: duplicate vault/item titles surface per-id as ambiguity
// errors with no Service Account fallback eligibility (so the resolver can
// never silently pick one), while zero-match title lookups stay per-id AND
// fallback-eligible, ID-shaped parts resolve directly, and unique titles
// resolve normally. None of these reference-shaped failures abort the batch.
func TestConnectResolutionClassification(t *testing.T) {
	var (
		vaultID  = strings.Repeat("a", 26)
		vaultID2 = strings.Repeat("d", 26)
		itemID   = strings.Repeat("b", 26)
		itemID2  = strings.Repeat("c", 26)
	)
	tests := []struct {
		name     string
		routes   map[string]string
		refs     []string
		wantErr  error
		wantFall bool
		wantVal  string
	}{
		{
			name: "duplicate vault titles surface as ambiguous",
			routes: map[string]string{
				"/v1/vaults": `[{"id":"` + vaultID + `","title":"Kai"},{"id":"` + vaultID2 + `","title":"Kai"}]`,
			},
			refs:     []string{"op://Kai/Radarr/hostname"},
			wantErr:  errVaultAmbiguous,
			wantFall: false,
		},
		{
			name: "missing vault title still falls back",
			routes: map[string]string{
				"/v1/vaults": `[]`,
			},
			refs:     []string{"op://Nope/Radarr/hostname"},
			wantErr:  errVaultNotFound,
			wantFall: true,
		},
		{
			name: "duplicate item titles surface as ambiguous",
			routes: map[string]string{
				"/v1/vaults":                                  `[{"id":"` + vaultID + `","title":"Kai"}]`,
				"/v1/vaults/" + vaultID + "/items":            `[{"id":"` + itemID + `","vault":{"id":"` + vaultID + `"}},{"id":"` + itemID2 + `","vault":{"id":"` + vaultID + `"}}]`,
				"/v1/vaults/" + vaultID + "/items/" + itemID:  `{"id":"` + itemID + `","vault":{"id":"` + vaultID + `"},"fields":[{"label":"hostname","value":"one"}]}`,
				"/v1/vaults/" + vaultID + "/items/" + itemID2: `{"id":"` + itemID2 + `","vault":{"id":"` + vaultID + `"},"fields":[{"label":"hostname","value":"two"}]}`,
			},
			refs:     []string{"op://Kai/Radarr/hostname"},
			wantErr:  errItemAmbiguous,
			wantFall: false,
		},
		{
			name: "missing item title still falls back",
			routes: map[string]string{
				"/v1/vaults":                       `[{"id":"` + vaultID + `","title":"Kai"}]`,
				"/v1/vaults/" + vaultID + "/items": `[]`,
			},
			refs:     []string{"op://Kai/Radarr/hostname"},
			wantErr:  errItemNotFound,
			wantFall: true,
		},
		{
			name: "unique titles resolve normally",
			routes: map[string]string{
				"/v1/vaults":                                 `[{"id":"` + vaultID + `","title":"Kai"}]`,
				"/v1/vaults/" + vaultID + "/items":           `[{"id":"` + itemID + `","vault":{"id":"` + vaultID + `"}}]`,
				"/v1/vaults/" + vaultID + "/items/" + itemID: `{"id":"` + itemID + `","vault":{"id":"` + vaultID + `"},"fields":[{"label":"hostname","value":"radarr.example"}]}`,
			},
			refs:    []string{"op://Kai/Radarr/hostname"},
			wantVal: "radarr.example",
		},
		{
			name: "id-shaped refs resolve directly without title lookups",
			routes: map[string]string{
				"/v1/vaults/" + vaultID + "/items/" + itemID: `{"id":"` + itemID + `","vault":{"id":"` + vaultID + `"},"fields":[{"label":"hostname","value":"direct"}]}`,
			},
			refs:    []string{"op://" + vaultID + "/" + itemID + "/hostname"},
			wantVal: "direct",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, ok := tc.routes[r.URL.Path]
				if !ok {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"status": 404, "message": "unhandled route"}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, body)
			}))
			defer srv.Close()

			t.Setenv("OP_CONNECT_HOST", srv.URL)
			t.Setenv("OP_CONNECT_TOKEN", "dummy-token")

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			out, batchErr := GetSecretFromConnect(ctx, tc.refs)
			if tc.wantErr != nil {
				if batchErr != nil {
					t.Fatalf("GetSecretFromConnect() batch err = %v, want nil (reference-shaped failures must stay per-id)", batchErr)
				}
				idErr, ok := out.Errors[tc.refs[0]]
				if !ok || !errors.Is(idErr, tc.wantErr) {
					t.Fatalf("GetSecretFromConnect() per-id error for %q = %v (present:%v), want %v", tc.refs[0], idErr, ok, tc.wantErr)
				}
				if len(out.Values) != 0 {
					t.Errorf("unexpected values on error case: %v", out.Values)
				}
				if got := shouldFallbackToServiceAccount(idErr); got != tc.wantFall {
					t.Fatalf("fallback classification = %v, want %v (err=%v)", got, tc.wantFall, idErr)
				}
				return
			}
			if batchErr != nil {
				t.Fatalf("GetSecretFromConnect() unexpected batch error: %v", batchErr)
			}
			if got := out.Values[tc.refs[0]]; got != tc.wantVal {
				t.Errorf("values[%q] = %q, want %q", tc.refs[0], got, tc.wantVal)
			}
		})
	}
}

// TestConnectErrorClassificationIntegration proves the full E1 wiring for
// structured Connect HTTP failures against a stub server: a 500 is
// backend-level (batch error, whole-batch fallback eligible, exactly as
// pre-E1), while a 404 on one reference is collected per-id as NOT_FOUND,
// keeps the batch alive, and is never fallback-eligible.
func TestConnectErrorClassificationIntegration(t *testing.T) {
	t.Run("server error 500 aborts the batch and falls back", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"status": 500, "message": "stub"}`)
		}))
		defer srv.Close()

		t.Setenv("OP_CONNECT_HOST", srv.URL)
		t.Setenv("OP_CONNECT_TOKEN", "dummy-token")

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, err := GetSecretFromConnect(ctx, []string{"op://Vault/Item/field"})
		if err == nil {
			t.Fatal("expected a batch error from a 500 response, got nil")
		}
		if !shouldFallbackToServiceAccount(err) {
			t.Fatalf("batch error should be fallback-eligible (err=%v)", err)
		}
	})

	t.Run("not found 404 is a per-id NOT_FOUND", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status": 404, "message": "stub"}`)
		}))
		defer srv.Close()

		t.Setenv("OP_CONNECT_HOST", srv.URL)
		t.Setenv("OP_CONNECT_TOKEN", "dummy-token")

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		refs := []string{"op://Vault/Item/field"}
		out, batchErr := GetSecretFromConnect(ctx, refs)
		if batchErr != nil {
			t.Fatalf("a per-reference 404 must not abort the batch, got %v", batchErr)
		}
		idErr, ok := out.Errors[refs[0]]
		if !ok {
			t.Fatalf("expected a per-id error for %q, got %+v", refs[0], out)
		}
		if code := errorCodeFor(idErr); code != errCodeNotFound {
			t.Fatalf("errorCodeFor(404) = %s, want %s", code, errCodeNotFound)
		}
		if !shouldFallbackToServiceAccount(idErr) {
			t.Fatal("a 404 should be fallback-eligible in case Connect lacks vault scope or is stale")
		}
		if isConnectInfraFailure(idErr) {
			t.Fatal("a reference-level 404 must not classify as backend infra failure")
		}
	})
}

func TestParseReference(t *testing.T) {
	tests := []struct {
		name    string
		ref     string
		want    secretReference
		wantErr bool
	}{
		{"3-part", "op://Vault/Item/Field", secretReference{vault: "Vault", item: "Item", field: "Field"}, false},
		{"4-part", "op://Vault/Item/Section/Field", secretReference{vault: "Vault", item: "Item", section: "Section", field: "Field"}, false},
		{"missing prefix", "Vault/Item/Field", secretReference{}, true},
		{"uppercase prefix rejected", "OP://Vault/Item/Field", secretReference{}, true},
		{"too few parts", "op://Vault/Item", secretReference{}, true},
		{"single part", "op://Vault", secretReference{}, true},
		{"empty body", "op://", secretReference{}, true},
		{"too many parts", "op://Vault/Item/Section/Sub/Field", secretReference{}, true},
		// Empty/whitespace segments are rejected rather than matching blank
		// labels or falling through to unsectioned lookups.
		{"empty vault rejected", "op:///Item/Field", secretReference{}, true},
		{"empty item rejected", "op://Vault//Field", secretReference{}, true},
		{"empty section rejected", "op://Vault/Item//Field", secretReference{}, true},
		{"empty field rejected", "op://Vault/Item/", secretReference{}, true},
		{"whitespace-only segment rejected", "op://Vault/ /Field", secretReference{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseReference(tt.ref)
			if tt.wantErr {
				if !errors.Is(err, errReferenceInvalid) {
					t.Fatalf("parseReference(%q) err = %v, want errReferenceInvalid", tt.ref, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseReference(%q) unexpected error: %v", tt.ref, err)
			}
			if got != tt.want {
				t.Errorf("parseReference(%q) = %+v, want %+v", tt.ref, got, tt.want)
			}
		})
	}
}

func TestFindMatchingField(t *testing.T) {
	section := func(id, label string) *connectop.ItemSection {
		return &connectop.ItemSection{ID: id, Label: label}
	}
	tests := []struct {
		name    string
		fields  []*connectop.ItemField
		ref     secretReference
		want    string // expected field Value on success
		wantErr error  // errFieldNotFound or errFieldAmbiguous
	}{
		{
			name:   "nil section matches unsectioned ref",
			fields: []*connectop.ItemField{{ID: "f1", Label: "username", Value: "v1"}},
			ref:    secretReference{field: "username"},
			want:   "v1",
		},
		{
			name:   "implicit add-more section counts as unsectioned",
			fields: []*connectop.ItemField{{ID: "f1", Label: "username", Value: "v1", Section: section(implicitSectionID, "")}},
			ref:    secretReference{field: "username"},
			want:   "v1",
		},
		{
			name:    "explicit section does not match unsectioned ref",
			fields:  []*connectop.ItemField{{ID: "f1", Label: "username", Value: "v1", Section: section("s1", "Login")}},
			ref:     secretReference{field: "username"},
			wantErr: errFieldNotFound,
		},
		{
			name:   "field matched by ID instead of label",
			fields: []*connectop.ItemField{{ID: "fld123", Label: "username", Value: "v1"}},
			ref:    secretReference{field: "fld123"},
			want:   "v1",
		},
		{
			name:   "section matched by label",
			fields: []*connectop.ItemField{{ID: "f1", Label: "password", Value: "v1", Section: section("s1", "Login")}},
			ref:    secretReference{section: "Login", field: "password"},
			want:   "v1",
		},
		{
			name:   "section matched by ID",
			fields: []*connectop.ItemField{{ID: "f1", Label: "password", Value: "v1", Section: section("s1", "Login")}},
			ref:    secretReference{section: "s1", field: "password"},
			want:   "v1",
		},
		{
			name:    "sectioned ref rejects unsectioned field",
			fields:  []*connectop.ItemField{{ID: "f1", Label: "password", Value: "v1"}},
			ref:     secretReference{section: "Login", field: "password"},
			wantErr: errFieldNotFound,
		},
		{
			name:    "sectioned ref does not match add-more field",
			fields:  []*connectop.ItemField{{ID: "f1", Label: "password", Value: "v1", Section: section(implicitSectionID, "")}},
			ref:     secretReference{section: "Login", field: "password"},
			wantErr: errFieldNotFound,
		},
		{
			name: "sectioned ref picks the right duplicate",
			fields: []*connectop.ItemField{
				{ID: "f1", Label: "username", Value: "outside"},
				{ID: "f2", Label: "username", Value: "inside", Section: section("s1", "Login")},
			},
			ref:  secretReference{section: "Login", field: "username"},
			want: "inside",
		},
		{
			name: "no match at all",
			fields: []*connectop.ItemField{
				{ID: "f1", Label: "username", Value: "v1"},
				{ID: "f2", Label: "password", Value: "v2"},
			},
			ref:     secretReference{field: "hostname"},
			wantErr: errFieldNotFound,
		},
		{
			name: "duplicate labels are ambiguous",
			fields: []*connectop.ItemField{
				{ID: "f1", Label: "username", Value: "v1"},
				{ID: "f2", Label: "username", Value: "v2"},
			},
			ref:     secretReference{field: "username"},
			wantErr: errFieldAmbiguous,
		},
		{
			name: "one label match plus one ID match is ambiguous",
			fields: []*connectop.ItemField{
				{ID: "f1", Label: "token", Value: "v1"},
				{ID: "token", Label: "api token", Value: "v2"},
			},
			ref:     secretReference{field: "token"},
			wantErr: errFieldAmbiguous,
		},
		{
			name: "two matches inside same section are ambiguous",
			fields: []*connectop.ItemField{
				{ID: "f1", Label: "key", Value: "v1", Section: section("s1", "API")},
				{ID: "f2", Label: "key", Value: "v2", Section: section("s1", "API")},
			},
			ref:     secretReference{section: "API", field: "key"},
			wantErr: errFieldAmbiguous,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := &connectop.Item{Fields: tt.fields}
			got, err := findMatchingField(item, tt.ref)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("findMatchingField() err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("findMatchingField() unexpected error: %v", err)
			}
			if got.Value != tt.want {
				t.Errorf("findMatchingField() matched Value = %q, want %q", got.Value, tt.want)
			}
		})
	}
}

// TestValidateRequest pins L1+L4: only OpenClaw exec protocol version 1 is
// served; everything else (including a missing/zero version) is refused with
// a message naming the offending version. Requests with no ids or an
// empty/whitespace-only id are refused. The provider alias is deliberately
// unvalidated (it is the operator's secrets.providers.<alias> name), so any
// provider value must pass alongside version 1.
func TestValidateRequest(t *testing.T) {
	oneID := []string{"op://Vault/Item/field"}
	tests := []struct {
		name     string
		version  int
		provider string
		ids      []string
		wantErr  string // required substring when an error is expected
	}{
		{"supported v1", 1, "opexec", oneID, ""},
		{"supported v1, arbitrary alias", 1, "vault", oneID, ""},
		{"supported v1, empty provider", 1, "", oneID, ""},
		{"zero (missing) version", 0, "opexec", oneID, "unsupported protocolVersion 0"},
		{"future version", 2, "opexec", oneID, "unsupported protocolVersion 2"},
		{"negative version", -3, "opexec", oneID, "unsupported protocolVersion -3"},
		{"nil ids", 1, "opexec", nil, "no ids"},
		{"empty ids list", 1, "opexec", []string{}, "no ids"},
		{"empty id entry", 1, "opexec", []string{"op://A/B/C", ""}, "empty id at position 1"},
		{"whitespace-only id entry", 1, "opexec", []string{"   "}, "empty id at position 0"},
		{"tab/newline-only id entry", 1, "opexec", []string{"\t\n "}, "empty id at position 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRequest(Request{
				ProtocolVersion: tt.version,
				Provider:        tt.provider,
				IDs:             tt.ids,
			})
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("validateRequest(version=%d, ids=%q) = nil, want error containing %q", tt.version, tt.ids, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %q does not contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateRequest(version=%d, provider=%q) unexpected error: %v", tt.version, tt.provider, err)
			}
		})
	}
}

// TestNormalizeRefs pins L4: surrounding whitespace is trimmed once so both
// backends resolve the same string and responses key on the canonical id;
// inner whitespace (legitimate title content) is preserved.
func TestNormalizeRefs(t *testing.T) {
	tests := []struct {
		name string
		ids  []string
		want []string
	}{
		{"already clean", []string{"op://Vault/Item/field"}, []string{"op://Vault/Item/field"}},
		{"trims leading and trailing", []string{"  op://Vault/Item/field \t"}, []string{"op://Vault/Item/field"}},
		{"preserves inner whitespace", []string{" op://My Vault/Some Item/field "}, []string{"op://My Vault/Some Item/field"}},
		{"multiple ids trimmed independently", []string{" op://A/B/C", "op://D/E/F "}, []string{"op://A/B/C", "op://D/E/F"}},
		{"newline padding trimmed", []string{"\nop://A/B/C\n"}, []string{"op://A/B/C"}},
		{"duplicate ids deduplicated preserving order", []string{"op://A/B/C", " op://D/E/F", "op://A/B/C "}, []string{"op://A/B/C", "op://D/E/F"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeRefs(Request{ProtocolVersion: 1, IDs: tt.ids})
			if len(got) != len(tt.want) {
				t.Fatalf("normalizeRefs() = %q, want %q", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("normalizeRefs()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestDecodeRequest pins L5: the request envelope is parsed strictly.
// Unknown fields (including typos like "id" for "ids") are rejected by name,
// trailing data after the object is refused, and malformed input errors —
// all before any credential or network use. Valid envelopes still parse.
func TestDecodeRequest(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string // required substring when an error is expected
	}{
		{"valid minimal", `{"protocolVersion":1,"ids":["op://V/I/F"]}`, ""},
		{"valid full", `{"protocolVersion":1,"provider":"opexec","ids":["op://V/I/F","op://V/S/F"]}`, ""},
		{"unknown extra field rejected by name", `{"protocolVersion":1,"provider":"opexec","ids":["op://V/I/F"],"secrets":"boom"}`, `unknown field "secrets"`},
		{"typo id rejected", `{"protocolVersion":1,"provider":"opexec","id":"op://V/I/F"}`, `unknown field "id"`},
		{"future field rejected", `{"protocolVersion":1,"ids":["op://V/I/F"],"requestId":"abc"}`, `unknown field "requestId"`},
		{"trailing second document rejected", `{"protocolVersion":1,"ids":["a"]} {"protocolVersion":1,"ids":["b"]}`, "trailing data"},
		{"trailing garbage rejected", `{"protocolVersion":1,"ids":["a"]}garbage`, "trailing data"},
		// Note: json.Decoder's wording differs from json.Unmarshal here
		// ("unexpected EOF" vs "unexpected end of JSON input"); both mean
		// truncated input. Pinned so the swap is deliberate.
		{"malformed json", `{"protocolVersion":`, "unexpected EOF"},
		{"empty input", ``, "EOF"},
		{"array instead of object", `[]`, "cannot unmarshal array"},
		{"ids wrong type", `{"protocolVersion":1,"ids":"op://V/I/F"}`, "cannot unmarshal string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := decodeRequest([]byte(tt.raw))
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("decodeRequest(%s) = %+v, want error containing %q", tt.raw, req, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %q does not contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeRequest(%s) unexpected error: %v", tt.raw, err)
			}
			if req.ProtocolVersion != 1 {
				t.Errorf("ProtocolVersion = %d, want 1", req.ProtocolVersion)
			}
			if len(req.IDs) == 0 {
				t.Error("IDs empty for a valid envelope")
			}
		})
	}
}

// TestErrorCodeFor pins the E1 sentinel/text -> wire-code mapping.
func TestErrorCodeFor(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"invalid reference", fmt.Errorf("ctx: %w", errReferenceInvalid), errCodeInvalidReference},
		{"field not found", errFieldNotFound, errCodeNotFound},
		{"vault not found", errVaultNotFound, errCodeNotFound},
		{"item not found", errItemNotFound, errCodeNotFound},
		{"field ambiguous", errFieldAmbiguous, errCodeAmbiguous},
		{"vault ambiguous", errVaultAmbiguous, errCodeAmbiguous},
		{"item ambiguous wrapped", fmt.Errorf("OP Connect ...: %w", errItemAmbiguous), errCodeAmbiguous},
		{"connect 404", &connectop.Error{StatusCode: http.StatusNotFound, Message: "gone"}, errCodeNotFound},
		{"connect 400", &connectop.Error{StatusCode: http.StatusBadRequest, Message: "bad"}, errCodeInvalidReference},
		// Service Account texts pinned verbatim from live 2026-12-30 runs.
		{"sa missing item", errors.New("error resolving secret reference: no item matched the secret reference query"), errCodeNotFound},
		{"sa missing field", errors.New("error resolving secret reference: the specified field cannot be found within the item"), errCodeNotFound},
		{"sa ambiguous field", errors.New("error resolving secret reference: more than one field matched the secret reference"), errCodeAmbiguous},
		{"sa unknown text is opaque", errors.New("error resolving secret reference: something nobody has seen"), errCodeProviderError},
		{"unknown error is opaque", errors.New("brand new failure"), errCodeProviderError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := errorCodeFor(tt.err); got != tt.want {
				t.Fatalf("errorCodeFor(%v) = %s, want %s", tt.err, got, tt.want)
			}
		})
	}
}

// TestClassifySAError pins the Service Account text classifier in isolation:
// recognized official-resolver phrasings map to displayable codes; anything
// else returns "" (the caller falls back to the hidden PROVIDER_ERROR), so
// upstream wording drift degrades quietly on the wire but is caught by the
// e2e per-id code assertions.
func TestClassifySAError(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{"missing item", "error resolving secret reference: no item matched the secret reference query", errCodeNotFound},
		{"missing field", "error resolving secret reference: the specified field cannot be found within the item", errCodeNotFound},
		{"ambiguous field", "error resolving secret reference: more than one field matched the secret reference", errCodeAmbiguous},
		{"unrecognized", "error resolving secret reference: vault unavailable", ""},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifySAError(errors.New(tt.text)); got != tt.want {
				t.Fatalf("classifySAError(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}

// TestIDsNeedingFallback pins the E1 per-id fallback selection: only
// policy-eligible ids retry, and the retry order follows the requested id
// order (deterministic logs), not map iteration order.
func TestIDsNeedingFallback(t *testing.T) {
	const (
		refA = "op://Kai/ItemA/token"   // item not found  -> retry
		refB = "op://Kai/dupe/token"    // item ambiguous  -> never
		refC = "not-a-reference"        // invalid syntax  -> never
		refD = "op://Kai/ItemD/field"   // field not found -> retry
		refE = "op://Kai/ItemE/missing" // already resolved by Connect
	)
	out := newBackendOutcome()
	out.recordError(refA, fmt.Errorf("no item titled: %w", errItemNotFound), "connect")
	out.recordError(refB, fmt.Errorf("2 items titled: %w", errItemAmbiguous), "connect")
	out.recordError(refC, fmt.Errorf("bad ref: %w", errReferenceInvalid), "connect")
	out.recordError(refD, fmt.Errorf("no field: %w", errFieldNotFound), "connect")
	out.recordValue(refE, "ok", "connect")

	ordered := []string{refD, refA, refC, refE, refB}
	got := out.idsNeedingFallback(ordered)
	want := []string{refD, refA}
	if len(got) != len(want) {
		t.Fatalf("idsNeedingFallback() = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("idsNeedingFallback()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestIsConnectInfraFailure pins the per-id vs backend-level split that keeps
// the dead-server batch fallback (and its provenance line) alive while a
// single bad id stays per-id.
func TestIsConnectInfraFailure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"sentinel item not found is per-id", errItemNotFound, false},
		{"sentinel ambiguity is per-id", fmt.Errorf("wrapped: %w", errItemAmbiguous), false},
		{"invalid reference is per-id", errReferenceInvalid, false},
		{"connect 404 is per-id", &connectop.Error{StatusCode: http.StatusNotFound}, false},
		{"connect 400 is per-id", &connectop.Error{StatusCode: http.StatusBadRequest}, false},
		{"connect 401 is infra", &connectop.Error{StatusCode: http.StatusUnauthorized}, true},
		{"connect 403 is infra", &connectop.Error{StatusCode: http.StatusForbidden}, true},
		{"connect 500 is infra", &connectop.Error{StatusCode: http.StatusInternalServerError}, true},
		{"deadline is infra", context.DeadlineExceeded, true},
		{"transport is infra", &url.Error{Op: "Get", URL: "http://connect", Err: errors.New("connection refused")}, true},
		{"unknown is infra", errors.New("brand new failure"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isConnectInfraFailure(tt.err); got != tt.want {
				t.Fatalf("isConnectInfraFailure(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestLogProvenance pins the E1 provenance contract: exact "Served by:"
// lines only for all-served single-backend runs (the e2e suite greps those
// strings); anything partial or errored gets the summary line instead.
func TestLogProvenance(t *testing.T) {
	capture := func(o backendOutcome) string {
		var buf bytes.Buffer
		old := log.Writer()
		log.SetOutput(&buf)
		defer log.SetOutput(old)
		logProvenance(o)
		return buf.String()
	}

	all := newBackendOutcome()
	all.recordValue("op://A/B/C", "1", "connect")
	all.recordValue("op://A/B/D", "2", "connect")
	if got, want := capture(all), "Served by: connect\n"; !strings.Contains(got, want) {
		t.Fatalf("all-connect provenance = %q, want line %q", got, want)
	}

	sa := newBackendOutcome()
	sa.recordValue("op://A/B/C", "1", "service-account")
	if got, want := capture(sa), "Served by: service-account\n"; !strings.Contains(got, want) {
		t.Fatalf("all-SA provenance = %q, want line %q", got, want)
	}

	mixed := newBackendOutcome()
	mixed.recordValue("op://A/B/C", "1", "connect")
	mixed.recordValue("op://A/B/D", "2", "service-account")
	if got, want := capture(mixed), "Resolution summary: connect=1, service-account=1, errors=0 of 2 ids\n"; !strings.Contains(got, want) {
		t.Fatalf("mixed provenance = %q, want line %q", got, want)
	}

	errored := newBackendOutcome()
	errored.recordValue("op://A/B/C", "1", "connect")
	errored.recordError("op://A/B/Bad", errItemNotFound, "service-account")
	if got, want := capture(errored), "Resolution summary: connect=1, service-account=0, errors=1 of 2 ids\n"; !strings.Contains(got, want) {
		t.Fatalf("errored provenance = %q, want line %q", got, want)
	}
	// A pure run that contains errors must never claim a "Served by:" line.
	if strings.Contains(capture(errored), "Served by:") {
		t.Fatal("errored run must not emit a Served by line")
	}
}

// TestResponseMarshaling pins the exact E1 wire shape: errors omitted when
// empty; when present it is {id: {code}} only (no message field on the
// wire); values and errors coexist for partial success. encoding/json sorts
// map keys, so single-key expectations are byte-stable.
func TestResponseMarshaling(t *testing.T) {
	t.Run("no errors omits the key", func(t *testing.T) {
		data, err := json.Marshal(Response{ProtocolVersion: 1, Values: map[string]string{"op://A/B/C": "v"}})
		if err != nil {
			t.Fatal(err)
		}
		want := `{"protocolVersion":1,"values":{"op://A/B/C":"v"}}`
		if string(data) != want {
			t.Fatalf("marshaled = %s, want %s", data, want)
		}
	})
	t.Run("values and errors coexist", func(t *testing.T) {
		data, err := json.Marshal(Response{
			ProtocolVersion: 1,
			Values:          map[string]string{"op://A/B/C": "v"},
			Errors:          map[string]ResponseError{"op://A/B/Bad": {Code: errCodeNotFound}},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := `{"protocolVersion":1,"values":{"op://A/B/C":"v"},"errors":{"op://A/B/Bad":{"code":"NOT_FOUND"}}}`
		if string(data) != want {
			t.Fatalf("marshaled = %s, want %s", data, want)
		}
	})
}

// TestGetSecretFromConnectMixedBatch proves E1's core promise against a stub
// server: one ambiguous item in a batch does NOT poison the healthy id; the
// good value and the bad id's per-id error coexist in one pass.
func TestGetSecretFromConnectMixedBatch(t *testing.T) {
	// Exactly 26 lowercase alphanumerics: the SDK's isValidUUID is
	// ^[a-z0-9]{26}$ and a wrong-length ID sends GetItem into a
	// title-lookup fallback loop.
	var (
		vaultID = strings.Repeat("v", 26)
		itemID  = strings.Repeat("i", 26)
		itemID2 = strings.Repeat("j", 26)
		itemID3 = strings.Repeat("k", 26)
	)
	routes := map[string]string{
		"/v1/vaults":                                  `[{"id":"` + vaultID + `","title":"Kai"}]`,
		"/v1/vaults/" + vaultID + "/items":            `[{"id":"` + itemID + `","vault":{"id":"` + vaultID + `"}}]`,
		"/v1/vaults/" + vaultID + "/items/" + itemID:  `{"id":"` + itemID + `","vault":{"id":"` + vaultID + `"},"fields":[{"label":"hostname","value":"good"}]}`,
		"/v1/vaults/" + vaultID + "/items/" + itemID2: `{"id":"` + itemID2 + `","vault":{"id":"` + vaultID + `"},"fields":[{"label":"token","value":"one"}]}`,
		"/v1/vaults/" + vaultID + "/items/" + itemID3: `{"id":"` + itemID3 + `","vault":{"id":"` + vaultID + `"},"fields":[{"label":"token","value":"two"}]}`,
	}
	dupeList := `[{"id":"` + itemID2 + `","vault":{"id":"` + vaultID + `"}},{"id":"` + itemID3 + `","vault":{"id":"` + vaultID + `"}}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The SDK queries title lookups as /v1/vaults/<id>/items?filter=title
		// eq "..." ; the duplicate-titled lookup returns two hits.
		if r.URL.Path == "/v1/vaults/"+vaultID+"/items" && strings.Contains(r.URL.Query().Get("filter"), `"dupe"`) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, dupeList)
			return
		}
		body, ok := routes[r.URL.Path]
		if !ok {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status": 404, "message": "unhandled route"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	defer srv.Close()

	t.Setenv("OP_CONNECT_HOST", srv.URL)
	t.Setenv("OP_CONNECT_TOKEN", "dummy-token")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	refs := []string{"op://Kai/good/hostname", "op://Kai/dupe/token"}
	out, batchErr := GetSecretFromConnect(ctx, refs)
	if batchErr != nil {
		t.Fatalf("one bad id must not abort the batch: %v", batchErr)
	}
	if got := out.Values[refs[0]]; got != "good" {
		t.Errorf("healthy id value = %q, want %q (bad id poisoned the batch?)", got, "good")
	}
	idErr, ok := out.Errors[refs[1]]
	if !ok || !errors.Is(idErr, errItemAmbiguous) {
		t.Fatalf("bad id per-id error = %v (present:%v), want errItemAmbiguous", idErr, ok)
	}
	// And the M2 guarantee: the ambiguous id is not quietly rescued.
	if shouldFallbackToServiceAccount(idErr) {
		t.Fatal("item ambiguity must never be fallback-eligible")
	}
	if code := errorCodeFor(idErr); code != errCodeAmbiguous {
		t.Fatalf("errorCodeFor(ambiguity) = %s, want %s", code, errCodeAmbiguous)
	}
}

func TestMergeSAFallback(t *testing.T) {
	const (
		goodRef = "op://Kai/good/token"
		badRef  = "op://Kai/missing/token"
	)
	saDown := errors.New("1Password unable to connect due to: bad token")

	t.Run("preserves Connect values when SA fallback fails", func(t *testing.T) {
		out := newBackendOutcome()
		out.recordValue(goodRef, "secret", "connect")
		out.recordError(badRef, errItemNotFound, "connect")

		if err := mergeSAFallback(&out, []string{badRef}, backendOutcome{}, saDown); err != nil {
			t.Fatalf("expected nil error when Connect resolved values, got %v", err)
		}
		if out.Values[goodRef] != "secret" {
			t.Fatalf("lost Connect value: %+v", out.Values)
		}
		if !errors.Is(out.Errors[badRef], saDown) {
			t.Fatalf("expected %v on %s, got %v", saDown, badRef, out.Errors[badRef])
		}
	})

	t.Run("returns batch error when nothing was resolved", func(t *testing.T) {
		out := newBackendOutcome()
		out.recordError(badRef, errItemNotFound, "connect")

		err := mergeSAFallback(&out, []string{badRef}, backendOutcome{}, saDown)
		if !errors.Is(err, saDown) {
			t.Fatalf("expected %v, got %v", saDown, err)
		}
	})
}
