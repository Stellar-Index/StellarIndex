---
title: Capability inventory — "does this already exist? where?"
status: canonical artifact — check this BEFORE writing any new utility code
---

# Capability inventory

**Before writing any utility (hash, HMAC, SSRF guard, rate limit, cache key, SCVal
decode, VWAP, email, XDR decode) — it almost certainly exists. Check here first.**
Intent-keyed: *Need to X → use `package.Symbol`*. Every symbol verified present (D4).

## Prices / aggregation math — pure funcs, `internal/aggregate`
- VWAP over a trade slice → `aggregate.VWAP(aggregate.NormalizeAmountScale(trades, decimalsFor))` (`*big.Rat`, never float; the `ScaledWindow` type keeps mixed source scales out)
- TWAP over a window → `aggregate.TWAP(trades, windowEnd)`
- OHLC bar → `aggregate.ComputeOHLC(trades)`
- Drop fat-tail outliers → `aggregate.FilterOutliers(trades, sigma)`
- Triangulate cross-pair → `aggregate.Triangulate` / `TriangulateChain`
- Full tiered global price (VWAP→aggregator fallback) → `aggregate.ComputeGlobalPrice` + `DefaultGlobalPriceOptions()`
- Stablecoin→fiat / expand target pair → `aggregate.FiatProxy`, `ProxyPair`, `ProxyTrade`, `ExpandTargetPair`, `FiatBackers`

## Serving prices — reads, `internal/storage/timescale/aggregates.go`
- Latest closed 1m VWAP → `(*Store).LatestClosedVWAP1mForPair` (closed-bucket contract, ADR-0015; sargable WHERE)
- Recent/point-in-time/ranged → `RecentClosedVWAP1mForPair`, `ClosedVWAP1mAtOrBefore`, `TimedVWAPsForPair1m`, `VWAPsForPair1m`
- USD price via FX pegs → `timescale.NewVWAPUSDFXResolver(...).USDPriceAt(...)` (has its own bucket cache — don't add another)

## Canonical domain types — `internal/canonical`
- Build/parse Asset → `NewCryptoAsset`/`NewFiatAsset`/`NewRWAAsset`/`NewClassicAsset`/`NewSorobanAsset`/`ParseAsset`
- Build/parse Pair → `NewPair`, `ParsePair`
- i128/u128 amount → `canonical.Amount` + `NewAmount(*big.Int)` (ADR-0003, never int64)
- Core rows → `canonical.Trade`, `Price`, `OracleUpdate`
- Clamp a raw on-chain u64 timestamp (sentinel/overflow-safe) → `canonical.SafeUnixSeconds(raw, closedAt)` / `SafeUnixMillis` — never cast u64→int64 then range-check (wrap-negative slips a future-only guard)

## Stablecoin supply / USD value
- Hand-vetted Stellar stablecoin set + valuation → `GET /v1/stablecoins`, `(*Server).handleStablecoins` (`internal/api/v1/stablecoins.go`; reuses `rwaListingRows`)

## SCVal / i128 decoding — `internal/scval`
- Parse XDR SCVal → `scval.Parse(b64)`, `ParseBytes(raw)`
- i128/u128/u256 → amount → `AsAmountFromI128`/`AsAmountFromU128`/`AsAmountFromU256` (never `int64(parts.Lo)`)
- map/vec/tuple/address/symbol/… → `AsMap`, `MapField`, `MustMapField` (decode-by-NAME, schema-safe), `AsVec`, `AsTupleN`, `AsAddressStrkey`, `AsSymbol`, `AsString`, `AsU32/U64`, `AsBytes`, `AsBool`
- Encode call args → `EncodeArgsAsScVec`, `DecodeScVecToArgs`
- Build a storage key without importing xdr → `NewSymbol`, `NewVec` (enum variant = `NewVec(NewSymbol(tag), args...)`), `NewContractAddress`, `NewU32`

## XDR ledger/op JSON — `internal/xdrjson`  ⚠ (was absent from AGENTS.md)
- Decode classic op body → `xdrjson.DecodeOperationBody(bodyB64)`
- Participant accounts → `xdrjson.ParticipantAccounts(bodyB64)`
- SAC contract id for a classic asset → `xdrjson.SACContractID(assetID, passphrase)`
- Decode a classic ledger entry to its state fields → `xdrjson.LedgerEntryFields(entry)`
- Human names → `OpTypeName`, `MemoTypeName`, `AssetID`, `TrustLineAssetID`

## SEP-1 / stellar.toml + verified currency
- Fetch+parse toml (SSRF-guarded, uncached) → `metadata.NewResolver(opts).Resolve(ctx, domain)`; the API reads the `sep1-refresh` result from `issuers.sep1_payload`, never a live fetch
- Issuer home_domain, latest observed (watched issuers only) → `metadata.NewLCMHomeDomainResolver`, `ChainedHomeDomainLookup`
- Verified currency → `currency.LoadEmbedded().LookupBySlug/LookupByTicker/LookupByStellarAssetID`, `.Browseable`, `.ByClass`, `.CoinGeckoIDs` (never auto-populate seed.yaml)

## SSRF-guarded outbound fetch — `internal/nettools`
- Blocklist (the one list; add a range there, never at a call site) → `nettools.IsBlockedIP(ip)`, `nettools.IsReservedTLD(host)`
- Dial pre-resolved, vetted IPs in order → `nettools.DialFirstReachable(ctx, dialer, network, ips, port)`
- ⚠ No shared guarded `http.Transport` exists (no `internal/safehttp`). Two private `DialContext` wrappers compose the primitives above: `metadata/sep1.go` (`ssrfDialer`) and `customerwebhook/ssrf.go` (`ssrfGuardedDialContext`); `dashboardwebhooks/handlers.go` vets at registration. A new outbound fetcher builds on `nettools` — do NOT write a third wrapper without extracting one.

## Webhooks — `internal/customerwebhook`
- Fan a domain event to customer webhooks → `NewFanout(store, logger).Publish(...)`, `MarshalPayload`
- Drain + HMAC-sign + POST queue → `New(store, opts).Run(ctx)` (signs via unexported `signHMACSHA256` — extract, don't rewrite, if you need to sign elsewhere)

## Rate limiting / usage — Redis
- Token-bucket → `ratelimit.New(rdb, limit, window, opts...).Take(ctx, key)` / `.Charge(ctx, key, cost, limit)` for weighted routes (atomic Lua, fail-open w/ dwell)
- N-per-window abuse cap → `ratelimit.NewFixedWindowCounter(rdb, window, nowFn).Incr(ctx, keyBase)` (INCR + drain TTL; the primitive under the auth throttles — never hand-roll INCR/EXPIRE)
- Per-subject daily / MTD counter → `usage.New(rdb, opts...).Increment/MonthToDate/Read` ⚠ (not in AGENTS.md)
- **A full throttle family already exists** (`auth.NewRedisLoginThrottle`, `NewRedisSignupIPThrottle`, …) — don't hand-roll a Redis throttle

## HTTP response writers
- Enveloped public v1 surface → `internal/api/v1/envelope.go` (`writeJSON`/`writeProblem` — canonical, package-private by design)
- Non-enveloped handler packages (dashboard session surfaces) → `httpx.WriteJSON(w, status, body)` / `httpx.WriteProblem(w, typeURL, status, detail, instance)` — never copy response writers into a new handler package

## Cache keys — `internal/cachekeys` (the ONLY canonical key builder, ADR-0007)
- `cachekeys.VWAP/OHLC/Price/Confidence/Freeze/RateLimitKey/TOML/Metadata/Divergence/APIKey/AssetsList/MarketsList/…` — never hand-format a Redis key; prewarm must call readers with byte-identical args
- In-process single-flight fill (`internal/api/v1`) → `runDetachedFill(logger, name, budget, done, upstream, settle)` in `cache_fill.go`: runs the upstream call on its own budget, never a request ctx, and turns a panic into an error; waiters select on the flight vs their own ctx

## Prometheus metrics — `internal/obs` (convention, no factory)
- Emit → declare a `prometheus.New*Vec` var in `obs/metrics.go` + register in `init()`; paired pattern `FooTotal{outcome}` + `FooDurationSeconds{outcome}` (copy `DivergenceRefreshTotal`)
- HTTP metrics/route → `obs.HTTPMetrics`, `obs.CaptureRoute` (already wired)
- Logger → `obs.NewLogger(cfg, binary)`; assert metric children in tests → `obstest.HistogramSampleCount`

## Files on disk — `internal/atomicfile`
- Atomic write (random temp + rename, never follows a planted link) → `atomicfile.Write` / `WriteBytes`; lock file open → `atomicfile.OpenLock`. Textfile-collector writers and root jobs use these (`scripts/ci/lint-predictable-temp.sh`); shell: `mktemp "$out.tmp.XXXXXX"`.

## Storage connectors
- Served tier (Timescale/PG) → `timescale.Open(ctx, dsn)` → `*Store`
- One daemon per database → `Store.HoldInstanceLock(ctx, name, onLost, logger)` (session advisory lock, re-verified; indexer + aggregator use it)
- ClickHouse lake → `clickhouse.NewExplorerReader`, `NewSupplyReader`, `clickhouse.Open` (sink), `NewLiveSink`
- A contract's current entries by exact key, each with its last-modified ledger → `ExplorerReader.ContractInstance` (WASM hash + storage in one read), `ContractPersistentEntry` (archived = error, never absent; removal ledger when removed); its current WASM hash alone → `ContractWasmHash`
- A lending pool's own-oracle price (Blend `oracle-aggregator` v1/v2 over Reflector v7.1.0) → `oracleagg.ProgramForHash` gate, `DecodeV2Instance`/`DecodeV1`, `DecodeFeedState` (the feed's own last round, resolution, history mask), pure `oracleagg.LastPrice` over `Store.OracleFeedRounds` (keyed on the feed contract) cross-checked against that state; API glue `Server.PoolOraclePrices` (`internal/api/v1/lending_oracle_price.go`)
- A lending pool's account health at one ledger → `deriveHealth` over the positions snapshot plus `PoolOraclePrices` and `ExplorerReader.LiveAuctionUsers` (`internal/api/v1/lending_health_derive.go`); a ceiling on a V2 reserve's rates after unaccrued interest → `blend.AccrualCeiling` (`internal/sources/blend/health_accrual.go`)
- Redis client from config → `redisclient.Build(cfg)`, `redisclient.Mode(cfg)` ⚠ (not in AGENTS.md; handles sentinel vs single; installs the command-error metrics hook — never construct a go-redis client directly)

## Ingest / decode — `ledgerstream`, `dispatcher`, `pipeline`, `projector`
- Stream archive/live LCM → `ledgerstream.Stream`, `StreamArchiveThenLive`, `NewTieredDataStore` (Galexie→MinIO only, never rpc)
- Executed Soroban call tree (sub-call args, returns, host errors; failed txs kept) → `stellar.contract_invocations`, written by the lake sink via `clickhouse.extractInvocations`; census `ledgers.invocation_count`; history `ch-backfill -invocations-only`; coverage `entry_history_watermark` row `clickhouse.InvocationsWatermarkName` (node-local trace, not consensus-hashed)
- Route a ledger → `dispatcher.New(decoders...)`; implement `Decoder`/`OpDecoder`/`ContractCallDecoder`/`LedgerEntryChangeDecoder` (pick by what the source emits)
- Add a projected Soroban source → one `SourceSpec` in `pipeline/source_spec.go` with `Projector` set (projector is the ONLY writer; catch-up = `projector-replay`)
- Add a CEX/FX venue → implement `external.Connector`/`Streamer`/`Poller`/`Backfiller` + register `Metadata` in `external/registry.go` (copy binance/kraken; NOT `consumer.Source`)
- Replay a vendor's daily close CSV into `trades` (history only, never VWAP) → `vendorcsv.Backfiller{Path}` through `backfill-external -source coingecko_daily -file …`; `ingest.refuseMixedBuckets` keeps vendor and VWAP series out of one week or month rollup bucket (probe widened by `ingest.bucketSpan`, runs under `-allow-overlap` too); `vendorcsv.SpanEnd` caps the series before 2017-01-01
- WS streamer lifecycle (dial/subscribe/read/reconnect + backoff/jitter/metrics) → `wsclient.Loop{...}.Run(ctx, out)` + `wsclient.Jitter`/`KeepAliveHTTPClient`/`ClassifyDisconnect` — never hand-roll a reconnect loop in a venue package

## Auth / sessions / API keys — `internal/auth`, `internal/platform`
- Hash an API key → `auth.HashAPIKey(key)` (single source of truth)
- Validate → `auth.NewRedisAPIKeyValidator` / `NewPostgresAPIKeyValidator` (split-brain-prone — don't query the table directly)
- Store/mint → `auth.NewRedisAPIKeyStore(...).Create` / `platform/postgresstore.NewAPIKeyStore(s).Create`
- SEP-10 → `sep10.NewValidator(opts)`, `sep10.NewRedisReplayGuard(rdb)`
- Throttles/verifiers → `NewRedisLoginThrottle`, `NewRedisSignupIPThrottle`, `NewRedisSignupVerifier`, `NewRedisSignupEmailLocker`, `NewRedisSignupTracker`, `NewRedisTouchDebouncer`
- Store contracts → `platform.{AccountStore,APIKeyStore,UsageStore,WebhookStore,TokenStore,AuditStore}` (impls in `postgresstore`)
- Erase / export an account → `accounterasure.Eraser.Erase` / `FinishBySlug`, `accounterasure.Exporter.Export` (the one writer; never hand-roll account deletes)
- Delete an identifier's Redis keys → `auth.RedisAPIKeyStore.DeleteKeysForIdentifier`; a subject's usage counters → `usage.Counter.DeleteSubject`

## Email — `internal/notify`
- Send → `notify.Sender`; `NewResendSender(apiKey)` (prod) / `NoopSender` (dev)
- Magic-link render → `notify.MagicLinkMessage(...)`

## Divergence / completeness / supply / incidents
- Cross-check vs reference → `divergence.Compare`; `NewCoinGeckoReference`, `NewOracleReference`; `divergence.NewService(opts)`
- CoinGecko key auth (Pro host switch + Pro/Demo header) → `coingecko.ResolveEndpoint`, `coingecko.SetAuthHeader` (`internal/sources/external/coingecko`)
- Completeness verdict (ADR-0033) → `completeness.ComputeWatermark`, `AuditRecognition`, `ReconcileCounts`, `SumKinds` (authoritative = `completeness_snapshots`)
- Network tip lower bound from a cursor + wall clock (catches a frozen ingest frontier) → `completeness.NetworkTipLowerBound`
- Supply → `supply.NewClassicComputer`, `NewSEP41Computer`, `NewRefresher`, `NewCrossCheckRefresher`, reserve readers
- Incident post-mortems → `incidents.Load(logger)`

## Config + SDK
- Config → `config.Load`, `LoadWithEnv`, `LoadReader`, `Default`
- Call our own API from Go → `pkg/client.New(opts)` (wire types in `pkg/client/types.go`)

## Local verification workflow
- Fast read-only feedback → `make check` / `scripts/dev/check.sh`
- Machine capability report → `make doctor VERIFY_PROFILE=<profile>` / `scripts/dev/doctor.sh`
- Push clearance over committed HEAD → `make prepush` / `scripts/dev/prepush.sh`
- Pinned native-architecture Linux lane → `make prepush-linux` / `docker/verify/Dockerfile`
- Parallel local integration shards → `make test-integration-local LOCAL_INT_SHARDS=N`
- Integration path decision → `scripts/ci/prepush-integration-required.sh BASE HEAD`

---
_Maintenance: this file must stay current. `lint-docs.sh` fails any `internal/` or `pkg/`
package without a package comment, and the Definition of Done
(docs/engineering-standards.md §2.1) requires checking this file before writing new
utility code._
