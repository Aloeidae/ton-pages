# ton-pages

[![CI](https://github.com/Aloeidae/ton-pages/actions/workflows/ci.yml/badge.svg)](https://github.com/Aloeidae/ton-pages/actions/workflows/ci.yml)

Static site deployment CLI, composite GitHub Action, and optional Tolk release registry for `.ton` Sites. Packs static web builds into standard TON Storage bags (`tonutils-storage` / `Tonutils-Proxy` / `Tonnet-Browser` compatible), queries real TON Storage providers over ADNL/DHT/RLDP2 to build on-chain Storage V1 contract funding payloads (or pins through HTTP gateways), generates TEP-81 `.ton` DNS update BoCs with release history and rollback, and verifies live `.ton` domains via TON liteservers, ADNL/RLDP2, or HTTP gateways.

Built on `github.com/xssnick/tonutils-go`, `github.com/xssnick/tonutils-storage`, and `github.com/xssnick/tonutils-storage-provider`.

[Use Cases](#use-cases) | [Quick Start](#quick-start) | [Provider Modes](#provider-modes) | [GitHub Action](#github-action) | [CLI Reference](#cli-reference) | [Tolk Contract](#tolk-contract) | [Repository Layout](#repository-layout)

## Use Cases

- **CI/CD publishing for `.ton` web apps**: Build a React, Vue, Vite, or static HTML site in GitHub Actions and pack deterministic TON Storage bags (`TorrentInfo` BoC, TL `TorrentHeader`, 128 KiB TON cell Merkle tree, and 256-bit `BagID`).
- **On-chain TON Storage contracts and multi-provider resilience**: Probe real TON Storage providers over ADNL/RLDP2, filter by price and capacity, and generate ready-to-sign Storage V1 contract deployment/funding BoCs (`0x3dc680ae`) plus `ton://transfer/...` and TonConnect payloads.
- **Keyless CI DNS updates**: Build TEP-81 `change_dns_record` (`0x4eb1f0f9`) BoC payloads for `sha256("storage")` and `sha256("site")` without placing wallet private keys in CI logs, and inspect live on-chain records via TON liteservers.
- **Instant rollback and live verification**: Track release history (`bagId`, git commit, timestamp, pinned providers), check provider storage proofs and lease health, roll back to a prior verified release, and verify live `.ton` domains natively over liteserver DNS + ADNL/RLDP2 or via HTTP gateways.

## Quick Start

```bash
go build -o ton-pages ./cmd/ton-pages

# 1. Pack a static build into a real deterministic TON Storage bag
./ton-pages pack --dir ./dist --out .ton-pages/bag --spa

# 2. Verify every piece against the TON Storage cell Merkle root and bagId
./ton-pages pack --verify --out .ton-pages/bag

# 3a. Pin via real TON Storage providers (ADNL/DHT/RLDP2 -> Storage V1 contract tx)
./ton-pages pin \
  --bag .ton-pages/bag \
  --providers provider:<64-hex-key-1>,provider:<64-hex-key-2> \
  --owner-address EQ... \
  --replicas 2 \
  --lease-days 30

# 3b. Or pin via an HTTP pinning gateway adapter
./ton-pages pin \
  --bag .ton-pages/bag \
  --providers https://p1.example.ton,https://p2.example.ton \
  --replicas 2 \
  --max-price-nanoton 50000000

# 4. Build TEP-81 .ton DNS update BoCs (optionally reading live on-chain state)
./ton-pages dns-update \
  --domain myapp.ton \
  --bag .ton-pages/bag \
  --global-config https://ton-blockchain.github.io/global.config.json \
  --wallet-version v5r1 \
  --tonconnect-link

# 5. Full deploy pipeline (pack -> pin -> history -> DNS update -> verify)
./ton-pages deploy \
  --dir ./dist \
  --domain myapp.ton \
  --providers provider:<64-hex-key-1>,provider:<64-hex-key-2> \
  --owner-address EQ... \
  --replicas 2 \
  --spa \
  --global-config https://ton-blockchain.github.io/global.config.json

# 6. Verify natively via liteserver DNS (+ optional ADNL/RLDP2 probe) or HTTP gateway
./ton-pages verify \
  --domain myapp.ton \
  --global-config https://ton-blockchain.github.io/global.config.json \
  --check-adnl \
  --expected-bag <bagId>

./ton-pages verify --domain myapp.ton --gateway https://gateway.example.ton --expected-bag <bagId>

# 7. Inspect history, roll back, or check lease health in CI
./ton-pages history --domain myapp.ton
./ton-pages rollback --domain myapp.ton
./ton-pages status --state .ton-pages/state.json --min-replicas 2 --renew-before 72h
```

## Provider Modes

`pin`, `deploy`, `status`, and `rollback` detect the provider mode from `--providers`:

| Mode | Format | Behavior |
| :--- | :--- | :--- |
| Native TON Storage Provider (`ton-storage-provider`) | 64-hex Ed25519 provider key or `provider:<64-hex>` | Queries providers over ADNL/DHT/RLDP2 (`GetStorageRates`), computes optimal proof spans via `tonutils-storage/provider`, and emits an on-chain TON Storage Contract V1 (`StateInit` + `0x3dc680ae` body BoC + `ton://transfer/...` + TonConnect message). `status` checks provider proofs over RLDP2. |
| HTTP Pinning Gateway (`http-gateway`) | `http://...` or `https://...` | Probes `/api/v1/info`, uploads the bag stream to `/api/v1/bags` concurrently with spillover retries, verifies returned `bag_id` and `proof_hash`, and checks `/api/v1/bags/<bagId>` during `status`. Useful for custom HTTP pinners and offline mock tests. |

## GitHub Action

Drop `Aloeidae/ton-pages@v0.2.0` into a workflow after building your frontend:

```yaml
name: Deploy to TON Sites

on:
  push:
    branches: [main]

jobs:
  deploy:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v4
      - run: npm ci && npm run build

      - name: Deploy static site
        id: ton
        uses: Aloeidae/ton-pages@v0.2.0
        with:
          dir: ./dist
          domain: myapp.ton
          providers: ${{ secrets.TON_STORAGE_PROVIDERS }}
          owner-address: ${{ secrets.TON_OWNER_ADDRESS }}
          replicas: "2"
          spa: "true"
          global-config: https://ton-blockchain.github.io/global.config.json

      - name: Print deployment outputs
        run: |
          echo "Bag ID: ${{ steps.ton.outputs.bag-id }}"
          echo "Release ID: ${{ steps.ton.outputs.release-id }}"
          echo "Providers: ${{ steps.ton.outputs.pinned-providers }}"
          echo "Storage Contract Link: ${{ steps.ton.outputs.storage-contract-link }}"
          echo "DNS Link: ${{ steps.ton.outputs.dns-link }}"
```

### Action Inputs and Outputs

| Direction | Name | Default | Description |
| :--- | :--- | :--- | :--- |
| Input | `dir` | required | Static site build directory to pack and deploy |
| Input | `domain` | required | Target `.ton` domain name |
| Input | `providers` | `""` | Comma-separated TON Storage provider keys or HTTP gateway URLs |
| Input | `owner-address` | `""` | TON wallet address owning the Storage V1 contract (native provider mode) |
| Input | `replicas` | `"2"` | Minimum independent storage replicas |
| Input | `spa` | `"false"` | Enable SPA fallback to `index.html` |
| Input | `verify-url` | `""` | Optional HTTP gateway URL for post-deploy check |
| Input | `global-config` | `""` | Optional TON `global.config.json` URL or file path |
| Input | `liteserver` | `""` | Optional single liteserver `host:port:base64_pubkey` |
| Input | `check-adnl` | `"false"` | Check ADNL/RLDP2 reachability over TON DHT |
| Input | `dry-run` | `"false"` | Pack and select providers without uploading or writing history |
| Input | `go-version` | `"1.26"` | Go version used to build `ton-pages` |
| Output | `bag-id` | - | Deterministic 256-bit TON Storage `bagId` |
| Output | `release-id` | - | Recorded release ID (empty on dry-run) |
| Output | `pinned-providers` | - | Comma-separated pinned providers |
| Output | `dns-link` | - | `ton://transfer/...` link for DNS `storage` record |
| Output | `storage-contract-link` | - | `ton://transfer/...` link for funding the Storage V1 contract |

## CLI Reference

| Command | Key Flags | Behavior |
| :--- | :--- | :--- |
| `pack` | `--dir`, `--out` (`.ton-pages/bag`), `--chunk-size` (`131072`), `--spa`, `--include-dotfiles`, `--description`, `--verify`, `--json` | Packs files in sorted POSIX order into a standard TON Storage bag (`files/`, `torrent.info.boc`, `torrent.header.tl`, `manifest.json`) with real TON cell Merkle tree and deterministic `BagID`. `--verify` checks every piece against the Merkle root with TON Merkle proofs. |
| `pin` | `--bag`, `--providers`, `--owner-address`, `--global-config`, `--replicas` (`3`), `--max-price-nanoton` (`0`), `--lease-days` (`30`), `--domain`, `--state` (`.ton-pages/state.json`), `--timeout` (`10s`), `--dry-run`, `--json` | Probes native TON Storage providers over ADNL/DHT/RLDP2 to generate Storage V1 contract funding payloads, or uploads to HTTP pinning gateways with spillover retries. Saves leases to `state.json`. |
| `dns-update` | `--domain`, `--bag`, `--site-adnl`, `--dns-address`, `--registry-address`, `--wallet-version` (`v5r1`), `--amount-nanoton` (`50000000`), `--query-id` (`0`), `--global-config`, `--liteserver`, `--timeout` (`15s`), `--tonconnect-link`, `--json` | Builds standard TEP-81 `change_dns_record` (`0x4eb1f0f9`) BoCs using `tonutils-go/tvm/cell` for `sha256("storage")`, `sha256("site")` (storage BagID `0x7473` and optional ADNL `0xad01`), optional `PagesRegistry` BoC, and `ton://transfer/...` links. Optionally resolves current on-chain records via liteserver. |
| `deploy` | `--dir`, `--domain`, `--state-dir` (`.ton-pages`), `--out`, `--chunk-size`, `--spa`, `--include-dotfiles`, `--providers`, `--owner-address`, `--replicas` (`2`), `--max-price-nanoton`, `--lease-days`, `--site-adnl`, `--dns-address`, `--registry-address`, `--dns-webhook`, `--wallet-version`, `--tonconnect-link`, `--verify-url`, `--global-config`, `--liteserver`, `--check-adnl`, `--commit`, `--timeout`, `--dry-run`, `--json` | Runs `pack`, `pin`, release history recording (`releases.json`), DNS payload generation (plus optional webhook delivery), and post-deploy verification. |
| `rollback` | `--domain`, `--to`, `--list`, `--state-dir` (`.ton-pages`), `--min-replicas` (`1`), `--site-adnl`, `--dns-address`, `--registry-address`, `--wallet-version`, `--tonconnect-link`, `--global-config`, `--skip-pin-check`, `--timeout`, `--dry-run`, `--json` | Lists prior releases or switches active release back to a previous `release-id` or `bagId`, re-checks live provider pin health, and builds a rollback DNS and `PagesRegistry` payload. |
| `history` | `--domain`, `--state-dir` (`.ton-pages`), `--limit` (`20`), `--json` | Displays recorded release history (release ID, timestamp, commit SHA, `bagId`, pin count, status). |
| `verify` | `--domain`, `--expected-bag`, `--expected-adnl`, `--expected-body-sha256`, `--global-config`, `--liteserver`, `--check-adnl`, `--gateway` / `--verify-url`, `--path` (`/`), `--timeout` (`10s`), `--json` | Verifies live `.ton` DNS records on-chain via TON liteserver (plus optional ADNL/RLDP2 DHT probe) and/or fetches over an HTTP gateway with per-stage latency breakdown. |
| `status` | `--state` (`.ton-pages/state.json`), `--min-replicas` (`2`), `--renew-before` (`72h`), `--global-config`, `--timeout` (`10s`), `--json` | Probes active provider pins (verifying TON Storage Merkle proofs in native mode), flags degraded replication or expiring leases, and exits non-zero when below threshold. |

## Tolk Contract

`contracts/pages_registry.tolk` implements an **optional** `PagesRegistry` smart contract (Tolk 1.5). Standard `.ton` browsers and proxies (`Tonutils-Proxy`, `Tonnet-Browser`) read TEP-81 `.ton` DNS records directly and do not require `PagesRegistry`. Teams that want an on-chain audit log of releases can deploy `PagesRegistry`, which maps each `domainHash = sha256(domain)` to `(activeBagId, previousBagId, releaseCount, updatedAt)` and a bounded 8-entry ring buffer (`index % 8`, `MAX_HISTORY_ENTRIES = 8`) so contract storage rent per domain stays constant over time.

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
├── action.yml                    # Composite GitHub Action (Aloeidae/ton-pages)
├── cmd/ton-pages/main.go         # CLI entry point
├── contracts/pages_registry.tolk # Optional Tolk PagesRegistry contract (8-slot ring buffer)
├── internal/
│   ├── bag/                      # Real TON Storage bags via tonutils-storage, cell Merkle proofs, verify
│   ├── cli/                      # Subcommands, flags, table/JSON formatting, pipeline tests
│   ├── dns/                      # TEP-81 BoCs via tonutils-go/tvm/cell, liteserver DNS resolution, history
│   ├── pinner/                   # Native ADNL/RLDP2 storage providers + Storage V1 contracts, HTTP adapter
│   └── verify/                   # Native liteserver DNS + ADNL/RLDP2 DHT prober, HTTP gateway verifier
└── .github/workflows/ci.yml      # ubuntu-24.04 CI (go vet, go test -race, go build)
```
