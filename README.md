# ton-pages

[![CI](https://github.com/Aloeidae/ton-pages/actions/workflows/ci.yml/badge.svg)](https://github.com/Aloeidae/ton-pages/actions/workflows/ci.yml)

Static site deployment CLI, composite GitHub Action, and optional Tolk release registry for `.ton` Sites. Packs static web builds into standard TON Storage bags (`tonutils-storage` / `Tonutils-Proxy` / `Tonnet-Browser` compatible), previews packed bags locally, seeds bags over ADNL/DHT until storage providers sync, queries real TON Storage providers over ADNL/DHT/RLDP2 to build on-chain Storage V1 contract funding payloads (plus combined Wallet W5 / TonConnect atomic deploy bundles), generates TEP-81 `.ton` DNS update BoCs with release history and rollback, and verifies live `.ton` domains via TON liteservers, ADNL/RLDP2, or HTTP gateways.

Built on `github.com/xssnick/tonutils-go`, `github.com/xssnick/tonutils-storage`, and `github.com/xssnick/tonutils-storage-provider`.

[Use Cases](#use-cases) | [Quick Start](#quick-start) | [Provider Modes](#provider-modes) | [GitHub Action](#github-action) | [CLI Reference](#cli-reference) | [Tolk Contract](#tolk-contract) | [Repository Layout](#repository-layout)

## Use Cases

- **CI/CD publishing for `.ton` web apps**: Build a React, Vue, Vite, or static HTML site in GitHub Actions and pack deterministic TON Storage bags (`TorrentInfo` BoC, TL `TorrentHeader`, 128 KiB TON cell Merkle tree, and 256-bit `BagID`).
- **Local preview and ephemeral ADNL/DHT seeding**: Preview packed bags locally with `_redirects` and SPA routing before publishing, then seed the bag directly onto the TON Storage DHT/ADNL swarm with `--until-synced` until providers reach 100%.
- **Single-approval Wallet W5 deploys**: Probe real TON Storage providers over ADNL/RLDP2, build Storage V1 contract deployment/funding BoCs (`0x3dc680ae`), and emit a combined `atomic_bundle` TonConnect multi-message payload (`[storageContractDeploy, dnsStorageUpdate, optional pagesRegistry]`) so Wallet W5 / Tonkeeper signs both in one approval.
- **Instant rollback and live verification**: Track release history (`bagId`, git commit, timestamp, pinned providers), check provider storage proofs and lease health, roll back to a prior verified release, and verify live `.ton` domains natively over liteserver DNS + ADNL/RLDP2 or via HTTP gateways.

## Quick Start

The fastest way to publish a static site to a `.ton` domain is the one-command wizard (packs your build, discovers mainnet TON Storage providers, starts an ephemeral ADNL/DHT seeder, and opens a local browser page for 1-tap TonConnect approval and live sync tracking):

```bash
go install github.com/Aloeidae/ton-pages/cmd/ton-pages@v0.3.0
# Or build from source:
go build -o ton-pages ./cmd/ton-pages

# Optional: scaffold a Tonnet-ready site and audit for external CDN/tracker URLs
./ton-pages init ./my-site --template landing
./ton-pages audit ./my-site

# Publish in one command (audit -> pack -> discover providers -> seed -> 1-tap TonConnect)
./ton-pages publish ./my-site myapp.ton
```

Or run each step individually for CI/CD and scripted pipelines:

```bash
# 1. Pack a static build into a real deterministic TON Storage bag
./ton-pages pack --dir ./dist --out .ton-pages/bag --spa

# 2. Verify every piece against the TON Storage cell Merkle root and bagId
./ton-pages pack --verify --out .ton-pages/bag

# 3. Preview the packed bag locally (honors _redirects, SPA fallback, MIME types, X-Ton-Bag-Id)
./ton-pages preview --bag .ton-pages/bag --listen 127.0.0.1:8080

# 4a. Discover live mainnet TON Storage providers from mytonprovider.org
./ton-pages providers --limit 10 --min-uptime 95
./ton-pages providers --limit 5 --format csv

# 4b. Pin via auto-discovered (or explicit) TON Storage providers (ADNL/DHT/RLDP2 -> Storage V1 contract tx)
./ton-pages pin \
  --bag .ton-pages/bag \
  --providers auto \
  --owner-address EQ... \
  --replicas 3 \
  --lease-days 30

# 4c. Seed the packed bag on the ADNL/DHT swarm until providers finish syncing
./ton-pages seed \
  --bag .ton-pages/bag \
  --listen :0 \
  --duration 10m \
  --until-synced \
  --providers auto \
  --min-replicas 2

# 4d. Or pin via an HTTP pinning gateway adapter
./ton-pages pin \
  --bag .ton-pages/bag \
  --providers https://p1.example.ton,https://p2.example.ton \
  --replicas 2 \
  --max-price-nanoton 50000000

# 5. Build TEP-81 .ton DNS update BoCs (resolving the domain's EQ... DNS NFT address via liteserver)
./ton-pages dns-update \
  --domain myapp.ton \
  --bag .ton-pages/bag \
  --global-config https://ton-blockchain.github.io/global.config.json \
  --wallet-version v5r1 \
  --tonconnect-link

# 6. Full deploy pipeline (pack -> auto-discover & pin -> atomic W5 bundle -> history -> DNS update -> verify)
./ton-pages deploy \
  --dir ./dist \
  --domain myapp.ton \
  --providers auto \
  --owner-address EQ... \
  --replicas 3 \
  --spa \
  --global-config https://ton-blockchain.github.io/global.config.json \
  --json

# 7. Verify natively via liteserver DNS (+ optional ADNL/RLDP2 probe) or HTTP gateway
./ton-pages verify \
  --domain myapp.ton \
  --global-config https://ton-blockchain.github.io/global.config.json \
  --check-adnl \
  --expected-bag <bagId>

./ton-pages verify --domain myapp.ton --gateway https://gateway.example.ton --expected-bag <bagId>

# 8. Inspect history, roll back, or check live domain + lease health
./ton-pages history --domain myapp.ton
./ton-pages rollback --domain myapp.ton
./ton-pages status myapp.ton --global-config https://ton-blockchain.github.io/global.config.json
./ton-pages status --state .ton-pages/state.json --min-replicas 2 --renew-before 72h
```

## Provider Modes

`pin`, `deploy`, `seed`, `status`, and `rollback` detect the provider mode from `--providers`:

| Mode | Format | Behavior |
| :--- | :--- | :--- |
| Native TON Storage Provider (`ton-storage-provider`) | `auto`, `ton://<64-hex>`, `provider:<64-hex>`, or 64-hex Ed25519 provider key | With `--providers auto` or `--auto-providers`, queries `mytonprovider.org` for live online mainnet providers (`max(replicas*3, 6)` candidates). Probes providers over ADNL/DHT/RLDP2 (`GetStorageRates`), computes optimal proof spans via `tonutils-storage/provider`, and emits an on-chain TON Storage Contract V1 (`StateInit` + `0x3dc680ae` body BoC + `ton://transfer/...` + TonConnect message). In `deploy`, also emits an `atomic_bundle` combining Storage Contract V1 deploy + `.ton` DNS update (+ optional `PagesRegistry`) for single-approval Wallet W5 signing. `status` verifies provider proofs over RLDP2. |
| HTTP Pinning Gateway (`http-gateway`) | `http://...` or `https://...` | Probes `/api/v1/info`, uploads the bag stream to `/api/v1/bags` concurrently with spillover retries, verifies returned `bag_id` and `proof_hash`, and checks `/api/v1/bags/<bagId>` during `status` and `seed --until-synced`. |

## GitHub Action

Drop `Aloeidae/ton-pages@v0.3.0` into a workflow after building your frontend. When pinned to a `v*` release tag, the action downloads the prebuilt release binary (strictly verified against `checksums.txt`) and falls back to building from source with Go if checksum verification or download fails.

```yaml
name: Deploy to TON Sites

on:
  push:
    branches: [main]

jobs:
  deploy:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v5
      - run: npm ci && npm run build

      - name: Deploy static site
        id: ton
        uses: Aloeidae/ton-pages@v0.3.0
        with:
          dir: ./dist
          domain: myapp.ton
          providers: auto
          owner-address: ${{ secrets.TON_OWNER_ADDRESS }}
          replicas: "3"
          lease-days: "30"
          spa: "true"
          audit: "true"
          global-config: https://ton-blockchain.github.io/global.config.json

      - name: Print deployment outputs
        run: |
          echo "Bag ID: ${{ steps.ton.outputs.bag-id }}"
          echo "Release ID: ${{ steps.ton.outputs.release-id }}"
          echo "Providers: ${{ steps.ton.outputs.pinned-providers }}"
          echo "Storage Contract Link: ${{ steps.ton.outputs.storage-contract-link }}"
          echo "DNS Link: ${{ steps.ton.outputs.dns-link }}"
          echo "Atomic W5 Bundle: ${{ steps.ton.outputs.atomic-bundle }}"
```

### Action Inputs and Outputs

| Direction | Name | Default | Description |
| :--- | :--- | :--- | :--- |
| Input | `dir` | required | Static site build directory to pack and deploy |
| Input | `domain` | required | Target `.ton` domain name |
| Input | `providers` | `""` | Comma-separated TON Storage provider keys, HTTP gateway URLs, or `auto` |
| Input | `owner-address` | `""` | TON wallet address owning the Storage V1 contract (native provider mode) |
| Input | `replicas` | `"2"` | Minimum independent storage replicas |
| Input | `lease-days` | `"30"` | Storage Contract V1 lease duration in days |
| Input | `dns-address` | `""` | Optional explicit `.ton` DNS NFT contract address |
| Input | `audit` | `"false"` | Run `ton-pages audit` before packing |
| Input | `spa` | `"false"` | Enable SPA fallback to `index.html` |
| Input | `verify-url` | `""` | Optional HTTP gateway URL for post-deploy check |
| Input | `global-config` | `""` | Optional TON `global.config.json` URL or file path |
| Input | `liteserver` | `""` | Optional single liteserver `host:port:base64_pubkey` |
| Input | `check-adnl` | `"false"` | Check ADNL/RLDP2 reachability over TON DHT |
| Input | `dry-run` | `"false"` | Pack and select providers without uploading or writing history |
| Input | `go-version` | `"1.26"` | Go version used when falling back to building from source |
| Output | `bag-id` | - | Deterministic 256-bit TON Storage `bagId` |
| Output | `release-id` | - | Recorded release ID (empty on dry-run) |
| Output | `pinned-providers` | - | Comma-separated pinned providers |
| Output | `dns-link` | - | `ton://transfer/...` link for DNS `storage` record |
| Output | `storage-contract-link` | - | `ton://transfer/...` link for funding the Storage V1 contract |
| Output | `atomic-bundle` | - | Combined Wallet W5 / TonConnect multi-message JSON payload (native provider mode) |

## CLI Reference

| Command | Key Flags | Behavior |
| :--- | :--- | :--- |
| `init` | `[dir]`, `--template` (`minimal\|landing\|spa`), `--force`, `--json` | Scaffolds a zero-dependency Tonnet-ready static site (system fonts, local SVG icon, `_redirects`) that passes `ton-pages audit` and `ton-pages pack --verify` out of the box. |
| `audit` | `<dir>`, `--strict`, `--json` | Scans HTML/CSS/JS for external network URLs (CDNs, Google Fonts, trackers) that break in `Tonnet-Browser`, broken internal links/assets, missing `index.html`, and accidental dotfiles or source maps. |
| `publish` | `<dir> <domain.ton>`, `--dir`, `--domain`, `--owner`, `--dns-address`, `--providers` (`auto`), `--registry`, `--replicas` (`3`), `--lease-days` (`30`), `--spa` (`true`), `--listen` (`127.0.0.1:8090`), `--public-ip`, `--state-dir` (`.ton-pages`), `--no-open`, `--no-audit`, `--global-config`, `--timeout` | One-command interactive publish wizard: runs pre-flight `audit`, packs the site, auto-discovers and probes mainnet TON Storage providers, starts an ADNL/DHT seeder, verifies `.ton` DNS NFT ownership, and opens a light/dark local browser UI for 1-tap TonConnect Wallet W5 approval with live sync tracking and release history recording. |
| `pack` | `--dir`, `--out` (`.ton-pages/bag`), `--chunk-size` (`131072`), `--spa`, `--include-dotfiles`, `--description`, `--verify`, `--json` | Streams files in sorted POSIX order into a standard TON Storage bag (`files/`, `torrent.info.boc`, `torrent.header.tl`, `manifest.json`) with real TON cell Merkle tree and deterministic `BagID`. `--verify` checks every piece against the Merkle root with TON Merkle proofs. |
| `preview` | `--bag` (`.ton-pages/bag`), `--listen` (`127.0.0.1:8080`) | Serves files directly from a packed bag directory, honoring `routing.redirects` (`301`/`302`/`200` rewrites), `routing.spa` (`index.html` fallback), `manifest.json` MIME types, path traversal rejection, and `X-Ton-Bag-Id` headers. |
| `seed` | `--bag` (`.ton-pages/bag`), `--listen` (`:0`), `--public-ip`, `--global-config`, `--duration` (`10m`), `--until-synced`, `--providers` (supports `auto`), `--auto-providers`, `--registry`, `--min-uptime` (`95`), `--state` (`.ton-pages/state.json`), `--min-replicas` (`1`), `--poll-interval` (`5s`), `--timeout` (`10s`), `--json` | Loads a packed bag into `tonutils-storage` and seeds it over ADNL/DHT (publishing inbound DHT address when `--public-ip` or explicit host is set, and proactively dialing storage provider overlays when behind NAT). With `--until-synced`, exits cleanly once `--min-replicas` reach 100%. |
| `providers` | `--limit` (`10`), `--min-uptime` (`95`), `--min-free-gb` (`0`), `--registry` (`https://mytonprovider.org/api/v1/providers/search`), `--format` (`table\|csv\|json`), `--timeout` (`10s`), `--json` | Queries live mainnet TON Storage providers, filters online nodes (`status == 0`) above `--min-uptime`, and ranks them by rating then uptime. `--format csv` outputs comma-separated `ton://<pubkey>` URIs ready for `--providers`. |
| `pin` | `--bag`, `--providers` (supports `auto`), `--auto-providers`, `--registry`, `--min-uptime` (`95`), `--owner-address`, `--global-config`, `--replicas` (`3`), `--max-price-nanoton` (`0`), `--lease-days` (`30`), `--domain`, `--state` (`.ton-pages/state.json`), `--timeout` (`10s`), `--dry-run`, `--json` | Probes native TON Storage providers over ADNL/DHT/RLDP2 to generate Storage V1 contract funding payloads, or uploads to HTTP pinning gateways with spillover retries. Saves leases to `state.json`. |
| `dns-update` | `--domain`, `--bag`, `--site-adnl`, `--dns-address`, `--registry-address`, `--wallet-version` (`v5r1`), `--amount-nanoton` (`50000000`), `--query-id` (`0`), `--global-config`, `--liteserver`, `--timeout` (`15s`), `--tonconnect-link`, `--json` | Builds standard TEP-81 `change_dns_record` (`0x4eb1f0f9`) BoCs using `tonutils-go/tvm/cell` for `sha256("storage")`, `sha256("site")` (storage BagID `0x7473` and optional ADNL `0xad01`), optional `PagesRegistry` BoC, and `ton://transfer/<EQ...>` links. Normalizes raw `0:...` or `UQ...` addresses to friendly bounceable `EQ...` and auto-resolves the `.ton` DNS NFT contract address when `--global-config` or `--liteserver` is set. |
| `deploy` | `--dir`, `--domain`, `--state-dir` (`.ton-pages`), `--out`, `--chunk-size`, `--spa`, `--include-dotfiles`, `--providers` (supports `auto`), `--auto-providers`, `--registry`, `--min-uptime` (`95`), `--owner-address`, `--replicas` (`2`), `--max-price-nanoton`, `--lease-days`, `--site-adnl`, `--dns-address`, `--registry-address`, `--dns-webhook`, `--wallet-version`, `--tonconnect-link`, `--verify-url`, `--global-config`, `--liteserver`, `--check-adnl`, `--commit`, `--timeout`, `--dry-run`, `--json` | Runs `pack`, `pin` (with optional auto-discovery), atomic Wallet W5 / TonConnect bundle generation (`atomic_bundle` in native provider mode), release history recording (`releases.json`), DNS payload generation (auto-resolving the `EQ...` DNS NFT address when `--global-config` is set), and post-deploy verification. |
| `rollback` | `--domain`, `--to`, `--list`, `--state-dir` (`.ton-pages`), `--min-replicas` (`1`), `--site-adnl`, `--dns-address`, `--registry-address`, `--wallet-version`, `--tonconnect-link`, `--global-config`, `--skip-pin-check`, `--timeout`, `--dry-run`, `--json` | Lists prior releases or switches active release back to a previous `release-id` or `bagId`, re-checks live provider pin health, and builds a rollback DNS and `PagesRegistry` payload. |
| `history` | `--domain`, `--state-dir` (`.ton-pages`), `--limit` (`20`), `--json` | Displays recorded release history (release ID, timestamp, commit SHA, `bagId`, pin count, status). |
| `verify` | `--domain`, `--expected-bag`, `--expected-adnl`, `--expected-body-sha256`, `--global-config`, `--liteserver`, `--check-adnl`, `--gateway` / `--verify-url`, `--path` (`/`), `--timeout` (`10s`), `--json` | Verifies live `.ton` DNS records on-chain via TON liteserver (plus optional ADNL/RLDP2 DHT probe) and/or fetches over an HTTP gateway with per-stage latency breakdown. |
| `status` | `[domain.ton]`, `--domain`, `--contract`, `--state` (`.ton-pages/state.json`), `--min-replicas` (`2`), `--renew-before` (`72h`), `--global-config`, `--timeout` (`10s`), `--json` | Inspects live on-chain `.ton` DNS records + Storage Contract V1 (`GetProvidersV1`, `GetStorageInfoV1`, balance, estimated days left) and/or probes active provider pins, flagging degraded replication or expiring leases. |

## Tolk Contract

`contracts/pages_registry.tolk` implements an **optional** `PagesRegistry` smart contract (Tolk 1.5). Standard `.ton` browsers and proxies (`Tonutils-Proxy`, `Tonnet-Browser`) read TEP-81 `.ton` DNS records directly and do not require `PagesRegistry`. Teams that want an on-chain audit log of releases can deploy `PagesRegistry`, which maps each `domainHash = sha256(domain)` to `(activeBagId, previousBagId, releaseCount, updatedAt)` and a bounded 8-entry ring buffer (`index % 8`, `MAX_HISTORY_ENTRIES = 8`) so contract storage rent per domain stays constant over time.

Compile and run the real TVM tests locally via `@ton/tolk-js` and `@ton/sandbox`:

```bash
cd contracts
npm ci
npm test
```

| Message / Get-Method | Opcode / Signature | Access | Description |
| :--- | :--- | :--- | :--- |
| `DeployRelease` | `0x50475201` (`queryId`, `domainHash`, `bagId`) | Owner only | Rotates `activeBagId`, stores old value in `previousBagId`, writes slot `releaseCount % 8` |
| `RollbackRelease` | `0x50475202` (`queryId`, `domainHash`, `targetBagId`) | Owner only | Reverts to `targetBagId` (or `previousBagId` when `targetBagId == 0`) |
| `TransferOwnership` | `0x50475203` (`queryId`, `newOwner`) | Owner only | Rotates contract owner address |
| `getCurrentRelease` | `(domainHash: uint256) -> (activeBagId, previousBagId, releaseCount, updatedAt)` | Public get | Returns current active/previous bag IDs, release counter, and timestamp |
| `getReleaseByIndex` | `(domainHash: uint256, index: uint32) -> (found, bagId, updatedAt)` | Public get | Returns historical release if still present in the 8-slot ring buffer |
| `getMaxHistoryEntries` | `() -> uint32` | Public get | Returns ring buffer size (`8`) |
| `getOwner` | `() -> address` | Public get | Returns current owner address |

## Repository Layout

```text
.
├── action.yml                          # Composite GitHub Action (prebuilt binary download + Go fallback)
├── cmd/ton-pages/main.go               # CLI entry point
├── contracts/
│   ├── pages_registry.tolk             # Optional Tolk 1.5 PagesRegistry contract (8-slot ring buffer)
│   ├── package.json                    # @ton/tolk-js + @ton/sandbox test harness
│   └── test/pages_registry.test.mjs    # TVM sandbox tests (deploy, 8-slot eviction, rollback, auth)
├── internal/
│   ├── audit/                          # Pre-publish static audit (external CDNs, broken links, dotfiles)
│   ├── bag/                            # Streaming TON Storage bags via tonutils-storage, cell Merkle proofs, verify
│   ├── cli/                            # Subcommands, flags, atomic W5 bundle wiring, pipeline tests
│   ├── dns/                            # TEP-81 BoCs, atomic W5 TonConnect bundles, liteserver DNS, history
│   ├── pinner/                         # Native ADNL/RLDP2 storage providers + Storage V1 contracts, HTTP adapter
│   ├── preview/                        # Local packed-bag HTTP preview server (_redirects, SPA, X-Ton-Bag-Id)
│   ├── publish/                        # One-command interactive publish wizard (TonConnect, live sync, light/dark UI)
│   ├── scaffold/                       # Zero-dependency Tonnet-ready starter templates (minimal, landing, spa)
│   ├── seeder/                         # Ephemeral ADNL/DHT bag seeder with --until-synced provider polling
│   └── verify/                         # Native liteserver DNS + ADNL/RLDP2 DHT prober, HTTP gateway verifier
├── site/                               # Bundled Mondrian-framed bento landing page for ton-pages
├── tonconnect-manifest.json            # Public TonConnect v2 manifest for ton-pages publish
└── .github/workflows/
    ├── ci.yml                          # ubuntu-24.04 CI (Go vet/test -race/build + contracts TVM tests)
    ├── live-smoke.yml                  # Manual/weekly mainnet smoke test (BagID parity + foundation.ton DNS)
    ├── release.yml                     # v* tag release workflow (cross-platform binaries + SHA-256 checksums)
    └── site-pack.yml                   # Deterministic BagID & Merkle verification for site/
```
