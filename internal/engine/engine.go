package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/scubadam/ebay-hunter/internal/ai"
	"github.com/scubadam/ebay-hunter/internal/config"
	"github.com/scubadam/ebay-hunter/internal/ebay"
	"github.com/scubadam/ebay-hunter/internal/notify"
	"github.com/scubadam/ebay-hunter/internal/store"
)

// EbayAPI defines the subset of ebay.Client used by the engine (easy to mock in tests).
type EbayAPI interface {
	Search(ctx context.Context, p ebay.SearchParams) (*ebay.SearchResponse, error)
	GetItem(ctx context.Context, itemID string) (*ebay.ItemDetail, error)
}

type Engine struct {
	cfg       *config.Config
	store     *store.Store
	ebay      EbayAPI
	validator ai.Validator
	notifier  notify.Notifier
	logger    *slog.Logger
}

func New(cfg *config.Config, st *store.Store, eb EbayAPI, val ai.Validator, not notify.Notifier, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		cfg:       cfg,
		store:     st,
		ebay:      eb,
		validator: val,
		notifier:  not,
		logger:    logger,
	}
}

// ScanStats summarizes a single ScanOnce execution.
type ScanStats struct {
	WatchesProcessed int
	ListingsSeen     int
	NewListings      int
	AIValidated      int
	AlertsSent       int
	CompsRecorded    int
}

func (e *Engine) activeWatches(ctx context.Context) []config.WatchProfile {
	if dbWatches, err := e.store.ListWatches(ctx, false); err == nil && len(dbWatches) > 0 {
		return dbWatches
	}
	// If DB has watches but all are paused, return empty instead of falling back to YAML.
	if allWatches, err := e.store.ListWatches(ctx, true); err == nil && len(allWatches) > 0 {
		return nil
	}
	return e.cfg.Watches
}

func (e *Engine) allWatches(ctx context.Context) []config.WatchProfile {
	if allWatches, err := e.store.ListWatches(ctx, true); err == nil && len(allWatches) > 0 {
		return allWatches
	}
	return e.cfg.Watches
}

// ScanOnce runs one full cycle: scans all active watches that are due according to their
// per-watch poll_interval_minutes (or forceAll=false on scheduled ticks), then reconciles ended items.
func (e *Engine) ScanOnce(ctx context.Context) (*ScanStats, error) {
	return e.scanActive(ctx, true)
}

// ScanDue scans only active watches whose per-watch poll_interval_minutes has elapsed since last_scanned_at.
func (e *Engine) ScanDue(ctx context.Context) (*ScanStats, error) {
	return e.scanActive(ctx, false)
}

func (e *Engine) scanActive(ctx context.Context, forceAll bool) (*ScanStats, error) {
	stats := &ScanStats{}
	now := time.Now().UTC()
	for _, w := range e.activeWatches(ctx) {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		if !forceAll && !isWatchDue(w, e.cfg.Poll.Interval(), now) {
			continue
		}
		if err := e.scanWatch(ctx, w, stats); err != nil {
			e.logger.Error("watch scan failed", "watch", w.ID, "err", err)
		} else {
			_ = e.store.MarkWatchScanned(ctx, w.ID, now)
		}
		stats.WatchesProcessed++
	}

	recorded, err := e.reconcileEndedListings(ctx)
	if err != nil {
		e.logger.Warn("reconcile ended listings error", "err", err)
	}
	stats.CompsRecorded = recorded
	return stats, nil
}

func isWatchDue(w config.WatchProfile, defaultInterval time.Duration, now time.Time) bool {
	if w.LastScannedAt == "" {
		return true
	}
	last, err := time.Parse(time.RFC3339, w.LastScannedAt)
	if err != nil {
		return true
	}
	iv := defaultInterval
	if w.PollIntervalMinutes > 0 {
		iv = time.Duration(w.PollIntervalMinutes) * time.Minute
	}
	// Allow 30s jitter tolerance so a 10m ticker fires a 10m watch cleanly every tick.
	return now.Sub(last) >= iv-30*time.Second
}

// ScanWatch scans a single watch by ID (even if paused) and prunes active listings matching its exclude keywords.
func (e *Engine) ScanWatch(ctx context.Context, watchID string) (*ScanStats, error) {
	stats := &ScanStats{}
	var target *config.WatchProfile
	for _, w := range e.allWatches(ctx) {
		if w.ID == watchID {
			cp := w
			target = &cp
			break
		}
	}
	if target == nil {
		return stats, fmt.Errorf("watch %q not found", watchID)
	}
	if pruned, err := e.store.DismissExcludedActive(ctx, target.ID, target.ExcludeKeywords); err == nil && pruned > 0 {
		e.logger.Info("pruned newly excluded listings", "watch", target.ID, "pruned", pruned)
	}
	if err := e.scanWatch(ctx, *target, stats); err != nil {
		return stats, err
	}
	_ = e.store.MarkWatchScanned(ctx, target.ID, time.Now().UTC())
	stats.WatchesProcessed = 1
	return stats, nil
}

func (e *Engine) scanWatch(ctx context.Context, w config.WatchProfile, stats *ScanStats) error {
	trend, err := e.store.GetTrendStats(ctx, w.ID, e.cfg.Poll.TrendWindowDays)
	if err != nil {
		return fmt.Errorf("get trend stats: %w", err)
	}

	alertSettings := e.store.GetAlertSettings(ctx, e.cfg.Notify)
	if w.EndingSoonMinutes <= 0 && alertSettings.DefaultEndingSoonHours > 0 {
		w.EndingSoonMinutes = int(alertSettings.DefaultEndingSoonHours * 60)
	}

	sorts := []string{"newlyListed"}
	if wantsAuctions(w.BuyingOptions) {
		sorts = append(sorts, "endingSoonest")
	}

	type dealCandidate struct {
		listing *store.Listing
		reason  string
	}
	var candidates []dealCandidate

	seenThisRun := make(map[string]bool)
	for _, sortMode := range sorts {
		resp, err := e.ebay.Search(ctx, ebay.SearchParams{
			Query:         w.Query,
			CategoryIDs:   w.CategoryIDs,
			BuyingOptions: w.BuyingOptions,
			Conditions:    w.Conditions,
			MaxPrice:      w.MaxTotalPrice,
			Sort:          sortMode,
			Limit:         w.Limit,
		})
		if err != nil {
			return fmt.Errorf("ebay search (%s): %w", sortMode, err)
		}

		for _, item := range resp.ItemSummaries {
			if seenThisRun[item.ItemID] {
				continue
			}
			seenThisRun[item.ItemID] = true

			if isExcluded(item.Title, w.ExcludeKeywords) {
				continue
			}
			if w.MinSellerFeedbackPct > 0 && item.Seller.FeedbackPct() > 0 && item.Seller.FeedbackPct() < w.MinSellerFeedbackPct {
				continue
			}

			price, cur := item.EffectivePrice()
			ship := item.MinShippingCost()
			total := price + ship

			imgURL := ""
			if item.Image != nil {
				imgURL = item.Image.ImageURL
			}

			listing := &store.Listing{
				ItemID:            item.ItemID,
				WatchID:           w.ID,
				Title:             item.Title,
				URL:               item.ItemWebURL,
				ImageURL:          imgURL,
				BuyingOptions:     item.BuyingOptions,
				Condition:         item.Condition,
				SellerFeedbackPct: item.Seller.FeedbackPct(),
				CurrentPrice:      price,
				ShippingCost:      ship,
				TotalPrice:        total,
				Currency:          cur,
				BidCount:          item.BidCount,
				EndTime:           item.ParsedEndTime(),
				Status:            store.StatusActive,
			}

			isNew, _, err := e.store.UpsertListing(ctx, listing)
			if err != nil {
				e.logger.Warn("upsert listing failed", "item_id", item.ItemID, "err", err)
				continue
			}
			stats.ListingsSeen++
			if isNew {
				stats.NewListings++
			}

			// Collect unalerted deal candidates (or previously alerted clean listings with a significant price drop).
			isDeal, reason := EvaluateDeal(w, listing, trend, e.cfg.Poll.MinCompsForAuto, time.Now().UTC())
			if isDeal {
				if listing.AlertedAt == nil {
					candidates = append(candidates, dealCandidate{listing: listing, reason: reason})
				} else if isSignificantPriceDrop(listing) {
					dropReason := fmt.Sprintf("📉 Price dropped %.2f → %.2f %s! (%s)", listing.AlertedPrice, listing.TotalPrice, listing.Currency, reason)
					candidates = append(candidates, dealCandidate{listing: listing, reason: dropReason})
				}
			}
		}
	}

	// Rank candidates cheapest total delivered price first.
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].listing.TotalPrice < candidates[j].listing.TotalPrice
	})

	maxAlerts := alertSettings.MaxAlertsPerWatch
	if maxAlerts <= 0 {
		maxAlerts = 2
	}
	inQuietHours := alertSettings.QuietHoursEnabled && isInQuietHours(time.Now(), alertSettings.QuietStart, alertSettings.QuietEnd)
	alertsThisWatch := 0

	for _, cand := range candidates {
		if alertsThisWatch >= maxAlerts {
			break
		}
		listing := cand.listing
		reason := cand.reason

		var valRes *ai.ValidationResult
		if listing.AIVerdict == "" {
			valRes, err = e.validateListing(ctx, w, listing)
			if err != nil {
				e.logger.Warn("ai validation failed", "item_id", listing.ItemID, "err", err)
				continue
			}
			stats.AIValidated++
			listing.AIVerdict = valRes.Verdict
			listing.AIConfidence = valRes.Confidence
			listing.AISummary = valRes.Summary
			listing.AIRedFlags = valRes.RedFlags
		} else {
			valRes = &ai.ValidationResult{
				Verdict:    listing.AIVerdict,
				Confidence: listing.AIConfidence,
				Summary:    listing.AISummary,
				RedFlags:   listing.AIRedFlags,
			}
		}

		if !shouldAlert(valRes.Verdict, alertSettings.AlertOnCaution) {
			e.logger.Info("skipping alert due to AI verdict",
				"watch", w.ID, "item_id", listing.ItemID, "verdict", valRes.Verdict, "flags", valRes.RedFlags)
			_ = e.store.MarkAlerted(ctx, listing.ItemID, listing.TotalPrice, time.Now().UTC())
			continue
		}

		// Respect global alerts toggle, quiet hours, and per-watch alert preferences.
		if !alertSettings.Enabled || !w.IsAlertsEnabled() || !matchesWatchAlertRules(w, listing, time.Now().UTC()) {
			alertsThisWatch++
			continue
		}
		if inQuietHours {
			e.logger.Info("suppressing alert during quiet hours", "watch", w.ID, "item_id", listing.ItemID)
			alertsThisWatch++
			continue
		}

		var maxBid float64
		if isAuction(listing.BuyingOptions) {
			target := w.TargetDealPrice
			if trend != nil && trend.SampleCount >= e.cfg.Poll.MinCompsForAuto && trend.Median > 0 {
				trendTarget := trend.Median * (1.0 - w.DealDiscountPct/100.0)
				if target <= 0 || trendTarget < target {
					target = trendTarget
				}
			}
			if target > listing.ShippingCost {
				maxBid = target - listing.ShippingCost
			}
		}

		alert := notify.DealAlert{
			WatchName:       w.Name,
			Reason:          reason,
			SuggestedMaxBid: maxBid,
			Listing:         listing,
			Trend:           trend,
			Validation:      valRes,
		}
		if e.notifier != nil {
			if err := e.notifier.Send(ctx, alert); err != nil {
				e.logger.Error("send alert failed", "item_id", listing.ItemID, "err", err)
				continue
			}
		}
		_ = e.store.MarkAlerted(ctx, listing.ItemID, listing.TotalPrice, time.Now().UTC())
		alertsThisWatch++
		stats.AlertsSent++
		e.logger.Info("deal alert sent",
			"watch", w.ID, "item_id", listing.ItemID, "total", listing.TotalPrice,
			"verdict", valRes.Verdict, "reason", reason)
	}
	return nil
}

// ValidateItem runs on-demand AI photo & description validation for any tracked listing by item_id.
func (e *Engine) ValidateItem(ctx context.Context, itemID string) (*ai.ValidationResult, error) {
	listing, err := e.store.GetListing(ctx, itemID)
	if err != nil {
		return nil, fmt.Errorf("lookup listing %s: %w", itemID, err)
	}
	var watch config.WatchProfile
	found := false
	for _, w := range e.allWatches(ctx) {
		if w.ID == listing.WatchID {
			watch = w
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("watch %q not found in config", listing.WatchID)
	}
	return e.validateListing(ctx, watch, listing)
}

func (e *Engine) validateListing(ctx context.Context, w config.WatchProfile, listing *store.Listing) (*ai.ValidationResult, error) {
	detail, err := e.ebay.GetItem(ctx, listing.ItemID)
	if err != nil {
		return nil, fmt.Errorf("fetch full item details: %w", err)
	}

	aspects := make(map[string]string, len(detail.LocalizedAspects))
	for _, a := range detail.LocalizedAspects {
		if a.Name != "" && a.Value != "" {
			aspects[a.Name] = a.Value
		}
	}

	input := ai.ListingInput{
		WatchName:            w.Name,
		SearchQuery:          w.Query,
		GotchaPrompt:         w.GotchaPrompt,
		Title:                detail.Title,
		Condition:            detail.Condition,
		ConditionDescription: detail.ConditionDescription,
		DescriptionHTML:      detail.Description,
		Aspects:              aspects,
		TotalPrice:           listing.TotalPrice,
		Currency:             listing.Currency,
		SellerFeedbackPct:    detail.Seller.FeedbackPct(),
		SellerFeedbackScore:  detail.Seller.FeedbackScore,
		ImageURLs:            detail.AllImageURLs(w.MaxPhotos),
	}

	res, err := e.validator.Validate(ctx, input)
	if err != nil {
		return nil, err
	}
	if err := e.store.SaveAIValidation(ctx, listing.ItemID, res.Verdict, res.Confidence, res.Summary, res.RedFlags); err != nil {
		return res, fmt.Errorf("save ai validation: %w", err)
	}
	return res, nil
}

// reconcileEndedListings checks previously active listings that have expired or vanished from searches,
// recording sold items into sold_comps to automatically build price trend history.
func (e *Engine) reconcileEndedListings(ctx context.Context) (int, error) {
	now := time.Now().UTC()
	staleAge := max(2*e.cfg.Poll.Interval(), 30*time.Minute)
	candidates, err := e.store.ListStaleOrExpiredActive(ctx, now, now.Add(-staleAge), 40)
	if err != nil {
		return 0, err
	}

	recorded := 0
	for _, l := range candidates {
		if ctx.Err() != nil {
			return recorded, ctx.Err()
		}
		detail, err := e.ebay.GetItem(ctx, l.ItemID)
		if errors.Is(err, ebay.ErrItemNotFound) {
			// Listing removed/ended. If it was an auction with bids, treat last seen price as sold comp.
			status := store.StatusEndedUnknown
			if isAuction(l.BuyingOptions) && l.BidCount > 0 {
				status = store.StatusEndedSold
				if err := e.store.InsertSoldComp(ctx, store.SoldComp{
					WatchID:    l.WatchID,
					ItemID:     l.ItemID,
					Title:      l.Title,
					TotalPrice: l.TotalPrice,
					Currency:   l.Currency,
					Source:     "tracked_auction",
					SoldAt:     now,
				}); err == nil {
					recorded++
				}
			}
			_ = e.store.MarkListingEnded(ctx, l.ItemID, status, l.TotalPrice, now)
			continue
		}
		if err != nil {
			e.logger.Debug("reconcile get item error", "item_id", l.ItemID, "err", err)
			continue
		}

		// Item still queryable: check if ended / out of stock.
		endPassed := l.EndTime != nil && !l.EndTime.After(now)
		outOfStock := detail.IsOutOfStock()

		if endPassed || outOfStock {
			finalItemPrice, cur := detail.EffectivePrice()
			finalTotal := finalItemPrice + l.ShippingCost
			if finalTotal <= 0 {
				finalTotal = l.TotalPrice
			}
			if cur == "" {
				cur = l.Currency
			}

			switch {
			case isAuction(l.BuyingOptions) && (detail.BidCount > 0 || l.BidCount > 0):
				_ = e.store.MarkListingEnded(ctx, l.ItemID, store.StatusEndedSold, finalTotal, now)
				if err := e.store.InsertSoldComp(ctx, store.SoldComp{
					WatchID:    l.WatchID,
					ItemID:     l.ItemID,
					Title:      l.Title,
					TotalPrice: finalTotal,
					Currency:   cur,
					Source:     "tracked_auction",
					SoldAt:     now,
				}); err == nil {
					recorded++
				}
			case outOfStock || detail.HasSoldQuantity():
				_ = e.store.MarkListingEnded(ctx, l.ItemID, store.StatusEndedSold, finalTotal, now)
				if err := e.store.InsertSoldComp(ctx, store.SoldComp{
					WatchID:    l.WatchID,
					ItemID:     l.ItemID,
					Title:      l.Title,
					TotalPrice: finalTotal,
					Currency:   cur,
					Source:     "tracked_bin_gone",
					SoldAt:     now,
				}); err == nil {
					recorded++
				}
			default:
				_ = e.store.MarkListingEnded(ctx, l.ItemID, store.StatusEndedUnsold, finalTotal, now)
			}
		} else {
			// Still active; refresh last_seen_at so we don't re-check immediately.
			p, cur := detail.EffectivePrice()
			l.CurrentPrice = p
			l.TotalPrice = p + l.ShippingCost
			l.Currency = cur
			l.BidCount = detail.BidCount
			_, _, _ = e.store.UpsertListing(ctx, l)
		}
	}
	return recorded, nil
}

// EvaluateDeal determines whether a listing qualifies as a deal worth validating and alerting.
func EvaluateDeal(w config.WatchProfile, l *store.Listing, trend *store.TrendStats, minComps int, now time.Time) (bool, string) {
	if w.MaxTotalPrice > 0 && l.TotalPrice > w.MaxTotalPrice {
		return false, ""
	}

	// 1. Trend-based deal detection (once we have enough sold comps in the DB).
	if trend != nil && trend.SampleCount >= minComps && trend.Median > 0 {
		threshold := trend.Median * (1.0 - w.DealDiscountPct/100.0)
		if l.TotalPrice <= threshold {
			pctBelow := ((trend.Median - l.TotalPrice) / trend.Median) * 100.0
			return true, fmt.Sprintf("%.0f%% below median sold (%.2f %s)", pctBelow, trend.Median, trend.Currency)
		}
	}

	// 2. Manual target price deal detection (works immediately on day 1).
	if w.TargetDealPrice > 0 && l.TotalPrice <= w.TargetDealPrice {
		return true, fmt.Sprintf("At or below target price (%.2f %s)", w.TargetDealPrice, l.Currency)
	}

	// 3. Ending soon auction alert (under max price or below median).
	if isAuction(l.BuyingOptions) && l.EndTime != nil {
		remaining := l.EndTime.Sub(now)
		if remaining > 0 && remaining <= time.Duration(w.EndingSoonMinutes)*time.Minute {
			remLabel := fmt.Sprintf("%dm", int(remaining.Minutes()))
			if remaining >= time.Hour {
				remLabel = fmt.Sprintf("%dh %dm", int(remaining.Hours()), int(remaining.Minutes())%60)
			}
			if trend != nil && trend.SampleCount >= minComps && trend.Median > 0 {
				if l.TotalPrice < trend.Median {
					return true, fmt.Sprintf("Auction ending in %s below median (%.2f %s)", remLabel, trend.Median, trend.Currency)
				}
			} else {
				return true, fmt.Sprintf("Auction ending in %s (%d bids)", remLabel, l.BidCount)
			}
		}
	}

	// 4. Best Offer listings at or below target/median (skip overpriced BIN+BO).
	if hasBuyingOption(l.BuyingOptions, "BEST_OFFER") {
		ref := w.TargetDealPrice
		if trend != nil && trend.SampleCount >= minComps && trend.Median > 0 {
			ref = trend.Median * (1.0 - w.DealDiscountPct/100.0)
		}
		if ref > 0 && l.TotalPrice <= ref {
			return true, fmt.Sprintf("Best Offer open at/below target (%.2f %s)", ref, l.Currency)
		}
	}

	return false, ""
}

func shouldAlert(verdict string, alertOnCaution bool) bool {
	switch verdict {
	case ai.VerdictClean, "":
		return true
	case ai.VerdictCaution:
		return alertOnCaution
	default:
		return false
	}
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

func wantsAuctions(opts []string) bool {
	return len(opts) == 0 || hasBuyingOption(opts, "AUCTION")
}

func isAuction(opts []string) bool {
	return hasBuyingOption(opts, "AUCTION")
}

func hasBuyingOption(opts []string, target string) bool {
	return slices.Contains(opts, target)
}

// isSignificantPriceDrop returns true if a previously alerted clean listing dropped
// by at least 10% or 5.00 currency units below the last alerted price.
func isSignificantPriceDrop(l *store.Listing) bool {
	if l.AlertedAt == nil || l.AIVerdict != ai.VerdictClean || l.AlertedPrice <= 0 {
		return false
	}
	drop := l.AlertedPrice - l.TotalPrice
	if drop <= 0 {
		return false
	}
	return drop >= 5.0 || (drop/l.AlertedPrice) >= 0.10
}

func matchesWatchAlertRules(w config.WatchProfile, l *store.Listing, now time.Time) bool {
	isBINOrBO := hasBuyingOption(l.BuyingOptions, "FIXED_PRICE") || hasBuyingOption(l.BuyingOptions, "BEST_OFFER")
	if isBINOrBO && w.IsAlertOnBIN() {
		return true
	}
	// Pure auctions only alert once they enter the ending-soon window (e.g. <= 10h)
	// so 7-day auctions starting at £0.99 don't fire premature alerts.
	if isAuction(l.BuyingOptions) && w.IsAlertOnEndingSoon() {
		if l.EndTime == nil {
			return false
		}
		remaining := l.EndTime.Sub(now)
		return remaining > 0 && remaining <= time.Duration(w.EndingSoonMinutes)*time.Minute
	}
	return false
}

// isInQuietHours checks if local time `now` falls within [startHHMM, endHHMM), supporting overnight ranges (e.g. 22:30 -> 07:30).
func isInQuietHours(now time.Time, startHHMM, endHHMM string) bool {
	parseMin := func(s string) (int, bool) {
		var h, m int
		if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d:%d", &h, &m); err != nil {
			return 0, false
		}
		if h < 0 || h > 23 || m < 0 || m > 59 {
			return 0, false
		}
		return h*60 + m, true
	}
	start, ok1 := parseMin(startHHMM)
	end, ok2 := parseMin(endHHMM)
	if !ok1 || !ok2 || start == end {
		return false
	}
	cur := now.Hour()*60 + now.Minute()
	if start < end {
		return cur >= start && cur < end
	}
	// Overnight wrap (e.g. 22:30 to 07:30)
	return cur >= start || cur < end
}
