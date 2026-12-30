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

func TestLinkupBackend_SearchSuccess(t *testing.T) {
	var got linkupAPIRequest
	var auth, ct string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		auth = r.Header.Get("Authorization")
		ct = r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("failed to decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"type":"text","name":"Alpha","url":"https://a.example/1","content":"Alpha snippet","favicon":"https://a.example/favicon.ico"},{"type":"image","name":"Image only","url":"https://img.example/x.png"},{"type":"text","name":"Beta","url":"https://b.example/2","content":"Beta snippet"}]}`))
	}))
	defer server.Close()

	b := NewLinkupBackend("test-key", 2*time.Second)
	b.BaseURL = server.URL
	results, err := b.Search(SearchOptions{Query: "golang", NumResults: 2})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if auth != "Bearer test-key" {
		t.Errorf("Authorization = %q, want Bearer test-key", auth)
	}
	if ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 text results, got %d: %#v", len(results), results)
	}
	if results[0].Title != "Alpha" || results[0].URL != "https://a.example/1" || results[0].Content != "Alpha snippet" {
		t.Errorf("unexpected first result: %#v", results[0])
	}
	if results[0].Engine != "linkup" || len(results[0].Engines) != 1 || results[0].Engines[0] != "linkup" {
		t.Errorf("unexpected engine fields: %#v", results[0])
	}
	if got.Query != "golang" || got.Depth != "standard" || got.OutputType != "searchResults" || got.MaxResults != 2 {
		t.Errorf("unexpected request body: %#v", got)
	}
}

func TestLinkupBackend_DefaultAndClampedResults(t *testing.T) {
	var got linkupAPIRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer server.Close()

	b := NewLinkupBackend("test-key", 2*time.Second)
	b.BaseURL = server.URL
	if _, err := b.Search(SearchOptions{Query: "q"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.MaxResults != 10 {
		t.Errorf("default maxResults = %d, want 10", got.MaxResults)
	}
	if _, err := b.Search(SearchOptions{Query: "q", NumResults: 50}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.MaxResults != 20 {
		t.Errorf("clamped maxResults = %d, want 20", got.MaxResults)
	}
}

func TestLinkupBackend_SitePrefix(t *testing.T) {
	var got linkupAPIRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer server.Close()

	b := NewLinkupBackend("test-key", 2*time.Second)
	b.BaseURL = server.URL
	if _, err := b.Search(SearchOptions{Query: "test", Site: "example.com"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Query != "site:example.com test" {
		t.Errorf("query = %q, want %q", got.Query, "site:example.com test")
	}
}

func TestLinkupBackend_ErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		code   int
		reason string
	}{
		{http.StatusUnauthorized, ErrCodeAuth, UnavailabilityCredentialsRejected},
		{http.StatusForbidden, ErrCodeAuth, ""},
		{http.StatusPaymentRequired, http.StatusPaymentRequired, UnavailabilityQuotaExhausted},
		{http.StatusTooManyRequests, ErrCodeRateLimit, ""},
		{http.StatusBadRequest, http.StatusBadRequest, ""},
		{http.StatusInternalServerError, http.StatusInternalServerError, ""},
	}
	for _, tc := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
		}))
		b := NewLinkupBackend("k", 2*time.Second)
		b.BaseURL = server.URL
		_, err := b.Search(SearchOptions{Query: "q"})
		assertBackendCode(t, err, tc.code)
		var be *BackendError
		if !errors.As(err, &be) || be.UnavailabilityReason != tc.reason {
			t.Errorf("status %d UnavailabilityReason = %q, want %q", tc.status, be.UnavailabilityReason, tc.reason)
		}
		server.Close()
	}
}

func TestLinkupBackend_VendorBodyNotExposed(t *testing.T) {
	const vendorBody = "VENDOR_PRIVATE_ERROR_BODY_77a1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(vendorBody))
	}))
	defer server.Close()
	b := NewLinkupBackend("k", 2*time.Second)
	b.BaseURL = server.URL
	_, err := b.Search(SearchOptions{Query: "q"})
	if err == nil || strings.Contains(err.Error(), vendorBody) || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("error = %v; want safe HTTP 502 without vendor body", err)
	}
}

func TestLinkupBackend_InvalidJSON(t *testing.T) {
	for _, body := range []string{`not json`, `{}`, `{"results":null}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		b := NewLinkupBackend("k", 2*time.Second)
		b.BaseURL = server.URL
		_, err := b.Search(SearchOptions{Query: "q"})
		assertBackendCode(t, err, ErrCodeInvalidResponse)
		server.Close()
	}
}

func TestLinkupBackend_NetworkError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()
	b := NewLinkupBackend("k", 2*time.Second)
	b.BaseURL = url
	_, err := b.Search(SearchOptions{Query: "q"})
	assertBackendCode(t, err, ErrCodeNetwork)
}

func TestLinkupBackend_NotConfigured(t *testing.T) {
	b := NewLinkupBackend("", 2*time.Second)
	if b.IsAvailable() {
		t.Fatal("expected IsAvailable false without an API key")
	}
	_, err := b.Search(SearchOptions{Query: "q"})
	assertBackendCode(t, err, ErrCodeUnavailable)
}

func TestLinkupBackend_ContextCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"type":"text","name":"X","url":"https://x","content":"no"}]}`))
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := NewLinkupBackend("k", 2*time.Second)
	b.BaseURL = server.URL
	results, err := b.Search(SearchOptions{Query: "q", Context: ctx})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want wrapped context.Canceled", err)
	}
	if len(results) != 0 {
		t.Fatalf("expected no results, got %#v", results)
	}
}

func TestLinkupBackend_FactoryAndEligibility(t *testing.T) {
	t.Setenv("LINKUP_API_KEY", "test-key")
	b, err := NewFromEnv("linkup", 0)
	if err != nil || b.Name() != "linkup" || !b.IsAvailable() {
		t.Fatalf("NewFromEnv linkup: b=%v err=%v", b, err)
	}
	t.Setenv("LINKUP_API_KEY", "")
	keyless, err := NewFromEnv("linkup", 0)
	if err != nil || keyless.IsAvailable() {
		t.Fatalf("keyless linkup should be unavailable: keyless=%v err=%v", keyless, err)
	}
	m := NewManager()
	m.Register(keyless)
	if got := m.GetAvailable(); len(got) != 0 {
		t.Fatalf("expected no eligible backends, got %v", got)
	}
}
