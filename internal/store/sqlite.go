package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/scubadam/ebay-hunter/internal/config"
	_ "modernc.org/sqlite"
)

// ListingStatus tracks the lifecycle of an eBay listing.
const (
	StatusActive       = "active"
	StatusEndedSold    = "ended_sold"
	StatusEndedUnsold  = "ended_unsold"
	StatusEndedUnknown = "ended_unknown"
)

// Listing represents an eBay item tracked in SQLite.
type Listing struct {
	ItemID            string
	WatchID           string
	Title             string
	URL               string
	ImageURL          string
	BuyingOptions     []string
	Condition         string
	SellerUsername    string
	SellerFeedbackPct float64
	CurrentPrice      float64
	ShippingCost      float64
	TotalPrice        float64
	Currency          string
	BidCount          int
	EndTime           *time.Time
	Status            string
	AIVerdict         string
	AIConfidence      int
	AISummary         string
	AIRedFlags        []string
	AlertedAt         *time.Time
	AlertedPrice      float64
	FirstSeenAt       time.Time
	LastSeenAt        time.Time
	EndedAt           *time.Time
}

// SoldComp represents a completed/sold price record used for trend analysis.
type SoldComp struct {
	ID         int64
	WatchID    string
	ItemID     string
	Title      string
	TotalPrice float64
	Currency   string
	Source     string // tracked_auction, tracked_bin_gone, manual_seed
	SoldAt     time.Time
}

// TrendStats summarizes historical sold prices for a watch profile.
type TrendStats struct {
	WatchID     string
	SampleCount int
	Min         float64
	P25         float64
	Median      float64
	P75         float64
	Max         float64
	Mean        float64
	Currency    string
}

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" && !strings.Contains(path, "?") {
		dsn = path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate(ctx context.Context) error {
	schema := `
CREATE TABLE IF NOT EXISTS listings (
	item_id TEXT PRIMARY KEY,
	watch_id TEXT NOT NULL,
	title TEXT NOT NULL,
	url TEXT NOT NULL,
	image_url TEXT NOT NULL DEFAULT '',
	buying_options TEXT NOT NULL DEFAULT '[]',
	condition TEXT NOT NULL DEFAULT '',
	seller_username TEXT NOT NULL DEFAULT '',
	seller_feedback_pct REAL NOT NULL DEFAULT 0,
	current_price REAL NOT NULL,
	shipping_cost REAL NOT NULL DEFAULT 0,
	total_price REAL NOT NULL,
	currency TEXT NOT NULL DEFAULT 'GBP',
	bid_count INTEGER NOT NULL DEFAULT 0,
	end_time TEXT,
	status TEXT NOT NULL DEFAULT 'active',
	ai_verdict TEXT NOT NULL DEFAULT '',
	ai_confidence INTEGER NOT NULL DEFAULT 0,
	ai_summary TEXT NOT NULL DEFAULT '',
	ai_red_flags TEXT NOT NULL DEFAULT '[]',
	alerted_at TEXT,
	alerted_price REAL NOT NULL DEFAULT 0,
	dismissed INTEGER NOT NULL DEFAULT 0,
	first_seen_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	ended_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_listings_watch_status ON listings(watch_id, status);
CREATE INDEX IF NOT EXISTS idx_listings_end_time ON listings(status, end_time);

CREATE TABLE IF NOT EXISTS price_snapshots (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	item_id TEXT NOT NULL,
	watch_id TEXT NOT NULL,
	current_price REAL NOT NULL,
	shipping_cost REAL NOT NULL,
	total_price REAL NOT NULL,
	bid_count INTEGER NOT NULL DEFAULT 0,
	captured_at TEXT NOT NULL,
	FOREIGN KEY(item_id) REFERENCES listings(item_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_snapshots_item ON price_snapshots(item_id, captured_at);

CREATE TABLE IF NOT EXISTS sold_comps (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	watch_id TEXT NOT NULL,
	item_id TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL,
	total_price REAL NOT NULL,
	currency TEXT NOT NULL DEFAULT 'GBP',
	source TEXT NOT NULL,
	sold_at TEXT NOT NULL,
	UNIQUE(watch_id, item_id, source)
);

CREATE INDEX IF NOT EXISTS idx_sold_comps_watch_date ON sold_comps(watch_id, sold_at);

CREATE TABLE IF NOT EXISTS watches (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	query TEXT NOT NULL,
	category_ids TEXT NOT NULL DEFAULT '[]',
	buying_options TEXT NOT NULL DEFAULT '[]',
	conditions TEXT NOT NULL DEFAULT '[]',
	exclude_keywords TEXT NOT NULL DEFAULT '[]',
	max_total_price REAL NOT NULL DEFAULT 0,
	target_deal_price REAL NOT NULL DEFAULT 0,
	deal_discount_pct REAL NOT NULL DEFAULT 15,
	ending_soon_minutes INTEGER NOT NULL DEFAULT 60,
	min_seller_feedback_pct REAL NOT NULL DEFAULT 98,
	max_photos INTEGER NOT NULL DEFAULT 3,
	gotcha_prompt TEXT NOT NULL DEFAULT '',
	result_limit INTEGER NOT NULL DEFAULT 50,
	paused INTEGER NOT NULL DEFAULT 0,
	alerts_enabled INTEGER NOT NULL DEFAULT 1,
	alert_on_bin INTEGER NOT NULL DEFAULT 1,
	alert_on_ending_soon INTEGER NOT NULL DEFAULT 1,
	poll_interval_minutes INTEGER NOT NULL DEFAULT 0,
	last_scanned_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}
	// Idempotent column migrations for existing DBs.
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE listings ADD COLUMN dismissed INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE listings ADD COLUMN alerted_price REAL NOT NULL DEFAULT 0`)
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE watches ADD COLUMN alerts_enabled INTEGER NOT NULL DEFAULT 1`)
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE watches ADD COLUMN alert_on_bin INTEGER NOT NULL DEFAULT 1`)
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE watches ADD COLUMN alert_on_ending_soon INTEGER NOT NULL DEFAULT 1`)
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE watches ADD COLUMN poll_interval_minutes INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE watches ADD COLUMN last_scanned_at TEXT NOT NULL DEFAULT ''`)
	return nil
}

// UpsertListing inserts or updates an active listing and records a price snapshot if new or changed.
func (s *Store) UpsertListing(ctx context.Context, l *Listing) (isNew bool, priceChanged bool, err error) {
	now := time.Now().UTC()
	if l.FirstSeenAt.IsZero() {
		l.FirstSeenAt = now
	}
	l.LastSeenAt = now
	if l.Status == "" {
		l.Status = StatusActive
	}

	existing, err := s.GetListing(ctx, l.ItemID)
	if err != nil && err != sql.ErrNoRows {
		return false, false, err
	}

	buyingJSON, _ := json.Marshal(l.BuyingOptions)
	redFlagsJSON, _ := json.Marshal(l.AIRedFlags)

	var endStr sql.NullString
	if l.EndTime != nil {
		endStr = sql.NullString{String: l.EndTime.UTC().Format(time.RFC3339), Valid: true}
	}

	if existing == nil {
		isNew = true
		_, err = s.db.ExecContext(ctx, `
			INSERT INTO listings (
				item_id, watch_id, title, url, image_url, buying_options, condition,
				seller_username, seller_feedback_pct, current_price, shipping_cost,
				total_price, currency, bid_count, end_time, status,
				ai_verdict, ai_confidence, ai_summary, ai_red_flags,
				first_seen_at, last_seen_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			l.ItemID, l.WatchID, l.Title, l.URL, l.ImageURL, string(buyingJSON), l.Condition,
			l.SellerUsername, l.SellerFeedbackPct, l.CurrentPrice, l.ShippingCost,
			l.TotalPrice, l.Currency, l.BidCount, endStr, l.Status,
			l.AIVerdict, l.AIConfidence, l.AISummary, string(redFlagsJSON),
			l.FirstSeenAt.UTC().Format(time.RFC3339), l.LastSeenAt.UTC().Format(time.RFC3339),
		)
		if err != nil {
			return false, false, fmt.Errorf("insert listing %s: %w", l.ItemID, err)
		}
	} else {
		priceChanged = math.Abs(existing.TotalPrice-l.TotalPrice) > 0.009 || existing.BidCount != l.BidCount
		_, err = s.db.ExecContext(ctx, `
			UPDATE listings SET
				title = ?, url = ?, image_url = ?, buying_options = ?, condition = ?,
				seller_username = ?, seller_feedback_pct = ?, current_price = ?,
				shipping_cost = ?, total_price = ?, currency = ?, bid_count = ?,
				end_time = ?, status = ?, last_seen_at = ?
			WHERE item_id = ?
		`,
			l.Title, l.URL, l.ImageURL, string(buyingJSON), l.Condition,
			l.SellerUsername, l.SellerFeedbackPct, l.CurrentPrice,
			l.ShippingCost, l.TotalPrice, l.Currency, l.BidCount,
			endStr, l.Status, l.LastSeenAt.UTC().Format(time.RFC3339),
			l.ItemID,
		)
		if err != nil {
			return false, false, fmt.Errorf("update listing %s: %w", l.ItemID, err)
		}
		// Preserve AI & alert metadata in caller struct
		l.AIVerdict = existing.AIVerdict
		l.AIConfidence = existing.AIConfidence
		l.AISummary = existing.AISummary
		l.AIRedFlags = existing.AIRedFlags
		l.AlertedAt = existing.AlertedAt
		l.AlertedPrice = existing.AlertedPrice
		l.FirstSeenAt = existing.FirstSeenAt
	}

	if isNew || priceChanged {
		_, err = s.db.ExecContext(ctx, `
			INSERT INTO price_snapshots (item_id, watch_id, current_price, shipping_cost, total_price, bid_count, captured_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, l.ItemID, l.WatchID, l.CurrentPrice, l.ShippingCost, l.TotalPrice, l.BidCount, now.Format(time.RFC3339))
		if err != nil {
			return isNew, priceChanged, fmt.Errorf("insert snapshot %s: %w", l.ItemID, err)
		}
	}
	return isNew, priceChanged, nil
}

func (s *Store) GetListing(ctx context.Context, itemID string) (*Listing, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT item_id, watch_id, title, url, image_url, buying_options, condition,
		       seller_username, seller_feedback_pct, current_price, shipping_cost,
		       total_price, currency, bid_count, end_time, status,
		       ai_verdict, ai_confidence, ai_summary, ai_red_flags,
		       alerted_at, alerted_price, first_seen_at, last_seen_at, ended_at
		FROM listings WHERE item_id = ?
	`, itemID)
	return scanListing(row)
}

func scanListing(scanner interface{ Scan(dest ...any) error }) (*Listing, error) {
	var l Listing
	var buyingJSON, redFlagsJSON string
	var endStr, alertedStr, firstStr, lastStr, endedStr sql.NullString

	err := scanner.Scan(
		&l.ItemID, &l.WatchID, &l.Title, &l.URL, &l.ImageURL, &buyingJSON, &l.Condition,
		&l.SellerUsername, &l.SellerFeedbackPct, &l.CurrentPrice, &l.ShippingCost,
		&l.TotalPrice, &l.Currency, &l.BidCount, &endStr, &l.Status,
		&l.AIVerdict, &l.AIConfidence, &l.AISummary, &redFlagsJSON,
		&alertedStr, &l.AlertedPrice, &firstStr, &lastStr, &endedStr,
	)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(buyingJSON), &l.BuyingOptions)
	_ = json.Unmarshal([]byte(redFlagsJSON), &l.AIRedFlags)
	l.EndTime = parseNullTime(endStr)
	l.AlertedAt = parseNullTime(alertedStr)
	if t := parseNullTime(firstStr); t != nil {
		l.FirstSeenAt = *t
	}
	if t := parseNullTime(lastStr); t != nil {
		l.LastSeenAt = *t
	}
	l.EndedAt = parseNullTime(endedStr)
	return &l, nil
}

func parseNullTime(ns sql.NullString) *time.Time {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, ns.String)
	if err != nil {
		return nil
	}
	return &t
}

func (s *Store) SaveAIValidation(ctx context.Context, itemID, verdict string, confidence int, summary string, redFlags []string) error {
	flagsJSON, _ := json.Marshal(redFlags)
	_, err := s.db.ExecContext(ctx, `
		UPDATE listings SET ai_verdict = ?, ai_confidence = ?, ai_summary = ?, ai_red_flags = ?
		WHERE item_id = ?
	`, verdict, confidence, summary, string(flagsJSON), itemID)
	return err
}

func (s *Store) MarkAlerted(ctx context.Context, itemID string, price float64, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE listings SET alerted_at = ?, alerted_price = ? WHERE item_id = ?`, at.UTC().Format(time.RFC3339), price, itemID)
	return err
}

func (s *Store) MarkListingEnded(ctx context.Context, itemID, status string, finalPrice float64, endedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE listings SET status = ?, total_price = ?, ended_at = ?
		WHERE item_id = ?
	`, status, finalPrice, endedAt.UTC().Format(time.RFC3339), itemID)
	return err
}

// ListStaleOrExpiredActive returns active listings whose end_time has passed
// OR which have not been seen since staleCutoff (useful for detecting sold BIN listings).
func (s *Store) ListStaleOrExpiredActive(ctx context.Context, now time.Time, staleCutoff time.Time, limit int) ([]*Listing, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT item_id, watch_id, title, url, image_url, buying_options, condition,
		       seller_username, seller_feedback_pct, current_price, shipping_cost,
		       total_price, currency, bid_count, end_time, status,
		       ai_verdict, ai_confidence, ai_summary, ai_red_flags,
		       alerted_at, alerted_price, first_seen_at, last_seen_at, ended_at
		FROM listings
		WHERE status = ?
		  AND ((end_time IS NOT NULL AND end_time <= ?) OR last_seen_at <= ?)
		ORDER BY last_seen_at ASC
		LIMIT ?
	`, StatusActive, now.UTC().Format(time.RFC3339), staleCutoff.UTC().Format(time.RFC3339), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) InsertSoldComp(ctx context.Context, c SoldComp) error {
	if c.SoldAt.IsZero() {
		c.SoldAt = time.Now().UTC()
	}
	if c.Currency == "" {
		c.Currency = "GBP"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO sold_comps (watch_id, item_id, title, total_price, currency, source, sold_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, c.WatchID, c.ItemID, c.Title, c.TotalPrice, c.Currency, c.Source, c.SoldAt.UTC().Format(time.RFC3339))
	return err
}

func (s *Store) ClearSoldComps(ctx context.Context, watchID string) error {
	if watchID == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM sold_comps`)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sold_comps WHERE watch_id = ?`, watchID)
	return err
}

// SeedWatchesIfEmpty populates the watches table from YAML config on first run.
func (s *Store) SeedWatchesIfEmpty(ctx context.Context, profiles []config.WatchProfile) error {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watches`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	for _, w := range profiles {
		if err := s.UpsertWatch(ctx, w); err != nil {
			return err
		}
	}
	return nil
}

// UpsertWatch inserts or updates a watch profile in SQLite.
func (s *Store) UpsertWatch(ctx context.Context, w config.WatchProfile) error {
	if strings.TrimSpace(w.ID) == "" {
		return fmt.Errorf("watch id is required")
	}
	if strings.TrimSpace(w.Query) == "" {
		return fmt.Errorf("watch query is required")
	}
	if w.Name == "" {
		w.Name = w.ID
	}
	if w.DealDiscountPct <= 0 {
		w.DealDiscountPct = 15
	}
	if w.EndingSoonMinutes < 0 {
		w.EndingSoonMinutes = 0
	}
	if w.MaxPhotos <= 0 {
		w.MaxPhotos = 3
	}
	if w.Limit <= 0 || w.Limit > 200 {
		w.Limit = 50
	}

	catJSON, _ := json.Marshal(w.CategoryIDs)
	buyJSON, _ := json.Marshal(w.BuyingOptions)
	condJSON, _ := json.Marshal(w.Conditions)
	exclJSON, _ := json.Marshal(w.ExcludeKeywords)
	pausedInt := boolToInt(w.Paused)
	alertsInt := boolToInt(w.IsAlertsEnabled())
	binInt := boolToInt(w.IsAlertOnBIN())
	endingInt := boolToInt(w.IsAlertOnEndingSoon())
	now := time.Now().UTC().Format(time.RFC3339)

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO watches (
			id, name, query, category_ids, buying_options, conditions, exclude_keywords,
			max_total_price, target_deal_price, deal_discount_pct, ending_soon_minutes,
			min_seller_feedback_pct, max_photos, gotcha_prompt, result_limit, paused,
			alerts_enabled, alert_on_bin, alert_on_ending_soon, poll_interval_minutes,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			query = excluded.query,
			category_ids = excluded.category_ids,
			buying_options = excluded.buying_options,
			conditions = excluded.conditions,
			exclude_keywords = excluded.exclude_keywords,
			max_total_price = excluded.max_total_price,
			target_deal_price = excluded.target_deal_price,
			deal_discount_pct = excluded.deal_discount_pct,
			ending_soon_minutes = excluded.ending_soon_minutes,
			min_seller_feedback_pct = excluded.min_seller_feedback_pct,
			max_photos = excluded.max_photos,
			gotcha_prompt = excluded.gotcha_prompt,
			result_limit = excluded.result_limit,
			paused = excluded.paused,
			alerts_enabled = excluded.alerts_enabled,
			alert_on_bin = excluded.alert_on_bin,
			alert_on_ending_soon = excluded.alert_on_ending_soon,
			poll_interval_minutes = excluded.poll_interval_minutes,
			updated_at = excluded.updated_at
	`,
		w.ID, w.Name, w.Query, string(catJSON), string(buyJSON), string(condJSON), string(exclJSON),
		w.MaxTotalPrice, w.TargetDealPrice, w.DealDiscountPct, w.EndingSoonMinutes,
		w.MinSellerFeedbackPct, w.MaxPhotos, w.GotchaPrompt, w.Limit, pausedInt,
		alertsInt, binInt, endingInt, w.PollIntervalMinutes,
		now, now,
	)
	return err
}

func (s *Store) MarkWatchScanned(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE watches SET last_scanned_at = ? WHERE id = ?`, at.UTC().Format(time.RFC3339), id)
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func boolPtr(b bool) *bool { return &b }

func (s *Store) SetWatchAlertsEnabled(ctx context.Context, id string, enabled bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE watches SET alerts_enabled = ?, updated_at = ? WHERE id = ?`, boolToInt(enabled), time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// AlertSettings stores global notification preferences persisted in SQLite.
type AlertSettings struct {
	Enabled                bool    `json:"enabled"`
	AlertOnCaution         bool    `json:"alert_on_caution"`
	MaxAlertsPerWatch      int     `json:"max_alerts_per_watch"`
	DefaultEndingSoonHours float64 `json:"default_ending_soon_hours"` // e.g. 10h to catch overnight auctions before bed
	QuietHoursEnabled      bool    `json:"quiet_hours_enabled"`
	QuietStart             string  `json:"quiet_start"` // HH:MM (local TZ, e.g. 22:30)
	QuietEnd               string  `json:"quiet_end"`   // HH:MM (local TZ, e.g. 07:30)
}

func DefaultAlertSettings(cfg config.NotifyConfig) AlertSettings {
	maxA := cfg.MaxAlertsPerWatch
	if maxA <= 0 {
		maxA = 2
	}
	return AlertSettings{
		Enabled:                true,
		AlertOnCaution:         cfg.AlertOnCaution,
		MaxAlertsPerWatch:      maxA,
		DefaultEndingSoonHours: 10,
		QuietHoursEnabled:      false,
		QuietStart:             "22:30",
		QuietEnd:               "07:30",
	}
}

func (s *Store) GetAlertSettings(ctx context.Context, fallback config.NotifyConfig) AlertSettings {
	def := DefaultAlertSettings(fallback)
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'alert_settings'`).Scan(&raw)
	if err != nil || raw == "" {
		return def
	}
	var out AlertSettings
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return def
	}
	if out.MaxAlertsPerWatch <= 0 {
		out.MaxAlertsPerWatch = def.MaxAlertsPerWatch
	}
	if out.DefaultEndingSoonHours <= 0 {
		out.DefaultEndingSoonHours = def.DefaultEndingSoonHours
	}
	if out.QuietStart == "" {
		out.QuietStart = "22:30"
	}
	if out.QuietEnd == "" {
		out.QuietEnd = "07:30"
	}
	return out
}

func (s *Store) SaveAlertSettings(ctx context.Context, as AlertSettings) error {
	if as.MaxAlertsPerWatch <= 0 {
		as.MaxAlertsPerWatch = 2
	}
	raw, _ := json.Marshal(as)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES ('alert_settings', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, string(raw))
	return err
}

func (s *Store) SetWatchPaused(ctx context.Context, id string, paused bool) error {
	p := 0
	if paused {
		p = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE watches SET paused = ?, updated_at = ? WHERE id = ?`, p, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) DeleteWatch(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM watches WHERE id = ?`, id)
	return err
}

func (s *Store) ListWatches(ctx context.Context, includePaused bool) ([]config.WatchProfile, error) {
	q := `SELECT id, name, query, category_ids, buying_options, conditions, exclude_keywords,
	             max_total_price, target_deal_price, deal_discount_pct, ending_soon_minutes,
	             min_seller_feedback_pct, max_photos, gotcha_prompt, result_limit, paused,
	             alerts_enabled, alert_on_bin, alert_on_ending_soon,
	             poll_interval_minutes, last_scanned_at
	      FROM watches`
	if !includePaused {
		q += ` WHERE paused = 0`
	}
	q += ` ORDER BY created_at ASC, id ASC`

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []config.WatchProfile
	for rows.Next() {
		var w config.WatchProfile
		var catJSON, buyJSON, condJSON, exclJSON string
		var pausedInt, alertsInt, binInt, endingInt int
		if err := rows.Scan(
			&w.ID, &w.Name, &w.Query, &catJSON, &buyJSON, &condJSON, &exclJSON,
			&w.MaxTotalPrice, &w.TargetDealPrice, &w.DealDiscountPct, &w.EndingSoonMinutes,
			&w.MinSellerFeedbackPct, &w.MaxPhotos, &w.GotchaPrompt, &w.Limit, &pausedInt,
			&alertsInt, &binInt, &endingInt, &w.PollIntervalMinutes, &w.LastScannedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(catJSON), &w.CategoryIDs)
		_ = json.Unmarshal([]byte(buyJSON), &w.BuyingOptions)
		_ = json.Unmarshal([]byte(condJSON), &w.Conditions)
		_ = json.Unmarshal([]byte(exclJSON), &w.ExcludeKeywords)
		w.Paused = pausedInt != 0
		w.AlertsEnabled = boolPtr(alertsInt != 0)
		w.AlertOnBIN = boolPtr(binInt != 0)
		w.AlertOnEndingSoon = boolPtr(endingInt != 0)
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetTrendStats computes rolling sold price statistics for a watch profile over the last windowDays.
func (s *Store) GetTrendStats(ctx context.Context, watchID string, windowDays int) (*TrendStats, error) {
	if windowDays <= 0 {
		windowDays = 90
	}
	since := time.Now().UTC().AddDate(0, 0, -windowDays).Format(time.RFC3339)

	rows, err := s.db.QueryContext(ctx, `
		SELECT total_price, currency FROM sold_comps
		WHERE watch_id = ? AND sold_at >= ?
		ORDER BY total_price ASC
	`, watchID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var prices []float64
	currency := "GBP"
	for rows.Next() {
		var p float64
		var cur string
		if err := rows.Scan(&p, &cur); err != nil {
			return nil, err
		}
		prices = append(prices, p)
		if cur != "" {
			currency = cur
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	stats := &TrendStats{
		WatchID:     watchID,
		SampleCount: len(prices),
		Currency:    currency,
	}
	if len(prices) == 0 {
		return stats, nil
	}

	sort.Float64s(prices)
	var sum float64
	for _, p := range prices {
		sum += p
	}
	stats.Min = prices[0]
	stats.Max = prices[len(prices)-1]
	stats.Mean = round2(sum / float64(len(prices)))
	stats.P25 = round2(percentile(prices, 25))
	stats.Median = round2(percentile(prices, 50))
	stats.P75 = round2(percentile(prices, 75))
	return stats, nil
}

func (s *Store) CountActiveListings(ctx context.Context, watchID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM listings WHERE watch_id = ? AND status = ? AND dismissed = 0`, watchID, StatusActive).Scan(&n)
	return n, err
}

func (s *Store) CountCleanListings(ctx context.Context, watchID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM listings WHERE watch_id = ? AND status = ? AND dismissed = 0 AND ai_verdict = 'clean'`, watchID, StatusActive).Scan(&n)
	return n, err
}

func (s *Store) DismissListing(ctx context.Context, itemID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE listings SET dismissed = 1 WHERE item_id = ?`, itemID)
	return err
}

// DismissExcludedActive hides active listings for a watch whose titles match any exclude keyword.
func (s *Store) DismissExcludedActive(ctx context.Context, watchID string, excludeKeywords []string) (int, error) {
	if len(excludeKeywords) == 0 {
		return 0, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT item_id, title FROM listings WHERE watch_id = ? AND status = ? AND dismissed = 0`, watchID, StatusActive)
	if err != nil {
		return 0, err
	}
	type pair struct{ id, title string }
	var toDismiss []string
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.id, &p.title); err != nil {
			rows.Close()
			return 0, err
		}
		lower := strings.ToLower(p.title)
		for _, kw := range excludeKeywords {
			k := strings.ToLower(strings.TrimSpace(kw))
			if k != "" && strings.Contains(lower, k) {
				toDismiss = append(toDismiss, p.id)
				break
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range toDismiss {
		_, _ = s.db.ExecContext(ctx, `UPDATE listings SET dismissed = 1 WHERE item_id = ?`, id)
	}
	return len(toDismiss), nil
}

// ListActiveListings returns active, non-dismissed listings ordered cheapest total_price first.
// verdictFilter: "", "all", "clean", "caution", "reject", "validated" (clean+caution).
func (s *Store) ListActiveListings(ctx context.Context, watchID, verdictFilter string, limit int) ([]*Listing, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var where []string
	var args []any
	where = append(where, "status = ?", "dismissed = 0")
	args = append(args, StatusActive)

	if watchID != "" && watchID != "all" {
		where = append(where, "watch_id = ?")
		args = append(args, watchID)
	}
	switch strings.ToLower(strings.TrimSpace(verdictFilter)) {
	case "clean":
		where = append(where, "ai_verdict = 'clean'")
	case "caution":
		where = append(where, "ai_verdict = 'caution'")
	case "reject":
		where = append(where, "ai_verdict = 'reject'")
	case "validated":
		where = append(where, "ai_verdict IN ('clean', 'caution')")
	}
	args = append(args, limit)

	q := `SELECT item_id, watch_id, title, url, image_url, buying_options, condition,
		         seller_username, seller_feedback_pct, current_price, shipping_cost,
		         total_price, currency, bid_count, end_time, status,
		         ai_verdict, ai_confidence, ai_summary, ai_red_flags,
		         alerted_at, alerted_price, first_seen_at, last_seen_at, ended_at
		  FROM listings
		  WHERE ` + strings.Join(where, " AND ") + `
		  ORDER BY total_price ASC, last_seen_at DESC
		  LIMIT ?`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// TuningSample is a compact listing record fed to AI watch tuning.
type TuningSample struct {
	Title      string
	TotalPrice float64
	Currency   string
	AIVerdict  string
	AIRedFlags []string
	Dismissed  bool
}

// ListListingsForTuning returns recent rejected, dismissed, caution, and active listings for a watch.
func (s *Store) ListListingsForTuning(ctx context.Context, watchID string, limit int) ([]TuningSample, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT title, total_price, currency, ai_verdict, ai_red_flags, dismissed
		FROM listings
		WHERE watch_id = ?
		ORDER BY
			CASE WHEN ai_verdict = 'reject' THEN 0
			     WHEN dismissed = 1 THEN 1
			     WHEN ai_verdict = 'caution' THEN 2
			     ELSE 3 END,
			last_seen_at DESC
		LIMIT ?
	`, watchID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TuningSample
	for rows.Next() {
		var ts TuningSample
		var flagsJSON string
		var dism int
		if err := rows.Scan(&ts.Title, &ts.TotalPrice, &ts.Currency, &ts.AIVerdict, &flagsJSON, &dism); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(flagsJSON), &ts.AIRedFlags)
		ts.Dismissed = dism != 0
		out = append(out, ts)
	}
	return out, rows.Err()
}

// ListSoldComps returns recent sold comps for research, newest first.
func (s *Store) ListSoldComps(ctx context.Context, watchID string, limit int) ([]SoldComp, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if watchID != "" && watchID != "all" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, watch_id, item_id, title, total_price, currency, source, sold_at
			FROM sold_comps WHERE watch_id = ? ORDER BY sold_at DESC, id DESC LIMIT ?
		`, watchID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, watch_id, item_id, title, total_price, currency, source, sold_at
			FROM sold_comps ORDER BY sold_at DESC, id DESC LIMIT ?
		`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SoldComp
	for rows.Next() {
		var c SoldComp
		var soldStr string
		if err := rows.Scan(&c.ID, &c.WatchID, &c.ItemID, &c.Title, &c.TotalPrice, &c.Currency, &c.Source, &soldStr); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339, soldStr); err == nil {
			c.SoldAt = t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func percentile(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	rank := (p / 100.0) * float64(n-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		return sorted[lo]
	}
	frac := rank - float64(lo)
	return sorted[lo] + frac*(sorted[hi]-sorted[lo])
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
