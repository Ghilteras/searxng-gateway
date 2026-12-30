package backends

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestJinaNameAvailability(t *testing.T) {
	for _, tc := range []struct {
		key  string
		want bool
	}{{"key", true}, {"  ", false}} {
		b := NewJinaBackend(tc.key, 0)
		if b.Name() != "jina" || b.IsAvailable() != tc.want {
			t.Fatalf("name=%q available=%v", b.Name(), b.IsAvailable())
		}
	}
}

func TestJinaRequestAndResultMapping(t *testing.T) {
	query := "hello world/?"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("q") != query || r.URL.RawQuery != "q="+url.QueryEscape(query) {
			t.Errorf("request=%s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("X-Respond-With") != "no-content" || r.Header.Get("X-Site") != "https://example.com" {
			t.Errorf("headers=%v", r.Header)
		}
		_, _ = w.Write([]byte(`{"data":[{"title":"one","url":"https://one","description":"preferred","content":"ignored"},{"title":"two","url":"https://two","content":"fallback"}]}`))
	}))
	defer srv.Close()
	b := NewJinaBackend("secret", time.Second)
	b.BaseURL = srv.URL
	got, err := b.Search(SearchOptions{Query: query, Site: "example.com", NumResults: 2})
	if err != nil || len(got) != 2 || got[0].Content != "preferred" || got[1].Content != "fallback" || got[0].Engine != "jina" || !reflect.DeepEqual(got[0].Engines, []string{"jina"}) {
		t.Fatalf("results=%+v err=%v", got, err)
	}
}

func TestJinaContentTruncatesRunesAndLocalLimit(t *testing.T) {
	content := strings.Repeat("界", 501)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"content":"` + content + `"},{"content":"second"}]}`))
	}))
	defer srv.Close()
	b := NewJinaBackend("k", time.Second)
	b.BaseURL = srv.URL
	got, err := b.Search(SearchOptions{Query: "q", NumResults: 1})
	if err != nil || len(got) != 1 || utf8.RuneCountInString(got[0].Content) != 500 || !utf8.ValidString(got[0].Content) {
		t.Fatalf("results=%d err=%v runes=%d", len(got), err, utf8.RuneCountInString(got[0].Content))
	}
}

func TestJinaEmptyAndInvalidData(t *testing.T) {
	for _, tc := range []struct {
		body    string
		invalid bool
	}{{`{"data":[]}`, false}, {`{}`, true}, {`{"data":null}`, true}, {`{`, true}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
		b := NewJinaBackend("k", time.Second)
		b.BaseURL = srv.URL
		got, err := b.Search(SearchOptions{Query: "q"})
		srv.Close()
		if tc.invalid {
			assertBackendCode(t, err, ErrCodeInvalidResponse)
		} else if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("results=%v err=%v", got, err)
		}
	}
}

func TestJinaStatusMapping(t *testing.T) {
	for _, tc := range []struct {
		status, code int
		reason       string
	}{{402, 402, UnavailabilityQuotaExhausted}, {401, ErrCodeAuth, UnavailabilityCredentialsRejected}, {403, ErrCodeAuth, ""}, {429, ErrCodeRateLimit, ""}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte("private vendor text"))
		}))
		b := NewJinaBackend("k", time.Second)
		b.BaseURL = srv.URL
		_, err := b.Search(SearchOptions{Query: "q"})
		srv.Close()
		var be *BackendError
		if !errors.As(err, &be) || be.Code != tc.code || be.UnavailabilityReason != tc.reason {
			t.Fatalf("status=%d error=%#v", tc.status, err)
		}
	}
}

func TestJinaCancellationWrapsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := NewJinaBackend("k", time.Second)
	b.BaseURL = "http://127.0.0.1:1"
	_, err := b.Search(SearchOptions{Query: "q", Context: ctx})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error does not wrap context.Canceled: %v", err)
	}
}
