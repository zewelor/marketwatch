# Marketwatch

Marketwatch checks cryptocurrency prices in USD (CoinLore by default) and sends Pushover
alerts. Each run checks once and exits. PostgreSQL remembers active alerts and
pending deliveries between runs.

## Run

1. Copy [config/example.yaml](config/example.yaml) to `config.yaml` and set your
   thresholds.
2. Set `DB_HOST`, `DB_NAME`, `DB_USER` and `DB_PASSWORD` for a direct read/write
   connection to PostgreSQL 18+. The role needs to create the state table in
   `public` on the first real run and read and write its row afterwards.
3. Preview a check with Docker (Linux amd64/arm64):

```sh
docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
  --env DB_HOST --env DB_NAME --env DB_USER --env DB_PASSWORD \
  --env DB_PORT --env DB_SSLMODE \
  --mount "type=bind,src=$PWD/config.yaml,dst=/config/config.yaml,readonly" \
  ghcr.io/zewelor/marketwatch:latest check --dry-run
```

`DB_HOST` must be reachable from inside the container. The default port is
`5432` and the default TLS mode is `require`. Use `DB_SSLMODE=disable` for a
local database without TLS.

To send alerts, pass `--env PUSHOVER_APP_TOKEN --env PUSHOVER_USER_KEY` to Docker
and remove `--dry-run`. Dry-run reads state without writing it or sending alerts.
Pass secrets through your environment. Optionally pass
`--env HEALTHCHECKS_PING_URL` to monitor scheduled runs.

Schedule `marketwatch check` without overlapping runs. Collect its JSON logs
and treat a nonzero exit as a failed check. Back up `public.marketwatch_state`
to preserve alert state across recovery.

With Go 1.27.4, run from source with
`go run ./cmd/marketwatch check --config config.yaml --dry-run`.

## Market data source

Leave `MARKETWATCH_PROVIDER` unset (or set to `coinlore`) to keep the default.
Set `MARKETWATCH_PROVIDER=coingecko` and pass a CoinGecko Demo key in
`COINGECKO_DEMO_API_KEY` to opt in. In Docker, pass both environment variables
with `--env`, without putting the secret value on the command line. The key is
sent in the `x-cg-demo-api-key` header, never in the query string. A check uses
one [CoinGecko Demo request](https://docs.coingecko.com/demo/reference/coins-markets)
for the mapped BTC, ETH, and DOGE configured in its rules; there is no fallback.
Other coins remain available on CoinLore and error explicitly on CoinGecko.

CoinGecko supplies USD prices, 24h and 7d changes, and per-coin `last_updated`;
fetch time is not a substitute. Missing or invalid timestamps, timestamps more
than a minute in the future, and quotes older than ten minutes skip the affected
rules and fail the check. The ten-minute cutoff allows several provider refresh
intervals without treating an hour-old quote as current. Healthy coins still
evaluate, and pending deliveries keep their existing retry/expiry behavior.
Rule IDs and existing notification state survive a switch; prices and percentage
values can differ between providers, especially near a threshold.

## Rules

```yaml
rules:
  - {coin: btc, threshold: 3, window: 24h}
  - {coin: btc, above: 86000}
  - {coin: btc, below: 80000}
```

`threshold` alerts on a rise or fall of at least that percentage over `24h` or
`7d`. `above` and `below` are inclusive USD limits. Use a quoted CoinLore ID
when a symbol is ambiguous.

Alerts group thousands with commas in prices and price thresholds, as in
`BTC 86,500.25 USD (threshold ≥ 86,000)`.

After firing, a rule stays quiet until it rearms. Percentage rules rearm when
the absolute change falls below the threshold minus 0.5 percentage points,
or at zero for thresholds of 0.5% or less. Price rules rearm once the price
moves more than 0.5% of the threshold back past the triggering level. Failed
sends are retried on later checks and expire after three hours.

## Verify locally

Requires Docker Compose, `flock`, and `mise`. [mise.toml](mise.toml) pins Go
and selects the latest releases of `just` and `droast`. [.tool-versions](.tool-versions)
pins golangci-lint.

```sh
mise install
mise exec -- just verify
```

`mise exec -- just lint` checks Go formatting, runs `go vet` and checks error handling.
When installing golangci-lint manually, put the exact release from
`.tool-versions` on `PATH` before running `just` directly.
`just test` runs the Go suite with the race detector and a disposable PostgreSQL
fixture. Invocations by the same user on the same host wait for the fixture lock,
including across checkouts. Test logs and state snapshots are in `artifacts/e2e/`.
