package comps

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/scubadam/ebay-hunter/internal/store"
)

// CSVProvider imports sold comps from a local CSV file (e.g., exported from Terapeak).
// Supported columns (header names case-insensitive):
//   watch_id (optional if req.WatchID is set), title, price (or total_price), shipping, currency, sold_date, item_id
type CSVProvider struct {
	filePath string
}

func NewCSVProvider(filePath string) *CSVProvider {
	return &CSVProvider{filePath: filePath}
}

func (c *CSVProvider) Name() string { return "csv" }

func (c *CSVProvider) FetchSold(_ context.Context, req FetchRequest) ([]store.SoldComp, error) {
	f, err := os.Open(c.filePath)
	if err != nil {
		return nil, fmt.Errorf("open csv %q: %w", c.filePath, err)
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.TrimLeadingSpace = true
	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("read csv header: %w", err)
	}

	col := make(map[string]int, len(header))
	for i, h := range header {
		col[strings.ToLower(strings.TrimSpace(h))] = i
	}
	get := func(row []string, keys ...string) string {
		for _, k := range keys {
			if idx, ok := col[k]; ok && idx < len(row) {
				if v := strings.TrimSpace(row[idx]); v != "" {
					return v
				}
			}
		}
		return ""
	}

	defaultCur := defaultCurrencyForMarketplace(req.MarketplaceID)
	var out []store.SoldComp
	rowNum := 1
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read csv row %d: %w", rowNum, err)
		}
		rowNum++

		wid := get(row, "watch_id", "watch")
		if wid == "" {
			wid = req.WatchID
		}
		if req.WatchID != "" && wid != req.WatchID {
			continue
		}
		if wid == "" {
			continue
		}

		title := get(row, "title", "item", "name")
		if title == "" {
			title = "CSV imported comp"
		}
		if isExcluded(title, req.ExcludeKeywords) {
			continue
		}

		priceStr := get(row, "total_price", "price", "sold_price")
		price, cur := extractMoney(priceStr, defaultCur)
		if price <= 0 {
			continue
		}
		if explicitCur := get(row, "currency"); explicitCur != "" {
			cur = strings.ToUpper(explicitCur)
		}
		if shipStr := get(row, "shipping", "shipping_price", "postage"); shipStr != "" && get(row, "total_price") == "" {
			ship, _ := extractMoney(shipStr, cur)
			price += ship
		}

		soldAt := parseFlexibleTime(get(row, "sold_date", "date", "sold_at"))
		if soldAt.IsZero() {
			soldAt = time.Now().UTC()
		}

		itemID := get(row, "item_id", "id")
		if itemID == "" {
			itemID = fmt.Sprintf("csv-%s-%d", wid, rowNum)
		}

		out = append(out, store.SoldComp{
			WatchID:    wid,
			ItemID:     itemID,
			Title:      title,
			TotalPrice: price,
			Currency:   cur,
			Source:     "csv_bootstrap",
			SoldAt:     soldAt,
		})
	}
	return out, nil
}
