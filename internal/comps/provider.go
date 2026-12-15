package comps

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/scubadam/ebay-hunter/internal/store"
)

// FetchRequest specifies what historical sold comps to retrieve for a watch profile.
type FetchRequest struct {
	WatchID         string
	Query           string
	MarketplaceID   string // e.g., EBAY_GB, EBAY_US
	MaxItems        int
	ExcludeKeywords []string
}

// Provider fetches historical sold/completed listings for bootstrapping price trends.
type Provider interface {
	Name() string
	FetchSold(ctx context.Context, req FetchRequest) ([]store.SoldComp, error)
}

// PriceSuggestion recommends target_deal_price and max_total_price based on sold history.
type PriceSuggestion struct {
	TargetDealPrice float64
	MaxTotalPrice   float64
}

// SuggestPrices computes practical target and max price caps from historical sold stats.
// Target = min(P25, Median*(1-discountPct/100)); Max = max(P75, Median*1.10).
func SuggestPrices(tr *store.TrendStats, discountPct float64) *PriceSuggestion {
	if tr == nil || tr.SampleCount == 0 || tr.Median <= 0 {
		return nil
	}
	if discountPct <= 0 {
		discountPct = 15
	}
	discTarget := tr.Median * (1.0 - discountPct/100.0)
	target := discTarget
	if tr.P25 > 0 && tr.P25 < target {
		target = tr.P25
	}
	maxCap := tr.Median * 1.10
	if tr.P75 > maxCap {
		maxCap = tr.P75
	}
	return &PriceSuggestion{
		TargetDealPrice: math.Round(target*2) / 2, // round to nearest 0.50
		MaxTotalPrice:   math.Ceil(maxCap),        // round up to whole currency unit
	}
}

// ComputeTrendStats computes Min/P25/Median/P75/Max directly from an in-memory slice of SoldComps.
func ComputeTrendStats(watchID string, items []store.SoldComp) *store.TrendStats {
	stats := &store.TrendStats{WatchID: watchID, SampleCount: len(items), Currency: "GBP"}
	if len(items) == 0 {
		return stats
	}
	prices := make([]float64, 0, len(items))
	var sum float64
	for _, it := range items {
		if it.TotalPrice <= 0 {
			continue
		}
		prices = append(prices, it.TotalPrice)
		sum += it.TotalPrice
		if it.Currency != "" {
			stats.Currency = it.Currency
		}
	}
	stats.SampleCount = len(prices)
	if len(prices) == 0 {
		return stats
	}
	sort.Float64s(prices)
	pct := func(p float64) float64 {
		n := len(prices)
		if n == 1 {
			return prices[0]
		}
		rank := (p / 100.0) * float64(n-1)
		lo := int(math.Floor(rank))
		hi := int(math.Ceil(rank))
		if lo == hi {
			return prices[lo]
		}
		return prices[lo] + (rank-float64(lo))*(prices[hi]-prices[lo])
	}
	round2 := func(v float64) float64 { return math.Round(v*100) / 100 }
	stats.Min = round2(prices[0])
	stats.Max = round2(prices[len(prices)-1])
	stats.Mean = round2(sum / float64(len(prices)))
	stats.P25 = round2(pct(25))
	stats.Median = round2(pct(50))
	stats.P75 = round2(pct(75))
	return stats
}

func isExcluded(title string, keywords []string) bool {
	lower := strings.ToLower(title)
	for _, kw := range keywords {
		k := strings.ToLower(strings.TrimSpace(kw))
		if k != "" && strings.Contains(lower, k) {
			return true
		}
	}
	return false
}
