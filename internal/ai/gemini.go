package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const defaultGeminiBaseURL = "https://generativelanguage.googleapis.com"

// GeminiValidator validates listings via Google Gemini REST API (e.g., gemini-2.5-flash).
type GeminiValidator struct {
	apiKey      string
	model       string
	temperature float64
	baseURL     string
	httpClient  *http.Client
}

func NewGeminiValidator(apiKey, model string, temperature float64, hc *http.Client) *GeminiValidator {
	if model == "" {
		model = "gemini-2.5-flash"
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	return &GeminiValidator{
		apiKey:      apiKey,
		model:       model,
		temperature: temperature,
		baseURL:     defaultGeminiBaseURL,
		httpClient:  hc,
	}
}

func (g *GeminiValidator) SetBaseURL(u string) {
	g.baseURL = strings.TrimRight(u, "/")
}

func (g *GeminiValidator) Name() string {
	return "gemini:" + g.model
}

func (g *GeminiValidator) Validate(ctx context.Context, in ListingInput) (*ValidationResult, error) {
	parts := []map[string]any{
		{"text": buildPrompt(in)},
	}
	imgs := fetchImages(ctx, g.httpClient, in.ImageURLs, len(in.ImageURLs))
	for _, img := range imgs {
		parts = append(parts, map[string]any{
			"inline_data": map[string]any{
				"mime_type": img.MIMEType,
				"data":      img.Base64,
			},
		})
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{"parts": parts},
		},
		"generationConfig": map[string]any{
			"temperature":      g.temperature,
			"responseMimeType": "application/json",
		},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s", g.baseURL, g.model, g.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini request: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gemini status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode gemini response: %w", err)
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return nil, fmt.Errorf("gemini returned no content candidates")
	}
	return parseValidationJSON(parsed.Candidates[0].Content.Parts[0].Text)
}
