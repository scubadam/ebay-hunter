package store

import (
	"context"
	"testing"
	"time"
)

func TestStoreLifecycleAndTrends(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	end := time.Now().UTC().Add(30 * time.Minute)
	l := &Listing{
		ItemID:            "v1|12345|0",
		WatchID:           "ddr4",
		Title:             "Corsair 2x16GB DDR4 3600 CL16",
		URL:               "https://www.ebay.co.uk/itm/12345",
		BuyingOptions:     []string{"FIXED_PRICE", "BEST_OFFER"},
		CurrentPrice:      50.00,
		ShippingCost:      3.50,
		TotalPrice:        53.50,
		Currency:          "GBP",
		SellerUsername:    "goodseller",
		SellerFeedbackPct: 99.5,
		EndTime:           &end,
	}

	isNew, changed, err := st.UpsertListing(ctx, l)
	if err != nil || !isNew || changed {
		t.Fatalf("first upsert: isNew=%v changed=%v err=%v", isNew, changed, err)
	}

	// Second upsert with same price -> not new, not changed
	isNew, changed, err = st.UpsertListing(ctx, l)
	if err != nil || isNew || changed {
		t.Fatalf("second upsert: isNew=%v changed=%v err=%v", isNew, changed, err)
	}

	// Price drop -> changed = true
	l.CurrentPrice = 45.00
	l.TotalPrice = 48.50
	isNew, changed, err = st.UpsertListing(ctx, l)
	if err != nil || isNew || !changed {
		t.Fatalf("price drop upsert: isNew=%v changed=%v err=%v", isNew, changed, err)
	}

	// Save AI validation and verify it persists across upserts
	if err := st.SaveAIValidation(ctx, l.ItemID, "clean", 95, "Genuine 2x16GB CL16 kit", nil); err != nil {
		t.Fatalf("save ai validation: %v", err)
	}
	got, err := st.GetListing(ctx, l.ItemID)
	if err != nil {
		t.Fatalf("get listing: %v", err)
	}
	if got.AIVerdict != "clean" || got.AIConfidence != 95 {
		t.Fatalf("unexpected ai fields: %+v", got)
	}

	// Insert sold comps and verify trend math
	prices := []float64{50, 60, 62, 65, 70, 80}
	for i, p := range prices {
		err := st.InsertSoldComp(ctx, SoldComp{
			WatchID:    "ddr4",
			ItemID:     "sold-" + string(rune('a'+i)),
			Title:      "Sold Kit",
			TotalPrice: p,
			Currency:   "GBP",
			Source:     "tracked_auction",
			SoldAt:     time.Now().UTC().Add(-time.Duration(i) * 24 * time.Hour),
		})
		if err != nil {
			t.Fatalf("insert sold comp: %v", err)
		}
	}

	tr, err := st.GetTrendStats(ctx, "ddr4", 90)
	if err != nil {
		t.Fatalf("get trend stats: %v", err)
	}
	if tr.SampleCount != 6 {
		t.Fatalf("expected 6 comps, got %d", tr.SampleCount)
	}
	if tr.Min != 50 || tr.Max != 80 || tr.Median != 63.5 {
		t.Fatalf("unexpected stats: %+v", tr)
	}
}
