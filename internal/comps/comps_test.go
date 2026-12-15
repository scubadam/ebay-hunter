package comps

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/scubadam/ebay-hunter/internal/store"
)

func TestAnyAPIProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_results": 3,
			"items": []map[string]any{
				{
					"itemId":        "111",
					"title":         "Crucial Ballistix 2x16GB DDR4 3600 CL16 White",
					"price":         map[string]any{"value": 72.00, "currency": "GBP"},
					"shippingPrice": map[string]any{"value": 3.50, "currency": "GBP"},
					"soldDate":      "2026-12-01T12:00:00Z",
				},
				{
					"itemId":        "222",
					"title":         "Crucial 32GB ECC Server RAM",
					"price":         "£35.00",
					"shippingPrice": "£0.00",
					"soldDate":      "2026-12-02T12:00:00Z",
				},
				{
					"itemId":        "333",
					"title":         "Crucial Ballistix 32GB 3600MHz CL16",
					"price":         "£80.00",
					"shippingPrice": "£4.00",
					"soldDate":      "2026-12-03T12:00:00Z",
				},
			},
		})
	}))
	defer srv.Close()

	p := NewAnyAPIProvider("test-key", srv.Client())
	p.SetBaseURL(srv.URL)

	got, err := p.FetchSold(context.Background(), FetchRequest{
		WatchID:         "beast-ddr4-ballistix-2x16",
		Query:           "Crucial Ballistix 32GB 2x16GB DDR4 3600",
		MarketplaceID:   "EBAY_GB",
		ExcludeKeywords: []string{"ECC"},
	})
	if err != nil {
		t.Fatalf("FetchSold: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 non-excluded comps, got %d (%+v)", len(got), got)
	}
	if got[0].TotalPrice != 75.50 || got[0].Currency != "GBP" {
		t.Fatalf("unexpected first comp: %+v", got[0])
	}
	if got[1].TotalPrice != 84.00 || got[1].Currency != "GBP" {
		t.Fatalf("unexpected second comp: %+v", got[1])
	}
}

func TestCSVProviderAndSuggestions(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "comps.csv")
	content := `watch_id,title,price,shipping,currency,sold_date
beast-cpu-5900x,AMD Ryzen 9 5900X CPU,150.00,4.50,GBP,2026-12-01
beast-cpu-5900x,AMD Ryzen 9 5900X Box Only,15.00,3.00,GBP,2026-12-02
beast-cpu-5900x,Ryzen 9 5900X Working,165.00,0,GBP,2026-12-05
`
	if err := os.WriteFile(csvPath, []byte(content), 0644); err != nil {
		t.Fatalf("write csv: %v", err)
	}

	p := NewCSVProvider(csvPath)
	got, err := p.FetchSold(context.Background(), FetchRequest{
		WatchID:         "beast-cpu-5900x",
		MarketplaceID:   "EBAY_GB",
		ExcludeKeywords: []string{"box only"},
	})
	if err != nil {
		t.Fatalf("FetchSold CSV: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 comps, got %d", len(got))
	}
	if got[0].TotalPrice != 154.50 || got[1].TotalPrice != 165.00 {
		t.Fatalf("unexpected prices: %+v", got)
	}

	sug := SuggestPrices(&store.TrendStats{SampleCount: 10, Median: 80.0, P25: 70.0, P75: 92.0}, 15)
	if sug == nil || sug.TargetDealPrice != 68.0 || sug.MaxTotalPrice != 92.0 {
		t.Fatalf("unexpected price suggestion: %+v", sug)
	}
}
