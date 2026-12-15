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

// OllamaValidator validates listings via a local Ollama vision model (e.g., qwen2.5vl:7b on beast).
type OllamaValidator struct {
	baseURL     string
	model       string
	temperature float64
	httpClient  *http.Client
}

func NewOllamaValidator(baseURL, model string, temperature float64, hc *http.Client) *OllamaValidator {
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}
	if model == "" {
		model = "qwen2.5vl:7b"
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	return &OllamaValidator{
		baseURL:     strings.TrimRight(baseURL, "/"),
		model:       model,
		temperature: temperature,
		httpClient:  hc,
	}
}

func (o *OllamaValidator) Name() string {
	return "ollama:" + o.model
}

func (o *OllamaValidator) Validate(ctx context.Context, in ListingInput) (*ValidationResult, error) {
	imgs := fetchImages(ctx, o.httpClient, in.ImageURLs, len(in.ImageURLs))
	b64Images := make([]string, 0, len(imgs))
	for _, img := range imgs {
		b64Images = append(b64Images, img.Base64)
	}

	msg := map[string]any{
		"role":    "user",
		"content": buildPrompt(in),
	}
	if len(b64Images) > 0 {
		msg["images"] = b64Images
	}

	payload := map[string]any{
		"model":  o.model,
		"stream": false,
		"format": "json",
		"options": map[string]any{
			"temperature": o.temperature,
		},
		"messages": []map[string]any{msg},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/api/chat", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ollama request: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode ollama response: %w", err)
	}
	if parsed.Message.Content == "" {
		return nil, fmt.Errorf("ollama returned empty content")
	}
	return parseValidationJSON(parsed.Message.Content)
}
