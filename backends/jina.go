package backends

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type JinaBackend struct {
	APIKey  string
	Timeout time.Duration
	BaseURL string
	client  *http.Client
}

func NewJinaBackend(apiKey string, timeout time.Duration) *JinaBackend {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &JinaBackend{APIKey: apiKey, Timeout: timeout, BaseURL: "https://s.jina.ai", client: &http.Client{Timeout: timeout}}
}

func (j *JinaBackend) Name() string { return "jina" }
func (j *JinaBackend) IsAvailable() bool {
	return strings.TrimSpace(j.APIKey) != ""
}

type jinaResponse struct {
	Code   int           `json:"code"`
	Status int           `json:"status"`
	Data   *[]jinaResult `json:"data"`
}

type jinaResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Content     string `json:"content"`
}

func (j *JinaBackend) Search(opts SearchOptions) ([]SearchResult, error) {
	if !j.IsAvailable() {
		return nil, &BackendError{Backend: j.Name(), Err: fmt.Errorf("jina API key not configured"), Code: ErrCodeUnavailable}
	}
	endpoint := strings.TrimRight(j.BaseURL, "/") + "/?q=" + url.QueryEscape(opts.Query)
	req, err := http.NewRequestWithContext(searchContext(opts), http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &BackendError{Backend: j.Name(), Err: fmt.Errorf("failed to create request: %w", err), Code: ErrCodeNetwork}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+j.APIKey)
	req.Header.Set("X-Respond-With", "no-content")
	if opts.Site != "" {
		site := opts.Site
		if !strings.Contains(site, "://") {
			site = "https://" + site
		}
		req.Header.Set("X-Site", site)
	}
	resp, err := j.client.Do(req)
	if err != nil {
		return nil, &BackendError{Backend: j.Name(), Err: fmt.Errorf("request failed: %w", err), Code: ErrCodeNetwork}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &BackendError{Backend: j.Name(), Err: fmt.Errorf("failed to read response: %w", err), Code: ErrCodeInvalidResponse}
	}
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusPaymentRequired:
			return nil, (&BackendError{Backend: j.Name(), Err: fmt.Errorf("account credits exhausted (HTTP %d)", resp.StatusCode), Code: http.StatusPaymentRequired}).WithUnavailabilityReason(UnavailabilityQuotaExhausted)
		case http.StatusUnauthorized:
			return nil, (&BackendError{Backend: j.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", resp.StatusCode), Code: ErrCodeAuth}).WithUnavailabilityReason(UnavailabilityCredentialsRejected)
		case http.StatusForbidden:
			return nil, &BackendError{Backend: j.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", resp.StatusCode), Code: ErrCodeAuth}
		case http.StatusTooManyRequests:
			return nil, &BackendError{Backend: j.Name(), Err: fmt.Errorf("rate limited (HTTP %d)", resp.StatusCode), Code: ErrCodeRateLimit}
		default:
			return nil, &BackendError{Backend: j.Name(), Err: fmt.Errorf("HTTP %d", resp.StatusCode), Code: resp.StatusCode}
		}
	}
	var parsed jinaResponse
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Data == nil {
		return nil, &BackendError{Backend: j.Name(), Err: fmt.Errorf("invalid JSON response"), Code: ErrCodeInvalidResponse}
	}
	limit := opts.NumResults
	results := make([]SearchResult, 0, len(*parsed.Data))
	for _, r := range *parsed.Data {
		content := r.Description
		if content == "" {
			runes := []rune(r.Content)
			if len(runes) > 500 {
				runes = runes[:500]
			}
			content = string(runes)
		}
		results = append(results, SearchResult{Title: r.Title, URL: r.URL, Content: content, Engine: j.Name(), Engines: []string{j.Name()}})
		if limit > 0 && len(results) >= limit {
			break
		}
	}
	return results, nil
}
