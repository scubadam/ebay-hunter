package ebay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClientOAuthCachingSearchAndGetItem(t *testing.T) {
	var oauthCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/identity/v1/oauth2/token":
			oauthCalls.Add(1)
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-123",
				"expires_in":   7200,
			})
		case r.URL.Path == "/buy/browse/v1/item_summary/search":
			if r.Header.Get("Authorization") != "Bearer tok-123" || r.Header.Get("X-EBAY-C-MARKETPLACE-ID") != "EBAY_GB" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("q") != "Ryzen 9 5900X" {
				t.Errorf("unexpected q: %s", r.URL.Query().Get("q"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 1,
				"itemSummaries": []map[string]any{
					{
						"itemId":        "v1|999888777|0",
						"title":         "AMD Ryzen 9 5900X CPU",
						"itemWebUrl":    "https://www.ebay.co.uk/itm/999888777",
						"price":         map[string]any{"value": "140.00", "currency": "GBP"},
						"buyingOptions": []string{"FIXED_PRICE"},
						"shippingOptions": []map[string]any{
							{"shippingCost": map[string]any{"value": "4.50", "currency": "GBP"}},
						},
						"seller": map[string]any{"username": "uk_seller", "feedbackPercentage": "99.6", "feedbackScore": 450},
					},
				},
			})
		case r.URL.Path == "/buy/browse/v1/item/v1|999888777|0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"itemId":      "v1|999888777|0",
				"title":       "AMD Ryzen 9 5900X CPU",
				"description": "<p>Clean pins, working pull.</p>",
				"image":       map[string]any{"imageUrl": "https://img.example/1.jpg"},
			})
		case r.URL.Path == "/buy/browse/v1/item/v1|404|0":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(ClientOptions{
		ClientID:      "id",
		ClientSecret:  "secret",
		MarketplaceID: "EBAY_GB",
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
	})

	ctx := context.Background()
	sr, err := c.Search(ctx, SearchParams{
		Query:         "Ryzen 9 5900X",
		BuyingOptions: []string{"FIXED_PRICE"},
		MaxPrice:      200,
		Sort:          "newlyListed",
		Limit:         20,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(sr.ItemSummaries) != 1 || sr.ItemSummaries[0].MinShippingCost() != 4.50 {
		t.Fatalf("unexpected search response: %+v", sr)
	}

	detail, err := c.GetItem(ctx, "v1|999888777|0")
	if err != nil || detail.Title != "AMD Ryzen 9 5900X CPU" {
		t.Fatalf("GetItem: detail=%+v err=%v", detail, err)
	}

	if _, err := c.GetItem(ctx, "v1|404|0"); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("expected ErrItemNotFound, got %v", err)
	}

	// OAuth token must be cached across all 3 API calls.
	if oauthCalls.Load() != 1 {
		t.Fatalf("expected 1 cached oauth call, got %d", oauthCalls.Load())
	}
}
