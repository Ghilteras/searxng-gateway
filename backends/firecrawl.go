package backends

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type FirecrawlBackend struct {
	APIKey       string
	AllowKeyless bool
	Timeout      time.Duration
	BaseURL      string
	client       *http.Client
}

func NewFirecrawlBackend(apiKey string, timeout time.Duration, allowKeyless bool) *FirecrawlBackend {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &FirecrawlBackend{APIKey: apiKey, AllowKeyless: allowKeyless, Timeout: timeout, BaseURL: "https://api.firecrawl.dev/v2/search", client: &http.Client{Timeout: timeout}}
}

func (f *FirecrawlBackend) Name() string { return "firecrawl" }
func (f *FirecrawlBackend) IsAvailable() bool {
	return strings.TrimSpace(f.APIKey) != "" || f.AllowKeyless
}

type firecrawlRequest struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

type firecrawlResponse struct {
	Success *bool `json:"success"`
	Data    *struct {
		Web *[]firecrawlResult `json:"web"`
	} `json:"data"`
}

type firecrawlResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

func (f *FirecrawlBackend) Search(opts SearchOptions) ([]SearchResult, error) {
	if !f.IsAvailable() {
		return nil, &BackendError{Backend: f.Name(), Err: fmt.Errorf("firecrawl API key not configured"), Code: ErrCodeUnavailable}
	}
	query := opts.Query
	if opts.Site != "" {
		query = fmt.Sprintf("site:%s %s", opts.Site, query)
	}
	limit := opts.NumResults
	if limit <= 0 {
		limit = 10
	}
	payload, err := json.Marshal(firecrawlRequest{Query: query, Limit: limit})
	if err != nil {
		return nil, &BackendError{Backend: f.Name(), Err: err, Code: ErrCodeInvalidResponse}
	}
	req, err := http.NewRequestWithContext(searchContext(opts), http.MethodPost, f.BaseURL, bytes.NewReader(payload))
	if err != nil {
		return nil, &BackendError{Backend: f.Name(), Err: fmt.Errorf("failed to create request: %w", err), Code: ErrCodeNetwork}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	keyConfigured := strings.TrimSpace(f.APIKey) != ""
	if keyConfigured {
		req.Header.Set("Authorization", "Bearer "+f.APIKey)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, &BackendError{Backend: f.Name(), Err: fmt.Errorf("request failed: %w", err), Code: ErrCodeNetwork}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &BackendError{Backend: f.Name(), Err: fmt.Errorf("failed to read response: %w", err), Code: ErrCodeInvalidResponse}
	}
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			be := &BackendError{Backend: f.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", resp.StatusCode), Code: ErrCodeAuth}
			if keyConfigured {
				be = be.WithUnavailabilityReason(UnavailabilityCredentialsRejected)
			}
			return nil, be
		case http.StatusForbidden:
			return nil, &BackendError{Backend: f.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", resp.StatusCode), Code: ErrCodeAuth}
		case http.StatusPaymentRequired:
			return nil, (&BackendError{Backend: f.Name(), Err: fmt.Errorf("account credits exhausted (HTTP %d)", resp.StatusCode), Code: http.StatusPaymentRequired}).WithUnavailabilityReason(UnavailabilityQuotaExhausted)
		case http.StatusTooManyRequests:
			return nil, &BackendError{Backend: f.Name(), Err: fmt.Errorf("rate limited (HTTP %d)", resp.StatusCode), Code: ErrCodeRateLimit}
		default:
			return nil, &BackendError{Backend: f.Name(), Err: fmt.Errorf("HTTP %d", resp.StatusCode), Code: resp.StatusCode}
		}
	}
	var parsed firecrawlResponse
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Success == nil || !*parsed.Success || parsed.Data == nil || parsed.Data.Web == nil {
		return nil, &BackendError{Backend: f.Name(), Err: fmt.Errorf("invalid JSON response"), Code: ErrCodeInvalidResponse}
	}
	results := make([]SearchResult, 0, len(*parsed.Data.Web))
	for _, r := range *parsed.Data.Web {
		results = append(results, SearchResult{Title: r.Title, URL: r.URL, Content: r.Description, Engine: f.Name(), Engines: []string{f.Name()}})
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}
