package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/scubadam/ebay-hunter/internal/ai"
	"github.com/scubadam/ebay-hunter/internal/config"
	"github.com/scubadam/ebay-hunter/internal/store"
)

// DealAlert is the payload delivered to configured notification channels.
type DealAlert struct {
	WatchName       string
	Reason          string
	SuggestedMaxBid float64 // Shipping-adjusted max bid for auctions (target - shipping)
	Listing         *store.Listing
	Trend           *store.TrendStats
	Validation      *ai.ValidationResult
}

// ExtractLegacyItemID extracts the numeric eBay item ID from Browse API IDs like "v1|123456789012|0".
func ExtractLegacyItemID(itemID string) string {
	parts := strings.Split(itemID, "|")
	if len(parts) >= 2 && parts[1] != "" {
		return parts[1]
	}
	return itemID
}

type Notifier interface {
	Name() string
	Send(ctx context.Context, alert DealAlert) error
}

// MultiNotifier fans out alerts to all configured channels.
type MultiNotifier struct {
	notifiers []Notifier
}

func NewMultiNotifier(cfg config.NotifyConfig) *MultiNotifier {
	hc := &http.Client{Timeout: 15 * time.Second}
	var list []Notifier
	if cfg.DiscordWebhookURL != "" {
		list = append(list, &DiscordNotifier{webhookURL: cfg.DiscordWebhookURL, httpClient: hc})
	}
	if cfg.TelegramBotToken != "" && cfg.TelegramChatID != "" {
		list = append(list, &TelegramNotifier{
			botToken:   cfg.TelegramBotToken,
			chatID:     cfg.TelegramChatID,
			baseURL:    "https://api.telegram.org",
			httpClient: hc,
		})
	}
	if cfg.NtfyURL != "" && cfg.NtfyTopic != "" {
		list = append(list, &NtfyNotifier{
			baseURL:    strings.TrimRight(cfg.NtfyURL, "/"),
			topic:      strings.TrimLeft(cfg.NtfyTopic, "/"),
			token:      cfg.NtfyToken,
			httpClient: hc,
		})
	}
	return &MultiNotifier{notifiers: list}
}

func (m *MultiNotifier) Name() string { return "multi" }

func (m *MultiNotifier) Count() int { return len(m.notifiers) }

func (m *MultiNotifier) Send(ctx context.Context, alert DealAlert) error {
	var errs []string
	for _, n := range m.notifiers {
		if err := n.Send(ctx, alert); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", n.Name(), err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("notify errors: %s", strings.Join(errs, "; "))
	}
	return nil
}

func verdictBadge(verdict string) (emoji string, color int) {
	switch verdict {
	case ai.VerdictClean:
		return "✅ CLEAN", 0x2ECC71 // green
	case ai.VerdictCaution:
		return "⚠️ CAUTION", 0xF39C12 // orange
	case ai.VerdictReject:
		return "❌ REJECT", 0xE74C3C // red
	default:
		return "ℹ️ UNCHECKED", 0x3498DB // blue
	}
}

func formatTimeLeft(end *time.Time) string {
	if end == nil {
		return "N/A"
	}
	d := time.Until(*end)
	if d <= 0 {
		return "Ended"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
}

// DiscordNotifier sends rich embeds to a Discord webhook.
type DiscordNotifier struct {
	webhookURL string
	httpClient *http.Client
}

func (d *DiscordNotifier) Name() string { return "discord" }

func (d *DiscordNotifier) Send(ctx context.Context, a DealAlert) error {
	verdict := ""
	if a.Validation != nil {
		verdict = a.Validation.Verdict
	}
	badge, color := verdictBadge(verdict)

	fields := []map[string]any{
		{
			"name":   "Total Price",
			"value":  fmt.Sprintf("%.2f %s (item %.2f + ship %.2f)", a.Listing.TotalPrice, a.Listing.Currency, a.Listing.CurrentPrice, a.Listing.ShippingCost),
			"inline": true,
		},
		{
			"name":   "Type",
			"value":  strings.Join(a.Listing.BuyingOptions, ", "),
			"inline": true,
		},
		{
			"name":   "AI Verdict",
			"value":  badge,
			"inline": true,
		},
	}

	if a.Trend != nil && a.Trend.SampleCount > 0 {
		fields = append(fields, map[string]any{
			"name":   fmt.Sprintf("Sold Trend (%d comps)", a.Trend.SampleCount),
			"value":  fmt.Sprintf("Median %.2f | P25 %.2f | Min %.2f %s", a.Trend.Median, a.Trend.P25, a.Trend.Min, a.Trend.Currency),
			"inline": false,
		})
	}
	if a.Listing.EndTime != nil {
		fields = append(fields, map[string]any{
			"name":   "Ends In",
			"value":  fmt.Sprintf("%s (%d bids)", formatTimeLeft(a.Listing.EndTime), a.Listing.BidCount),
			"inline": true,
		})
	}
	if a.Listing.SellerUsername != "" {
		fields = append(fields, map[string]any{
			"name":   "Seller",
			"value":  fmt.Sprintf("%s (%.1f%%)", a.Listing.SellerUsername, a.Listing.SellerFeedbackPct),
			"inline": true,
		})
	}
	if a.Validation != nil && a.Validation.Summary != "" {
		fields = append(fields, map[string]any{
			"name":   "AI Summary",
			"value":  a.Validation.Summary,
			"inline": false,
		})
	}
	if a.Validation != nil && len(a.Validation.RedFlags) > 0 {
		fields = append(fields, map[string]any{
			"name":   "Red Flags",
			"value":  "• " + strings.Join(a.Validation.RedFlags, "\n• "),
			"inline": false,
		})
	}

	embed := map[string]any{
		"title":       fmt.Sprintf("[%s] %s", a.WatchName, a.Listing.Title),
		"url":         a.Listing.URL,
		"description": a.Reason,
		"color":       color,
		"fields":      fields,
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	}
	if a.Listing.ImageURL != "" {
		embed["thumbnail"] = map[string]string{"url": a.Listing.ImageURL}
	}

	payload, _ := json.Marshal(map[string]any{
		"username": "eBay Hunter",
		"embeds":   []any{embed},
	})
	return postJSON(ctx, d.httpClient, d.webhookURL, payload, nil)
}

// TelegramNotifier sends HTML-formatted alerts via Telegram Bot API.
type TelegramNotifier struct {
	botToken   string
	chatID     string
	baseURL    string
	httpClient *http.Client
}

func (t *TelegramNotifier) Name() string { return "telegram" }

func (t *TelegramNotifier) Send(ctx context.Context, a DealAlert) error {
	verdict := ""
	if a.Validation != nil {
		verdict = a.Validation.Verdict
	}
	badge, _ := verdictBadge(verdict)

	var b strings.Builder
	fmt.Fprintf(&b, "<b>%s</b> — %s\n", html.EscapeString(a.WatchName), badge)
	fmt.Fprintf(&b, "<a href=\"%s\">%s</a>\n", html.EscapeString(a.Listing.URL), html.EscapeString(a.Listing.Title))
	fmt.Fprintf(&b, "<b>Price:</b> %.2f %s (item %.2f + ship %.2f)\n", a.Listing.TotalPrice, a.Listing.Currency, a.Listing.CurrentPrice, a.Listing.ShippingCost)
	fmt.Fprintf(&b, "<b>Why:</b> %s\n", html.EscapeString(a.Reason))
	if a.Trend != nil && a.Trend.SampleCount > 0 {
		fmt.Fprintf(&b, "<b>Sold Trend (%d):</b> Median %.2f | P25 %.2f %s\n", a.Trend.SampleCount, a.Trend.Median, a.Trend.P25, a.Trend.Currency)
	}
	if a.Listing.EndTime != nil {
		fmt.Fprintf(&b, "<b>Ends in:</b> %s (%d bids)\n", formatTimeLeft(a.Listing.EndTime), a.Listing.BidCount)
	}
	if a.Validation != nil && a.Validation.Summary != "" {
		fmt.Fprintf(&b, "<b>AI:</b> %s\n", html.EscapeString(a.Validation.Summary))
	}
	if a.Validation != nil && len(a.Validation.RedFlags) > 0 {
		fmt.Fprintf(&b, "<b>Flags:</b> %s\n", html.EscapeString(strings.Join(a.Validation.RedFlags, "; ")))
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", strings.TrimRight(t.baseURL, "/"), t.botToken)
	payload, _ := json.Marshal(map[string]any{
		"chat_id":                  t.chatID,
		"text":                     b.String(),
		"parse_mode":               "HTML",
		"disable_web_page_preview": false,
	})
	return postJSON(ctx, t.httpClient, endpoint, payload, nil)
}

// NtfyNotifier sends push alerts to an ntfy server/topic.
type NtfyNotifier struct {
	baseURL    string
	topic      string
	token      string
	httpClient *http.Client
}

func (n *NtfyNotifier) Name() string { return "ntfy" }

func (n *NtfyNotifier) Send(ctx context.Context, a DealAlert) error {
	verdict := ""
	if a.Validation != nil {
		verdict = a.Validation.Verdict
	}
	badge, _ := verdictBadge(verdict)
	legacyID := ExtractLegacyItemID(a.Listing.ItemID)

	var body strings.Builder
	fmt.Fprintf(&body, "%s\n", a.Listing.Title)
	fmt.Fprintf(&body, "Total: %.2f %s (item %.2f + ship %.2f)\n", a.Listing.TotalPrice, a.Listing.Currency, a.Listing.CurrentPrice, a.Listing.ShippingCost)
	fmt.Fprintf(&body, "Why: %s\n", a.Reason)
	if a.Trend != nil && a.Trend.SampleCount > 0 {
		fmt.Fprintf(&body, "UK Trend (%d sold): Median %.2f | P25 %.2f %s\n", a.Trend.SampleCount, a.Trend.Median, a.Trend.P25, a.Trend.Currency)
	}
	if a.SuggestedMaxBid > 0 {
		fmt.Fprintf(&body, "Gixen Snipe -> Item #%s | Max Bid (ex. ship): %.2f %s\n", legacyID, a.SuggestedMaxBid, a.Listing.Currency)
	}
	if a.Listing.EndTime != nil {
		fmt.Fprintf(&body, "Ends in: %s (%d bids)\n", formatTimeLeft(a.Listing.EndTime), a.Listing.BidCount)
	}
	if a.Validation != nil && a.Validation.Summary != "" {
		fmt.Fprintf(&body, "AI (%s): %s\n", badge, a.Validation.Summary)
	}
	if a.Validation != nil && len(a.Validation.RedFlags) > 0 {
		fmt.Fprintf(&body, "Red Flags: %s\n", strings.Join(a.Validation.RedFlags, "; "))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.baseURL+"/"+n.topic, strings.NewReader(body.String()))
	if err != nil {
		return err
	}
	req.Header.Set("Title", fmt.Sprintf("[%s] %.2f %s %s", a.WatchName, a.Listing.TotalPrice, a.Listing.Currency, badge))
	req.Header.Set("Click", a.Listing.URL)

	actions := []string{
		fmt.Sprintf("view, Open eBay, %s", a.Listing.URL),
	}
	if a.SuggestedMaxBid > 0 {
		actions = append(actions, "view, Snipe on Gixen, https://www.gixen.com/index.php")
	}
	req.Header.Set("Actions", strings.Join(actions, "; "))
	req.Header.Set("Tags", "shopping_cart")
	if a.Listing.EndTime != nil && time.Until(*a.Listing.EndTime) <= time.Hour && time.Until(*a.Listing.EndTime) > 0 {
		req.Header.Set("Priority", "high")
	}
	if a.Listing.ImageURL != "" {
		req.Header.Set("Attach", a.Listing.ImageURL)
	}
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	resp, err := n.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("ntfy status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func postJSON(ctx context.Context, hc *http.Client, endpoint string, body []byte, headers map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("webhook status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}
