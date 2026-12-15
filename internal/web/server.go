package web

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/scubadam/ebay-hunter/internal/ai"
	"github.com/scubadam/ebay-hunter/internal/comps"
	"github.com/scubadam/ebay-hunter/internal/config"
	"github.com/scubadam/ebay-hunter/internal/notify"
	"github.com/scubadam/ebay-hunter/internal/store"
)

//go:embed static/*
var staticFS embed.FS

// ScanTrigger triggers an asynchronous scan cycle. If watchID is non-empty (and not "all"), only that watch is scanned.
type ScanTrigger func(watchID string)

// ItemValidator runs on-demand AI validation for a single tracked listing.
type ItemValidator func(ctx context.Context, itemID string) (*ai.ValidationResult, error)

type Server struct {
	cfg           *config.Config
	store         *store.Store
	trigger       ScanTrigger
	validator     ItemValidator
	generator     ai.WatchGenerator
	compsProvider comps.Provider
	notifier      notify.Notifier
	logger        *slog.Logger
	scanning      atomic.Bool
}

func NewServer(cfg *config.Config, st *store.Store, trigger ScanTrigger, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		cfg:     cfg,
		store:   st,
		trigger: trigger,
		logger:  logger,
	}
}

func (s *Server) SetValidator(v ItemValidator) {
	s.validator = v
}

func (s *Server) SetGenerator(g ai.WatchGenerator) {
	s.generator = g
}

func (s *Server) SetCompsProvider(p comps.Provider) {
	s.compsProvider = p
}

func (s *Server) SetNotifier(n notify.Notifier) {
	s.notifier = n
}

func (s *Server) SetScanning(v bool) {
	s.scanning.Store(v)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/overview", s.handleOverview)
	mux.HandleFunc("GET /api/watches", s.handleListWatches)
	mux.HandleFunc("POST /api/watches", s.handleUpsertWatch)
	mux.HandleFunc("POST /api/watches/generate", s.handleGenerateWatch)
	mux.HandleFunc("POST /api/watches/tune", s.handleTuneWatch)
	mux.HandleFunc("POST /api/watches/import", s.handleImportWatches)
	mux.HandleFunc("POST /api/watches/toggle", s.handleToggleWatch)
	mux.HandleFunc("POST /api/watches/alerts", s.handleToggleWatchAlerts)
	mux.HandleFunc("DELETE /api/watches", s.handleDeleteWatch)
	mux.HandleFunc("GET /api/settings/alerts", s.handleGetAlertSettings)
	mux.HandleFunc("POST /api/settings/alerts", s.handleSaveAlertSettings)
	mux.HandleFunc("POST /api/notify/test", s.handleTestNotify)
	mux.HandleFunc("GET /api/listings", s.handleListings)
	mux.HandleFunc("GET /api/comps", s.handleComps)
	mux.HandleFunc("POST /api/comps/import", s.handleImportComps)
	mux.HandleFunc("POST /api/listings/dismiss", s.handleDismiss)
	mux.HandleFunc("POST /api/listings/validate", s.handleValidateListing)
	mux.HandleFunc("POST /api/scan", s.handleTriggerScan)

	sub, _ := fs.Sub(staticFS, "static")
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("/", fileServer)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scanning": s.scanning.Load()})
}

func (s *Server) allWatches(ctx context.Context) []config.WatchProfile {
	if dbWatches, err := s.store.ListWatches(ctx, true); err == nil && len(dbWatches) > 0 {
		return dbWatches
	}
	return s.cfg.Watches
}

type watchOverview struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Query           string            `json:"query"`
	TargetDealPrice float64           `json:"target_deal_price"`
	MaxTotalPrice   float64           `json:"max_total_price"`
	Paused          bool              `json:"paused"`
	ActiveCount     int               `json:"active_count"`
	CleanCount      int               `json:"clean_count"`
	Trend           *store.TrendStats `json:"trend"`
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	watches := s.allWatches(ctx)
	out := make([]watchOverview, 0, len(watches))
	for _, wp := range watches {
		active, _ := s.store.CountActiveListings(ctx, wp.ID)
		clean, _ := s.store.CountCleanListings(ctx, wp.ID)
		trend, _ := s.store.GetTrendStats(ctx, wp.ID, s.cfg.Poll.TrendWindowDays)
		out = append(out, watchOverview{
			ID:              wp.ID,
			Name:            wp.Name,
			Query:           wp.Query,
			TargetDealPrice: wp.TargetDealPrice,
			MaxTotalPrice:   wp.MaxTotalPrice,
			Paused:          wp.Paused,
			ActiveCount:     active,
			CleanCount:      clean,
			Trend:           trend,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"marketplace": s.cfg.Ebay.MarketplaceID,
		"scanning":    s.scanning.Load(),
		"watches":     out,
	})
}

func (s *Server) handleListWatches(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"watches": s.allWatches(r.Context())})
}

func (s *Server) handleUpsertWatch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		config.WatchProfile
		SeedComps []store.SoldComp `json:"seed_comps,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid watch JSON"})
		return
	}
	wp := req.WatchProfile
	wp.ID = slugify(wp.ID)
	if wp.ID == "" {
		wp.ID = slugify(wp.Name)
	}
	if wp.ID == "" || strings.TrimSpace(wp.Query) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name/id and query are required"})
		return
	}
	if len(wp.BuyingOptions) == 0 {
		wp.BuyingOptions = []string{"FIXED_PRICE", "BEST_OFFER", "AUCTION"}
	}
	if err := s.store.UpsertWatch(r.Context(), wp); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	imported := 0
	for _, c := range req.SeedComps {
		c.WatchID = wp.ID
		if c.TotalPrice > 0 {
			if err := s.store.InsertSoldComp(r.Context(), c); err == nil {
				imported++
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"watch": wp, "comps_imported": imported})
}

func (s *Server) handleGenerateWatch(w http.ResponseWriter, r *http.Request) {
	if s.generator == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "AI watch generator requires Gemini provider"})
		return
	}
	var body struct {
		Description string `json:"description"`
		FetchComps  *bool  `json:"fetch_comps"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || strings.TrimSpace(body.Description) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "description is required"})
		return
	}

	wp, err := s.generator.GenerateWatch(r.Context(), body.Description, s.cfg.Ebay.MarketplaceID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	wp.ID = slugify(wp.Name)

	wantComps := body.FetchComps == nil || *body.FetchComps
	var soldComps []store.SoldComp
	var trend *store.TrendStats
	var compsErr string

	if wantComps && s.compsProvider != nil {
		fetched, err := s.compsProvider.FetchSold(r.Context(), comps.FetchRequest{
			WatchID:         wp.ID,
			Query:           wp.Query,
			MarketplaceID:   s.cfg.Ebay.MarketplaceID,
			MaxItems:        35,
			ExcludeKeywords: wp.ExcludeKeywords,
		})
		if err != nil {
			compsErr = err.Error()
			s.logger.Warn("comps lookup during AI watch generation failed", "query", wp.Query, "err", err)
		} else if len(fetched) > 0 {
			soldComps = fetched
			trend = comps.ComputeTrendStats(wp.ID, fetched)
			if sug := comps.SuggestPrices(trend, wp.DealDiscountPct); sug != nil {
				wp.TargetDealPrice = sug.TargetDealPrice
				wp.MaxTotalPrice = sug.MaxTotalPrice
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"watch":       wp,
		"trend":       trend,
		"comps":       soldComps,
		"comps_error": compsErr,
	})
}

func (s *Server) handleTuneWatch(w http.ResponseWriter, r *http.Request) {
	if s.generator == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "AI watch tuner requires Gemini provider"})
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "watch id is required"})
		return
	}
	var current *config.WatchProfile
	for _, wp := range s.allWatches(r.Context()) {
		if wp.ID == body.ID {
			cp := wp
			current = &cp
			break
		}
	}
	if current == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "watch not found"})
		return
	}
	samples, err := s.store.ListListingsForTuning(r.Context(), current.ID, 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if len(samples) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no live listings seen for this watch yet — run a scan first"})
		return
	}
	res, err := s.generator.TuneWatch(r.Context(), *current, samples)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"watch":        res.Watch,
		"notes":        res.Notes,
		"sample_count": len(samples),
	})
}

func (s *Server) handleImportWatches(w http.ResponseWriter, r *http.Request) {
	var list []config.WatchProfile
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&list); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected JSON array of watches"})
		return
	}
	imported := 0
	for _, wp := range list {
		wp.ID = slugify(wp.ID)
		if wp.ID == "" {
			wp.ID = slugify(wp.Name)
		}
		if wp.ID == "" || strings.TrimSpace(wp.Query) == "" {
			continue
		}
		if err := s.store.UpsertWatch(r.Context(), wp); err == nil {
			imported++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"imported": imported})
}

func (s *Server) handleToggleWatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID     string `json:"id"`
		Paused bool   `json:"paused"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	if err := s.store.SetWatchPaused(r.Context(), body.ID, body.Paused); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": body.ID, "paused": body.Paused})
}

func (s *Server) handleToggleWatchAlerts(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID            string `json:"id"`
		AlertsEnabled bool   `json:"alerts_enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	if err := s.store.SetWatchAlertsEnabled(r.Context(), body.ID, body.AlertsEnabled); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": body.ID, "alerts_enabled": body.AlertsEnabled})
}

func (s *Server) handleGetAlertSettings(w http.ResponseWriter, r *http.Request) {
	as := s.store.GetAlertSettings(r.Context(), s.cfg.Notify)
	writeJSON(w, http.StatusOK, as)
}

func (s *Server) handleSaveAlertSettings(w http.ResponseWriter, r *http.Request) {
	var as store.AlertSettings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&as); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid settings JSON"})
		return
	}
	if err := s.store.SaveAlertSettings(r.Context(), as); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, as)
}

func (s *Server) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	if s.notifier == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no notification channel configured"})
		return
	}
	end := time.Now().UTC().Add(35 * time.Minute)
	err := s.notifier.Send(r.Context(), notify.DealAlert{
		WatchName:       "Test Alert",
		Reason:          "Manual test from eBay Hunter Alert Settings",
		SuggestedMaxBid: 42.00,
		Listing: &store.Listing{
			ItemID:        "v1|123456789012|0",
			Title:         "eBay Hunter Test Notification",
			URL:           "https://www.ebay.co.uk",
			BuyingOptions: []string{"AUCTION"},
			CurrentPrice:  35.00,
			ShippingCost:  3.00,
			TotalPrice:    38.00,
			Currency:      "GBP",
			BidCount:      2,
			EndTime:       &end,
		},
		Validation: &ai.ValidationResult{
			Verdict:    ai.VerdictClean,
			Confidence: 99,
			Summary:    "Notifications are working cleanly!",
		},
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true})
}

func (s *Server) handleDeleteWatch(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id query param is required"})
		return
	}
	if err := s.store.DeleteWatch(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

type listingDTO struct {
	ItemID            string   `json:"item_id"`
	LegacyItemID      string   `json:"legacy_item_id"`
	WatchID           string   `json:"watch_id"`
	WatchName         string   `json:"watch_name"`
	Title             string   `json:"title"`
	URL               string   `json:"url"`
	ImageURL          string   `json:"image_url"`
	BuyingOptions     []string `json:"buying_options"`
	Condition         string   `json:"condition"`
	SellerFeedbackPct float64  `json:"seller_feedback_pct"`
	CurrentPrice      float64  `json:"current_price"`
	ShippingCost      float64  `json:"shipping_cost"`
	TotalPrice        float64  `json:"total_price"`
	Currency          string   `json:"currency"`
	BidCount          int      `json:"bid_count"`
	EndTime           string   `json:"end_time,omitempty"`
	AIVerdict         string   `json:"ai_verdict"`
	AIConfidence      int      `json:"ai_confidence"`
	AISummary         string   `json:"ai_summary"`
	AIRedFlags        []string `json:"ai_red_flags"`
	SuggestedMaxBid   float64  `json:"suggested_max_bid"`
	MedianSold        float64  `json:"median_sold"`
	PctVsMedian       *float64 `json:"pct_vs_median,omitempty"`
	FirstSeenAt       string   `json:"first_seen_at"`
}

func (s *Server) handleListings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	watchID := r.URL.Query().Get("watch")
	verdict := r.URL.Query().Get("verdict")
	if verdict == "" {
		verdict = "clean"
	}

	listings, err := s.store.ListActiveListings(ctx, watchID, verdict, 150)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	watches := s.allWatches(ctx)
	watchMap := make(map[string]config.WatchProfile, len(watches))
	trendMap := make(map[string]*store.TrendStats, len(watches))
	for _, wp := range watches {
		watchMap[wp.ID] = wp
		if tr, err := s.store.GetTrendStats(ctx, wp.ID, s.cfg.Poll.TrendWindowDays); err == nil {
			trendMap[wp.ID] = tr
		}
	}

	dtos := make([]listingDTO, 0, len(listings))
	for _, l := range listings {
		wp := watchMap[l.WatchID]
		tr := trendMap[l.WatchID]

		dto := listingDTO{
			ItemID:            l.ItemID,
			LegacyItemID:      notify.ExtractLegacyItemID(l.ItemID),
			WatchID:           l.WatchID,
			WatchName:         wp.Name,
			Title:             l.Title,
			URL:               l.URL,
			ImageURL:          l.ImageURL,
			BuyingOptions:     l.BuyingOptions,
			Condition:         l.Condition,
			SellerFeedbackPct: l.SellerFeedbackPct,
			CurrentPrice:      l.CurrentPrice,
			ShippingCost:      l.ShippingCost,
			TotalPrice:        l.TotalPrice,
			Currency:          l.Currency,
			BidCount:          l.BidCount,
			AIVerdict:         l.AIVerdict,
			AIConfidence:      l.AIConfidence,
			AISummary:         l.AISummary,
			AIRedFlags:        l.AIRedFlags,
			FirstSeenAt:       l.FirstSeenAt.Format(time.RFC3339),
		}
		if l.EndTime != nil {
			dto.EndTime = l.EndTime.Format(time.RFC3339)
		}
		if tr != nil && tr.SampleCount > 0 && tr.Median > 0 {
			dto.MedianSold = tr.Median
			pct := ((l.TotalPrice - tr.Median) / tr.Median) * 100.0
			dto.PctVsMedian = &pct
		}
		// Compute shipping-adjusted suggested max bid for auctions
		for _, opt := range l.BuyingOptions {
			if opt == "AUCTION" {
				target := wp.TargetDealPrice
				if tr != nil && tr.SampleCount >= s.cfg.Poll.MinCompsForAuto && tr.Median > 0 {
					t2 := tr.Median * (1.0 - wp.DealDiscountPct/100.0)
					if target <= 0 || t2 < target {
						target = t2
					}
				}
				if target > l.ShippingCost {
					dto.SuggestedMaxBid = target - l.ShippingCost
				}
				break
			}
		}
		dtos = append(dtos, dto)
	}
	writeJSON(w, http.StatusOK, map[string]any{"listings": dtos})
}

func (s *Server) handleComps(w http.ResponseWriter, r *http.Request) {
	watchID := r.URL.Query().Get("watch")
	items, err := s.store.ListSoldComps(r.Context(), watchID, 100)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"comps": items})
}

func (s *Server) handleImportComps(w http.ResponseWriter, r *http.Request) {
	var items []store.SoldComp
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&items); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json array of sold comps"})
		return
	}
	imported := 0
	for _, c := range items {
		if c.WatchID == "" || c.TotalPrice <= 0 {
			continue
		}
		if err := s.store.InsertSoldComp(r.Context(), c); err == nil {
			imported++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"imported": imported})
}

func (s *Server) handleDismiss(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ItemID string `json:"item_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ItemID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "item_id is required"})
		return
	}
	if err := s.store.DismissListing(r.Context(), body.ItemID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dismissed": true})
}

func (s *Server) handleValidateListing(w http.ResponseWriter, r *http.Request) {
	if s.validator == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "on-demand AI validator not configured"})
		return
	}
	var body struct {
		ItemID string `json:"item_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ItemID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "item_id is required"})
		return
	}
	res, err := s.validator(r.Context(), body.ItemID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"validation": res})
}

func (s *Server) handleTriggerScan(w http.ResponseWriter, r *http.Request) {
	if s.trigger == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "scan trigger unavailable"})
		return
	}
	if s.scanning.Load() {
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "already_running"})
		return
	}
	watchID := strings.TrimSpace(r.URL.Query().Get("watch"))
	if watchID == "all" {
		watchID = ""
	}
	go s.trigger(watchID)
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "started", "watch": watchID})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ListenAndServe runs the HTTP server until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("web UI listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
}
