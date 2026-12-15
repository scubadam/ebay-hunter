package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/scubadam/ebay-hunter/internal/ai"
	"github.com/scubadam/ebay-hunter/internal/store"
)

func TestExtractLegacyItemID(t *testing.T) {
	if got := ExtractLegacyItemID("v1|123456789012|0"); got != "123456789012" {
		t.Fatalf("expected 123456789012, got %q", got)
	}
	if got := ExtractLegacyItemID("987654321"); got != "987654321" {
		t.Fatalf("expected 987654321, got %q", got)
	}
}

func TestNtfyAndDiscordNotifiers(t *testing.T) {
	var gotTitle, gotActions, gotPriority, gotAuth, gotBody string
	ntfySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTitle = r.Header.Get("Title")
		gotActions = r.Header.Get("Actions")
		gotPriority = r.Header.Get("Priority")
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer ntfySrv.Close()

	end := time.Now().UTC().Add(30 * time.Minute)
	alert := DealAlert{
		WatchName:       "Tau Devilfish",
		Reason:          "20% below median sold",
		SuggestedMaxBid: 18.50,
		Listing: &store.Listing{
			ItemID:        "v1|555444333222|0",
			Title:         "Warhammer 40k Tau Devilfish Unpainted",
			URL:           "https://www.ebay.co.uk/itm/555444333222",
			BuyingOptions: []string{"AUCTION"},
			CurrentPrice:  14.00,
			ShippingCost:  3.50,
			TotalPrice:    17.50,
			Currency:      "GBP",
			BidCount:      2,
			EndTime:       &end,
		},
		Trend: &store.TrendStats{SampleCount: 20, Median: 32.50, P25: 22.00, Currency: "GBP"},
		Validation: &ai.ValidationResult{
			Verdict:    ai.VerdictClean,
			Confidence: 95,
			Summary:    "Complete hull with engines and drones.",
		},
	}

	n := &NtfyNotifier{baseURL: ntfySrv.URL, topic: "ebay-hunter", token: "tk_test", httpClient: ntfySrv.Client()}
	if err := n.Send(context.Background(), alert); err != nil {
		t.Fatalf("ntfy Send: %v", err)
	}
	if gotAuth != "Bearer tk_test" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if gotPriority != "high" {
		t.Fatalf("expected high priority for ending-soon auction, got %q", gotPriority)
	}
	if !strings.Contains(gotTitle, "17.50 GBP") || !strings.Contains(gotActions, "https://www.gixen.com/index.php") {
		t.Fatalf("unexpected title/actions: title=%q actions=%q", gotTitle, gotActions)
	}
	if !strings.Contains(gotBody, "Item #555444333222") || !strings.Contains(gotBody, "18.50 GBP") {
		t.Fatalf("expected gixen item id and max bid in body: %q", gotBody)
	}

	var discordCalled bool
	discordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		discordCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer discordSrv.Close()

	d := &DiscordNotifier{webhookURL: discordSrv.URL, httpClient: discordSrv.Client()}
	if err := d.Send(context.Background(), alert); err != nil {
		t.Fatalf("discord Send: %v", err)
	}
	if !discordCalled {
		t.Fatalf("expected discord webhook to be called")
	}
}
