package backends

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	brave "sx/internal/brave"
)

// BraveBackend implements SearchBackend for Brave Search API
type BraveBackend struct {
	APIKey  string
	Timeout time.Duration
	BaseURL string // overridable for testing
	client  *http.Client
}

// NewBraveBackend creates a new Brave Search backend
func NewBraveBackend(apiKey string, timeout time.Duration) *BraveBackend {
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	return &BraveBackend{
		APIKey:  apiKey,
		Timeout: timeout,
		BaseURL: "https://api.search.brave.com/res/v1/web/search",
		client: &http.Client{
			Timeout: timeout,
		},
	}
}

// Name returns the backend identifier
func (b *BraveBackend) Name() string {
	return "brave"
}

// IsAvailable checks if Brave API key is configured
func (b *BraveBackend) IsAvailable() bool {
	return b.APIKey != ""
}

// braveSearchResponse matches Brave Search API response structure
type braveSearchResponse struct {
	Query braveQuery      `json:"query"`
	Web   braveWebResults `json:"web"`
}

type braveQuery struct {
	Original string `json:"original"`
}

type braveWebResults struct {
	Results []braveResult `json:"results"`
}

type braveResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Age         string `json:"age,omitempty"`
}

type braveErrorEnvelope struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func braveErrorCode(body []byte) string {
	var env braveErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	return env.Error.Code
}

// Search performs a search against Brave Search API
func (b *BraveBackend) Search(opts SearchOptions) ([]SearchResult, error) {
	if !b.IsAvailable() {
		return nil, &BackendError{
			Backend: b.Name(),
			Err:     fmt.Errorf("brave API key not configured"),
			Code:    ErrCodeUnavailable,
		}
	}

	// Build URL
	baseURL := b.BaseURL
	params := url.Values{}
	params.Set("q", opts.Query)

	// Set result count (max 20)
	count := opts.NumResults
	if count <= 0 || count > 20 {
		count = 10
	}
	params.Set("count", fmt.Sprintf("%d", count))

	// Offset for pagination
	if opts.PageNo > 1 {
		offset := (opts.PageNo - 1) * count
		params.Set("offset", fmt.Sprintf("%d", offset))
	}

	// Safe search
	safeSearch := "moderate"
	switch opts.SafeSearch {
	case "none":
		safeSearch = "off"
	case "strict":
		safeSearch = "strict"
	}
	params.Set("safesearch", safeSearch)

	// Filter by site
	if opts.Site != "" {
		params.Set("site", opts.Site)
	}

	reqURL := baseURL + "?" + params.Encode()

	req, err := http.NewRequestWithContext(searchContext(opts), "GET", reqURL, nil)
	if err != nil {
		return nil, &BackendError{
			Backend: b.Name(),
			Err:     fmt.Errorf("failed to create request: %w", err),
			Code:    ErrCodeNetwork,
		}
	}

	// Add headers
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", b.APIKey)

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, &BackendError{
			Backend: b.Name(),
			Err:     fmt.Errorf("request failed: %w", err),
			Code:    ErrCodeNetwork,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	// Emit rate-limit Prometheus gauges from response headers.
	brave.ObserveRateLimitHeaders(resp.Header)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &BackendError{
			Backend: b.Name(),
			Err:     fmt.Errorf("failed to read response: %w", err),
			Code:    ErrCodeInvalidResponse,
		}
	}

	if resp.StatusCode != http.StatusOK {
		code := resp.StatusCode
		switch code {
		case http.StatusUnauthorized:
			return nil, (&BackendError{
				Backend: b.Name(),
				Err:     fmt.Errorf("authentication failed (HTTP %d)", code),
				Code:    ErrCodeAuth,
			}).WithUnavailabilityReason(UnavailabilityCredentialsRejected)
		case http.StatusForbidden:
			return nil, &BackendError{Backend: b.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", code), Code: ErrCodeAuth}
		case http.StatusUnprocessableEntity:
			if braveErrorCode(body) == "SUBSCRIPTION_TOKEN_INVALID" {
				return nil, (&BackendError{Backend: b.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", code), Code: ErrCodeAuth}).WithUnavailabilityReason(UnavailabilityCredentialsRejected)
			}
		case 429:
			if braveErrorCode(body) == "QUOTA_LIMITED" {
				backendErr := (&BackendError{
					Backend: b.Name(),
					Err:     fmt.Errorf("plan quota exhausted (HTTP %d)", code),
					Code:    code,
				}).WithUnavailabilityReason(UnavailabilityQuotaExhausted)
				if delay, ok := brave.MonthlyResetDelay(resp.Header); ok {
					backendErr.RetryAfter = delay
				}
				return nil, backendErr
			}
			return nil, &BackendError{
				Backend: b.Name(),
				Err:     fmt.Errorf("rate limited (HTTP %d)", code),
				Code:    ErrCodeRateLimit,
			}
		case http.StatusPaymentRequired:
			errorCode := braveErrorCode(body)
			if errorCode == "CREDIT_EXHAUSTED" || errorCode == "USAGE_LIMIT_EXCEEDED" {
				return nil, (&BackendError{Backend: b.Name(), Err: fmt.Errorf("plan usage limit exceeded (HTTP %d)", code), Code: code}).WithUnavailabilityReason(UnavailabilityQuotaExhausted)
			}
			return nil, &BackendError{Backend: b.Name(), Err: fmt.Errorf("HTTP %d", code), Code: code}
		default:
			return nil, &BackendError{Backend: b.Name(), Err: fmt.Errorf("HTTP %d", code), Code: code}
		}
		return nil, &BackendError{Backend: b.Name(), Err: fmt.Errorf("HTTP %d", code), Code: code}
	}

	var braveResp braveSearchResponse
	if err := json.Unmarshal(body, &braveResp); err != nil {
		return nil, &BackendError{
			Backend: b.Name(),
			Err:     fmt.Errorf("invalid JSON response"),
			Code:    ErrCodeInvalidResponse,
		}
	}

	// Convert Brave results to SearchResult
	results := make([]SearchResult, len(braveResp.Web.Results))
	for i, r := range braveResp.Web.Results {
		results[i] = SearchResult{
			Title:   r.Title,
			URL:     r.URL,
			Content: r.Description,
			Engine:  b.Name(),
			Engines: []string{b.Name()},
		}
	}

	return results, nil
}
