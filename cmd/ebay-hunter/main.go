package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/scubadam/ebay-hunter/internal/ai"
	"github.com/scubadam/ebay-hunter/internal/comps"
	"github.com/scubadam/ebay-hunter/internal/config"
	"github.com/scubadam/ebay-hunter/internal/ebay"
	"github.com/scubadam/ebay-hunter/internal/engine"
	"github.com/scubadam/ebay-hunter/internal/notify"
	"github.com/scubadam/ebay-hunter/internal/store"
	"github.com/scubadam/ebay-hunter/internal/web"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	subcmd := os.Args[1]
	fs := flag.NewFlagSet(subcmd, flag.ExitOnError)
	cfgPath := fs.String("config", "watches.yaml", "Path to YAML config file")
	verbose := fs.Bool("v", false, "Verbose debug logging")
	dryRun := fs.Bool("dry-run", false, "Log deal alerts without sending notifications")
	listenAddr := fs.String("listen", os.Getenv("LISTEN_ADDR"), "HTTP listen address for mobile web UI in run mode (e.g. :8080)")

	switch subcmd {
	case "run", "scan", "trends", "test-notify":
		_ = fs.Parse(os.Args[2:])
	case "bootstrap":
		providerName := fs.String("provider", "compsniper", "Sold comps provider: compsniper, anyapi, or csv")
		csvFile := fs.String("file", "", "Path to CSV file (required when -provider csv)")
		watchFilter := fs.String("watch", "", "Optional single watch ID to bootstrap (default: all)")
		limit := fs.Int("limit", 50, "Max sold items to fetch per watch")
		reset := fs.Bool("reset", false, "Clear existing sold comps for target watch(es) before importing")
		_ = fs.Parse(os.Args[2:])
		if err := runBootstrap(*cfgPath, *providerName, *csvFile, *watchFilter, *limit, *reset); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	case "seed":
		watchID := fs.String("watch", "", "Watch ID to seed sold comp for")
		price := fs.Float64("price", 0, "Total sold price (including shipping)")
		currency := fs.String("currency", "GBP", "Currency code")
		title := fs.String("title", "Manual Terapeak comp", "Description of the sold comp")
		_ = fs.Parse(os.Args[2:])
		if err := runSeed(*cfgPath, *watchID, *price, *currency, *title); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	default:
		usage()
		os.Exit(1)
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		logger.Error("failed to load config", "err", err)
		os.Exit(1)
	}

	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		logger.Error("failed to open database", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	if err := st.SeedWatchesIfEmpty(context.Background(), cfg.Watches); err != nil {
		logger.Error("failed to seed watches", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if subcmd == "trends" {
		if err := printTrends(ctx, cfg, st); err != nil {
			logger.Error("trends failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if subcmd == "test-notify" {
		notifier := notify.NewMultiNotifier(cfg.Notify)
		if notifier.Count() == 0 {
			logger.Error("no notification channels configured in watches.yaml or env")
			os.Exit(1)
		}
		end := time.Now().UTC().Add(42 * time.Minute)
		sample := notify.DealAlert{
			WatchName:       "Crucial Ballistix 2x16GB DDR4 3600 CL16",
			Reason:          "22% below UK median sold (187.22 GBP)",
			SuggestedMaxBid: 152.50,
			Listing: &store.Listing{
				ItemID:            "v1|123456789012|0",
				Title:             "TEST ALERT - Crucial Ballistix 32GB (2x16GB) DDR4 3600 CL16 White",
				URL:               "https://www.ebay.co.uk/itm/123456789012",
				BuyingOptions:     []string{"AUCTION"},
				CurrentPrice:      141.50,
				ShippingCost:      4.50,
				TotalPrice:        146.00,
				Currency:          "GBP",
				BidCount:          5,
				EndTime:           &end,
				SellerUsername:    "uk_pc_parts",
				SellerFeedbackPct: 99.8,
			},
			Trend: &store.TrendStats{
				SampleCount: 17,
				Median:      187.22,
				P25:         157.07,
				Currency:    "GBP",
			},
			Validation: &ai.ValidationResult{
				Verdict:    ai.VerdictClean,
				Confidence: 96,
				Summary:    "Sticker confirms BL2K16G36C16U4W 2x16GB 3600 CL16 desktop UDIMM. Clean pins.",
			},
		}
		if err := notifier.Send(ctx, sample); err != nil {
			logger.Error("test notification failed", "err", err)
			os.Exit(1)
		}
		logger.Info("test notification sent successfully", "channels", notifier.Count())
		return
	}

	validator, err := ai.NewValidator(cfg.AI)
	if err != nil {
		logger.Error("failed to initialize AI validator", "err", err)
		os.Exit(1)
	}
	ebayClient := ebay.NewClient(ebay.ClientOptions{
		ClientID:      cfg.Ebay.ClientID,
		ClientSecret:  cfg.Ebay.ClientSecret,
		MarketplaceID: cfg.Ebay.MarketplaceID,
		Sandbox:       cfg.Ebay.Sandbox,
	})
	var notifier notify.Notifier
	notifCount := 0
	if *dryRun {
		logger.Info("dry-run enabled; notifications will be logged only")
	} else {
		mn := notify.NewMultiNotifier(cfg.Notify)
		notifier = mn
		notifCount = mn.Count()
		if notifCount == 0 {
			logger.Warn("no notification channels configured; alerts will only be logged")
		}
	}

	eng := engine.New(cfg, st, ebayClient, validator, notifier, logger)
	logger.Info("ebay-hunter initialized",
		"marketplace", cfg.Ebay.MarketplaceID,
		"watches", len(cfg.Watches),
		"ai", validator.Name(),
		"notifiers", notifCount,
		"db", cfg.Database.Path,
	)

	if subcmd == "scan" {
		stats, err := eng.ScanOnce(ctx)
		if err != nil {
			logger.Error("scan failed", "err", err)
			os.Exit(1)
		}
		logger.Info("scan complete",
			"watches", stats.WatchesProcessed,
			"seen", stats.ListingsSeen,
			"new", stats.NewListings,
			"ai_validated", stats.AIValidated,
			"alerts", stats.AlertsSent,
			"comps_recorded", stats.CompsRecorded,
		)
		return
	}

	// Continuous daemon mode ("run") with optional embedded mobile web UI
	addr := *listenAddr
	if addr == "" {
		addr = ":8080"
	}
	scanTriggerCh := make(chan string, 1)
	webSrv := web.NewServer(cfg, st, func(watchID string) {
		select {
		case scanTriggerCh <- watchID:
		default:
		}
	}, logger)
	webSrv.SetValidator(eng.ValidateItem)
	webSrv.SetNotifier(notifier)
	if gen, ok := validator.(ai.WatchGenerator); ok {
		webSrv.SetGenerator(gen)
	}
	if csKey := os.Getenv("COMPSNIPER_API_KEY"); csKey != "" {
		webSrv.SetCompsProvider(comps.NewCompSniperProvider(csKey, nil))
	}
	go func() {
		if err := webSrv.ListenAndServe(ctx, addr); err != nil && ctx.Err() == nil {
			logger.Error("web server stopped", "err", err)
		}
	}()

	interval := cfg.Poll.Interval()
	logger.Info("starting daemon loop", "interval", interval.String(), "web", addr)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	runCycle := func(watchID string, forceAll bool) {
		webSrv.SetScanning(true)
		defer webSrv.SetScanning(false)
		var (
			stats *engine.ScanStats
			err   error
		)
		switch {
		case watchID != "":
			stats, err = eng.ScanWatch(ctx, watchID)
		case forceAll:
			stats, err = eng.ScanOnce(ctx)
		default:
			stats, err = eng.ScanDue(ctx)
		}
		if err != nil && ctx.Err() == nil {
			logger.Error("scan cycle failed", "watch", watchID, "err", err)
		} else if stats != nil {
			logger.Info("scan cycle complete",
				"watch", watchID,
				"watches_scanned", stats.WatchesProcessed,
				"seen", stats.ListingsSeen,
				"new", stats.NewListings,
				"ai_validated", stats.AIValidated,
				"alerts", stats.AlertsSent,
				"comps_recorded", stats.CompsRecorded,
			)
		}
	}

	runCycle("", false)
	for {
		select {
		case <-ctx.Done():
			logger.Info("shutting down cleanly")
			return
		case <-ticker.C:
			runCycle("", false)
		case watchID := <-scanTriggerCh:
			logger.Info("manual scan triggered from web UI", "watch", watchID)
			runCycle(watchID, true)
		}
	}
}

func runSeed(cfgPath, watchID string, price float64, currency, title string) error {
	if watchID == "" || price <= 0 {
		return fmt.Errorf("both --watch and --price (> 0) are required")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer st.Close()

	itemID := "seed-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := st.InsertSoldComp(context.Background(), store.SoldComp{
		WatchID:    watchID,
		ItemID:     itemID,
		Title:      title,
		TotalPrice: price,
		Currency:   strings.ToUpper(currency),
		Source:     "manual_seed",
		SoldAt:     time.Now().UTC(),
	}); err != nil {
		return err
	}
	fmt.Printf("Seeded sold comp for %q: %.2f %s (%s)\n", watchID, price, strings.ToUpper(currency), title)
	return nil
}

func runBootstrap(cfgPath, providerName, csvFile, watchFilter string, limit int, reset bool) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer st.Close()

	var provider comps.Provider
	switch strings.ToLower(strings.TrimSpace(providerName)) {
	case "compsniper":
		provider = comps.NewCompSniperProvider(os.Getenv("COMPSNIPER_API_KEY"), nil)
	case "anyapi":
		provider = comps.NewAnyAPIProvider(os.Getenv("ANYAPI_API_KEY"), nil)
	case "csv":
		if csvFile == "" {
			return fmt.Errorf("-file is required when -provider csv")
		}
		provider = comps.NewCSVProvider(csvFile)
	default:
		return fmt.Errorf("unsupported bootstrap provider %q (expected compsniper, anyapi, or csv)", providerName)
	}

	ctx := context.Background()
	if reset {
		if err := st.ClearSoldComps(ctx, watchFilter); err != nil {
			return fmt.Errorf("clear sold comps: %w", err)
		}
	}
	totalInserted := 0
	for _, w := range cfg.Watches {
		if watchFilter != "" && w.ID != watchFilter {
			continue
		}
		fmt.Printf("Bootstrapping %s (%q) via %s...\n", w.ID, w.Query, provider.Name())
		items, err := provider.FetchSold(ctx, comps.FetchRequest{
			WatchID:         w.ID,
			Query:           w.Query,
			MarketplaceID:   cfg.Ebay.MarketplaceID,
			MaxItems:        limit,
			ExcludeKeywords: w.ExcludeKeywords,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "  warning: %s failed: %v\n", w.ID, err)
			continue
		}
		for _, c := range items {
			if err := st.InsertSoldComp(ctx, c); err != nil {
				fmt.Fprintf(os.Stderr, "  warning: insert comp %s: %v\n", c.ItemID, err)
				continue
			}
			totalInserted++
		}
		fmt.Printf("  imported %d sold comps for %s\n", len(items), w.ID)
	}

	fmt.Printf("\nBootstrap complete (%d comps processed). Current trends & suggested caps:\n\n", totalInserted)
	return printTrends(ctx, cfg, st)
}

func printTrends(ctx context.Context, cfg *config.Config, st *store.Store) error {
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WATCH\tACTIVE\tCOMPS\tCUR\tMIN\tP25\tMEDIAN\tP75\tMAX\tCUR TARGET\tSUGG TARGET\tSUGG MAX")
	for _, w := range cfg.Watches {
		active, err := st.CountActiveListings(ctx, w.ID)
		if err != nil {
			return err
		}
		tr, err := st.GetTrendStats(ctx, w.ID, cfg.Poll.TrendWindowDays)
		if err != nil {
			return err
		}
		if tr.SampleCount == 0 {
			fmt.Fprintf(tw, "%s\t%d\t0\t-\t-\t-\t-\t-\t-\t%.2f\t-\t-\n", w.ID, active, w.TargetDealPrice)
		} else {
			sug := comps.SuggestPrices(tr, w.DealDiscountPct)
			suggTarget, suggMax := "-", "-"
			if sug != nil {
				suggTarget = fmt.Sprintf("%.2f", sug.TargetDealPrice)
				suggMax = fmt.Sprintf("%.2f", sug.MaxTotalPrice)
			}
			fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%.2f\t%.2f\t%.2f\t%.2f\t%.2f\t%.2f\t%s\t%s\n",
				w.ID, active, tr.SampleCount, tr.Currency, tr.Min, tr.P25, tr.Median, tr.P75, tr.Max, w.TargetDealPrice, suggTarget, suggMax)
		}
	}
	return tw.Flush()
}

func usage() {
	fmt.Fprintf(os.Stderr, `ebay-hunter - Official eBay Browse API deal finder with AI photo/description validation

Usage:
  ebay-hunter scan      [-config watches.yaml] [-v]                      Run one scan + reconcile cycle
  ebay-hunter run       [-config watches.yaml] [-v]                      Run continuously on poll interval
  ebay-hunter trends    [-config watches.yaml]                           Show sold-price trends & suggested caps
  ebay-hunter bootstrap [-config watches.yaml] -provider anyapi|csv ...  Bootstrap 90-day sold comps into SQLite
  ebay-hunter seed      [-config watches.yaml] -watch <id> -price <n>    Seed a single manual sold comp
`)
}
