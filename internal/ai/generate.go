package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/scubadam/ebay-hunter/internal/config"
	"github.com/scubadam/ebay-hunter/internal/store"
)

// TuneResult holds an AI-refined watch configuration and bullet-point explanations.
type TuneResult struct {
	Watch *config.WatchProfile `json:"watch"`
	Notes []string             `json:"notes"`
}

// WatchGenerator drafts or tunes a WatchProfile using AI.
type WatchGenerator interface {
	GenerateWatch(ctx context.Context, description, marketplaceID string) (*config.WatchProfile, error)
	TuneWatch(ctx context.Context, current config.WatchProfile, samples []store.TuningSample) (*TuneResult, error)
}

// GenerateWatch uses Gemini to turn a plain-English wish into an optimized eBay watch profile.
func (g *GeminiValidator) GenerateWatch(ctx context.Context, description, marketplaceID string) (*config.WatchProfile, error) {
	if strings.TrimSpace(description) == "" {
		return nil, fmt.Errorf("description is required")
	}
	if marketplaceID == "" {
		marketplaceID = "EBAY_GB"
	}

	prompt := fmt.Sprintf(`You are an expert eBay deal hunter and hardware/collectibles researcher for marketplace %s.
The user described what they want to buy on eBay:
%q

Generate a crisp, practical eBay watch configuration as ONLY valid JSON matching this exact schema:
{
  "name": "Short clean display title (max 50 chars)",
  "query": "Concise high-signal eBay search query (3-7 keywords; no quotes unless essential; avoid overly narrow terms that miss good listings)",
  "buying_options": ["FIXED_PRICE", "BEST_OFFER", "AUCTION"],
  "exclude_keywords": ["keyword1", "keyword2", "... up to 12 common junk/scam/wrong-item terms to filter out"],
  "min_seller_feedback_pct": 98.0,
  "deal_discount_pct": 15,
  "max_photos": 4,
  "gotcha_prompt": "3-5 numbered, domain-specific checks for a vision AI inspecting listing photos, labels, and descriptions to catch fakes, wrong specs, missing parts, empty boxes, or damage."
}

Guidelines:
- Keep "query" tight and realistic so eBay returns plenty of relevant listings (e.g., "Ryzen 9 5900X" or "DDR4 32GB 2x16GB 3600 CL16" or "Warhammer 40k Tau Broadside").
- Put specific negative filters (like "box only", "faulty", "spares", "3d print", "ECC", "SODIMM", etc.) in "exclude_keywords".
- Make "gotcha_prompt" concrete about what to verify in photos (stickers, pin photos, completeness, genuine vs proxy/recast, etc.).
`, marketplaceID, description)

	payload := map[string]any{
		"contents": []map[string]any{
			{"parts": []map[string]any{{"text": prompt}}},
		},
		"generationConfig": map[string]any{
			"temperature":      0.2,
			"responseMimeType": "application/json",
		},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	hc := g.httpClient
	if hc == nil {
		hc = &http.Client{Timeout: 45 * time.Second}
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s", g.baseURL, g.model, g.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini generate watch: %w", err)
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
		return nil, fmt.Errorf("gemini returned no candidates")
	}

	raw := strings.TrimSpace(parsed.Candidates[0].Content.Parts[0].Text)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)
	if start := strings.Index(raw, "{"); start >= 0 {
		if end := strings.LastIndex(raw, "}"); end > start {
			raw = raw[start : end+1]
		}
	}

	var wp config.WatchProfile
	if err := json.Unmarshal([]byte(raw), &wp); err != nil {
		return nil, fmt.Errorf("parse generated watch json: %w", err)
	}
	if len(wp.BuyingOptions) == 0 {
		wp.BuyingOptions = []string{"FIXED_PRICE", "BEST_OFFER", "AUCTION"}
	}
	if wp.DealDiscountPct <= 0 {
		wp.DealDiscountPct = 15
	}
	if wp.MinSellerFeedbackPct <= 0 {
		wp.MinSellerFeedbackPct = 98.0
	}
	if wp.MaxPhotos <= 0 {
		wp.MaxPhotos = 4
	}
	return &wp, nil
}

// TuneWatch reviews real live, rejected, and dismissed listings for a watch and proposes
// tighter search terms, additional exclude_keywords, and sharper gotcha_prompt checks.
func (g *GeminiValidator) TuneWatch(ctx context.Context, current config.WatchProfile, samples []store.TuningSample) (*TuneResult, error) {
	var sb strings.Builder
	for i, s := range samples {
		status := s.AIVerdict
		if status == "" {
			status = "unreviewed"
		}
		if s.Dismissed {
			status += ",USER_DISMISSED"
		}
		flags := ""
		if len(s.AIRedFlags) > 0 {
			flags = " | flags: " + strings.Join(s.AIRedFlags, "; ")
		}
		fmt.Fprintf(&sb, "%d. [%s] %.2f %s — %s%s\n", i+1, status, s.TotalPrice, s.Currency, s.Title, flags)
	}

	curJSON, _ := json.MarshalIndent(current, "", "  ")
	prompt := fmt.Sprintf(`You are an expert eBay search & deal-filtering optimizer.
Review this watch configuration and the real live eBay listings it actually returned (especially [reject], [caution], and USER_DISMISSED items):

Current Watch Config:
%s

Real Listings Seen (%d samples):
%s

Analyze recurring noise, wrong item variants, sprues/bits/accessories, bundles, or recurring red flags in the listings above.
Return ONLY valid JSON matching this schema:
{
  "query": "tighter or unchanged eBay search query",
  "exclude_keywords": ["all existing useful excludes PLUS any new high-signal excludes spotted in the noise"],
  "gotcha_prompt": "improved, sharper photo/description gotcha checklist",
  "notes": [
    "Short bullet 1 explaining a noise pattern spotted and what you changed",
    "Short bullet 2 ..."
  ]
}

Guidelines:
- Preserve the user's intent; do NOT make the query so narrow that it misses legitimate bargains.
- Keep existing good exclude_keywords and add specific words/phrases that appear repeatedly in rejected or dismissed listings.
- Keep notes concise (2-4 bullet points max).
`, string(curJSON), len(samples), sb.String())

	payload := map[string]any{
		"contents": []map[string]any{
			{"parts": []map[string]any{{"text": prompt}}},
		},
		"generationConfig": map[string]any{
			"temperature":      0.2,
			"responseMimeType": "application/json",
		},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	hc := g.httpClient
	if hc == nil {
		hc = &http.Client{Timeout: 45 * time.Second}
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s", g.baseURL, g.model, g.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini tune watch: %w", err)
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
		return nil, fmt.Errorf("decode gemini tune response: %w", err)
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return nil, fmt.Errorf("gemini returned no tune candidates")
	}

	raw := strings.TrimSpace(parsed.Candidates[0].Content.Parts[0].Text)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)
	if start := strings.Index(raw, "{"); start >= 0 {
		if end := strings.LastIndex(raw, "}"); end > start {
			raw = raw[start : end+1]
		}
	}

	var diff struct {
		Query           string   `json:"query"`
		ExcludeKeywords []string `json:"exclude_keywords"`
		GotchaPrompt    string   `json:"gotcha_prompt"`
		Notes           []string `json:"notes"`
	}
	if err := json.Unmarshal([]byte(raw), &diff); err != nil {
		return nil, fmt.Errorf("parse tune json: %w", err)
	}

	tuned := current
	if strings.TrimSpace(diff.Query) != "" {
		tuned.Query = strings.TrimSpace(diff.Query)
	}
	if len(diff.ExcludeKeywords) > 0 {
		tuned.ExcludeKeywords = diff.ExcludeKeywords
	}
	if strings.TrimSpace(diff.GotchaPrompt) != "" {
		tuned.GotchaPrompt = strings.TrimSpace(diff.GotchaPrompt)
	}
	return &TuneResult{Watch: &tuned, Notes: diff.Notes}, nil
}
