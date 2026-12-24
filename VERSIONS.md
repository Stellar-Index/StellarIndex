# Dependency versions — pinned snapshots

**Purpose:** capture the exact commit SHAs, tags, and dates of every
third-party repo this project reads or depends on, so the build and
the integration facts (event topics, struct shapes, ABI surfaces) are
reproducible. If you bump a pin to a different SHA and the facts
change, those changes need to flow into the decode notes and tests
that reference them.

## Pinned snapshots

| Repo | SHA | Last commit | Tag | Our dependency? |
| ---- | --- | ----------- | --- | --------------- |
| `stellar/stellar-galexie` | `10ea4686eccab82e7494749cde9b3c054dccff88` | 2026-11-11 | `galexie-v30.0.1` | Runtime binary — we run Galexie alongside our code, not link as a library. Pinned in `configs/ansible/roles/archival-node/defaults/main.yml` (`galexie_version`). 2026-11-24: bumped v30.0.0 -> v30.0.1 (go-stellar-sdk v0.9.0; captive core reads a ledger's meta whatever its size; startup datastore-schema check rejects `ledgers_per_file`/`files_per_partition` of 0 or a 32-bit-overflowing product, ours are 1 and 64000); the built binary reports `stellar-galexie v0.0.0-20261111092205-10ea4686ecca`, sha256 `4743db59…` from two identical `go install -trimpath` builds on r1. Prior v30.0.0 commit was `4d89b44ed267` (2026-10-20). 2026-10-21: bumped v29.0.0 -> v30.0.0 for Protocol 30 (CAP-0084/0087/0088); the built binary reports `stellar-galexie v0.0.0-20261020214347-4d89b44ed267`, sha256 `63bd6c97…` from two identical `go install -trimpath` builds on r1. Prior v29.0.0 commit was `c927ffc38c29` (2026-09-24). 2026-10-02: bumped v28.0.1 -> v29.0.0 after mainnet activated Protocol 29 (ledger 64717645); the built binary reports `stellar-galexie v0.0.0-20260924160425-c927ffc38c29`, sha256 `435dfd27…` from two identical `go install -trimpath` builds on r1. Prior v28.0.1 commit was `72ee2a965e7e` (2026-08-27). 2026-09-13: bumped v28.0.0 -> v28.0.1 ahead of the mainnet P28 activation ledger (2026-09-16); same protocol major, so this is a point upgrade, not a protocol cutover. SHA and date are the galexie-v29.0.0 tag commit, stamped from a real build on r1 rather than computed offline (audit deps F-002). Prior v28.0.0 commit was `a94b31e18ce4` (2026-08-14); v26.0.0 was `6dec23e2` (2026-04-01). |
| `stellar/go-stellar-sdk` — `tools/stellar-archivist` | `83d77301a1966946cc5864856b08694b5a82c662` | 2026-08-20 | `v0.7.3` | Runtime binary, apt-installed as `stellar-archivist` (`07-galexie.yml`) and run by `verify-archive -tier archivist` as `stellar-archivist scan --verify <url>` (monthly Tier E cron). The argv is verified against this tag's `tools/stellar-archivist/main.go`: `--verify` is the flag that re-hashes every bucket. **Not an enforced apt-install pin**: `configs/ansible/roles/archival-node/defaults/main.yml` (`stellar_archivist_version`) defaults to `""`, which — same posture as `stellar_core_version` — means "never upgrade an already-provisioned host, install apt's latest candidate on a fresh one." To pin, set `stellar_archivist_version` in inventory to the version `apt-cache policy stellar-archivist` reports on the host. The Rust port `stellar/rs-stellar-archivist` is not a dependency: nothing installs or invokes it. |
| `stellar/stellar-rpc` | `99a61f337b66635ba6f9d70d2403ee5faed1d7c1` | 2026-04-07 | (no tag visible locally) | Removed from r1 on 2026-04-23 — kept ONLY for the `stellarindex-ops rpc-probe` operator diagnostic that dials remote public endpoints; not on the data path. |
| `stellar/go-stellar-sdk` | `5410d3410e212331399d1518cc13150279969dac` | 2026-11-12 | `v0.9.0` | **Go library — direct dep.** SHA is the `v0.9.0` tag commit (go.mod pins `v0.9.0`). v0.8.0 -> v0.9.0: `strkey` rejects characters outside base32, and the transaction reader refuses a ledger whose transaction set and results differ in count. Prior v0.8.0 commit was `921a5b16af9a` (2026-10-20). 2026-10-21: v0.7.3 -> v0.8.0 for Protocol 30 — decodes the CAP-0084 muxed-contract `ScAddress` arm (handled in `scval.AsAddressStrkey`) and the CAP-0088 millisecond `StellarValue` arms; `ScpValue.CloseTime` stays in seconds. Prior v0.7.3 commit was `83d77301a196` (2026-08-20). Compat pass done 2026-07-01 at `v0.6.0`: v0.6 changed `datastore.DataStore.GetFile` to return `(io.ReadCloser, int64, error)` (adds object size); adapted `internal/ledgerstream/tiered.go` (+test) + `cmd/stellarindex-ops/rehydrate_galexie_archive.go` (size threaded through, unused). Full `go build ./...` + unit suite green (SCVal/XDR decoding + ingest path unchanged). Prior `v0.6.0` SHA was `dd844ab3`; `v0.5.0` SHA was `475bbd9a`. |
| `withObsrvr/stellar-extract` | `e3658ced9023bc30f0e19871987dd50270dfe192` | 2026-04-20 | `v0.1.2` | **Reference only — not a dep today.** We evaluated it for SDEX trade extraction but implemented that path against the SDK directly (`internal/sources/sdex/decode.go`). Kept as the reference fixture source per AGENTS.md. |
| `stellar/stellar-etl` | `427d2e2565c8cc98c7a2fbc65305a314c114aa33` | 2026-04-09 | `v2.8.18` | Reference implementation + test-fixture source. Not a dep. |
| `withObsrvr/cdp-pipeline-workflow` | `741ac3d206be99dd22589b1ed4c6aa082f76c904` | 2026-04-16 | (no tag) | Not a dep. Reference only; contains verified bugs. |
| `withObsrvr/nebu` | `72eca11c148c03ab1d18dd945e828ada8f3c61f3` | 2026-04-13 | (no tag) | Design inspiration. Not a dep. |
| `withObsrvr/flowctl` | `2f0f4337d105aa7c813d0fc5d9a220e152a8a545` | 2026-01-19 | (no tag) | Reference only. Not a dep. |
| `reflector-network/reflector-contract` | `4c6368f5d66ae848adb9cfa2591198b54c4db6e1` | 2026-03-09 | `v6.0.0` | Oracle we read on-chain; ABI/interface verified against this SHA. |
| `soroswap/core` | `bb90a65556d8eee0dc698ac75de0f280e547fedc` | 2025-12-22 | (no tag) | Soroban AMM we index — contract ABI/events verified. |
| `AquaToken/soroban-amm` | `5ca19bb14ec421340ff4ca9e138ec877550940d7` | 2026-04-22 | `v2.0.2` | Soroban AMM we index. |
| `blend-capital/blend-contracts-v2` | `ba22b487b2c5057a4ecc28b05b5193c28e4bd117` | 2025-08-14 | (no tag) | Lending protocol we index (events only). |
| `Phoenix-Protocol-Group/phoenix-contracts` | `3af5ffafed41f1a5444f79ab1642cf9a7f0f59bc` | 2025-06-07 | (no tag) | Soroban DEX we index. |
| `CometDEX/comet-contracts-v1` | `ef4cbfad0a35202ad267c14d163d2f362995a8d3` | 2024-05-02 | `v1.0.0` | Weighted AMM we index (via Blend backstop minimum). |
| `bandprotocol/band-std-reference-contracts-soroban` | `90e22e1424d357e099118c978f5e7a66073aad8f` | 2024-02-29 | (no tag) | Oracle we read on-chain. |
| `redstone-finance/redstone-public-contracts` | `15133304d0c9eb775ccd3b02ead981280e35e0a6` | 2026-03-17 | (no tag) | Oracle we read on-chain (Adapter + 19 feeds). |
| `zenith-protocols/orbit-contracts` | `1d02ab3ec917ad5ad825567e19840924ab03811d` | 2026-01-23 | `v2.0` | Stablecoin issuer we ingest supply events from. |
| `stellar/stellar-ledger-data-indexer` | `3458befeafbb69dc3d59c3b737820fc22012b3a5` | 2026-04-16 | (no tag) | Reference Soroban-contract-data indexer. Not a dep. |
| `stellar/stellar-protocol` (for SEPs & CAPs) | `2fa80ace9b7e2d22b4ad6d722a8aa007abd29b02` | 2026-04-10 | (no tag, repo evolves) | Spec source — SEP-1/10/20/23/40/41, CAP-67 all verified against this SHA. |
| `stellar/stellar-docs` | `882abe547f16bbd16c0b8a4a2c98a962c95fde53` | 2026-04-21 | (no tag) | Docs source — hardware recommendations, validator admin guide, Hubble catalog. |

## Our actual production dependencies (shortlist)

At deploy-time we will pin these:

```go
// go.mod
module github.com/Stellar-Index/StellarIndex
go 1.27.0

require (
    github.com/stellar/go-stellar-sdk v0.9.0
    // + our own deps (timescale driver, redis client, echo/chi, prometheus, etc.)
)
```

`withObsrvr/stellar-extract` was an early candidate but didn't make
it into go.mod — the SDEX trade-extraction logic is in
`internal/sources/sdex/decode.go` running against the SDK directly.
Reference link kept in the pinned-snapshots table above.

Runtime binaries / Debian packages:

```
stellar-galexie   v30.0.1      (pinned per tag galexie-v30.0.1; commit
                                10ea4686ecca, 2026-11-11; binary reports
                                v0.0.0-20261111092205-10ea4686ecca)
                                — embeds captive stellar-core internally;
                                  the only stellar-core on r1 today.
rs-stellar-archivist  (pre-tag; verified against SHA a6a25033 — NOT an
                                enforced apt pin, see the caveat in the
                                pinned-snapshots table above)
                                — used by `verify-archive` for cross-anchor
                                  checkpoint verification.
```

Removed from r1 on 2026-04-23 (see
`docs/operations/r1-deployment-state.md` §"Architecture after
2026-04-23 trim"):

- **stellar-core** as a standalone daemon — captive-core inside
  Galexie now serves the same role; running both wasted RAM/CPU
  without changing the data path. Re-add when validating
  Phase-3 Tier-1 validator work (ADR-0004).
- **stellar-rpc** — our indexer reads MinIO directly via
  `go-stellar-sdk`'s buffered storage backend; the JSON-RPC
  surface isn't on the data path. Source removed from r1; the
  binary is retained only for the `stellarindex-ops rpc-probe`
  operator diagnostic, which dials a remote public endpoint.

Install-time tooling pinned by this repo snapshot:

```
mvdan.cc/gofumpt                  v0.8.0
golang.org/x/tools/cmd/goimports  v0.42.0
github.com/golangci/golangci-lint/v2/cmd/golangci-lint v2.14.0
golang.org/x/vuln/cmd/govulncheck v1.8.0
gitleaks                          v8.21.2
```

On-chain contracts we read (the WASM hashes are the strong pin;
the repo SHA is how the source that produced that hash was verified):

| Contract | Mainnet address | WASM hash (verified via stellar.expert) |
| -------- | --------------- | --------------------------------------- |
| Soroswap Factory | `CA4HEQTL…VRYZ7AW2` | (factory hash) |
| Soroswap Pair template | (one per pair) | `18051456…770f73e` |
| Aquarius Router | `CBQDHNBF…WC6QUK` | `8844a760…1096fd` |
| Blend Pool Factory V2 | `CDSYOAVX…3G4QSU` | `31328050…d755ca9` |
| Blend Backstop V2 | `CAQQR5SW…PJKRG3IM7` | `c1f4502a…faffbc2` |
| Blend Pool Factory v2.1 | `CACUXRNB…RM6C63AL` | `31328050…d755ca9` |
| Blend Backstop v2.1 | `CCS4AZ5O…ZDMQFHOQMJ` | `c1f4502a…faffbc2` |
| Comet v2.1 BLND/USDC pool | `CASYAKK3…QMW4UMIHE` | `d735c339…2b3e687` |
| Redstone Adapter | `CA526Y2N…HDXUSG` | (adapter hash) |
| Redstone per-feed (×19, identical hash) | (see oracles/redstone.md) | `3e464b6d…df5c` |
| Band (StandardReference) | `CCQXWMZV…3NFBGG5M` | (band hash) |
| Reflector — DEX | `CALI2BYU…OB2PLE6M` | (reflector hash) |
| Reflector — External CEX/DEX | `CAFJZQWS…JLN34DLN` | (reflector hash) |
| Reflector — Fiat FX | `CBKGPWGK…4DXMCJZC` | (reflector hash) |

Full address tables live in the per-protocol verification pages
under `docs/protocols/`.

## How to keep this file honest

Rule: **every integration fact a decode note or test relies on must
be re-verifiable by checking out the SHA in that row.** If a note
cites `stellar-extract/trades.go:55-57`, that line reference must
match at the pinned SHA `e3658ced…`.

Process when upgrading a dependency:

1. Bump the SHA + tag + date in this file.
2. `git diff` the upstream repo between old and new SHA on the
   specific files our decoders / notes reference.
3. Update the decode notes with any changed facts — file paths, line
   numbers, struct shapes, event topics.
4. Re-run fixture tests against the new version.
5. Commit the note updates in the same PR as the dependency bump.
