# Keyless mode — zero API keys

The gateway works without any paid API keys. By default, keyless mode uses Tier 2 engines only (free, keyless). Firecrawl is the only zero-key premium provider option, and it requires the explicit `FIRECRAWL_ALLOW_KEYLESS=true` opt-in.

## What you get

| Engine | Source | Notes |
|--------|--------|-------|
| Bing | Microsoft | Good general coverage |
| Wikipedia | Wikimedia | Encyclopedia |
| Wikidata | Wikimedia | Structured data |
| GitHub | GitHub | Code repositories |
| StackOverflow | Stack Exchange | Q&A |
| ArXiv | Cornell | Academic papers |
| PyPI | Python Packaging | Python packages |
| Docker Hub | Docker | Container images |
| Mwmbl | Community | Non-profit search index |
| Marginalia | Independent | Small-web search engine |

## What you lose

- **No Google results** (Serper requires API key)
- **No Brave fallback** (Brave requires API key)
- **Mojeek API** (requires API key, £2 CPM)
- **Firecrawl premium fallback by default** (keyless REST egress is not enabled unless explicitly opted in)

## Setup

1. In `settings.yml`, keep `disabled: true` on `serper`, `brave`, and `mojeek api` engines
2. Start the stack without provider env vars:
   ```bash
   docker compose -f docker-compose.example.yml up -d
   ```
3. The gateway will still apply circuit breaker, retry, and caching — just without Tier 1 and Tier 3. No API keys are needed, and no anonymous Firecrawl request is sent by default.

## Explicit Firecrawl keyless opt-in

Firecrawl is the only premium provider that can be enrolled without an API key. To enable its REST search without a key, set `FIRECRAWL_ALLOW_KEYLESS=true`. This is an explicit opt-in because keyless requests expose the host's IP and are subject to Firecrawl's per-IP daily caps (the cap values are undocumented). Leaving the variable unset or false keeps Firecrawl out of the pool and avoids silent anonymous egress. The gateway still uses zero API keys.

## Adding keys later

1. Get a free Serper API key: https://serper.dev (2,500 queries/month)
2. Get a free Brave Search API key: https://brave.com/search/api/ (2,000 queries/month credit)
3. Create a `.env` file:
   ```
   SERPER_API_KEY=your_key_here
   BRAVE_API_KEY=your_key_here
   ```
4. Restart: `docker compose down && docker compose up -d`
