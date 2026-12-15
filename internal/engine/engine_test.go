package engine

import (
	"context"
	"testing"
	"time"

	"github.com/scubadam/ebay-hunter/internal/ai"
	"github.com/scubadam/ebay-hunter/internal/config"
	"github.com/scubadam/ebay-hunter/internal/ebay"
	"github.com/scubadam/ebay-hunter/internal/notify"
	"github.com/scubadam/ebay-hunter/internal/store"
)

type mockEbay struct {
	summaries []ebay.ItemSummary
	details   map[string]*ebay.ItemDetail
}

func (m *mockEbay) Search(_ context.Context, _ ebay.SearchParams) (*ebay.SearchResponse, error) {
	return &ebay.SearchResponse{Total: len(m.summaries), ItemSummaries: m.summaries}, nil
}

func (m *mockEbay) GetItem(_ context.Context, itemID string) (*ebay.ItemDetail, error) {
	d, ok := m.details[itemID]
	if !ok {
		return nil, ebay.ErrItemNotFound
	}
	return d, nil
}

type mockValidator struct {
	verdicts map[string]*ai.ValidationResult
	calls    int
}

func (m *mockValidator) Name() string { return "mock-ai" }

func (m *mockValidator) Validate(_ context.Context, in ai.ListingInput) (*ai.ValidationResult, error) {
	m.calls++
	if v, ok := m.verdicts[in.Title]; ok {
		return v, nil
	}
	return &ai.ValidationResult{Verdict: ai.VerdictClean, Confidence: 90, Summary: "OK"}, nil
}

type mockNotifier struct {
	alerts []notify.DealAlert
}

func (m *mockNotifier) Name() string { return "mock-notify" }

func (m *mockNotifier) Send(_ context.Context, a notify.DealAlert) error {
	m.alerts = append(m.alerts, a)
	return nil
}

func TestEngineScanValidateAlertAndReconcile(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		Notify: config.NotifyConfig{AlertOnCaution: true},
		Poll:   config.PollConfig{IntervalSeconds: 600, TrendWindowDays: 90, MinCompsForAuto: 5},
		Watches: []config.WatchProfile{
			{
				ID:                   "ddr4",
				Name:                 "DDR4 2x16GB 3600 CL16",
				Query:                "DDR4 32GB 3600 CL16",
				BuyingOptions:        []string{"FIXED_PRICE", "AUCTION"},
				ExcludeKeywords:      []string{"ECC"},
				MaxTotalPrice:        75,
				TargetDealPrice:      55,
				DealDiscountPct:      15,
				EndingSoonMinutes:    60,
				MinSellerFeedbackPct: 98,
				MaxPhotos:            3,
			},
		},
	}

	endedTime := time.Now().UTC().Add(-10 * time.Minute)
	// Pre-populate an expired auction with bids so reconcileEndedListings records a sold comp!
	_, _, err = st.UpsertListing(context.Background(), &store.Listing{
		ItemID:        "old-auction-1",
		WatchID:       "ddr4",
		Title:         "G.Skill Ripjaws 2x16GB 3600 CL16",
		URL:           "https://ebay.co.uk/itm/old1",
		BuyingOptions: []string{"AUCTION"},
		CurrentPrice:  58,
		ShippingCost:  4,
		TotalPrice:    62,
		Currency:      "GBP",
		BidCount:      7,
		EndTime:       &endedTime,
	})
	if err != nil {
		t.Fatalf("seed expired auction: %v", err)
	}

	eb := &mockEbay{
		summaries: []ebay.ItemSummary{
			{
				ItemID:        "good-1",
				Title:         "Crucial Ballistix 2x16GB DDR4 3600 CL16",
				ItemWebURL:    "https://ebay.co.uk/itm/good1",
				BuyingOptions: []string{"FIXED_PRICE"},
				Price:         &ebay.Money{Value: "48.00", Currency: "GBP"},
				Seller:        ebay.Seller{Username: "seller1", FeedbackPercentage: "99.8"},
			},
			{
				ItemID:        "gotcha-2",
				Title:         "Corsair Vengeance 2x16GB DDR4 3600",
				ItemWebURL:    "https://ebay.co.uk/itm/gotcha2",
				BuyingOptions: []string{"FIXED_PRICE"},
				Price:         &ebay.Money{Value: "45.00", Currency: "GBP"},
				Seller:        ebay.Seller{Username: "seller2", FeedbackPercentage: "99.1"},
			},
			{
				ItemID:        "excluded-3",
				Title:         "Samsung 32GB DDR4 ECC Server RAM",
				ItemWebURL:    "https://ebay.co.uk/itm/excluded3",
				BuyingOptions: []string{"FIXED_PRICE"},
				Price:         &ebay.Money{Value: "30.00", Currency: "GBP"},
				Seller:        ebay.Seller{Username: "seller3", FeedbackPercentage: "100"},
			},
		},
		details: map[string]*ebay.ItemDetail{
			"good-1": {
				ItemID:      "good-1",
				Title:       "Crucial Ballistix 2x16GB DDR4 3600 CL16",
				Description: "<p>Working 2x16GB 3600 CL16 desktop kit</p>",
			},
			"gotcha-2": {
				ItemID:      "gotcha-2",
				Title:       "Corsair Vengeance 2x16GB DDR4 3600",
				Description: "<p>Photo shows CL18 and one stick untested</p>",
			},
			"old-auction-1": {
				ItemID:          "old-auction-1",
				Title:           "G.Skill Ripjaws 2x16GB 3600 CL16",
				CurrentBidPrice: &ebay.Money{Value: "60.00", Currency: "GBP"},
				BidCount:        8,
				EstimatedAvailabilities: []ebay.EstimatedAvailability{
					{EstimatedAvailabilityStatus: "OUT_OF_STOCK"},
				},
			},
		},
	}

	val := &mockValidator{
		verdicts: map[string]*ai.ValidationResult{
			"Crucial Ballistix 2x16GB DDR4 3600 CL16": {Verdict: ai.VerdictClean, Confidence: 96, Summary: "Matches 2x16GB 3600 CL16."},
			"Corsair Vengeance 2x16GB DDR4 3600":      {Verdict: ai.VerdictReject, Confidence: 93, Summary: "CL18 + untested.", RedFlags: []string{"CL18", "Untested"}},
		},
	}
	not := &mockNotifier{}

	eng := New(cfg, st, eb, val, not, nil)
	stats, err := eng.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}

	if stats.ListingsSeen != 2 {
		t.Fatalf("expected 2 non-excluded listings seen, got %d", stats.ListingsSeen)
	}
	if stats.AIValidated != 2 {
		t.Fatalf("expected 2 AI validations, got %d", stats.AIValidated)
	}
	if stats.AlertsSent != 1 || len(not.alerts) != 1 || not.alerts[0].Listing.ItemID != "good-1" {
		t.Fatalf("expected 1 alert for good-1, got %d (%+v)", stats.AlertsSent, not.alerts)
	}
	if stats.CompsRecorded != 1 {
		t.Fatalf("expected 1 sold comp recorded from expired auction, got %d", stats.CompsRecorded)
	}

	// Second scan should not re-validate or duplicate alerts
	stats2, err := eng.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("second ScanOnce: %v", err)
	}
	if stats2.AlertsSent != 0 || stats2.AIValidated != 0 {
		t.Fatalf("expected 0 new alerts/validations on repeat scan, got %+v", stats2)
	}

	// Significant price drop (£48 -> £40) on already-alerted clean listing SHOULD re-alert!
	eb.summaries[0].Price.Value = "40.00"
	stats3, err := eng.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("third ScanOnce (price drop): %v", err)
	}
	if stats3.AlertsSent != 1 || len(not.alerts) != 2 {
		t.Fatalf("expected price-drop re-alert, got stats=%+v totalAlerts=%d", stats3, len(not.alerts))
	}

	// Verify sold comp trend was stored
	tr, err := st.GetTrendStats(context.Background(), "ddr4", 90)
	if err != nil {
		t.Fatalf("GetTrendStats: %v", err)
	}
	if tr.SampleCount != 1 || tr.Median != 64.00 {
		t.Fatalf("expected 1 comp at 64.00 (60 + 4 shipping), got %+v", tr)
	}
}
