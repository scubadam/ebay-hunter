<p align="center">
  <img src="docs/images/logo.png" width="260" alt="EBAY HUNTER — Deal Hunter · AI Validator · Price Trends">
</p>

# ebay-hunter

Official eBay Browse API deal-finding engine in Go with:
- **Zero ban risk:** Uses eBay's official OAuth2 Browse API (no Chrome scraping, no CAPTCHAs, no burner accounts).
- **Multi-mode watching:** Tracks Buy It Now (`FIXED_PRICE`), Make Offer (`BEST_OFFER`), and Auctions (`AUCTION`, including ending-soon alerts).
- **AI Photo & Description Gotcha Validator:** Pluggable **Gemini 2.5 Flash** or local **Ollama VLM** backend that inspects full descriptions, item specifics, and listing photos for domain-specific traps (e.g., Warhammer recasts/3D prints/box-only, or DDR4 ECC/SODIMM/CL18 mislabels).
- **SQLite Price Trend Database:** Automatically tracks active listings to completion (`ended_sold` auctions and `OUT_OF_STOCK` BIN items) to build rolling 90-day sold-price trends (Min / P25 / Median / P75 / Max), plus a `seed` CLI command to bootstrap baselines from eBay Terapeak.
- **Instant Alerts:** Discord rich embeds, Telegram HTML messages, and ntfy push notifications.

## Quick Start

### 1. Get Free eBay Developer Credentials
1. Sign in at https://developer.ebay.com/ (free developer account, 5,000 Browse API calls/day).
2. Create a Production Application Keyset to get your **App ID (Client ID)** and **Cert ID (Client Secret)**.

### 2. Configure Watches
```bash
cp config.example.yaml watches.yaml
# Edit watches.yaml with your search queries, target prices, and gotcha checklists
```

### 3. Export Secrets & Run
```bash
export EBAY_CLIENT_ID="your-app-id"
export EBAY_CLIENT_SECRET="your-cert-id"

# Choose Gemini OR Ollama:
export AI_PROVIDER="gemini"
export GEMINI_API_KEY="your-gemini-key"
# Or for local Ollama VLM:
# export AI_PROVIDER="ollama"
# export OLLAMA_URL="http://localhost:11434"
# export OLLAMA_MODEL="qwen2.5vl:7b"

# Configure at least one notifier:
export DISCORD_WEBHOOK_URL="https://discord.com/api/webhooks/..."
# export TELEGRAM_BOT_TOKEN="..."
# export TELEGRAM_CHAT_ID="..."
# export NTFY_URL="https://ntfy.sh"
# export NTFY_TOPIC="ebay-deals"

# Run a single scan:
go run ./cmd/ebay-hunter scan -config watches.yaml

# Or run continuously as a daemon:
go run ./cmd/ebay-hunter run -config watches.yaml
```

### 4. View Price Trends & Seed Initial Comps
```bash
# Optional: seed initial sold comps from eBay Terapeak so trend scoring starts on day 1
go run ./cmd/ebay-hunter seed -config watches.yaml -watch ddr4-32gb-3600-cl16 -price 62.50 -title "Corsair Vengeance 2x16GB 3600 CL16"

# View rolling sold price statistics:
go run ./cmd/ebay-hunter trends -config watches.yaml
```

## Building & Testing
```bash
go test -v ./...
CGO_ENABLED=0 go build -o ebay-hunter ./cmd/ebay-hunter
```
