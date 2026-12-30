package backends

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

type tavilyReadErrorBody struct {
	closed bool
}

func (b *tavilyReadErrorBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (b *tavilyReadErrorBody) Close() error {
	b.closed = true
	return nil
}

type tavilyRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f tavilyRoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestTavilyInvalidJSONDoesNotExposePayload(t *testing.T) {
	const marker = "9182736450918273645"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"score":` + marker + `e999}]}`))
	}))
	defer srv.Close()
	b := NewTavilyBackend("key", time.Second, "basic", false, false)
	b.BaseURL = srv.URL
	_, err := b.Search(SearchOptions{Query: "q"})
	be, ok := err.(*BackendError)
	if !ok || be.Code != ErrCodeInvalidResponse {
		t.Fatalf("error = %v; want ErrCodeInvalidResponse", err)
	}
	if be.UnavailabilityReason != "" {
		t.Fatalf("UnavailabilityReason = %q, want empty", be.UnavailabilityReason)
	}
	if strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "invalid JSON response") {
		t.Fatalf("error = %v; want safe JSON error without payload", err)
	}
}

func TestTavilyErrorDoesNotExposeVendorBody(t *testing.T) {
	const vendorBody = "VENDOR_PRIVATE_TAVILY_BODY_91d7"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(vendorBody))
	}))
	defer srv.Close()
	b := NewTavilyBackend("key", time.Second, "basic", false, false)
	b.BaseURL = srv.URL
	_, err := b.Search(SearchOptions{Query: "q"})
	if err == nil || strings.Contains(err.Error(), vendorBody) {
		t.Fatalf("error = %v; vendor response body must not be exposed", err)
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("error = %v; want safe HTTP status", err)
	}
}

func TestTavilyBackend_Name(t *testing.T) {
	b := NewTavilyBackend("key", 10*time.Second, "basic", false, false)
	if b.Name() != "tavily" {
		t.Errorf("expected 'tavily', got %q", b.Name())
	}
}

func TestTavilyBackend_IsAvailable(t *testing.T) {
	tests := []struct {
		apiKey string
		want   bool
	}{
		{"", false},
		{"tvly-xxx", true},
	}
	for _, tt := range tests {
		b := NewTavilyBackend(tt.apiKey, 10*time.Second, "basic", false, false)
		if got := b.IsAvailable(); got != tt.want {
			t.Errorf("IsAvailable(%q) = %v, want %v", tt.apiKey, got, tt.want)
		}
	}
}

func TestTavilyBackend_Defaults(t *testing.T) {
	b := NewTavilyBackend("key", 0, "", false, false)
	if b.Timeout != 15*time.Second {
		t.Errorf("expected default timeout 15s, got %v", b.Timeout)
	}
	if b.SearchDepth != "basic" {
		t.Errorf("expected default search_depth 'basic', got %q", b.SearchDepth)
	}
}

func TestTavilyBackend_Search_Unavailable(t *testing.T) {
	b := NewTavilyBackend("", 10*time.Second, "basic", false, false)
	_, err := b.Search(SearchOptions{Query: "test"})
	if err == nil {
		t.Fatal("expected error for unavailable backend")
	}
	backendErr, ok := err.(*BackendError)
	if !ok {
		t.Fatalf("expected BackendError, got %T", err)
	}
	if backendErr.Code != ErrCodeUnavailable {
		t.Errorf("expected ErrCodeUnavailable, got %d", backendErr.Code)
	}
}

func newTestTavilyBackend(serverURL, apiKey, depth string, rawContent, answer bool) *TavilyBackend {
	return &TavilyBackend{
		APIKey:            apiKey,
		Timeout:           10 * time.Second,
		SearchDepth:       depth,
		IncludeRawContent: rawContent,
		IncludeAnswer:     answer,
		BaseURL:           serverURL,
		client:            &http.Client{Timeout: 10 * time.Second},
	}
}

func TestTavilyBackend_Search_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify method
		if r.Method != "POST" {
			t.Errorf("expected POST, got %s", r.Method)
		}

		// Verify auth
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		// Parse request body
		body, _ := io.ReadAll(r.Body)
		var req tavilyRequest
		_ = json.Unmarshal(body, &req)

		if req.Query != "golang" {
			t.Errorf("expected query 'golang', got %q", req.Query)
		}
		if req.SearchDepth != "basic" {
			t.Errorf("expected search_depth 'basic', got %q", req.SearchDepth)
		}

		resp := tavilyResponse{
			Query:        "golang",
			Answer:       "Go is a programming language",
			ResponseTime: 0.5,
			Results: []tavilyResult{
				{Title: "Go Dev", URL: "https://go.dev", Content: "Official Go site", Score: 0.95},
				{Title: "Go Wiki", URL: "https://wiki.com/go", Content: "Go language wiki", Score: 0.85},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	b := newTestTavilyBackend(server.URL, "test-key", "basic", false, false)
	results, err := b.Search(SearchOptions{Query: "golang", NumResults: 5})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if results[0].Title != "Go Dev" {
		t.Errorf("expected 'Go Dev', got %q", results[0].Title)
	}
	if results[0].URL != "https://go.dev" {
		t.Errorf("expected 'https://go.dev', got %q", results[0].URL)
	}
	if results[0].Content != "Official Go site" {
		t.Errorf("expected 'Official Go site', got %q", results[0].Content)
	}
	if results[0].Engine != "tavily" {
		t.Errorf("expected engine 'tavily', got %q", results[0].Engine)
	}
}

func TestTavilyBackend_Search_WithRawContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req tavilyRequest
		_ = json.Unmarshal(body, &req)

		if !req.IncludeRawContent {
			t.Error("expected include_raw_content to be true")
		}

		resp := tavilyResponse{
			Results: []tavilyResult{
				{
					Title:      "Test",
					URL:        "https://test.com",
					Content:    "Short snippet",
					RawContent: "Full page content with lots of text here",
					Score:      0.9,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	b := newTestTavilyBackend(server.URL, "key", "basic", true, false)
	results, err := b.Search(SearchOptions{Query: "test"})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}

	// When IncludeRawContent is true and RawContent is available, it should be used
	if results[0].Content != "Full page content with lots of text here" {
		t.Errorf("expected raw content, got %q", results[0].Content)
	}
}

func TestTavilyBackend_Search_SiteFilter(t *testing.T) {
	var capturedQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req tavilyRequest
		_ = json.Unmarshal(body, &req)
		capturedQuery = req.Query

		resp := tavilyResponse{Results: []tavilyResult{}}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	b := newTestTavilyBackend(server.URL, "key", "basic", false, false)
	_, _ = b.Search(SearchOptions{Query: "test", Site: "example.com"})

	if capturedQuery != "site:example.com test" {
		t.Errorf("expected 'site:example.com test', got %q", capturedQuery)
	}
}

func TestTavilyBackend_Search_AuthError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail": {"error": "invalid key"}}`))
	}))
	defer server.Close()

	b := newTestTavilyBackend(server.URL, "bad-key", "basic", false, false)
	_, err := b.Search(SearchOptions{Query: "test"})
	if err == nil {
		t.Fatal("expected error")
	}
	backendErr, ok := err.(*BackendError)
	if !ok {
		t.Fatalf("expected BackendError, got %T", err)
	}
	if backendErr.Code != ErrCodeAuth {
		t.Errorf("expected ErrCodeAuth, got %d", backendErr.Code)
	}
	if backendErr.UnavailabilityReason != UnavailabilityCredentialsRejected {
		t.Errorf("UnavailabilityReason = %q, want %q", backendErr.UnavailabilityReason, UnavailabilityCredentialsRejected)
	}
}

func TestTavilyStructuralAccountStatuses(t *testing.T) {
	for _, status := range []int{432, 433} {
		t.Run("status-"+strconv.Itoa(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer server.Close()

			b := newTestTavilyBackend(server.URL, "key", "basic", false, false)
			_, err := b.Search(SearchOptions{Query: "test"})
			backendErr, ok := err.(*BackendError)
			if !ok {
				t.Fatalf("error = %T (%v), want *BackendError", err, err)
			}
			if backendErr.Code != status {
				t.Errorf("Code = %d, want original HTTP status %d", backendErr.Code, status)
			}
			if backendErr.UnavailabilityReason != UnavailabilityQuotaExhausted {
				t.Errorf("UnavailabilityReason = %q, want %q", backendErr.UnavailabilityReason, UnavailabilityQuotaExhausted)
			}
		})
	}
}

func TestTavilyAmbiguousFailuresRemainUnannotated(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   int
		url    string
	}{
		{name: "forbidden", status: http.StatusForbidden, want: ErrCodeAuth},
		{name: "rate limit", status: http.StatusTooManyRequests, want: ErrCodeRateLimit},
		{name: "capacity limited", status: 434, want: ErrCodeDegraded},
		{name: "unknown 4xx", status: http.StatusBadRequest, want: http.StatusBadRequest},
		{name: "malformed body", status: http.StatusOK, body: "not json", want: ErrCodeInvalidResponse},
		{name: "network", url: "http://127.0.0.1:1", want: ErrCodeNetwork},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := tt.url
			if url == "" {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tt.status != http.StatusOK {
						w.WriteHeader(tt.status)
					}
					_, _ = w.Write([]byte(tt.body))
				}))
				defer server.Close()
				url = server.URL
			}
			b := newTestTavilyBackend(url, "key", "basic", false, false)
			_, err := b.Search(SearchOptions{Query: "test"})
			backendErr, ok := err.(*BackendError)
			if !ok || backendErr.Code != tt.want {
				t.Fatalf("error = %T (%v), want BackendError code %d", err, err, tt.want)
			}
			if tt.status == 434 && backendErr.UnavailabilityReason != "" {
				t.Errorf("UnavailabilityReason = %q, want empty", backendErr.UnavailabilityReason)
			}
			if backendErr.UnavailabilityReason != "" {
				t.Errorf("UnavailabilityReason = %q, want empty", backendErr.UnavailabilityReason)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-release
		}))
		defer server.Close()
		b := newTestTavilyBackend(server.URL, "key", "basic", false, false)
		b.client = &http.Client{Timeout: 10 * time.Millisecond}
		_, err := b.Search(SearchOptions{Query: "test"})
		close(release)
		backendErr, ok := err.(*BackendError)
		if !ok {
			t.Fatalf("error = %T (%v), want BackendError", err, err)
		}
		if backendErr.UnavailabilityReason != "" {
			t.Errorf("UnavailabilityReason = %q, want empty", backendErr.UnavailabilityReason)
		}
	})
	t.Run("response body read failure", func(t *testing.T) {
		body := &tavilyReadErrorBody{}
		b := newTestTavilyBackend("http://tavily.test", "key", "basic", false, false)
		b.client = &http.Client{Transport: tavilyRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       body,
				Header:     make(http.Header),
			}, nil
		})}

		results, err := b.Search(SearchOptions{Query: "test"})
		if len(results) != 0 {
			t.Errorf("results = %v, want none", results)
		}
		backendErr, ok := err.(*BackendError)
		if !ok {
			t.Fatalf("error = %T (%v), want *BackendError", err, err)
		}
		if backendErr.Code != ErrCodeInvalidResponse {
			t.Errorf("Code = %d, want %d", backendErr.Code, ErrCodeInvalidResponse)
		}
		if backendErr.UnavailabilityReason != "" {
			t.Errorf("UnavailabilityReason = %q, want empty", backendErr.UnavailabilityReason)
		}
		if !body.closed {
			t.Error("response body was not closed")
		}
	})
}

func TestTavilyContextCancellationIsWrapped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := newTestTavilyBackend("http://127.0.0.1:1", "key", "basic", false, false)
	_, err := b.Search(SearchOptions{Query: "test", Context: ctx})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want wrapped context.Canceled", err)
	}
}

func TestTavilyBackend_Search_RateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`rate limited`))
	}))
	defer server.Close()

	b := newTestTavilyBackend(server.URL, "key", "basic", false, false)
	_, err := b.Search(SearchOptions{Query: "test"})
	if err == nil {
		t.Fatal("expected error")
	}
	backendErr, ok := err.(*BackendError)
	if !ok {
		t.Fatalf("expected BackendError, got %T", err)
	}
	if backendErr.Code != ErrCodeRateLimit {
		t.Errorf("expected ErrCodeRateLimit, got %d", backendErr.Code)
	}
}

func TestTavilyBackend_Search_InvalidJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json at all`))
	}))
	defer server.Close()

	b := newTestTavilyBackend(server.URL, "key", "basic", false, false)
	_, err := b.Search(SearchOptions{Query: "test"})
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestTavilyBackend_Search_NumResults(t *testing.T) {
	var capturedMaxResults int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req tavilyRequest
		_ = json.Unmarshal(body, &req)
		capturedMaxResults = req.MaxResults

		resp := tavilyResponse{Results: []tavilyResult{}}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	// Test with valid num
	b := newTestTavilyBackend(server.URL, "key", "basic", false, false)
	_, _ = b.Search(SearchOptions{Query: "test", NumResults: 7})
	if capturedMaxResults != 7 {
		t.Errorf("expected max_results=7, got %d", capturedMaxResults)
	}

	// Test with 0 (should default to 10)
	_, _ = b.Search(SearchOptions{Query: "test", NumResults: 0})
	if capturedMaxResults != 10 {
		t.Errorf("expected default max_results=10, got %d", capturedMaxResults)
	}

	// Test with >20 (should cap at 10)
	_, _ = b.Search(SearchOptions{Query: "test", NumResults: 50})
	if capturedMaxResults != 10 {
		t.Errorf("expected capped max_results=10, got %d", capturedMaxResults)
	}
}
