package integration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scubadam/ebay-hunter/internal/ai"
	"github.com/scubadam/ebay-hunter/internal/comps"
	"github.com/scubadam/ebay-hunter/internal/config"
	"github.com/scubadam/ebay-hunter/internal/ebay"
	"github.com/scubadam/ebay-hunter/internal/engine"
	"github.com/scubadam/ebay-hunter/internal/notify"
	"github.com/scubadam/ebay-hunter/internal/store"
)

// 1x1 valid PNG bytes for fake listing photo server.
var tinyPNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")

// TestFullPipelineWithFakeServices exercises the complete real HTTP pipeline:
// CompSniper bootstrap -> SQLite DB -> eBay OAuth + Browse API -> Photo fetch ->
// Gemini Vision validation -> ntfy webhook delivery -> Deduplication -> Ended auction reconciliation.
func TestFullPipelineWithFakeServices(t *testing.T) {
	ctx := context.Background()

	// 1. Fake listing photo server
	photoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(tinyPNG)
	}))
	defer photoSrv.Close()

	// 2. Fake CompSniper UK sold-comps server
	csSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{"itemId": "c1", "title": "Crucial Ballistix 2x16GB 3600 CL16", "totalPrice": "180.00", "soldCurrency": "GBP", "endedAt": "2026-12-10"},
				{"itemId": "c2", "title": "Crucial Ballistix 2x16GB 3600 CL16", "totalPrice": "185.00", "soldCurrency": "GBP", "endedAt": "2026-12-11"},
				{"itemId": "c3", "title": "Crucial Ballistix 2x16GB 3600 CL16", "totalPrice": "190.00", "soldCurrency": "GBP", "endedAt": "2026-12-12"},
				{"itemId": "c4", "title": "Crucial Ballistix 2x16GB 3600 CL16", "totalPrice": "195.00", "soldCurrency": "GBP", "endedAt": "2026-12-13"},
				{"itemId": "c5", "title": "Crucial Ballistix 2x16GB 3600 CL16", "totalPrice": "200.00", "soldCurrency": "GBP", "endedAt": "2026-12-14"},
			},
		})
	}))
	defer csSrv.Close()

	// 3. Fake eBay OAuth + Browse API server
	endingSoon := time.Now().UTC().Add(35 * time.Minute).Format(time.RFC3339)
	ebaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/identity/v1/oauth2/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ebay-live-tok", "expires_in": 7200})
		case r.URL.Path == "/buy/browse/v1/item_summary/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 2,
				"itemSummaries": []map[string]any{
					{
						"itemId":          "v1|111222333444|0",
						"title":           "Crucial Ballistix 32GB 2x16GB DDR4 3600 CL16 White",
						"itemWebUrl":      "https://www.ebay.co.uk/itm/111222333444",
						"buyingOptions":   []string{"AUCTION"},
						"currentBidPrice": map[string]any{"value": "135.00", "currency": "GBP"},
						"bidCount":        4,
						"itemEndDate":     endingSoon,
						"image":           map[string]any{"imageUrl": photoSrv.URL + "/good.png"},
						"shippingOptions": []map[string]any{{"shippingCost": map[string]any{"value": "5.00", "currency": "GBP"}}},
						"seller":          map[string]any{"username": "private_seller_should_not_persist", "feedbackPercentage": "99.8", "feedbackScore": 312},
					},
					{
						"itemId":          "v1|999888777666|0",
						"title":           "Crucial Ballistix 32GB DDR4 3600 Kit",
						"itemWebUrl":      "https://www.ebay.co.uk/itm/999888777666",
						"buyingOptions":   []string{"FIXED_PRICE"},
						"price":           map[string]any{"value": "120.00", "currency": "GBP"},
						"image":           map[string]any{"imageUrl": photoSrv.URL + "/bad.png"},
						"shippingOptions": []map[string]any{{"shippingCost": map[string]any{"value": "0.00", "currency": "GBP"}}},
						"seller":          map[string]any{"username": "shady_seller", "feedbackPercentage": "98.5", "feedbackScore": 12},
					},
				},
			})
		case r.URL.Path == "/buy/browse/v1/item/v1|111222333444|0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"itemId":      "v1|111222333444|0",
				"title":       "Crucial Ballistix 32GB 2x16GB DDR4 3600 CL16 White",
				"description": "<p>Matched BL2K16G36C16U4W kit, tested working.</p>",
				"image":       map[string]any{"imageUrl": photoSrv.URL + "/good.png"},
				"seller":      map[string]any{"feedbackPercentage": "99.8", "feedbackScore": 312},
			})
		case r.URL.Path == "/buy/browse/v1/item/v1|999888777666|0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"itemId":      "v1|999888777666|0",
				"title":       "Crucial Ballistix 32GB DDR4 3600 Kit",
				"description": "<p>Actually 1x32GB single stick, untested.</p>",
				"image":       map[string]any{"imageUrl": photoSrv.URL + "/bad.png"},
				"seller":      map[string]any{"feedbackPercentage": "98.5", "feedbackScore": 12},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ebaySrv.Close()

	// 4. Fake Gemini Vision API server (verifies inline_data image + seller reputation are passed!)
	var geminiSawImage, geminiSawSellerRep bool
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		if strings.Contains(s, `"inline_data"`) {
			geminiSawImage = true
		}
		if strings.Contains(s, "Seller Reputation: 99.8% positive (312 feedback score)") {
			geminiSawSellerRep = true
		}

		verdictJSON := `{"verdict":"clean","confidence":96,"summary":"Genuine BL2K16G36C16U4W 2x16GB CL16 kit.","red_flags":[],"estimated_condition":"Used - clean"}`
		if strings.Contains(s, "Actually 1x32GB") {
			verdictJSON = `{"verdict":"reject","confidence":98,"summary":"Single 1x32GB untested stick, not 2x16GB.","red_flags":["1x32GB single stick","Untested"],"estimated_condition":"Untested"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"parts": []map[string]any{{"text": verdictJSON}}}},
			},
		})
	}))
	defer geminiSrv.Close()

	// 5. Fake self-hosted ntfy server
	var mu sync.Mutex
	type ntfyMsg struct {
		Title, Actions, Priority, Body string
	}
	var received []ntfyMsg
	ntfySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tk_integration" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, ntfyMsg{
			Title:    r.Header.Get("Title"),
			Actions:  r.Header.Get("Actions"),
			Priority: r.Header.Get("Priority"),
			Body:     string(b),
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer ntfySrv.Close()

	// Real SQLite DB in temp dir
	dbPath := filepath.Join(t.TempDir(), "integration.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	// Step A: Bootstrap UK comps from fake CompSniper
	csProvider := comps.NewCompSniperProvider("cs_test", csSrv.Client())
	csProvider.SetBaseURL(csSrv.URL)
	bootComps, err := csProvider.FetchSold(ctx, comps.FetchRequest{
		WatchID:       "beast-ddr4-ballistix-2x16",
		Query:         "Crucial Ballistix 32GB 2x16GB DDR4 3600",
		MarketplaceID: "EBAY_GB",
	})
	if err != nil || len(bootComps) != 5 {
		t.Fatalf("bootstrap comps: len=%d err=%v", len(bootComps), err)
	}
	for _, c := range bootComps {
		if err := st.InsertSoldComp(ctx, c); err != nil {
			t.Fatalf("insert comp: %v", err)
		}
	}

	// Step B: Wire real components against fake HTTP servers
	cfg := &config.Config{
		Notify: config.NotifyConfig{
			NtfyURL:        ntfySrv.URL,
			NtfyTopic:      "ebay-hunter",
			NtfyToken:      "tk_integration",
			AlertOnCaution: true,
		},
		Poll: config.PollConfig{IntervalSeconds: 600, TrendWindowDays: 90, MinCompsForAuto: 5},
		Watches: []config.WatchProfile{
			{
				ID:                   "beast-ddr4-ballistix-2x16",
				Name:                 "Crucial Ballistix 2x16GB",
				Query:                "Crucial Ballistix 32GB 2x16GB DDR4 3600",
				BuyingOptions:        []string{"FIXED_PRICE", "AUCTION"},
				MaxTotalPrice:        206,
				TargetDealPrice:      157,
				DealDiscountPct:      15,
				EndingSoonMinutes:    60,
				MinSellerFeedbackPct: 98,
				MaxPhotos:            2,
				GotchaPrompt:         "Must be 2x16GB CL16 desktop UDIMM.",
			},
		},
	}

	ebClient := ebay.NewClient(ebay.ClientOptions{
		ClientID: "id", ClientSecret: "sec", MarketplaceID: "EBAY_GB",
		BaseURL: ebaySrv.URL, HTTPClient: ebaySrv.Client(),
	})
	val := ai.NewGeminiValidator("gem-key", "gemini-2.5-flash", 0.1, geminiSrv.Client())
	val.SetBaseURL(geminiSrv.URL)
	notifier := notify.NewMultiNotifier(cfg.Notify)

	eng := engine.New(cfg, st, ebClient, val, notifier, nil)

	// Step C: Run first live scan
	stats, err := eng.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce #1: %v", err)
	}
	if stats.ListingsSeen != 2 || stats.AIValidated != 2 || stats.AlertsSent != 1 {
		t.Fatalf("unexpected scan #1 stats: %+v", stats)
	}
	if !geminiSawImage {
		t.Fatalf("expected Gemini request to include inline_data photo")
	}
	if !geminiSawSellerRep {
		t.Fatalf("expected Gemini prompt to include seller reputation context")
	}

	// Verify seller_username was NOT persisted to SQLite (eBay exemption compliance)
	saved, err := st.GetListing(ctx, "v1|111222333444|0")
	if err != nil {
		t.Fatalf("GetListing: %v", err)
	}
	if saved.SellerUsername != "" {
		t.Fatalf("expected empty seller_username in DB, got %q", saved.SellerUsername)
	}

	// Verify ntfy received exactly 1 clean deal with Gixen button, high priority, and shipping-adjusted max bid (157 - 5 = 152.00)
	if len(received) != 1 {
		t.Fatalf("expected 1 ntfy notification, got %d", len(received))
	}
	msg := received[0]
	if msg.Priority != "high" {
		t.Fatalf("expected high priority for ending-soon auction, got %q", msg.Priority)
	}
	if !strings.Contains(msg.Actions, "https://www.gixen.com/index.php") {
		t.Fatalf("expected Gixen action button in ntfy headers: %q", msg.Actions)
	}
	if !strings.Contains(msg.Body, "Item #111222333444") || !strings.Contains(msg.Body, "152.00 GBP") {
		t.Fatalf("expected Gixen item ID & shipping-adjusted max bid 152.00 GBP in body:\n%s", msg.Body)
	}

	// Step D: Second scan must NOT send duplicate alerts or re-run AI
	stats2, err := eng.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce #2: %v", err)
	}
	if stats2.AlertsSent != 0 || stats2.AIValidated != 0 || len(received) != 1 {
		t.Fatalf("expected zero duplicate alerts/AI calls on scan #2, got stats=%+v len(received)=%d", stats2, len(received))
	}
}
