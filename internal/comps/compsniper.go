package comps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/scubadam/ebay-hunter/internal/store"
)

const defaultCompSniperBaseURL = "https://api.compsniper.com"

// CompSniperProvider fetches regional eBay sold comps (including ebay.co.uk in GBP) via CompSniper.
type CompSniperProvider struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
}

func NewCompSniperProvider(apiKey string, hc *http.Client) *CompSniperProvider {
	if hc == nil {
		hc = &http.Client{Timeout: 75 * time.Second}
	}
	return &CompSniperProvider{
		apiKey:     apiKey,
		baseURL:    defaultCompSniperBaseURL,
		httpClient: hc,
	}
}

func (c *CompSniperProvider) SetBaseURL(u string) {
	c.baseURL = strings.TrimRight(u, "/")
}

func (c *CompSniperProvider) Name() string { return "compsniper" }

func (c *CompSniperProvider) FetchSold(ctx context.Context, req FetchRequest) ([]store.SoldComp, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("COMPSNIPER_API_KEY is required for provider=compsniper")
	}
	count := req.MaxItems
	if count <= 0 || count > 240 {
		count = 50
	}

	q := url.Values{}
	q.Set("keyword", req.Query)
	q.Set("ebaySite", marketplaceToEbayDomain(req.MarketplaceID))
	q.Set("count", strconv.Itoa(count))
	q.Set("sortOrder", "endedRecently")
	q.Set("sold", "true")

	endpoint := c.baseURL + "/v1/scrape?" + q.Encode()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("compsniper request: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("compsniper status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Items []struct {
			ItemID        string `json:"itemId"`
			Title         string `json:"title"`
			TotalPrice    any    `json:"totalPrice"`
			SoldPrice     any    `json:"soldPrice"`
			ShippingPrice any    `json:"shippingPrice"`
			SoldCurrency  string `json:"soldCurrency"`
			EndedAt       string `json:"endedAt"`
			ScrapedAt     string `json:"scrapedAt"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode compsniper response: %w", err)
	}

	defaultCur := defaultCurrencyForMarketplace(req.MarketplaceID)
	var out []store.SoldComp
	for idx, it := range parsed.Items {
		if it.Title == "" || isExcluded(it.Title, req.ExcludeKeywords) {
			continue
		}
		cur := it.SoldCurrency
		if cur == "" {
			cur = defaultCur
		}
		total, cur := extractMoney(it.TotalPrice, cur)
		if total <= 0 {
			sold, c2 := extractMoney(it.SoldPrice, cur)
			ship, _ := extractMoney(it.ShippingPrice, c2)
			total = sold + ship
			cur = c2
		}
		if total <= 0 {
			continue
		}

		itemID := it.ItemID
		if itemID == "" {
			itemID = fmt.Sprintf("cs-%d-%d", time.Now().UnixNano(), idx)
		}
		soldAt := parseFlexibleTime(it.EndedAt)
		if soldAt.IsZero() {
			soldAt = parseFlexibleTime(it.ScrapedAt)
		}
		if soldAt.IsZero() {
			soldAt = time.Now().UTC()
		}

		out = append(out, store.SoldComp{
			WatchID:    req.WatchID,
			ItemID:     itemID,
			Title:      it.Title,
			TotalPrice: total,
			Currency:   strings.ToUpper(cur),
			Source:     "compsniper_bootstrap",
			SoldAt:     soldAt,
		})
	}
	return out, nil
}

func marketplaceToEbayDomain(mkt string) string {
	switch strings.ToUpper(strings.TrimSpace(mkt)) {
	case "EBAY_GB", "":
		return "ebay.co.uk"
	case "EBAY_US":
		return "ebay.com"
	case "EBAY_DE":
		return "ebay.de"
	case "EBAY_FR":
		return "ebay.fr"
	case "EBAY_IT":
		return "ebay.it"
	case "EBAY_ES":
		return "ebay.es"
	case "EBAY_AU":
		return "ebay.com.au"
	case "EBAY_CA":
		return "ebay.ca"
	default:
		return "ebay.co.uk"
	}
}
