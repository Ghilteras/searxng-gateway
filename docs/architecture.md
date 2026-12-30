# Architecture

## Overview

`searxng-gateway` is an HTTP search gateway that sits in front of a SearXNG instance and a configurable pool of premium search providers. Current release: the newest GitHub Release (generated from `main` on every push, so the number is never restated here). Per uncached request it runs the bounded **SearXNG stage** (skipped during cooldown) and the **first premium call** (exactly one admitted provider call) **in parallel**, then a **serial premium top-up** that continues round-robin only while the distinct-URL count is below the target (a deliberate design choice; see [Why the premium top-up is serial](#why-the-premium-top-up-is-serial-deliberate)). The response lists premium results first, then SearXNG-only results; premium owns duplicate URLs. Accumulated non-empty results are returned even below target; the client never talks to SearXNG directly.

The gateway response is a reduced SearXNG-compatible web-results representation: it guarantees `query` and `results`, but does not transparently forward the complete SearXNG envelope. `answers`, `corrections`, and `infoboxes` are not modelled; modelled `suggestions` and `unresponsive_engines` are not forwarded into the assembled output.

`GET /search` rejects a missing or whitespace-only `q` with HTTP 400 before invoking SearXNG, a premium provider, or the cache.

```
Client ───▶ searxng-gateway (:8080)
                    │
                    ├──▶ cache (key = lower-cased, whitespace-collapsed query)
                    │
                    ├──▶ 1a. SearXNG stage (bounded; skipped during cooldown) ─┐
                    │       Retry (network-class) up to 3 attempts within      │ run in
                    │       SEARXNG_TIMEOUT_SECONDS; cooldown after repeated   │ parallel,
                    │       failures; its distinct URLs count toward target.   │ same parent
                    │                                                          │ budget
                    ├──▶ 1b. FIRST premium call (one admitted call) ───────────┘
                    │       next provider in round-robin order; breaker
                    │       admission and outcome accounting as in the loop.
                    │
                    ├──▶ 2. Serial premium top-up (join 1a + 1b first)
                    │       ├── Brave ──┐
                    │       ├── Exa     │
                    │       ├── Parallel│
                    │       ├── Tavily  ├── round-robin, serial; continues only
                    │       ├── Serper  │   while distinct URLs < target.
                    │       ├── Firecrawl
                    │       ├── Linkup
                    │       └── Jina ───┘
                    │
                    └──▶ 3. Response: premium results first, then SearXNG-only
                            results; a URL both stages returned appears once, at
                            the premium position.
```

| Latency (typical, uncached) | |
|---|---|
| p50 | ~1.0–1.7s |
| p95 | ~3.5–5s |
| Worst case | `FALLBACK_TIMEOUT_SECONDS` (default 8s) |

The upstream query keeps the caller's case (trim + whitespace collapse) so operators such as `OR` survive; only the cache key is lower-cased.

## Request contract

`GET /search` is query-only. Every successful response is JSON; the `q`-validation `400` is plain text (`Content-Type: text/plain`).

- `q` is the only input that affects the result set; a missing or whitespace-only `q` is rejected with HTTP 400 before any cache, SearXNG or provider work.
- `format` is accepted only for SearXNG compatibility and is ignored: a successful response is JSON whatever `format` asks for, and the SearXNG stage is always called with `format=json`.
- SearXNG parameters — `language`, `time_range`, `safesearch`, `pageno`, `categories`, `engines` — are not forwarded and are silently ignored, so they neither narrow, paginate nor filter the merged response.
- Premium providers receive fixed gateway options, not caller input: Brave is always called with `safesearch=moderate`, and a caller can neither change nor read that from the response.
- A result whose upstream provider supplied no text carries `content_is_fallback: true` and a label: `No snippet available (result host: <host>)` when the result URL has an http(s) host, and the bare `No snippet available` otherwise. Real snippets are never rewritten, and the marker is never accepted from upstream.
- Engine bangs inside `q` (for example `!bi`) therefore narrow only the SearXNG stage, while premium providers receive the literal query string.

## Request flow

1. **Normalise** the query for the **cache key only** (lowercase, collapse whitespace) and check the **LRU cache**. Cache hit returns immediately without calling any backend. The query sent upstream (SearXNG and every premium provider) is the raw query trimmed and whitespace-collapsed, **case preserved**.
2. **SearXNG cooldown check**: if SearXNG has hit `SEARXNG_FAIL_THRESHOLD` consecutive failures (default 6), it is skipped entirely for `SEARXNG_FAIL_COOLDOWN_SECONDS` (default 180s). Success resets the counter.
3. **SearXNG stage (concurrent with the first premium call)**: unless SearXNG is in cooldown, it is called with up to 3 attempts (250ms/500ms between attempts) within the parent's remaining budget capped at `SEARXNG_TIMEOUT_SECONDS`. Its distinct URLs count toward `SUFFICIENT_MIN_RESULTS` before the serial top-up starts, and per-engine metrics are recorded from its `unresponsive_engines` field. Its stage span carries `phase=primary`. The search cooldown after repeated failures is unchanged.
4. **Premium stage**: providers are selected via atomic round-robin in fixed order (brave, exa, parallel, tavily, serper, firecrawl, jina, linkup). The pool is derived from configured API keys, except Firecrawl may be enrolled without a key only when `FIRECRAWL_ALLOW_KEYLESS=true` explicitly opts into its keyless REST API; Jina and Linkup remain keyed only. On every uncached request whose context is still live, a goroutine started alongside the SearXNG stage makes exactly one *admitted* provider call (the first `NextAvailable` provider the breaker admits; the call consumes one round-robin slot) on request-local accumulators. **The join is bounded by the parent budget**: if the first call has not finished when the request context is done, the handler stops waiting instead of awaiting it, discards that unfinished call's results, and continues with whatever the SearXNG stage produced; the worker itself is not cancelled twice and still records exactly one terminal provider attempt when it returns. A first call that does finish is merged (premium-only dedup; the union drives the target) and the **serial** loop (by design; see [Why the premium top-up is serial](#why-the-premium-top-up-is-serial-deliberate)) continues to further providers only while the distinct-URL count (SearXNG + premium) is below `SUFFICIENT_MIN_RESULTS`, until all providers have been tried or the request deadline expires. Both stages share one parent budget: cancelling or expiring it stops both.
     - Each premium provider is called at most once; skips (missing key, open circuit breaker, refused admission) are not admitted calls, so the round-robin moves to the next provider.
     - If the one admitted call errors or returns empty, the stage stops there (no second provider) when SearXNG already met the target. On cooldown the first call and the top-up run the same way and continue to the target. The response lists premium results first, then SearXNG-only results; a URL returned by both stages appears once, at the premium position.
5. **Return**: accumulated non-empty results are returned even below `SUFFICIENT_MIN_RESULTS` (an under-target response is a success, cached with the normal TTL). At the parent deadline an empty result set is a `timeout`; an empty aggregation returns HTTP 200 with `{"query":"<effective query>","results":[]}` and records `no_results` only with zero results, a live context, a successful SearXNG stage, at least one admitted premium call, and an acceptable diagnostic for every registered provider: admitted `empty`; admitted `auth`, `quota`, or `not_configured` carrying positive structural evidence (`credentials_rejected`, `quota_exhausted`, or `disabled`); a `missing_key` skip; or an open-breaker skip whose frozen trip cause is structural. No skip is acceptable merely because its label reads like a structural reason. `not_attempted`, unknown or contradictory evidence, a bare breaker skip, and every transient fault (including `rate_limit`/429) force `fallback_fail`. SearXNG `unresponsive_engines` degradation remains diagnostic and does not itself veto the outcome. `no_results` means no results from the capabilities available to this request, not that no results exist. It is never cached. Both fresh and cached responses carry the effective query; cache hits shallow-copy the cached response before substituting the current request's case-preserving query.
6. **Outcome**: cache_hit, searxng_ok, premium_ok, searxng_plus_premium_ok, no_results, fallback_fail, or timeout. Every zero-result request emits one privacy-safe structured terminal diagnostic; it contains outcomes, counts, bounded SearXNG engine failure reasons and trace id when available, but never the query, URLs, response bodies, or query hashes.

## Why the premium top-up is serial (deliberate)

The premium top-up — `premiumLoop`, from the second admitted call on — invokes providers serially. Only the guaranteed first call overlaps with SearXNG (it is going to be made anyway, so the overlap adds no billed call). Serial top-up is a deliberate design choice, not a TODO to be fixed. The trade-offs behind the choice, and why concurrency is not the fix, are:

**1. Quota and rate-limit control.** Concurrency defeats early stop: calls already launched cannot be un-launched even when the first provider alone would have sufficed, so it is strictly more billed calls (Brave ~1,000/mo, Exa ~2,800/mo, Tavily credits). Firecrawl has 1,000 free credits/month (search costs 2 credits per 10 results); keyless REST has per-IP daily caps with undocumented numbers. Jina's free key allowance is 10M shared tokens, not a monthly recurring grant. The loop stops as soon as the target is reached (and the one guaranteed admitted call is done) and skips providers that are unavailable or circuit-broken. Serial execution also preserves best-effort pacing against per-second and per-minute caps (Brave QPS) — response-time spacing, not an explicit rate limiter.

**2. Attribution determinism.** Output order is load-bearing and deliberately order-dependent. Premium results are listed *before* the SearXNG-only results, so premium owns duplicate URLs and stays visible to clients that keep only the first results, and response contents/ordering do not depend on goroutine scheduling. Tests pin these cases.

**3. Latency — extra providers only when needed.** `SearchOptions.Context` carries the premium-stage context through each built-in backend to its outbound HTTP requests (including both Exa MCP calls). SearXNG is bounded by its own timeout and the first premium call overlaps with it, so the premium stage runs directly under the request deadline; once the target is met and the one guaranteed admitted call is done, no further provider is called.

**Non-goal:** Do not convert the top-up to a concurrent fan-out; only the one guaranteed first call runs in parallel with SearXNG.

**Budget and degraded-result trade-offs:** `FALLBACK_TIMEOUT_SECONDS` (default 8s) is the hard parent request budget; `SEARXNG_TIMEOUT_SECONDS` (default 3s) bounds the entire SearXNG retry stage; the legacy `BRAVE_TIMEOUT_SECONDS` variable (default 3s) sets the HTTP timeout for every premium provider except Exa, which uses `EXA_TIMEOUT_SECONDS` (default 3s). Premium top-up remains serial. If the parent budget expires after some results have accumulated, those partial results are returned and cached with the configured cache TTL; if no result exists, the search fails. Only one case is exempt from the SearXNG cooldown counter: when the request's own parent budget has already expired (or the caller cancelled), the outcome says nothing about SearXNG's health. A stage that cannot answer within `SEARXNG_TIMEOUT_SECONDS` while the parent budget is still alive **is** a failure and counts toward the consecutive-failure cooldown — otherwise a hung upstream could never be skipped and every request would pay the full stage budget forever. Residual: SearXNG's child budget is `min(SEARXNG_TIMEOUT_SECONDS, remaining parent budget)`. When the remaining parent budget is the smaller value (only when `FALLBACK_TIMEOUT_SECONDS` is configured tighter than the SearXNG timeout) the child deadline coincides with the parent deadline, so a stage expiry there is not counted as a SearXNG failure and the cooldown can under-trip; that request is already degraded. Because the first premium call runs concurrently, it is not delayed by a slow SearXNG stage and has the whole parent budget; only the serial top-up begins after SearXNG finishes, so a SearXNG stage that runs to its full timeout leaves the top-up `FALLBACK_TIMEOUT_SECONDS − SEARXNG_TIMEOUT_SECONDS` (by default 8s − 3s). The join carries the same authority as the rest of the budget: a first premium call still running when the parent budget expires is abandoned, not awaited, so the handler's return is bounded by cancellation rather than by the slowest provider — the zero-result diagnostic shows it as `in_flight`, and its eventual terminal accounting is recorded once by the worker. This is cancellation-bounded waiting, NOT a real-time guarantee: synchronous stages, scheduling and response writing remain cooperative, and an abandoned call's results are discarded by design. The invariant no configuration can violate is that the parent budget plus operational headroom must fit below the tightest supported caller timeout (OpenCode's HTTP client uses 10s, OpenClaw 20s).

## Per-engine circuit breaker

Uses `sony/gobreaker`. Each premium provider (and each SearXNG engine) gets its own breaker instance.

- **Trip trigger**: confirmed structural quota exhaustion opens on the first event and holds for `EngineSettings.QuotaTimeout` (default 1 hour), or the provider's `RetryAfter` reset delay when available, floored by the native timeout. Confirmed cases include Brave 402 credit/usage limit or 429 `QUOTA_LIMITED` (using monthly `X-RateLimit-Reset` when available), Exa/Parallel 402 quota, and Tavily 432/433. Each confirmed quota reopening starts a fresh hold; there is no exponential ladder or calendar guessing, so without a reset hint the next probe is about hourly. All other genuine provider faults—including auth/credentials, quota without structural proof, rate limits, network, timeout, 5xx, degraded, invalid response, or unexpected provider error—retain the two-consecutive-fault trigger and 5-minute open window. Caller cancellation, overall deadline, query validation, empty results, and missing configuration do not trip. SearXNG engine breakers still use reported client errors. Premium breaker identities are namespaced as `premium:<provider>`.
- **Open state**: the engine is excluded from subsequent requests. During a quota hold the provider is skipped as `breaker_open` with frozen eligibility reason `quota_exhausted`; it is not `missing_key`, and providers are not unenrolled by blanking keys.
- **Timeout**: when the applicable hold expires, the circuit enters half-open and admits one request-driven probe. Real success or genuine empty closes the circuit and increments `recovery_total`; a confirmed quota failure reopens with a fresh quota hold. During a half-open quota probe, caller cancellation, overall deadline, or query validation is neutral: it releases the probe permit without success/failure accounting, recovery, or a new hold. Neutral completions elsewhere retain existing accounting.
- **SearXNG is handled separately** via a binary cooldown counter (not `gobreaker`): after N consecutive SearXNG failures, the entire SearXNG call is skipped for the cooldown duration.

**Quota faults and provider enrollment.** Classification uses compatible typed evidence: Brave 402 credit/usage limit or 429 `QUOTA_LIMITED`, Exa/Parallel 402 quota, Tavily 432/433 (quota), HTTP 401 and Brave `SUBSCRIPTION_TOKEN_INVALID` credentials; a bare 429 is `rate_limit` and a bare 402 never satisfies structural clean-empty. Confirmed quota opens the breaker on the first event and holds per the rules above. Keep the provider's key configured and leave it enrolled while the breaker backs off; removing or blanking the key only changes eligibility to `missing_key` and does not reset vendor account quota. `searxng_gateway_provider_eligibility` reports `quota_exhausted` during a structural quota hold (or `breaker_open` for a transient trip cause).

## Supported backends

The premium pool is derived from configured `<NAME>_API_KEY` variables, except Firecrawl can be enrolled without a key only with explicit `FIRECRAWL_ALLOW_KEYLESS=true`; missing-key providers otherwise are not enrolled. Jina and Linkup are keyed only. Round-robin order is brave, exa, parallel, tavily, serper, firecrawl, jina, linkup. The first admitted premium call runs in parallel with SearXNG, then further enrolled providers run serially only until the distinct-URL target is reached.

| Backend | Factory name | Key env var | Keyless? | Notes |
|---------|-------------|-------------|----------|-------|
| Brave Search API | `brave` | `BRAVE_API_KEY` | No | `$5 credit = ~1,000 queries/mo`; HTTP 402 → `quota` |
| Exa | `exa` | `EXA_API_KEY` | No | Also supports MCP mode (`EXA_MCP_URL`). API requests use search `type: fast`; HTTP timeout `EXA_TIMEOUT_SECONDS` (default 3s). Requests `contents.highlights` (500 chars) with `contents.maxAgeHours: -1`, i.e. cached content only, so no live page fetch is added |
| Parallel | `parallel` | `PARALLEL_API_KEY` | No | Auto-enrolled when key is configured |
| Tavily | `tavily` | `TAVILY_API_KEY` | No | `TAVILY_SEARCH_DEPTH=basic\|advanced`; HTTP 432/433 → `quota` |
| Serper | `serper` | `SERPER_API_KEY` | No | Homepage example; docs page returned 404; free-query recurrence unverified |
| Firecrawl | `firecrawl` | `FIRECRAWL_API_KEY` | Opt-in | REST `POST https://api.firecrawl.dev/v2/search`; without a key enroll only with `FIRECRAWL_ALLOW_KEYLESS=true` (no default anonymous egress). Key free tier: 1,000 credits/month, search costs 2 credits per 10 results; keyless per-IP daily cap values are undocumented. 402 is structural quota; 429 is rate limit. |
| Jina | `jina` | `JINA_API_KEY` | No | Keyed-only `GET https://s.jina.ai/?q=...`, JSON accept and `X-Respond-With: no-content`; free key allowance is 10M shared tokens (not monthly recurring). 402 is structural quota; 401 is credentials rejected. |
| Linkup | `linkup` | `LINKUP_API_KEY` | No | POST `https://api.linkup.so/v1/search`, bearer auth, `depth: standard`, `outputType: searchResults`, `maxResults` 1..20 (default 10); 402 is structural quota; 401 is credentials rejected; 429 is rate limit. |

All backends implement the `SearchBackend` interface in `backends/interface.go`. The `backends/factory.go` factory instantiates them from env vars. See [README](../README.md) for the full env var table and [keyless.md](keyless.md) for a zero-API-key setup.

## Response shape

The gateway returns JSON in SearXNG format regardless of which backend provided the results. Each result carries:

| Field | Source | Notes |
|-------|--------|-------|
| `title` | Backend-specific title | — |
| `url` | Backend-specific URL | Deduplicated across all backends |
| `content` | Backend-specific snippet | `description` from Brave; first highlight from Exa (falling back to its `text`/`summary`); `content`/`summary` from Tavily; `snippet` from Serper; first non-empty excerpt from Parallel; description from Firecrawl; Jina preferred description, otherwise content truncated to 500 Unicode code points; `name`/`content` from Linkup |
| `content_is_fallback` | Gateway | `true` only when `content` is the gateway's absence label; never accepted from upstream and omitted on real snippets |
| `engine` | Backend name | e.g. `"brave"`, `"exa"`, `"parallel"`, `"tavily"`, `"serper"`, `"firecrawl"`, `"jina", "linkup"`, or a SearXNG engine name; the label is ambiguous between a gateway premium provider and an upstream engine of the same name |
| `engines` | `[]string{engine}` for gateway providers; SearXNG results pass through upstream's array | List format for compatibility |
| `score` | — | Not set by premium providers (omitted) |

Premium provider results are normalised to `searxng.Result` at merge time in `proxy.go`. SearXNG results are passed through as-is.

## Retry and error classification

SearXNG requests retry only `network`-class failures, up to 3 attempts total with 250ms then 500ms backoff between attempts, all within the `SEARXNG_TIMEOUT_SECONDS` child budget. `5xx`, `4xx`, `timeout`, and `other` errors are not retried and cannot reach exhaustion, but are still emitted per attempt in `retry_attempts_total`. Errors are classified for metrics:

| Error class | Trigger |
|-------------|---------|
| `timeout` | `context.DeadlineExceeded` |
| `cancelled` | `context.Canceled` |
| `5xx` | HTTP 500–599, "internal server error", "bad gateway", etc. |
| `4xx` | HTTP 400–499 (rare in SearXNG, more common in premium providers) |
| `network` | Connection refused, DNS failure, dial timeout, connection reset |
| `other` | Anything else |

## Prometheus metrics

### Monitoring contract

`testdata/monitoring/provider_contract.json` is the versioned producer interface between this gateway and its monitoring consumers. It freezes provider eligibility reason labels, per-reason `healthy`/`runtime_failure`/`configuration` classification, production status, and representative one-hot snapshots. `alert_mask_expected` contains all non-configuration reasons: consumers must include new healthy or runtime-failure reasons in their masks, while configuration reasons must remain excluded. A vocabulary or classification change requires updating the consumer fixture in the same release.

All metrics are exposed at `:8080/metrics` (configurable via `METRICS_PATH`), prefixed `searxng_gateway_`.

### Request metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `requests_total` | Counter | `outcome` | Exactly one final outcome per request: `cache_hit`, `searxng_ok`, `premium_ok`, `searxng_plus_premium_ok`, `no_results` (clean zero-result exhaustion), `fallback_fail` (other zero-result fault/incomplete execution), or `timeout` (overall budget expired with no results). A SearXNG child-stage timeout that falls back to a result is not a `timeout` request outcome; inspect `retry_attempts_total` for attempt-level timeout/cancellation. |
| `search_request_duration_seconds` | Histogram | — | Complete `/search` handler duration, including cache hits, validation errors and failures |
| `searxng_stage_duration_seconds` | Histogram | — | Complete SearXNG retry stage: exactly one sample per attempted stage, including failures and timeouts, independent of how many engines responded |
| `searxng_stage_total` | Counter | `outcome` | Exactly one per uncached request: `success`, `timeout` (stage's own `SEARXNG_TIMEOUT_SECONDS` expired, parent alive), `budget_capped` (parent budget was the smaller bound or already gone), `error` (other failure or caller cancellation), `skipped_cooldown` |
| `premium_stage_duration_seconds` | Histogram | — | Active premium time of an uncached request: first (concurrent) call plus serial top-up, excluding time waiting for SearXNG |
| `premium_calls_per_request` | Histogram | — | Admitted premium calls per uncached request (0–8), observed when the request completes |
| `search_results_total` | Counter | `source` | Results in a freshly assembled response by `searxng`, `brave`, `exa`, `parallel`, `serper`, `tavily`, `firecrawl`, `jina`, or `linkup` (`other` for any other premium engine name); cache hits are not counted |
| `provider_duration_seconds` | Histogram | `provider`, `phase` | Duration of an actual premium-provider call, labelled by provider and phase (`primary`, `canary`) |
| `provider_attempts_total` | Counter | `provider`, `phase`, `outcome` | Exactly one terminal outcome per actual premium Search call; phases `primary`, `canary`; outcomes are bounded provider results/errors |
| `provider_skips_total` | Counter | `provider`, `reason` | Provider exclusions, not attempts; reason is bounded (`missing_key`, `breaker_open`, etc.) |
| `provider_eligibility` | Gauge | `provider`, `reason` | Bounded one-hot current eligibility state per intended provider |
| `results_count` | Histogram | — | Number of results returned per request |
| `engines_count` | Gauge | — | Distinct engines in last response |

Latency histograms use second buckets `0.1, 0.25, 0.5, 0.75, 1, 2, 3, 4, 5, 8, 10, 15, 20, 30`. There is deliberately **no per-engine duration series**: the gateway can only time the whole SearXNG call, not the individual engines inside it, so attributing that duration to each engine that responded was misleading. Use `retry_attempts_total` and `engine_unresponsive_total` for per-engine signals, and instrument SearXNG itself for true per-engine timing.

### Tracing (OpenTelemetry)

Tracing is **disabled by default**. Set `OTEL_TRACES_EXPORTER` to `console` (structured, allow-listed span records on stdout) or `otlp` (OTLP/HTTP) to enable it. `otlp` requires `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, used verbatim); a generic endpoint gets `/v1/traces` appended. Sampling is a trace-ID ratio (`OTEL_TRACES_SAMPLER_ARG`, default `0.1`) and deliberately ignores an incoming sampled flag, so an external caller cannot force full sampling. Only W3C `tracecontext` is propagated; baggage is never extracted. Spans cover the `/search` handler, the cache lookup, each premium call (`primary`; the first one runs concurrently with the SearXNG stage), and the SearXNG stage (`phase=primary`) with its attempts and backoff (the per-attempt child spans carry the same `phase=primary`). Attributes are restricted to fixed low-cardinality keys — query text, URLs, provider bodies and raw error strings are never recorded.

### Engine metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `engine_results_total` | Counter | `engine` | Results contributed per engine (SearXNG engines + premium backends; provider labels include `brave`, `exa`, `parallel`, `tavily`, `serper`, `firecrawl`, `jina`, `linkup`) |
| `searxng_gateway_low_results_engine_results_total` | Counter | `engine` | Unit = RESULT COUNT (not response count); only counts results from responses with ≤5 results. Never compare as a share of `results_count_bucket{le="5"}` thin-response counts. |
| `engine_unresponsive_total` | Counter | `engine`, `reason` | Times an engine was reported unresponsive by SearXNG |
| `engine_status` | Gauge | `engine` | 1 if the engine responded in the last request, 0 otherwise |

### Circuit breaker metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `circuit_breaker_state` | Gauge | `engine` | 0=closed, 1=half-open, 2=open; premium providers use `premium:<provider>` identities |
| `circuit_breaker_triggered_at` | Gauge | `engine`, `reason` | Unix timestamp when breaker went open |
| `circuit_breaker_trips_total` | Counter | `engine`, `reason` | Cumulative CB trips |
| `circuit_breaker_recovery_total` | Counter | `engine` | Auto-recovery events |

### SearXNG cooldown metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `searxng_failure_streak` | Gauge | — | Current consecutive SearXNG failures; reset to 0 on success or when an expired cooldown is cleared |
| `searxng_cooldown_until_seconds` | Gauge | — | Unix timestamp (seconds) when the current SearXNG cooldown expires; 0 when not in cooldown |

The cooldown gauge is cleared lazily: it keeps the expired timestamp until `inCooldown()` runs on the next request that checks it, so an alert must compare against the current time (`> time()`), not against zero (`> 0`).

### Retry metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `retry_attempts_total` | Counter | `attempt`, `outcome`, `error_class` | Every retry attempt (including first) |
| `retry_exhausted_total` | Counter | `error_class` | Requests where all network-class retry attempts failed (`network` only) |

### Cache metrics

| Metric | Type | Description |
|--------|------|-------------|
| `cache_size` | Gauge | Current LRU cache entry count |

### Quota metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `searxng_gateway_brave_rate_limit_remaining` | Gauge | `period` | Brave API requests remaining in the current request window (from `X-RateLimit-Remaining` header) |
| `searxng_gateway_brave_rate_limit_limit` | Gauge | `period` | Brave API requests allowed in the current request window (from `X-RateLimit-Limit` header) |
| `searxng_gateway_brave_rate_limit_reset_seconds` | Gauge | `period` | Seconds until the Brave API request window resets (from `X-RateLimit-Reset` header) |

## Configuration

All configuration is via environment variables. Key variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `LISTEN_ADDR` | `:8080` | HTTP listen address |
| `SEARXNG_BACKEND_URL` | `http://searxng-primary:8080` | SearXNG instance URL |
| `SUFFICIENT_MIN_RESULTS` | `1` | Target distinct-URL result count before the premium stage stops (values < 1 are treated as 1). Code default is 1 (`internal/config/config.go`); the homelab deployment sets it to 10 |
| `FALLBACK_TIMEOUT_SECONDS` | `8` | Hard total budget shared by the concurrent SearXNG stage and first premium call and the serial top-up; returns accumulated results on expiry |
| `SEARXNG_TIMEOUT_SECONDS` | `3` | Total SearXNG stage budget shared across the request and retries/backoff |
| `BRAVE_TIMEOUT_SECONDS` | `3` | HTTP timeout applied to every premium provider except Exa (legacy name) |
| `EXA_TIMEOUT_SECONDS` | `3` | HTTP timeout for the Exa backend only |
| `OTEL_TRACES_EXPORTER` | *(empty)* | Tracing off. `console` or `otlp` to enable |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | *(empty)* | OTLP/HTTP base endpoint; `/v1/traces` is appended |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | *(empty)* | Trace-specific endpoint, used verbatim; wins over the generic one |
| `OTEL_TRACES_SAMPLER_ARG` | `0.1` | Trace-ID ratio sampler, `0`–`1` |
| `OTEL_SERVICE_NAME` | `searxng-gateway` | Resource `service.name`; resolved via `resource.Default()` |
| `OTEL_RESOURCE_ATTRIBUTES` | *(empty)* | Standard extra resource attributes (merged from the environment) |
| `SEARXNG_FAIL_THRESHOLD` | `6` | Consecutive SearXNG failures before cooldown |
| `SEARXNG_FAIL_COOLDOWN_SECONDS` | `180` | Cooldown duration for SearXNG |
| `CACHE_SIZE` | `1000` | LRU cache entries |
| `CACHE_TTL_SECONDS` | `3600` | Cache entry TTL |
| `LOG_LEVEL` | `info` | Log level |
| `METRICS_PATH` | `/metrics` | Prometheus endpoint path |

See [README](../README.md) for the complete env var table including per-provider keys.

## Deployment

- **Docker**: `docker compose -f docker-compose.example.yml up -d` starts SearXNG + gateway. See [keyless.md](keyless.md) for a zero-key setup.
- **Endpoints**: `GET /search?q=<query>` (JSON responses, except the `q`-validation `400` which is plain text; `format=json` is accepted and ignored), `GET /healthz`, `GET /metrics`
- The gateway image is built and pushed automatically by GitHub Actions on push to `main` and `v*` tags (`.github/workflows/build.yml`). See [README](../README.md) for build details.
