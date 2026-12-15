package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/scubadam/ebay-hunter/internal/config"
)

const (
	VerdictClean   = "clean"
	VerdictCaution = "caution"
	VerdictReject  = "reject"
)

// ListingInput contains all listing metadata and photos sent to the AI validator.
type ListingInput struct {
	WatchName            string
	SearchQuery          string
	GotchaPrompt         string
	Title                string
	Condition            string
	ConditionDescription string
	DescriptionHTML      string
	Aspects              map[string]string
	TotalPrice           float64
	Currency             string
	SellerFeedbackPct    float64
	SellerFeedbackScore  int
	ImageURLs            []string
}

// ValidationResult is the structured verdict returned by the AI backend.
type ValidationResult struct {
	Verdict            string   `json:"verdict"` // clean, caution, reject
	Confidence         int      `json:"confidence"`
	Summary            string   `json:"summary"`
	RedFlags           []string `json:"red_flags"`
	EstimatedCondition string   `json:"estimated_condition"`
}

// Validator inspects a listing's text and photos for gotchas.
type Validator interface {
	Name() string
	Validate(ctx context.Context, in ListingInput) (*ValidationResult, error)
}

// NewValidator builds the configured AI provider (gemini, ollama, or none).
func NewValidator(cfg config.AIConfig) (Validator, error) {
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	hc := &http.Client{Timeout: timeout}

	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "gemini":
		if cfg.GeminiKey == "" {
			return nil, fmt.Errorf("ai.provider=gemini requires GEMINI_API_KEY")
		}
		return NewGeminiValidator(cfg.GeminiKey, cfg.GeminiModel, cfg.Temperature, hc), nil
	case "ollama":
		return NewOllamaValidator(cfg.OllamaURL, cfg.OllamaModel, cfg.Temperature, hc), nil
	case "none", "":
		return NoopValidator{}, nil
	default:
		return nil, fmt.Errorf("unsupported ai.provider %q (expected gemini, ollama, or none)", cfg.Provider)
	}
}

// NoopValidator skips AI inspection and marks listings clean.
type NoopValidator struct{}

func (NoopValidator) Name() string { return "none" }

func (NoopValidator) Validate(_ context.Context, _ ListingInput) (*ValidationResult, error) {
	return &ValidationResult{
		Verdict:    VerdictClean,
		Confidence: 0,
		Summary:    "AI validation disabled",
	}, nil
}

type downloadedImage struct {
	MIMEType string
	Base64   string
}

func fetchImages(ctx context.Context, hc *http.Client, urls []string, maxCount int) []downloadedImage {
	if maxCount <= 0 {
		maxCount = 3
	}
	var imgs []downloadedImage
	for _, u := range urls {
		if len(imgs) >= maxCount {
			break
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		resp, err := hc.Do(req)
		if err != nil {
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 5<<20)) // 5MB cap per photo
		ct := resp.Header.Get("Content-Type")
		resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || len(data) == 0 {
			continue
		}
		mime := normalizeImageMIME(ct, data)
		if mime == "" {
			continue
		}
		imgs = append(imgs, downloadedImage{
			MIMEType: mime,
			Base64:   base64.StdEncoding.EncodeToString(data),
		})
	}
	return imgs
}

func normalizeImageMIME(contentType string, data []byte) string {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if strings.HasPrefix(ct, "image/") {
		return ct
	}
	detected := http.DetectContentType(data)
	if strings.HasPrefix(detected, "image/") {
		return detected
	}
	return ""
}

var (
	reScriptStyle = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(script|style)>`)
	reHTMLTags    = regexp.MustCompile(`<[^>]+>`)
	reMultiSpace  = regexp.MustCompile(`\s+`)
)

// StripHTML converts eBay HTML descriptions into compact plain text.
func StripHTML(s string) string {
	s = reScriptStyle.ReplaceAllString(s, " ")
	s = reHTMLTags.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = reMultiSpace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	if len(s) > 4000 {
		s = s[:4000] + "..."
	}
	return s
}

func buildPrompt(in ListingInput) string {
	var b strings.Builder
	b.WriteString("You are an expert eBay buyer's assistant inspecting a listing for hidden gotchas, mismatches, scams, or damage.\n")
	b.WriteString("Carefully cross-check the title, description, item specifics, AND all attached photos.\n\n")
	fmt.Fprintf(&b, "Buyer's Watch Target: %s (query: %q)\n", in.WatchName, in.SearchQuery)
	if strings.TrimSpace(in.GotchaPrompt) != "" {
		fmt.Fprintf(&b, "Specific Gotchas to Check:\n%s\n\n", strings.TrimSpace(in.GotchaPrompt))
	}
	fmt.Fprintf(&b, "Listing Title: %s\n", in.Title)
	fmt.Fprintf(&b, "Total Price: %.2f %s\n", in.TotalPrice, in.Currency)
	if in.Condition != "" {
		fmt.Fprintf(&b, "Condition: %s\n", in.Condition)
	}
	if in.ConditionDescription != "" {
		fmt.Fprintf(&b, "Condition Notes: %s\n", in.ConditionDescription)
	}
	if in.SellerFeedbackPct > 0 || in.SellerFeedbackScore > 0 {
		fmt.Fprintf(&b, "Seller Reputation: %.1f%% positive (%d feedback score)\n", in.SellerFeedbackPct, in.SellerFeedbackScore)
	}
	if len(in.Aspects) > 0 {
		b.WriteString("Item Specifics:\n")
		for k, v := range in.Aspects {
			fmt.Fprintf(&b, "- %s: %s\n", k, v)
		}
	}
	desc := StripHTML(in.DescriptionHTML)
	if desc != "" {
		fmt.Fprintf(&b, "\nDescription:\n%s\n", desc)
	}
	b.WriteString(`
Return ONLY valid JSON matching this exact schema:
{
  "verdict": "clean" | "caution" | "reject",
  "confidence": 0-100,
  "summary": "1-2 concise sentences explaining if this is genuinely what the buyer wants and any concerns.",
  "red_flags": ["short specific gotcha 1", "short specific gotcha 2"],
  "estimated_condition": "brief condition assessment from photos/text"
}

Verdict guidelines:
- "clean": Clearly matches what the buyer wants, photos and specs align, no major gotchas.
- "caution": Likely matches, but has minor ambiguity, wear, missing info, or needs buyer to double-check a photo/detail.
- "reject": Wrong item, empty box, recast/3D print when genuine expected, broken/for-parts, wrong specs (e.g. ECC/SODIMM/single stick), or misleading listing.
`)
	return b.String()
}

func parseValidationJSON(raw string) (*ValidationResult, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)

	// If model included surrounding prose, extract the first JSON object.
	if start := strings.Index(cleaned, "{"); start >= 0 {
		if end := strings.LastIndex(cleaned, "}"); end > start {
			cleaned = cleaned[start : end+1]
		}
	}

	var res ValidationResult
	if err := json.Unmarshal([]byte(cleaned), &res); err != nil {
		return nil, fmt.Errorf("parse ai validation json: %w (raw: %.200s)", err, raw)
	}
	res.Verdict = strings.ToLower(strings.TrimSpace(res.Verdict))
	switch res.Verdict {
	case VerdictClean, VerdictCaution, VerdictReject:
	default:
		res.Verdict = VerdictCaution
	}
	if res.Confidence < 0 {
		res.Confidence = 0
	}
	if res.Confidence > 100 {
		res.Confidence = 100
	}
	return &res, nil
}
