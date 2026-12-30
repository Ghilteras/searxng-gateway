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

// LinkupBackend implements SearchBackend for the Linkup Web Search API.
// Request/response schema:
// https://docs.linkup.so/pages/documentation/api-reference/endpoint/post-search
type LinkupBackend struct {
	APIKey  string
	Timeout time.Duration
	BaseURL string // overridable for testing
	client  *http.Client
}

const (
	linkupDepth       = "standard"
	linkupOutputType  = "searchResults"
	linkupDefaultHits = 10
	linkupMaxResults  = 20
)

// NewLinkupBackend creates a new Linkup Search backend.
func NewLinkupBackend(apiKey string, timeout time.Duration) *LinkupBackend {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &LinkupBackend{
		APIKey:  apiKey,
		Timeout: timeout,
		BaseURL: "https://api.linkup.so/v1/search",
		client:  &http.Client{Timeout: timeout},
	}
}

func (l *LinkupBackend) Name() string      { return "linkup" }
func (l *LinkupBackend) IsAvailable() bool { return strings.TrimSpace(l.APIKey) != "" }

type linkupAPIRequest struct {
	Query      string `json:"q"`
	Depth      string `json:"depth"`
	OutputType string `json:"outputType"`
	MaxResults int    `json:"maxResults"`
}

type linkupAPIResult struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	Content string `json:"content"`
}

type linkupAPIResponse struct {
	Results *[]linkupAPIResult `json:"results"`
}

func (l *LinkupBackend) Search(opts SearchOptions) ([]SearchResult, error) {
	if !l.IsAvailable() {
		return nil, &BackendError{Backend: l.Name(), Err: fmt.Errorf("linkup API key not configured"), Code: ErrCodeUnavailable}
	}
	query := opts.Query
	if opts.Site != "" {
		query = fmt.Sprintf("site:%s %s", opts.Site, query)
	}
	count := opts.NumResults
	if count <= 0 {
		count = linkupDefaultHits
	}
	if count > linkupMaxResults {
		count = linkupMaxResults
	}
	payload, err := json.Marshal(linkupAPIRequest{
		Query:      query,
		Depth:      linkupDepth,
		OutputType: linkupOutputType,
		MaxResults: count,
	})
	if err != nil {
		return nil, &BackendError{Backend: l.Name(), Err: err, Code: ErrCodeInvalidResponse}
	}
	req, err := http.NewRequestWithContext(searchContext(opts), http.MethodPost, l.BaseURL, bytes.NewReader(payload))
	if err != nil {
		return nil, &BackendError{Backend: l.Name(), Err: fmt.Errorf("failed to create request: %w", err), Code: ErrCodeNetwork}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+l.APIKey)
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, &BackendError{Backend: l.Name(), Err: fmt.Errorf("request failed: %w", err), Code: ErrCodeNetwork}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &BackendError{Backend: l.Name(), Err: fmt.Errorf("failed to read response: %w", err), Code: ErrCodeInvalidResponse}
	}
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return nil, (&BackendError{Backend: l.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", resp.StatusCode), Code: ErrCodeAuth}).WithUnavailabilityReason(UnavailabilityCredentialsRejected)
		case http.StatusForbidden:
			return nil, &BackendError{Backend: l.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", resp.StatusCode), Code: ErrCodeAuth}
		case http.StatusPaymentRequired:
			return nil, (&BackendError{Backend: l.Name(), Err: fmt.Errorf("payment required (HTTP %d)", resp.StatusCode), Code: http.StatusPaymentRequired}).WithUnavailabilityReason(UnavailabilityQuotaExhausted)
		case http.StatusTooManyRequests:
			return nil, &BackendError{Backend: l.Name(), Err: fmt.Errorf("rate limited (HTTP %d)", resp.StatusCode), Code: ErrCodeRateLimit}
		default:
			return nil, &BackendError{Backend: l.Name(), Err: fmt.Errorf("HTTP %d", resp.StatusCode), Code: resp.StatusCode}
		}
	}
	var parsed linkupAPIResponse
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Results == nil {
		return nil, &BackendError{Backend: l.Name(), Err: fmt.Errorf("invalid JSON response"), Code: ErrCodeInvalidResponse}
	}
	results := make([]SearchResult, 0, len(*parsed.Results))
	for _, r := range *parsed.Results {
		if r.Type != "" && r.Type != "text" {
			continue
		}
		results = append(results, SearchResult{
			Title:   r.Name,
			URL:     r.URL,
			Content: r.Content,
			Engine:  l.Name(),
			Engines: []string{l.Name()},
		})
	}
	return results, nil
}
