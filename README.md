# ton-pages

[![CI](https://github.com/Aloeidae/ton-pages/actions/workflows/ci.yml/badge.svg)](https://github.com/Aloeidae/ton-pages/actions/workflows/ci.yml)

Static site deployment CLI, composite GitHub Action, and Tolk release registry for `.ton` Sites. Packs static web builds into deterministic TON Storage bags, pins them across independent storage providers with lease health checks, builds atomic `.ton` DNS update payloads with deployment history and one-command rollback, and verifies live reachability across DNS, ADNL, QUIC, RLDP2, and HTTP gateways.

Built with Go 1.22 standard library only (zero external Go module dependencies).

[Use Cases](#use-cases) | [Quick Start](#quick-start) | [GitHub Action](#github-action) | [CLI Reference](#cli-reference) | [Tolk Contract](#tolk-contract) | [Repository Layout](#repository-layout)

## Use Cases

- **CI/CD publishing for `.ton` web apps**: Build a React, Vue, Vite, or static HTML site in GitHub Actions and publish deterministic TON Storage bags on every push to `main`.
- **Multi-provider storage resilience**: Pin each bag across `N` independent TON Storage providers with price filtering, spillover retries, and scheduled `status` checks that fail CI before leases expire.
- **Keyless CI DNS updates**: Generate deterministic TEP-81 `change_dns_record` BoC payloads, `ton://transfer/...` links, TonConnect bundles, or webhook notifications without placing wallet private keys in CI logs.
- **Instant rollback with verification**: Track release history (`bagId`, git commit, timestamp, pinned providers) and roll back a `.ton` domain to any prior verified release after confirming provider pin health.

## Quick Start

```bash
go build -o ton-pages ./cmd/ton-pages

# 1. Pack a static build into a deterministic TON Storage bag
./ton-pages pack --dir ./dist --out .ton-pages/bag --spa

# 2. Verify bag integrity and Merkle root
./ton-pages pack --verify --out .ton-pages/bag

# 3. Pin across independent TON Storage providers
./ton-pages pin \
  --bag .ton-pages/bag \
  --providers https://p1.example.ton,https://p2.example.ton,https://p3.example.ton \
  --replicas 3 \
  --max-price-nanoton 50000000

# 4. Generate .ton DNS storage/site update payload + TonConnect link
./ton-pages dns-update \
  --domain myapp.ton \
  --bag .ton-pages/bag \
  --wallet-version v5r1 \
  --tonconnect-link

# 5. Full deploy pipeline (pack -> pin -> history -> DNS update -> live verify)
./ton-pages deploy \
  --dir ./dist \
  --domain myapp.ton \
  --providers https://p1.example.ton,https://p2.example.ton \
  --replicas 2 \
  --spa \
  --verify-url https://gateway.example.ton

# 6. Inspect history, roll back, or check lease health in CI
./ton-pages history --domain myapp.ton
./ton-pages rollback --domain myapp.ton
./ton-pages verify --domain myapp.ton --gateway https://gateway.example.ton --expected-bag <bagId>
./ton-pages status --state .ton-pages/state.json --min-replicas 2 --renew-before 72h
```

## GitHub Action

Drop `Aloeidae/ton-pages@v0.1.0` into a workflow after building your frontend:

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
        uses: Aloeidae/ton-pages@v0.1.0
        with:
          dir: ./dist
          domain: myapp.ton
          providers: ${{ secrets.TON_STORAGE_PROVIDERS }}
          replicas: "2"
          spa: "true"
          verify-url: https://gateway.example.ton

      - name: Print deployment outputs
        run: |
          echo "Bag ID: ${{ steps.ton.outputs.bag-id }}"
          echo "Release ID: ${{ steps.ton.outputs.release-id }}"
          echo "Providers: ${{ steps.ton.outputs.pinned-providers }}"
          echo "DNS Link: ${{ steps.ton.outputs.dns-link }}"
```

### Action Inputs and Outputs

| Direction | Name | Default | Description |
| :--- | :--- | :--- | :--- |
| Input | `dir` | required | Static site build directory to pack and deploy |
| Input | `domain` | required | Target `.ton` domain name |
| Input | `providers` | `""` | Comma-separated TON Storage provider URLs |
| Input | `replicas` | `"2"` | Minimum independent storage replicas |
| Input | `spa` | `"false"` | Enable SPA fallback to `index.html` |
| Input | `verify-url` | `""` | Optional gateway URL for post-deploy check |
| Input | `dry-run` | `"false"` | Pack and select providers without uploading |
| Input | `go-version` | `"1.22"` | Go version used to build `ton-pages` |
| Output | `bag-id` | - | Deterministic 256-bit TON Storage `bagId` |
| Output | `release-id` | - | Recorded release ID (empty on dry-run) |
| Output | `pinned-providers` | - | Comma-separated pinned provider URLs |
| Output | `dns-link` | - | `ton://transfer/...` link for DNS `storage` record |

## CLI Reference

| Command | Key Flags | Behavior |
| :--- | :--- | :--- |
| `pack` | `--dir`, `--out` (`.ton-pages/bag`), `--chunk-size` (`131072`), `--spa`, `--include-dotfiles`, `--description`, `--verify`, `--json` | Packs files in sorted POSIX order into `bag.bin` + `manifest.json` with SHA-256 binary Merkle tree and deterministic `bagId`. `--verify` detects bit-rot or manifest tampering. |
| `pin` | `--bag`, `--providers`, `--replicas` (`3`), `--max-price-nanoton` (`0`), `--lease-days` (`30`), `--domain`, `--state` (`.ton-pages/state.json`), `--timeout` (`10s`), `--dry-run`, `--json` | Probes `/api/v1/info`, filters unhealthy/overpriced/low-capacity providers, pins concurrently to `N` providers with spillover retries, verifies returned `bagId` and `proof_hash`, and updates `state.json`. |
| `dns-update` | `--domain`, `--bag`, `--site-adnl`, `--dns-address`, `--registry-address`, `--wallet-version` (`v5r1`), `--amount-nanoton` (`50000000`), `--query-id` (`0`), `--tonconnect-link`, `--json` | Builds TEP-81 `change_dns_record` (`0x4eb1f0f9`) BoC payloads for `sha256("storage")` and optional `sha256("site")`, a `PagesRegistry` message BoC, and `ton://transfer/...` links. |
| `deploy` | `--dir`, `--domain`, `--state-dir` (`.ton-pages`), `--out`, `--chunk-size`, `--spa`, `--providers`, `--replicas` (`2`), `--max-price-nanoton`, `--lease-days`, `--site-adnl`, `--dns-address`, `--registry-address`, `--dns-webhook`, `--wallet-version`, `--tonconnect-link`, `--verify-url`, `--commit`, `--dry-run`, `--json` | Runs `pack`, `pin`, release history recording (`releases.json`), DNS payload generation (plus optional webhook delivery), and post-deploy gateway verification. |
| `rollback` | `--domain`, `--to`, `--list`, `--state-dir` (`.ton-pages`), `--min-replicas` (`1`), `--site-adnl`, `--dns-address`, `--registry-address`, `--wallet-version`, `--tonconnect-link`, `--skip-pin-check`, `--dry-run`, `--json` | Lists prior releases or switches active release back to a previous `release-id` or `bagId`, re-checks live provider pin health, and builds a rollback DNS and `PagesRegistry` update payload. |
| `history` | `--domain`, `--state-dir` (`.ton-pages`), `--limit` (`20`), `--json` | Displays recorded release history (release ID, timestamp, commit SHA, `bagId`, pin count, status). |
| `verify` | `--domain`, `--expected-bag`, `--expected-body-sha256`, `--gateway` / `--verify-url`, `--path` (`/`), `--timeout` (`10s`), `--json` | Checks live reachability and content integrity with stage latency breakdown (`dns`, `transport`, `http`, `integrity`). |
| `status` | `--state` (`.ton-pages/state.json`), `--min-replicas` (`2`), `--renew-before` (`72h`), `--timeout` (`10s`), `--json` | Probes active provider pins, flags degraded replication or expiring leases, and exits non-zero when below threshold. |

## Tolk Contract

`contracts/pages_registry.tolk` implements the `PagesRegistry` smart contract (Tolk 1.5) mapping each `domainHash = sha256(domain)` to `(activeBagId, previousBagId, releaseCount, updatedAt)` and an indexed release history map.

| Message / Get-Method | Opcode / Signature | Access | Description |
| :--- | :--- | :--- | :--- |
| `DeployRelease` | `0x50475201` (`queryId`, `domainHash`, `bagId`) | Owner only | Rotates `activeBagId`, stores old value in `previousBagId`, appends history entry |
| `RollbackRelease` | `0x50475202` (`queryId`, `domainHash`, `targetBagId`) | Owner only | Reverts to `targetBagId` (or `previousBagId` when `targetBagId == 0`) |
| `TransferOwnership` | `0x50475203` (`queryId`, `newOwner`) | Owner only | Rotates contract owner address |
| `getCurrentRelease` | `(domainHash: uint256) -> (activeBagId, previousBagId, releaseCount, updatedAt)` | Public get | Returns current active/previous bag IDs, release counter, and timestamp |
| `getReleaseByIndex` | `(domainHash: uint256, index: uint32) -> (found, bagId, updatedAt)` | Public get | Returns historical release entry by 0-based index |
| `getOwner` | `() -> address` | Public get | Returns current owner address |

## Repository Layout

```text
.
├── action.yml                    # Composite GitHub Action (Aloeidae/ton-pages)
├── cmd/ton-pages/main.go         # CLI entry point
├── contracts/pages_registry.tolk # Tolk PagesRegistry smart contract
├── internal/
│   ├── bag/                      # Deterministic chunking, SHA-256 Merkle tree, pack & verify
│   ├── cli/                      # Subcommands, flags, table/JSON formatting, pipeline tests
│   ├── dns/                      # TEP-81 DNS keys, stdlib TON BoC builder, release history & rollback
│   ├── pinner/                   # Multi-provider HTTP client, lease state, status checks, mock server
│   └── verify/                   # Gateway reachability, transport trace, and bag/body integrity verifier
└── .github/workflows/ci.yml      # ubuntu-24.04 CI (go vet, go test -race, go build)
```
