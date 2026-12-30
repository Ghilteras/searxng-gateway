package backends

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestFirecrawlNameAvailability(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		allow bool
		want  bool
	}{{"key", "k", false, true}, {"keyless allowed", "", true, true}, {"unconfigured", "", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewFirecrawlBackend(tc.key, 0, tc.allow)
			if b.Name() != "firecrawl" || b.IsAvailable() != tc.want {
				t.Fatalf("name=%q available=%v", b.Name(), b.IsAvailable())
			}
		})
	}
}

func TestFirecrawlSearchSuccessAndHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("request method/header = %s / %q", r.Method, r.Header.Get("Authorization"))
		}
		var body firecrawlRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Query != "site:example.com cats" || body.Limit != 1 || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
			t.Errorf("request = %#v headers=%v", body, r.Header)
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"web":[{"title":"Title","url":"https://example.com","description":"Snippet"},{"title":"ignored"}]}}`))
	}))
	defer srv.Close()
	b := NewFirecrawlBackend("secret", time.Second, true)
	b.BaseURL = srv.URL
	got, err := b.Search(SearchOptions{Query: "cats", Site: "example.com", NumResults: 1})
	if err != nil || len(got) != 1 || got[0].Title != "Title" || got[0].URL != "https://example.com" || got[0].Content != "Snippet" || got[0].Engine != "firecrawl" || !reflect.DeepEqual(got[0].Engines, []string{"firecrawl"}) {
		t.Fatalf("results=%+v err=%v", got, err)
	}
}

func TestFirecrawlKeylessOmitsAuthorization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			t.Errorf("Authorization unexpectedly present: %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"web":[]}}`))
	}))
	defer srv.Close()
	b := NewFirecrawlBackend("", time.Second, true)
	b.BaseURL = srv.URL
	if got, err := b.Search(SearchOptions{Query: "q"}); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("results=%v err=%v", got, err)
	}
}

func TestFirecrawlStatusMappingAndNoAnonymousRetry(t *testing.T) {
	for _, tc := range []struct {
		status int
		key    string
		allow  bool
		code   int
		reason string
	}{{402, "k", false, 402, UnavailabilityQuotaExhausted}, {429, "k", false, ErrCodeRateLimit, ""}, {401, "k", true, ErrCodeAuth, UnavailabilityCredentialsRejected}, {401, "", true, ErrCodeAuth, ""}, {403, "k", false, ErrCodeAuth, ""}} {
		t.Run(http.StatusText(tc.status)+tc.key, func(t *testing.T) {
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if tc.key != "" && r.Header.Get("Authorization") != "Bearer "+tc.key {
					t.Errorf("Authorization=%q", r.Header.Get("Authorization"))
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("vendor details must not leak"))
			}))
			defer srv.Close()
			b := NewFirecrawlBackend(tc.key, time.Second, tc.allow)
			b.BaseURL = srv.URL
			_, err := b.Search(SearchOptions{Query: "q"})
			var be *BackendError
			if !errors.As(err, &be) || be.Code != tc.code || be.UnavailabilityReason != tc.reason {
				t.Fatalf("error=%#v", err)
			}
			if requests != 1 || strings.Contains(err.Error(), "vendor details must not leak") {
				t.Fatalf("requests=%d error=%v", requests, err)
			}
		})
	}
}

func TestFirecrawlInvalidAndEmptyResponses(t *testing.T) {
	for _, body := range []string{`{`, `{"success":false,"data":{"web":[]}}`, `{"success":true,"data":{}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		b := NewFirecrawlBackend("k", time.Second, false)
		b.BaseURL = srv.URL
		_, err := b.Search(SearchOptions{Query: "q"})
		srv.Close()
		assertBackendCode(t, err, ErrCodeInvalidResponse)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"web":[]}}`))
	}))
	defer srv.Close()
	b := NewFirecrawlBackend("k", time.Second, false)
	b.BaseURL = srv.URL
	if got, err := b.Search(SearchOptions{Query: "q"}); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("results=%v err=%v", got, err)
	}
}

func TestFirecrawlCancellationWrapsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := NewFirecrawlBackend("k", time.Second, false)
	b.BaseURL = "http://127.0.0.1:1"
	_, err := b.Search(SearchOptions{Query: "q", Context: ctx})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error does not wrap context.Canceled: %v", err)
	}
}
