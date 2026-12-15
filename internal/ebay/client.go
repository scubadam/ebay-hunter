package ebay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ProdBaseURL    = "https://api.ebay.com"
	SandboxBaseURL = "https://api.sandbox.ebay.com"
	OAuthScope     = "https://api.ebay.com/oauth/api_scope"
)

var ErrItemNotFound = errors.New("ebay item not found")

// Client is an official eBay Browse API client using OAuth2 Client Credentials.
type Client struct {
	baseURL       string
	clientID      string
	clientSecret  string
	marketplaceID string
	httpClient    *http.Client

	mu          sync.Mutex
	accessToken string
	tokenExpiry time.Time
}

type ClientOptions struct {
	ClientID      string
	ClientSecret  string
	MarketplaceID string
	Sandbox       bool
	BaseURL       string // Optional override for testing
	HTTPClient    *http.Client
}

func NewClient(opts ClientOptions) *Client {
	base := opts.BaseURL
	if base == "" {
		if opts.Sandbox {
			base = SandboxBaseURL
		} else {
			base = ProdBaseURL
		}
	}
	mkt := opts.MarketplaceID
	if mkt == "" {
		mkt = "EBAY_GB"
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{
		baseURL:       strings.TrimRight(base, "/"),
		clientID:      opts.ClientID,
		clientSecret:  opts.ClientSecret,
		marketplaceID: mkt,
		httpClient:    hc,
	}
}

// SearchParams configures a Browse API item_summary/search call.
type SearchParams struct {
	Query         string
	CategoryIDs   []string
	BuyingOptions []string // FIXED_PRICE, BEST_OFFER, AUCTION
	Conditions    []string // NEW, USED, OPEN_BOX, etc.
	MaxPrice      float64
	Sort          string // newlyListed, endingSoonest, price
	Limit         int
}

type SearchResponse struct {
	Total         int           `json:"total"`
	ItemSummaries []ItemSummary `json:"itemSummaries"`
}

type Money struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

func (m Money) Float64() float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(m.Value), 64)
	return v
}

type Image struct {
	ImageURL string `json:"imageUrl"`
}

type Seller struct {
	Username           string `json:"username"`
	FeedbackPercentage string `json:"feedbackPercentage"`
	FeedbackScore      int    `json:"feedbackScore"`
}

func (s Seller) FeedbackPct() float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(s.FeedbackPercentage), 64)
	return v
}

type ShippingOption struct {
	ShippingCost     *Money `json:"shippingCost"`
	ShippingCostType string `json:"shippingCostType"`
}

type ItemSummary struct {
	ItemID               string           `json:"itemId"`
	Title                string           `json:"title"`
	ItemWebURL           string           `json:"itemWebUrl"`
	Image                *Image           `json:"image"`
	AdditionalImages     []Image          `json:"additionalImages"`
	Price                *Money           `json:"price"`
	CurrentBidPrice      *Money           `json:"currentBidPrice"`
	BidCount             int              `json:"bidCount"`
	BuyingOptions        []string         `json:"buyingOptions"`
	Condition            string           `json:"condition"`
	Seller               Seller           `json:"seller"`
	ShippingOptions      []ShippingOption `json:"shippingOptions"`
	ItemEndDate          string           `json:"itemEndDate"`
	ItemCreationDate     string           `json:"itemCreationDate"`
	ShortDescription     string           `json:"shortDescription"`
	ItemLocation         *ItemLocation    `json:"itemLocation"`
}

type ItemLocation struct {
	Country    string `json:"country"`
	PostalCode string `json:"postalCode"`
}

// EffectivePrice returns the active price (currentBidPrice for auctions if present, else price).
func (i ItemSummary) EffectivePrice() (float64, string) {
	if i.CurrentBidPrice != nil && i.CurrentBidPrice.Value != "" {
		return i.CurrentBidPrice.Float64(), i.CurrentBidPrice.Currency
	}
	if i.Price != nil {
		return i.Price.Float64(), i.Price.Currency
	}
	return 0, "GBP"
}

// MinShippingCost returns the cheapest listed shipping cost (0 if free or unspecified).
func (i ItemSummary) MinShippingCost() float64 {
	if len(i.ShippingOptions) == 0 {
		return 0
	}
	best := -1.0
	for _, opt := range i.ShippingOptions {
		if opt.ShippingCost == nil {
			continue
		}
		c := opt.ShippingCost.Float64()
		if best < 0 || c < best {
			best = c
		}
	}
	if best < 0 {
		return 0
	}
	return best
}

func (i ItemSummary) ParsedEndTime() *time.Time {
	if i.ItemEndDate == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, i.ItemEndDate)
	if err != nil {
		return nil
	}
	return &t
}

type LocalizedAspect struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type EstimatedAvailability struct {
	EstimatedAvailabilityStatus string `json:"estimatedAvailabilityStatus"` // IN_STOCK, LIMITED_STOCK, OUT_OF_STOCK
	EstimatedRemainingQuantity  int    `json:"estimatedRemainingQuantity"`
	EstimatedSoldQuantity       int    `json:"estimatedSoldQuantity"`
}

// ItemDetail is returned by GET /buy/browse/v1/item/{item_id}.
type ItemDetail struct {
	ItemID                  string                  `json:"itemId"`
	Title                   string                  `json:"title"`
	ShortDescription        string                  `json:"shortDescription"`
	Description             string                  `json:"description"`
	ItemWebURL              string                  `json:"itemWebUrl"`
	Price                   *Money                  `json:"price"`
	CurrentBidPrice         *Money                  `json:"currentBidPrice"`
	BidCount                int                     `json:"bidCount"`
	BuyingOptions           []string                `json:"buyingOptions"`
	Condition               string                  `json:"condition"`
	ConditionDescription    string                  `json:"conditionDescription"`
	Image                   *Image                  `json:"image"`
	AdditionalImages        []Image                 `json:"additionalImages"`
	Seller                  Seller                  `json:"seller"`
	ShippingOptions         []ShippingOption        `json:"shippingOptions"`
	ItemEndDate             string                  `json:"itemEndDate"`
	LocalizedAspects        []LocalizedAspect       `json:"localizedAspects"`
	EstimatedAvailabilities []EstimatedAvailability `json:"estimatedAvailabilities"`
}

func (d ItemDetail) AllImageURLs(max int) []string {
	var urls []string
	seen := make(map[string]bool)
	add := func(u string) {
		if u == "" || seen[u] {
			return
		}
		if max > 0 && len(urls) >= max {
			return
		}
		seen[u] = true
		urls = append(urls, u)
	}
	if d.Image != nil {
		add(d.Image.ImageURL)
	}
	for _, img := range d.AdditionalImages {
		add(img.ImageURL)
	}
	return urls
}

func (d ItemDetail) EffectivePrice() (float64, string) {
	if d.CurrentBidPrice != nil && d.CurrentBidPrice.Value != "" {
		return d.CurrentBidPrice.Float64(), d.CurrentBidPrice.Currency
	}
	if d.Price != nil {
		return d.Price.Float64(), d.Price.Currency
	}
	return 0, "GBP"
}

func (d ItemDetail) IsOutOfStock() bool {
	if len(d.EstimatedAvailabilities) == 0 {
		return false
	}
	for _, a := range d.EstimatedAvailabilities {
		if a.EstimatedAvailabilityStatus == "IN_STOCK" || a.EstimatedAvailabilityStatus == "LIMITED_STOCK" {
			return false
		}
	}
	return true
}

func (d ItemDetail) HasSoldQuantity() bool {
	for _, a := range d.EstimatedAvailabilities {
		if a.EstimatedSoldQuantity > 0 {
			return true
		}
	}
	return false
}

// getAccessToken fetches or returns a cached OAuth2 application token.
func (c *Client) getAccessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.accessToken != "" && time.Now().Add(60*time.Second).Before(c.tokenExpiry) {
		return c.accessToken, nil
	}
	if c.clientID == "" || c.clientSecret == "" {
		return "", fmt.Errorf("EBAY_CLIENT_ID and EBAY_CLIENT_SECRET are required")
	}

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("scope", OAuthScope)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/identity/v1/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	creds := base64.StdEncoding.EncodeToString([]byte(c.clientID + ":" + c.clientSecret))
	req.Header.Set("Authorization", "Basic "+creds)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("ebay oauth request: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ebay oauth status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", fmt.Errorf("decode ebay oauth response: %w", err)
	}
	if tok.AccessToken == "" {
		return "", fmt.Errorf("empty access_token in ebay oauth response")
	}
	c.accessToken = tok.AccessToken
	c.tokenExpiry = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	return c.accessToken, nil
}

// Search queries eBay's Browse API for active listings.
func (c *Client) Search(ctx context.Context, p SearchParams) (*SearchResponse, error) {
	token, err := c.getAccessToken(ctx)
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("q", p.Query)
	if len(p.CategoryIDs) > 0 {
		q.Set("category_ids", strings.Join(p.CategoryIDs, ","))
	}
	if p.Limit > 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.Sort != "" {
		q.Set("sort", p.Sort)
	}

	var filters []string
	if len(p.BuyingOptions) > 0 {
		filters = append(filters, "buyingOptions:{"+strings.Join(p.BuyingOptions, "|")+"}")
	}
	if len(p.Conditions) > 0 {
		filters = append(filters, "conditions:{"+strings.Join(p.Conditions, "|")+"}")
	}
	if p.MaxPrice > 0 {
		filters = append(filters, fmt.Sprintf("price:[..%.2f]", p.MaxPrice))
	}
	if len(filters) > 0 {
		q.Set("filter", strings.Join(filters, ","))
	}

	endpoint := c.baseURL + "/buy/browse/v1/item_summary/search?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-EBAY-C-MARKETPLACE-ID", c.marketplaceID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ebay search request: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ebay search status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var sr SearchResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		return nil, fmt.Errorf("decode ebay search response: %w", err)
	}
	return &sr, nil
}

// GetItem retrieves full item details, description, gallery photos, and availability status.
func (c *Client) GetItem(ctx context.Context, itemID string) (*ItemDetail, error) {
	token, err := c.getAccessToken(ctx)
	if err != nil {
		return nil, err
	}

	endpoint := c.baseURL + "/buy/browse/v1/item/" + url.PathEscape(itemID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-EBAY-C-MARKETPLACE-ID", c.marketplaceID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ebay get item %s: %w", itemID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrItemNotFound
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ebay get item %s status %d: %s", itemID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var detail ItemDetail
	if err := json.Unmarshal(body, &detail); err != nil {
		return nil, fmt.Errorf("decode ebay item %s: %w", itemID, err)
	}
	return &detail, nil
}
