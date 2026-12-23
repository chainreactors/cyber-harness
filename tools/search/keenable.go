package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const keenableSearchURL = "https://api.keenable.ai/v1/search"

type keenableRequest struct {
	Query            string `json:"query"`
	Mode             string `json:"mode"`
	MaxResults       int    `json:"max_results"`
	SnippetMaxLength int    `json:"snippet_max_length"`
	DisableCards     bool   `json:"disable_cards"`
}

type keenableResponse struct {
	Results []struct {
		Title   string `json:"title"`
		URL     string `json:"url"`
		Snippet string `json:"snippet"`
	} `json:"results"`
}

func doKeenableRequest(ctx context.Context, client *http.Client, apiKey, query string, num int) (keenableResponse, error) {
	var out keenableResponse
	bodyBytes, err := json.Marshal(keenableRequest{
		Query: query, Mode: "realtime", MaxResults: num, SnippetMaxLength: 300, DisableCards: true,
	})
	if err != nil {
		return out, fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, keenableSearchURL, strings.NewReader(string(bodyBytes)))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return out, fmt.Errorf("keenable request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return out, fmt.Errorf("read keenable response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("keenable returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("parse keenable response: %w", err)
	}
	if out.Results == nil {
		return out, errors.New("keenable response has no results array")
	}
	return out, nil
}

func (c *Client) searchKeenable(ctx context.Context, query string, num int) (string, error) {
	resp, err := doKeenableRequest(ctx, c.client, c.config.KeenableKey, query, num)
	if err != nil {
		return "", err
	}
	// Same rendering as Tavily, so the tool output does not depend on the upstream.
	var results tavilyResponse
	for _, r := range resp.Results {
		results.Results = append(results.Results, tavilyResult{Title: r.Title, URL: r.URL, Content: r.Snippet})
	}
	return formatTavilyResults(results, query), nil
}

// ProbeKeenable verifies a Keenable API key with a minimal search and no fallback.
func ProbeKeenable(ctx context.Context, apiKey, proxy string) (string, error) {
	client := &http.Client{Timeout: searchTimeout, Transport: proxyTransport(proxy)}
	defer client.CloseIdleConnections()
	resp, err := doKeenableRequest(ctx, client, apiKey, "ping", 1)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d results", len(resp.Results)), nil
}
