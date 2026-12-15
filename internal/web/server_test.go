package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scubadam/ebay-hunter/internal/config"
	"github.com/scubadam/ebay-hunter/internal/store"
)

func TestWebAPIAndStaticUI(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	_, _, err = st.UpsertListing(ctx, &store.Listing{
		ItemID:        "v1|1234567890|0",
		WatchID:       "tau-devilfish",
		Title:         "Tau Devilfish Unpainted",
		URL:           "https://www.ebay.co.uk/itm/1234567890",
		BuyingOptions: []string{"AUCTION"},
		CurrentPrice:  16.00,
		ShippingCost:  3.00,
		TotalPrice:    19.00,
		Currency:      "GBP",
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	_ = st.SaveAIValidation(ctx, "v1|1234567890|0", "clean", 94, "Complete hull.", nil)

	cfg := &config.Config{
		Ebay: config.EbayConfig{MarketplaceID: "EBAY_GB"},
		Poll: config.PollConfig{TrendWindowDays: 90, MinCompsForAuto: 5},
		Watches: []config.WatchProfile{
			{ID: "tau-devilfish", Name: "T'au Devilfish", TargetDealPrice: 22, MaxTotalPrice: 47},
		},
	}

	srv := NewServer(cfg, st, func(string) {}, nil)
	h := srv.Handler()

	// 1. Static HTML UI serves on /
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "eBay Hunter") {
		t.Fatalf("GET /: status=%d", rec.Code)
	}

	// 2. Overview returns watches & clean counts
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"clean_count":1`) {
		t.Fatalf("GET /api/overview: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Listings returns clean listing with Gixen max bid (22 - 3 = 19)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/listings?watch=tau-devilfish&verdict=clean", nil))
	var listResp struct {
		Listings []listingDTO `json:"listings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Listings) != 1 {
		t.Fatalf("GET /api/listings: err=%v body=%s", err, rec.Body.String())
	}
	if listResp.Listings[0].LegacyItemID != "1234567890" || listResp.Listings[0].SuggestedMaxBid != 19.0 {
		t.Fatalf("unexpected listing DTO: %+v", listResp.Listings[0])
	}

	// 4. Dismiss hides listing
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/listings/dismiss", bytes.NewBufferString(`{"item_id":"v1|1234567890|0"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST dismiss: status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/listings?watch=tau-devilfish&verdict=clean", nil))
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if len(listResp.Listings) != 0 {
		t.Fatalf("expected 0 listings after dismiss, got %d", len(listResp.Listings))
	}

	// 5. Watch CRUD: create -> pause -> delete
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/watches", bytes.NewBufferString(`{"name":"Tau Broadside","query":"Warhammer 40k Tau Broadside","target_deal_price":25,"max_total_price":40}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"tau-broadside"`) {
		t.Fatalf("POST /api/watches: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/watches/toggle", bytes.NewBufferString(`{"id":"tau-broadside","paused":true}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"paused":true`) {
		t.Fatalf("POST /api/watches/toggle: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/watches?id=tau-broadside", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/watches: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
