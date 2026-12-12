package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yedamao/wally/internal/tools"
)

func validateSearchQuery(providerLabel, rawQuery string, maxChars int) (string, *tools.Result) {
	query := strings.TrimSpace(rawQuery)
	if query == "" {
		r := tools.Errorf("%s search requires a non-blank query.", providerLabel)
		return "", &r
	}
	if utf8.RuneCountInString(query) > maxChars {
		r := tools.Errorf("%s search accepts at most %d Unicode characters. Shorten or split the query.", providerLabel, maxChars)
		return "", &r
	}
	return query, nil
}

// searchHTTPDo executes an HTTP request (rebuilding the body per attempt),
// retrying once on transient 408/429/5xx statuses.
func (w *WebSearch) searchHTTPDo(ctx context.Context, providerLabel, method, endpoint string, body []byte, headers map[string]string) (int, []byte, *tools.Result) {
	fail := func(format string, args ...any) (int, []byte, *tools.Result) {
		r := tools.Errorf("%s search "+format, append([]any{providerLabel}, args...)...)
		return 0, nil, &r
	}
	var (
		status int
		respB  []byte
		err    error
	)
	for attempt := 0; attempt < 2; attempt++ {
		var bodyReader io.Reader
		if len(body) > 0 {
			bodyReader = bytes.NewReader(body)
		}
		req, reqErr := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
		if reqErr != nil {
			return fail("failed: %v", reqErr)
		}
		req.Header.Set("User-Agent", w.cfg.UserAgent)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, doErr := w.client.Do(req)
		if doErr != nil {
			err = scrubURLError(doErr)
			if isTimeout(err) {
				return fail("timed out. Retry later or raise tools.web.search.timeout.")
			}
			return fail("failed: %v", err)
		}
		respB, err = io.ReadAll(io.LimitReader(resp.Body, deepseekMaxResponse))
		resp.Body.Close()
		if err != nil {
			err = scrubURLError(err)
			if isTimeout(err) {
				return fail("timed out. Retry later or raise tools.web.search.timeout.")
			}
			return fail("failed: %v", err)
		}
		status = resp.StatusCode
		if !deepseekRetryable(status) || attempt == 1 {
			break
		}
		select {
		case <-ctx.Done():
			return fail("failed: %v", ctx.Err())
		case <-time.After(w.retryDelay):
		}
	}
	return status, respB, nil
}

func appendQueryParams(base string, params url.Values) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, vals := range params {
		for _, v := range vals {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ── DuckDuckGo (zero-config default) ─────────────────────────────────────────

func (w *WebSearch) searchDuckDuckGo(ctx context.Context, rawQuery string, n int) tools.Result {
	query, fail := validateSearchQuery("DuckDuckGo", rawQuery, generalMaxQueryChars)
	if fail != nil {
		return *fail
	}
	endpoint, err := appendQueryParams(w.cfg.URL, url.Values{"q": {query}})
	if err != nil {
		return tools.Errorf("DuckDuckGo search URL is invalid: %v", err)
	}
	status, body, httpFail := w.searchHTTPDo(ctx, "DuckDuckGo", http.MethodGet, endpoint, nil, map[string]string{
		"Accept":          "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "en-US,en;q=0.9",
	})
	if httpFail != nil {
		return *httpFail
	}
	htmlBody := string(body)
	if status == http.StatusAccepted || isDuckDuckGoChallenge(htmlBody) {
		return tools.Errorf("DuckDuckGo rate-limited this request (bot challenge). Retry later or switch tools.web.search.provider to tavily, brave, searxng, or deepseek.")
	}
	if status == http.StatusTooManyRequests {
		return tools.Errorf("DuckDuckGo search rate limited after retry. Retry later or switch tools.web.search.provider.")
	}
	if status < 200 || status > 299 {
		return tools.Errorf("DuckDuckGo search failed (HTTP %d).", status)
	}
	items := parseDuckDuckGoHTML(htmlBody, n)
	return tools.Text(formatSearchResults(query, items, n))
}

func isDuckDuckGoChallenge(htmlBody string) bool {
	return strings.Contains(htmlBody, "anomaly-modal") ||
		strings.Contains(htmlBody, "Unfortunately, bots use DuckDuckGo too") ||
		strings.Contains(htmlBody, "Please complete the following challenge")
}

var (
	reDDGAnchor  = regexp.MustCompile(`(?is)<a\b([^>]*\bclass\s*=\s*["'][^"']*\bresult__a\b[^"']*["'][^>]*)>([\s\S]*?)</a>`)
	reDDGHref    = regexp.MustCompile(`(?is)\bhref\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	reDDGSnippet = regexp.MustCompile(`(?is)<(?:a|div|span)\b[^>]*\bclass\s*=\s*["'][^"']*\bresult__snippet\b[^"']*["'][^>]*>([\s\S]*?)</(?:a|div|span)>`)
)

// parseDuckDuckGoHTML extracts organic result titles, unwrapped URLs and
// snippets from DuckDuckGo's HTML endpoint.
func parseDuckDuckGoHTML(htmlBody string, limit int) []searchItem {
	matches := reDDGAnchor.FindAllStringSubmatchIndex(htmlBody, -1)
	if len(matches) == 0 {
		return nil
	}
	items := make([]searchItem, 0, min(limit, len(matches)))
	for i, m := range matches {
		if len(items) >= limit {
			break
		}
		attrs := htmlBody[m[2]:m[3]]
		titleHTML := htmlBody[m[4]:m[5]]
		href := extractHref(attrs)
		resolved := unwrapDuckDuckGoURL(href)
		if resolved == "" {
			continue
		}
		// Look ahead until the next result anchor for this result's snippet.
		blockEnd := len(htmlBody)
		if i+1 < len(matches) {
			blockEnd = matches[i+1][0]
		}
		snippet := ""
		if sm := reDDGSnippet.FindStringSubmatch(htmlBody[m[1]:blockEnd]); len(sm) == 2 {
			snippet = truncateRunes(normalizeText(stripTags(sm[1])), deepseekMaxSummaryChars)
		}
		title := normalizeText(stripTags(titleHTML))
		if title == "" {
			title = resolved
		}
		items = append(items, searchItem{title: title, url: resolved, content: snippet})
	}
	return items
}

func extractHref(attrs string) string {
	m := reDDGHref.FindStringSubmatch(attrs)
	if len(m) < 3 {
		return ""
	}
	raw := m[1]
	if raw == "" {
		raw = m[2]
	}
	return strings.TrimSpace(html.UnescapeString(raw))
}

// unwrapDuckDuckGoURL resolves DuckDuckGo /l/?uddg=... redirect links to
// the target URL and skips ad tracking links.
func unwrapDuckDuckGoURL(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	if strings.HasPrefix(raw, "/") {
		raw = "https://duckduckgo.com" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if strings.Contains(u.Path, "/y.js") || u.Query().Get("ad_domain") != "" {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(u.Hostname()), "duckduckgo.com") && strings.HasPrefix(u.Path, "/l/") {
		target := strings.TrimSpace(u.Query().Get("uddg"))
		if target == "" {
			return ""
		}
		u, err = url.Parse(target)
		if err != nil {
			return ""
		}
		raw = target
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return raw
}

// ── Tavily ───────────────────────────────────────────────────────────────────

func (w *WebSearch) searchTavily(ctx context.Context, rawQuery string, n int) tools.Result {
	if w.cfg.APIKey == "" {
		return tools.Errorf("Tavily search requires an API key. Set tools.web.search.apiKey or TAVILY_API_KEY.")
	}
	query, fail := validateSearchQuery("Tavily", rawQuery, generalMaxQueryChars)
	if fail != nil {
		return *fail
	}
	count := min(n, tavilyMaxResults)
	reqBody, err := json.Marshal(map[string]any{
		"query":        query,
		"max_results":  count,
		"search_depth": "basic",
	})
	if err != nil {
		return tools.Errorf("Tavily search failed: %v", err)
	}
	status, body, httpFail := w.searchHTTPDo(ctx, "Tavily", http.MethodPost, w.cfg.URL, reqBody, map[string]string{
		"Authorization": "Bearer " + w.cfg.APIKey,
		"Content-Type":  "application/json",
		"Accept":        "application/json",
	})
	if httpFail != nil {
		return *httpFail
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return tools.Errorf("Tavily search rejected the API key (HTTP %d). Set a valid key in tools.web.search.apiKey or TAVILY_API_KEY.", status)
	case status == http.StatusTooManyRequests:
		return tools.Errorf("Tavily search rate limited after retry. Retry later.")
	case deepseekRetryable(status):
		return tools.Errorf("Tavily search failed (%d) after retry. Retry later.", status)
	case status < 200 || status > 299:
		return tools.Errorf("Tavily search failed (HTTP %d).", status)
	}
	var resp struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return tools.Errorf("Tavily search returned invalid JSON.")
	}
	items := make([]searchItem, 0, len(resp.Results))
	for _, r := range resp.Results {
		items = append(items, searchItem{
			title:   strings.TrimSpace(r.Title),
			url:     strings.TrimSpace(r.URL),
			content: truncateRunes(strings.TrimSpace(r.Content), deepseekMaxSummaryChars),
		})
	}
	return tools.Text(formatSearchResults(query, items, count))
}

// ── Brave Search ─────────────────────────────────────────────────────────────

func (w *WebSearch) searchBrave(ctx context.Context, rawQuery string, n int) tools.Result {
	if w.cfg.APIKey == "" {
		return tools.Errorf("Brave search requires an API key. Set tools.web.search.apiKey or BRAVE_API_KEY.")
	}
	query, fail := validateSearchQuery("Brave", rawQuery, generalMaxQueryChars)
	if fail != nil {
		return *fail
	}
	count := min(n, braveMaxResults)
	endpoint, err := appendQueryParams(w.cfg.URL, url.Values{
		"q":     {query},
		"count": {strconv.Itoa(count)},
	})
	if err != nil {
		return tools.Errorf("Brave search URL is invalid: %v", err)
	}
	status, body, httpFail := w.searchHTTPDo(ctx, "Brave", http.MethodGet, endpoint, nil, map[string]string{
		"X-Subscription-Token": w.cfg.APIKey,
		"Accept":               "application/json",
	})
	if httpFail != nil {
		return *httpFail
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return tools.Errorf("Brave search rejected the API key (HTTP %d). Set a valid key in tools.web.search.apiKey or BRAVE_API_KEY.", status)
	case status == http.StatusTooManyRequests:
		return tools.Errorf("Brave search rate limited after retry. Retry later.")
	case deepseekRetryable(status):
		return tools.Errorf("Brave search failed (%d) after retry. Retry later.", status)
	case status < 200 || status > 299:
		return tools.Errorf("Brave search failed (HTTP %d).", status)
	}
	var resp struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
				Age         string `json:"age"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return tools.Errorf("Brave search returned invalid JSON.")
	}
	items := make([]searchItem, 0, len(resp.Web.Results))
	for _, r := range resp.Web.Results {
		content := truncateRunes(strings.TrimSpace(r.Description), deepseekMaxSummaryChars)
		if age := strings.TrimSpace(r.Age); age != "" {
			if content != "" {
				content = age + "\n" + content
			} else {
				content = age
			}
		}
		items = append(items, searchItem{
			title:   strings.TrimSpace(r.Title),
			url:     strings.TrimSpace(r.URL),
			content: content,
		})
	}
	return tools.Text(formatSearchResults(query, items, count))
}

// ── SearXNG (self-hosted) ────────────────────────────────────────────────────

func (w *WebSearch) searchSearXNG(ctx context.Context, rawQuery string, n int) tools.Result {
	base := strings.TrimSpace(w.cfg.URL)
	if base == "" {
		return tools.Errorf("SearXNG search requires an instance URL. Set tools.web.search.baseUrl or SEARXNG_URL.")
	}
	query, fail := validateSearchQuery("SearXNG", rawQuery, generalMaxQueryChars)
	if fail != nil {
		return *fail
	}
	endpoint, err := searxngSearchURL(base, query)
	if err != nil {
		return tools.Errorf("SearXNG search URL is invalid: %v", err)
	}
	headers := map[string]string{"Accept": "application/json"}
	if w.cfg.APIKey != "" {
		headers["Authorization"] = "Bearer " + w.cfg.APIKey
	}
	status, body, httpFail := w.searchHTTPDo(ctx, "SearXNG", http.MethodGet, endpoint, nil, headers)
	if httpFail != nil {
		return *httpFail
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return tools.Errorf("SearXNG search refused the request (HTTP %d). Ensure JSON format is enabled on the instance (and check tools.web.search.apiKey if required).", status)
	case status == http.StatusTooManyRequests:
		return tools.Errorf("SearXNG search rate limited after retry. Retry later.")
	case deepseekRetryable(status):
		return tools.Errorf("SearXNG search failed (%d) after retry. Retry later.", status)
	case status < 200 || status > 299:
		return tools.Errorf("SearXNG search failed (HTTP %d).", status)
	}
	var resp struct {
		Results []struct {
			Title         string `json:"title"`
			URL           string `json:"url"`
			Content       string `json:"content"`
			PublishedDate string `json:"publishedDate"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return tools.Errorf("SearXNG search returned invalid JSON (ensure the instance allows format=json).")
	}
	items := make([]searchItem, 0, len(resp.Results))
	for _, r := range resp.Results {
		content := truncateRunes(strings.TrimSpace(r.Content), deepseekMaxSummaryChars)
		if date := strings.TrimSpace(r.PublishedDate); date != "" {
			if content != "" {
				content = date + "\n" + content
			} else {
				content = date
			}
		}
		items = append(items, searchItem{
			title:   strings.TrimSpace(r.Title),
			url:     strings.TrimSpace(r.URL),
			content: content,
		})
	}
	return tools.Text(formatSearchResults(query, items, n))
}

func searxngSearchURL(base, query string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("must be http:// or https://")
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, "/search") {
		u.Path = p + "/search"
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("format", "json")
	u.RawQuery = q.Encode()
	return u.String(), nil
}
