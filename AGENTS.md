---
tier: 1
description: Rules and constraints of the SearXNG Gateway project. Read at the start of every session.
size_limit: 730 words (wc -w)
last_curated: 2026-12-29
---

# SearXNG Gateway — proxy con fallback e circuit breaker

**Current feature version: see the newest GitHub Release** — tags and Releases are generated from `main` by the `release` job in `.github/workflows/build.yml`, so never restate the number here; a copied version drifts the moment the next push lands. The reduced SearXNG-compatible response guarantees `query` and `results`; it does not forward the complete upstream envelope (`answers`/`corrections`/`infoboxes` are unmodelled; `suggestions`/`unresponsive_engines` are not forwarded). `/search` rejects a missing or whitespace-only `q` with HTTP 400 before cache or provider work. Empty aggregation produces `no_results` / HTTP 200 only with zero results, a live request context, a successful SearXNG stage, and at least one admitted premium call, when every registered provider has an acceptable diagnostic: an admitted `empty` result; an admitted `auth`, `quota`, or `not_configured` outcome with positive structural evidence (`credentials_rejected`, `quota_exhausted`, or `disabled`); a `missing_key` skip; or an open-breaker skip whose frozen trip cause is structural; no skip is acceptable merely because its label reads like a structural reason. `not_attempted`, unknown or contradictory evidence, a bare breaker skip, and every transient fault (including `rate_limit`/429) force `fallback_fail`; parent deadline expiry remains `timeout`. Empty results are never cached; fresh and cached responses always carry the effective query (cache hits copy before updating it). Every zero-result request writes one structured diagnostic; never include raw queries, URLs, response bodies, or query hashes. `/search` is query-only: `q` is its only input and `format` is accepted for compatibility and ignored; the request contract, including which SearXNG parameters are silently ignored, is authoritative in `docs/architecture.md#request-contract`.

Proxy HTTP davanti a SearXNG: stage SearXNG e primo provider premium in parallelo; top-up premium seriale per risultati insufficienti. Roster: Brave, Exa, Parallel, Tavily, Serper, Firecrawl, Jina, Linkup. Circuit breaker, metriche Prometheus, cache. Non svuotare chiavi per quota: il breaker gestisce il backoff.

- **Linguaggio**: Go
- **Build**: automatica via GitHub Actions su push main e tag `v*` — `.github/workflows/build.yml`, build e push multi-platform su GHCR. NIENTE build locale multi-arch.
- **Test**: `go test ./...`
- **Lint**: `/home/angelo/go/bin/golangci-lint run` — v2.1.6, the same version CI pins via `golangci-lint-action@v7.0.1` (`.github/workflows/build.yml:37-40`). The binary is NOT on PATH, so the bare command fails with `command not found`; there is no repo-level `.golangci.yml`, so CI and a local run use the same default linter set (`errcheck`, `govet`, `ineffassign`, `staticcheck`, `unused`).
- **Semantic tooling**: Serena/gopls symbol lookup is unavailable in this repo — use direct file edits (`read`/`grep`/`edit`) and never abort a task because gopls is unavailable.

## Architettura

```
cmd/gateway/main.go → internal/proxy/proxy.go (bounded SearXNG stage and the guaranteed first admitted premium call run concurrently; serial premiumLoop top-up only while distinct URLs < target; premium-first output order)
                        → internal/breaker/breaker.go (circuit breaker per engine, isClientError gate)
                        → backends/manager.go (GetAvailable, NextAvailable — round-robin atomico)
                        → backends/ (provider esterni: brave.go, exa.go, parallel.go, tavily.go, serper.go, firecrawl.go, jina.go, linkup.go; Brave rate-limit header gauges in brave.go)
                        → internal/cache/cache.go (golang-lru/v2 in-memory, TTL da CACHE_TTL_SECONDS)
```

## Aggiungere un nuovo backend

1. Creare `backends/<nome>.go` implementando l'interfaccia `SearchBackend`:
   ```go
   type SearchBackend interface {
       Name() string
       Search(ctx context.Context, query string) (*SearchResult, error)
       IsAvailable() bool
   }
   ```
2. Registrarlo in `backends/factory.go` e nell'ordine `PremiumPoolOrder`.
3. Costruire il backend dalla sua variabile `<NAME>_API_KEY`; i backend con chiave entrano nel pool nell'ordine fisso. Firecrawl consente accesso keyless solo con `FIRECRAWL_ALLOW_KEYLESS=true`.
4. Build e push dell'immagine

## Deploy
- Ogni modifica viene rilasciata: aggiornare la versione e la documentazione nella stessa release, pubblicare l’immagine e fare il deploy; non lasciare modifiche atterrate ma non rilasciate.
- Le release che modificano il vocabolario di monitoraggio (nomi delle metriche, valori delle label, set dei motivi di eleggibilità o vocabolario zero-result/outcome) devono eseguire anche il contract producer/consumer in homelab-config: la procedura esatta è solo in `scripts/test-searxng-monitoring.py` e non va copiata altrove.
- Deploy SOLO via Portainer API (skill portainer-redeploy), MAI docker compose/run/rm.
- Stack 31 (id: ai) è il target di deploy ROUTINE di questo repo: un aggiornamento del gateway si deploya come qualsiasi altro stack, SENZA conferma extra.
- Qualsiasi altro stack → fermati e chiedi ad Angelo di usare homelab-config.
- Routine: improvements ship as releases without waiting for a go; stack 31 deploy is routine.

L'immagine si deploya da homelab-config (`stacks/31-ai.yml`): aggiornare il tag e le env var, redeploy stack 31 via Portainer.
