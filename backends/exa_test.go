package backends

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExaBackend_API(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("missing key"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"results": []map[string]string{
				{"title": "Exa A", "url": "https://exa.example/a", "text": "A content"},
			},
		})
	}))
	defer server.Close()

	b := NewExaBackend(ExaModeAPI, "test-key", 2*time.Second, "", "", 10)
	b.BaseURL = server.URL

	results, err := b.Search(SearchOptions{Query: "test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Title != "Exa A" {
		t.Fatalf("unexpected title: %s", results[0].Title)
	}
}

func TestExaInvalidJSONDoesNotExposePayload(t *testing.T) {
	const marker = "9182736450918273645"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":` + marker + `}]}`))
	}))
	defer srv.Close()
	b := NewExaBackend(ExaModeAPI, "key", time.Second, "", "", 10)
	b.BaseURL = srv.URL
	_, err := b.Search(SearchOptions{Query: "q"})
	be, ok := err.(*BackendError)
	if !ok || be.Code != ErrCodeInvalidResponse {
		t.Fatalf("error = %v; want ErrCodeInvalidResponse", err)
	}
	if strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "invalid JSON response") {
		t.Fatalf("error = %v; want safe JSON error without payload", err)
	}
}

func TestExaErrorDoesNotExposeVendorBody(t *testing.T) {
	const vendorBody = "VENDOR_PRIVATE_EXA_BODY_91d7"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(vendorBody))
	}))
	defer srv.Close()
	b := NewExaBackend(ExaModeAPI, "key", time.Second, "", "", 10)
	b.BaseURL = srv.URL
	_, err := b.Search(SearchOptions{Query: "q"})
	if err == nil || strings.Contains(err.Error(), vendorBody) {
		t.Fatalf("error = %v; vendor response body must not be exposed", err)
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("error = %v; want safe HTTP status", err)
	}
}

func TestExaBackend_AutoAPIFailureIsNotReportedAsUnconfigured(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	b := NewExaBackend(ExaModeAuto, "test-key", 2*time.Second, "", "", 10)
	b.BaseURL = server.URL
	_, err := b.Search(SearchOptions{Query: "test"})
	if err == nil {
		t.Fatal("expected API failure")
	}
	if strings.Contains(err.Error(), "not configured") {
		t.Fatalf("API failure was misreported as configuration failure: %v", err)
	}
	var backendErr *BackendError
	if !errors.As(err, &backendErr) || backendErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected original API status 503, got %v", err)
	}
}

func TestExaAPIErrorClassification(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		code   int
		reason string
	}{
		{"no more credits", 402, `{"tag":"NO_MORE_CREDITS"}`, 402, UnavailabilityQuotaExhausted},
		{"api key budget", 402, `{"tag":"API_KEY_BUDGET_EXCEEDED"}`, 402, UnavailabilityQuotaExhausted},
		{"team budget", 402, `{"tag":"TEAM_BUDGET_EXCEEDED"}`, 402, UnavailabilityQuotaExhausted},
		{"payment required", 402, `{"tag":"X402_PAYMENT_REQUIRED"}`, 402, ""},
		{"unknown", 402, `{"tag":"OTHER"}`, 402, ""},
		{"absent", 402, `{}`, 402, ""},
		{"401", 401, "", ErrCodeAuth, UnavailabilityCredentialsRejected},
		{"403", 403, "", ErrCodeAuth, ""},
		{"429", 429, "", ErrCodeRateLimit, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			b := NewExaBackend(ExaModeAPI, "key", time.Second, "", "", 10)
			b.BaseURL = srv.URL
			_, err := b.Search(SearchOptions{Query: "q"})
			var be *BackendError
			if !errors.As(err, &be) {
				t.Fatalf("error = %v, want BackendError", err)
			}
			if be.Code != tt.code || be.UnavailabilityReason != tt.reason {
				t.Fatalf("BackendError = {Code:%d Reason:%q}, want {%d %q}", be.Code, be.UnavailabilityReason, tt.code, tt.reason)
			}
			if be.RetryAfter != 0 {
				t.Fatalf("RetryAfter = %v, want 0", be.RetryAfter)
			}
		})
	}
}

func TestExaAPICancellationPreservesCause(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	b := NewExaBackend(ExaModeAPI, "key", time.Second, "", "", 10)
	b.BaseURL = srv.URL
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := b.Search(SearchOptions{Query: "q", Context: ctx})
	var be *BackendError
	if err == nil || !errors.As(err, &be) || be.Code != ErrCodeNetwork || !errors.Is(err, context.Canceled) {
		t.Fatalf("Search error = %v, want network BackendError preserving context.Canceled", err)
	}
}

func TestExaBackend_AutoWithoutCredentialsIsNotConfigured(t *testing.T) {
	b := NewExaBackend(ExaModeAuto, "", 2*time.Second, "", "", 10)
	_, err := b.Search(SearchOptions{Query: "test"})
	if err == nil || !strings.Contains(err.Error(), "exa not configured (need API key or MCP URL)") {
		t.Fatalf("expected not-configured error, got %v", err)
	}
}

func TestExaBackend_MCP(t *testing.T) {
	var callCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		method, _ := req["method"].(string)

		if method == "initialize" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result": map[string]interface{}{
					"protocolVersion": "2024-11-05",
				},
			})
			return
		}
		if method == "tools/call" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result": map[string]interface{}{
					"structuredContent": map[string]interface{}{
						"results": []map[string]string{{
							"title": "Exa MCP",
							"url":   "https://exa.example/mcp",
							"text":  "from mcp",
						}},
					},
				},
			})
			return
		}

		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	b := NewExaBackend(ExaModeMCP, "", 2*time.Second, server.URL, "exa-web-search", 10)
	results, err := b.Search(SearchOptions{Query: "test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Title != "Exa MCP" {
		t.Fatalf("unexpected result title: %s", results[0].Title)
	}
	if callCount < 1 {
		t.Fatal("expected at least one MCP call")
	}
}

func TestExaBackend_AutoFallsBackToMCP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		method, _ := req["method"].(string)
		if method == "initialize" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req["id"], "result": map[string]interface{}{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      req["id"],
			"result": map[string]interface{}{
				"content": []map[string]string{{
					"type": "text",
					"text": "- [Fallback](https://exa.example/fallback)",
				}},
			},
		})
	}))
	defer server.Close()

	b := NewExaBackend(ExaModeAuto, "", 2*time.Second, server.URL, "exa-web-search", 10)
	results, err := b.Search(SearchOptions{Query: "test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 1 || results[0].URL != "https://exa.example/fallback" {
		t.Fatalf("unexpected fallback results: %#v", results)
	}
}

// TestExaAPIRequestBodyCarriesTypeAndNumResults asserts the exact JSON the Exa
// API receives: type "fast" with numResults and cached highlights.
func TestExaAPIRequestBodyCarriesTypeAndNumResults(t *testing.T) {
	var got map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]string{}})
	}))
	defer srv.Close()
	b := NewExaBackend(ExaModeAPI, "key", time.Second, "", "", 10)
	b.BaseURL = srv.URL
	if _, err := b.Search(SearchOptions{Query: "Postgres OR MariaDB", NumResults: 7}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got["type"] != "fast" {
		t.Errorf("type = %v, want fast", got["type"])
	}
	if got["numResults"] != float64(7) {
		t.Errorf("numResults = %v, want 7", got["numResults"])
	}
	if got["query"] != "Postgres OR MariaDB" {
		t.Errorf("query = %v, want case preserved", got["query"])
	}
	if _, present := got["contents"]; !present {
		t.Error("contents missing from request body; cached highlights should be requested")
	}
}

// TestConfiguredPoolExaUsesOwnTimeout asserts EXA_TIMEOUT_SECONDS reaches the
// Exa backend only; every other provider keeps the shared timeout.
func TestConfiguredPoolExaUsesOwnTimeout(t *testing.T) {
	providers, _, err := ConfiguredPool(5*time.Second, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, p := range providers {
		seen[p.Name()] = true
		if exa, ok := p.(*ExaBackend); ok {
			if exa.Timeout != 2*time.Second || exa.client.Timeout != 2*time.Second {
				t.Errorf("exa timeout = %v / client %v, want 2s", exa.Timeout, exa.client.Timeout)
			}
		}
		if br, ok := p.(*BraveBackend); ok && br.client.Timeout != 5*time.Second {
			t.Errorf("brave client timeout = %v, want shared 5s", br.client.Timeout)
		}
	}
	if !seen["exa"] || !seen["brave"] {
		t.Fatalf("pool missing exa/brave: %v", seen)
	}
	providers, _, _ = ConfiguredPool(5*time.Second, 0)
	for _, p := range providers {
		if exa, ok := p.(*ExaBackend); ok && exa.Timeout != 5*time.Second {
			t.Errorf("exa timeout with no override = %v, want shared 5s", exa.Timeout)
		}
	}
}

func TestExaRequestAsksForCachedHighlights(t *testing.T) {
	var body map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]interface{}{}})
	}))
	defer server.Close()

	b := NewExaBackend(ExaModeAPI, "test-key", 2*time.Second, "", "", 10)
	b.BaseURL = server.URL

	if _, err := b.Search(SearchOptions{Query: "q"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body["type"] != "fast" {
		t.Errorf("type = %v, want fast", body["type"])
	}
	// maxAgeHours belongs to ContentsOptions; a top-level field is ignored by the
	// API, so the wire shape must be asserted on a raw map, never on our struct.
	if _, present := body["maxAgeHours"]; present {
		t.Error("maxAgeHours must not be sent at the top level; the API ignores it there")
	}
	contents, ok := body["contents"].(map[string]interface{})
	if !ok {
		t.Fatalf("contents missing or not an object: %v", body["contents"])
	}
	if got := contents["maxAgeHours"]; got != float64(exaMaxAgeHoursCachedOnly) {
		t.Errorf("contents.maxAgeHours = %v, want %d", got, exaMaxAgeHoursCachedOnly)
	}
	highlights, ok := contents["highlights"].(map[string]interface{})
	if !ok {
		t.Fatalf("contents.highlights missing or not an object: %v", contents["highlights"])
	}
	if got := highlights["maxCharacters"]; got != float64(exaHighlightMaxCharacters) {
		t.Errorf("contents.highlights.maxCharacters = %v, want %d", got, exaHighlightMaxCharacters)
	}
}

func TestExaContentFromHighlights(t *testing.T) {
	cases := []struct {
		name        string
		result      map[string]interface{}
		wantContent string
	}{
		{"first non-blank highlight wins", map[string]interface{}{"highlights": []string{"", "  ", "the answer"}, "text": "full text"}, "the answer"},
		{"blank highlights fall back to text", map[string]interface{}{"highlights": []string{}, "text": "full text", "summary": "s"}, "full text"},
		{"blank text falls back to summary", map[string]interface{}{"highlights": []string{}, "text": "", "summary": "s"}, "s"},
		{"all absent yields empty content", map[string]interface{}{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				res := tc.result
				res["title"] = "T"
				res["url"] = "https://exa.example/x"
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]interface{}{res}})
			}))
			defer server.Close()

			b := NewExaBackend(ExaModeAPI, "test-key", 2*time.Second, "", "", 10)
			b.BaseURL = server.URL

			results, err := b.Search(SearchOptions{Query: "q"})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(results) != 1 {
				t.Fatalf("expected 1 result, got %d", len(results))
			}
			if results[0].Content != tc.wantContent {
				t.Errorf("content = %q, want %q", results[0].Content, tc.wantContent)
			}
		})
	}
}
