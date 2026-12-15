package comps

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/scubadam/ebay-hunter/internal/store"
)

const defaultAnyAPIBaseURL = "https://api.getanyapi.com"

// AnyAPIProvider fetches historical eBay sold listings via AnyAPI (ebay.sold_listings).
type AnyAPIProvider struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
}

func NewAnyAPIProvider(apiKey string, hc *http.Client) *AnyAPIProvider {
	if hc == nil {
		hc = &http.Client{Timeout: 45 * time.Second}
	}
	return &AnyAPIProvider{
		apiKey:     apiKey,
		baseURL:    defaultAnyAPIBaseURL,
		httpClient: hc,
	}
}

func (a *AnyAPIProvider) SetBaseURL(u string) {
	a.baseURL = strings.TrimRight(u, "/")
}

func (a *AnyAPIProvider) Name() string { return "anyapi" }

func (a *AnyAPIProvider) FetchSold(ctx context.Context, req FetchRequest) ([]store.SoldComp, error) {
	if a.apiKey == "" {
		return nil, fmt.Errorf("ANYAPI_API_KEY is required for provider=anyapi")
	}
	maxItems := req.MaxItems
	if maxItems <= 0 {
		maxItems = 50
	}

	payload := map[string]any{
		"query": req.Query,
		"sort":  "ended_recently",
		"limit": maxItems,
		"site":  "ebay.com",
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/v1/run/ebay.sold_listings", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+a.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := a.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anyapi request: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anyapi status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var rawItems []json.RawMessage
	var wrapped struct {
		Output struct {
			Data struct {
				Items []json.RawMessage `json:"items"`
			} `json:"data"`
		} `json:"output"`
	}
	if err := json.Unmarshal(respBody, &wrapped); err == nil && len(wrapped.Output.Data.Items) > 0 {
		rawItems = wrapped.Output.Data.Items
	} else {
		var flat struct {
			Items   json.RawMessage `json:"items"`
			Results json.RawMessage `json:"results"`
			Data    json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(respBody, &flat); err != nil {
			return nil, fmt.Errorf("decode anyapi response: %w", err)
		}
		for _, candidate := range []json.RawMessage{flat.Items, flat.Results, flat.Data} {
			if len(candidate) > 0 && candidate[0] == '[' {
				if err := json.Unmarshal(candidate, &rawItems); err == nil && len(rawItems) > 0 {
					break
				}
			}
		}
	}

	defaultCur := "USD"
	var out []store.SoldComp
	for idx, raw := range rawItems {
		comp, ok := parseAnyAPIItem(raw, req.WatchID, defaultCur, idx)
		if !ok {
			continue
		}
		if isExcluded(comp.Title, req.ExcludeKeywords) {
			continue
		}
		out = append(out, comp)
	}
	return out, nil
}

func parseAnyAPIItem(raw json.RawMessage, watchID, defaultCur string, idx int) (store.SoldComp, bool) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return store.SoldComp{}, false
	}

	title := firstString(m, "title", "name")
	if title == "" {
		return store.SoldComp{}, false
	}

	cur := firstString(m, "soldCurrency", "currency")
	if cur == "" {
		cur = defaultCur
	}
	price, cur := extractMoney(m["soldPrice"], cur)
	if price <= 0 {
		price, cur = extractMoney(m["price"], cur)
	}
	if price <= 0 {
		return store.SoldComp{}, false
	}

	ship, _ := extractMoney(m["shippingCost"], cur)
	if ship == 0 {
		ship, _ = extractMoney(m["shippingPrice"], cur)
	}
	if ship == 0 {
		ship, _ = extractMoney(m["shipping"], cur)
	}

	itemID := firstString(m, "itemId", "item_id", "id")
	if itemID == "" {
		itemID = fmt.Sprintf("anyapi-%d-%d", time.Now().UnixNano(), idx)
	}

	var soldAt time.Time
	if utcVal, ok := m["soldUtc"]; ok {
		if f, ok := utcVal.(float64); ok && f > 0 {
			soldAt = time.Unix(int64(f), 0).UTC()
		}
	}
	if soldAt.IsZero() {
		soldAt = parseFlexibleTime(firstString(m, "soldDate", "sold_date", "endDate", "endedAt"))
	}
	if soldAt.IsZero() {
		soldAt = time.Now().UTC()
	}

	return store.SoldComp{
		WatchID:    watchID,
		ItemID:     itemID,
		Title:      title,
		TotalPrice: price + ship,
		Currency:   cur,
		Source:     "anyapi_bootstrap",
		SoldAt:     soldAt,
	}, true
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

var reNumber = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?`)

func extractMoney(v any, defaultCur string) (float64, string) {
	if v == nil {
		return 0, defaultCur
	}
	switch t := v.(type) {
	case float64:
		return t, defaultCur
	case string:
		cur := detectCurrency(t, defaultCur)
		cleaned := strings.ReplaceAll(t, ",", "")
		match := reNumber.FindString(cleaned)
		if match == "" {
			return 0, cur
		}
		f, _ := strconv.ParseFloat(match, 64)
		return f, cur
	case map[string]any:
		cur := firstString(t, "currency", "currencyCode")
		if cur == "" {
			cur = defaultCur
		}
		if val, ok := t["value"]; ok {
			f, c := extractMoney(val, cur)
			return f, c
		}
		if val, ok := t["amount"]; ok {
			f, c := extractMoney(val, cur)
			return f, c
		}
		if val, ok := t["raw"]; ok {
			f, c := extractMoney(val, cur)
			return f, c
		}
	}
	return 0, defaultCur
}

func detectCurrency(s, fallback string) string {
	switch {
	case strings.Contains(s, "£") || strings.Contains(strings.ToUpper(s), "GBP"):
		return "GBP"
	case strings.Contains(s, "€") || strings.Contains(strings.ToUpper(s), "EUR"):
		return "EUR"
	case strings.Contains(s, "$") || strings.Contains(strings.ToUpper(s), "USD"):
		return "USD"
	default:
		return fallback
	}
}

func marketplaceToAnyAPISite(mkt string) string {
	switch strings.ToUpper(strings.TrimSpace(mkt)) {
	case "EBAY_GB":
		return "EBAY_GB"
	case "EBAY_US":
		return "EBAY_US"
	case "EBAY_DE":
		return "EBAY_DE"
	case "":
		return ""
	default:
		return mkt
	}
}

func defaultCurrencyForMarketplace(mkt string) string {
	switch strings.ToUpper(mkt) {
	case "EBAY_GB":
		return "GBP"
	case "EBAY_DE", "EBAY_FR", "EBAY_IT", "EBAY_ES":
		return "EUR"
	default:
		return "USD"
	}
}

func parseFlexibleTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02",
		"02 Jan 2006",
		"Jan 2, 2006",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
