package backends

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	ExaModeAuto = "auto"
	ExaModeAPI  = "api"
	ExaModeMCP  = "mcp"
)

var markdownLinkRe = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)]+)\)`)

type exaErrorEnvelope struct {
	Tag string `json:"tag"`
}

func exaQuotaTag(body []byte) bool {
	var env exaErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return false
	}
	switch env.Tag {
	case "NO_MORE_CREDITS", "API_KEY_BUDGET_EXCEEDED", "TEAM_BUDGET_EXCEEDED":
		return true
	}
	return false
}

// ExaBackend supports Exa via direct API or MCP.
type ExaBackend struct {
	Mode       string
	APIKey     string
	Timeout    time.Duration
	BaseURL    string
	MCPURL     string
	MCPTool    string
	NumResults int
	client     *http.Client
}

func NewExaBackend(mode, apiKey string, timeout time.Duration, mcpURL, mcpTool string, numResults int) *ExaBackend {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if mode == "" {
		mode = ExaModeAuto
	}
	if mcpTool == "" {
		mcpTool = "exa-web-search"
	}
	if numResults <= 0 {
		numResults = 10
	}
	return &ExaBackend{
		Mode:       mode,
		APIKey:     apiKey,
		Timeout:    timeout,
		BaseURL:    "https://api.exa.ai/search",
		MCPURL:     mcpURL,
		MCPTool:    mcpTool,
		NumResults: numResults,
		client:     &http.Client{Timeout: timeout},
	}
}

func (e *ExaBackend) Name() string {
	return "exa"
}

func (e *ExaBackend) IsAvailable() bool {
	switch e.Mode {
	case ExaModeAPI:
		return strings.TrimSpace(e.APIKey) != ""
	case ExaModeMCP:
		return strings.TrimSpace(e.MCPURL) != ""
	case ExaModeAuto:
		fallthrough
	default:
		return strings.TrimSpace(e.APIKey) != "" || strings.TrimSpace(e.MCPURL) != ""
	}
}

func (e *ExaBackend) Search(opts SearchOptions) ([]SearchResult, error) {
	query := opts.Query
	if opts.Site != "" {
		query = fmt.Sprintf("site:%s %s", opts.Site, query)
	}

	count := opts.NumResults
	if count <= 0 {
		count = e.NumResults
	}
	if count <= 0 {
		count = 10
	}

	switch e.Mode {
	case ExaModeAPI:
		return e.searchAPI(searchContext(opts), query, count)
	case ExaModeMCP:
		return e.searchMCP(searchContext(opts), query, count)
	case ExaModeAuto:
		fallthrough
	default:
		var apiErr error
		if strings.TrimSpace(e.APIKey) != "" {
			results, err := e.searchAPI(searchContext(opts), query, count)
			if err == nil {
				return results, nil
			}
			apiErr = err
		}
		if strings.TrimSpace(e.MCPURL) != "" {
			return e.searchMCP(searchContext(opts), query, count)
		}
		if apiErr != nil {
			return nil, apiErr
		}
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("exa not configured (need API key or MCP URL)"), Code: ErrCodeUnavailable}
	}
}

// exaSearchType is the Exa search mode sent with every API request. Per the
// Exa OpenAPI spec (docs.exa.ai/reference/search) `type` accepts instant, fast,
// lite, auto, deep-lite, deep, deep-reasoning alongside numResults; `fast` is
// the reduced-latency mode we keep. Adopted 2026-10-11: p50 fell from 1.5s to
// 0.35s after 16 breaker trips. Exa now marks `fast` legacy with `lite` as the
// replacement; `lite` restricts several parameters, so switching types is a
// separate, separately measured decision.
const exaSearchType = "fast"

// Exa content options. `highlights` is Exa's documented default for compact,
// query-relevant excerpts and carries no extra Search charge (only `summary`
// adds a per-result model call). `maxAgeHours: -1` restricts retrieval to
// cached content: a live page fetch would reintroduce the latency that
// `type: fast` was adopted to remove.
const (
	exaHighlightMaxCharacters = 500
	exaMaxAgeHoursCachedOnly  = -1
)

type exaAPIRequest struct {
	Query      string       `json:"query"`
	NumResults int          `json:"numResults,omitempty"`
	Type       string       `json:"type,omitempty"`
	Contents   *exaContents `json:"contents,omitempty"`
}

// exaContents mirrors Exa's ContentsOptions: maxAgeHours belongs here, not at the
// top level of the search body, where the API ignores it as an unknown field.
type exaContents struct {
	Highlights  *exaHighlights `json:"highlights,omitempty"`
	MaxAgeHours *int           `json:"maxAgeHours,omitempty"`
}

type exaHighlights struct {
	MaxCharacters int `json:"maxCharacters,omitempty"`
}

type exaAPIResponse struct {
	Results []struct {
		Title      string   `json:"title"`
		URL        string   `json:"url"`
		Text       string   `json:"text"`
		Summary    string   `json:"summary"`
		Highlights []string `json:"highlights"`
	} `json:"results"`
}

// newExaAPIRequest builds the search payload. Highlights are requested on every
// call so results carry a snippet; the parser still falls back to text/summary
// for responses that omit them.
func newExaAPIRequest(query string, count int) exaAPIRequest {
	cachedOnly := exaMaxAgeHoursCachedOnly
	return exaAPIRequest{
		Query:      query,
		NumResults: count,
		Type:       exaSearchType,
		Contents: &exaContents{
			Highlights:  &exaHighlights{MaxCharacters: exaHighlightMaxCharacters},
			MaxAgeHours: &cachedOnly,
		},
	}
}

func (e *ExaBackend) searchAPI(ctx context.Context, query string, count int) ([]SearchResult, error) {
	if strings.TrimSpace(e.APIKey) == "" {
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("exa API key not configured"), Code: ErrCodeUnavailable}
	}

	payload, err := json.Marshal(newExaAPIRequest(query, count))
	if err != nil {
		return nil, &BackendError{Backend: e.Name(), Err: err, Code: ErrCodeInvalidResponse}
	}

	req, err := http.NewRequestWithContext(ctx, "POST", e.BaseURL, bytes.NewReader(payload))
	if err != nil {
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("failed to create request: %w", err), Code: ErrCodeNetwork}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", e.APIKey)

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("request failed: %w", err), Code: ErrCodeNetwork}
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("failed to read response: %w", err), Code: ErrCodeInvalidResponse}
	}
	if resp.StatusCode != http.StatusOK {
		code := resp.StatusCode
		switch code {
		case http.StatusUnauthorized:
			return nil, (&BackendError{Backend: e.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", code), Code: ErrCodeAuth}).WithUnavailabilityReason(UnavailabilityCredentialsRejected)
		case http.StatusForbidden:
			return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("authentication failed (HTTP %d)", code), Code: ErrCodeAuth}
		case http.StatusPaymentRequired:
			backendErr := &BackendError{Backend: e.Name(), Err: fmt.Errorf("HTTP %d", code), Code: code}
			if exaQuotaTag(body) {
				backendErr.Err = fmt.Errorf("account credits exhausted (HTTP %d)", code)
				backendErr = backendErr.WithUnavailabilityReason(UnavailabilityQuotaExhausted)
			}
			return nil, backendErr
		case http.StatusTooManyRequests:
			return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("rate limited (HTTP %d)", code), Code: ErrCodeRateLimit}
		default:
			return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("HTTP %d", code), Code: code}
		}
	}

	var parsed exaAPIResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("invalid JSON response"), Code: ErrCodeInvalidResponse}
	}

	results := make([]SearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		content := firstNonEmpty(r.Highlights...)
		if strings.TrimSpace(content) == "" {
			content = firstNonEmpty(r.Text, r.Summary)
		}
		results = append(results, SearchResult{
			Title:   r.Title,
			URL:     r.URL,
			Content: content,
			Engine:  e.Name(),
			Engines: []string{e.Name()},
		})
	}

	return results, nil
}

type mcpToolCallResult struct {
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	Content           []struct {
		Type string `json:"type"`
		Text string `json:"text,omitempty"`
	} `json:"content,omitempty"`
}

func (e *ExaBackend) searchMCP(ctx context.Context, query string, count int) ([]SearchResult, error) {
	if strings.TrimSpace(e.MCPURL) == "" {
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("exa MCP URL not configured"), Code: ErrCodeUnavailable}
	}
	client := NewMCPHTTPClient(e.MCPURL, e.Timeout)
	_ = client.InitializeContext(ctx) // best effort for servers that require initialize first

	resultRaw, err := client.CallToolContext(ctx, e.MCPTool, map[string]interface{}{
		"query":       query,
		"num_results": count,
		"numResults":  count,
	})
	if err != nil {
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("exa MCP search failed: %w", err), Code: ErrCodeNetwork}
	}

	var toolResult mcpToolCallResult
	if err := json.Unmarshal(resultRaw, &toolResult); err != nil {
		return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("invalid JSON response"), Code: ErrCodeInvalidResponse}
	}

	results := extractResultsFromStructured(toolResult.StructuredContent, e.Name())
	if len(results) > 0 {
		return results, nil
	}

	for _, c := range toolResult.Content {
		if c.Type != "text" || strings.TrimSpace(c.Text) == "" {
			continue
		}
		parsed := parseMarkdownLinks(c.Text, e.Name())
		if len(parsed) > 0 {
			return parsed, nil
		}
	}

	return nil, &BackendError{Backend: e.Name(), Err: fmt.Errorf("MCP tool returned no parsable search results"), Code: ErrCodeInvalidResponse}
}

func extractResultsFromStructured(raw json.RawMessage, engine string) []SearchResult {
	if len(raw) == 0 {
		return nil
	}

	var withResults struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Text    string `json:"text"`
			Summary string `json:"summary"`
			Snippet string `json:"snippet"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &withResults); err == nil && len(withResults.Results) > 0 {
		results := make([]SearchResult, 0, len(withResults.Results))
		for _, r := range withResults.Results {
			content := firstNonEmpty(r.Text, r.Content, r.Summary, r.Snippet)
			results = append(results, SearchResult{Title: r.Title, URL: r.URL, Content: content, Engine: engine, Engines: []string{engine}})
		}
		return results
	}

	return nil
}

func parseMarkdownLinks(text, engine string) []SearchResult {
	matches := markdownLinkRe.FindAllStringSubmatch(text, -1)
	results := make([]SearchResult, 0, len(matches))
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		results = append(results, SearchResult{Title: strings.TrimSpace(m[1]), URL: strings.TrimSpace(m[2]), Content: "", Engine: engine, Engines: []string{engine}})
	}
	return results
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
