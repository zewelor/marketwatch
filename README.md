# Marketwatch

Marketwatch checks CoinLore cryptocurrency prices in USD and sends Pushover
alerts. Each run checks once and exits. PostgreSQL remembers active alerts,
pending deliveries, the last check hour, and any current series of identical quotes.

## Run

1. Copy [config/example.yaml](config/example.yaml) to `config.yaml` and set your
   thresholds.
2. Set `DB_HOST`, `DB_NAME`, `DB_USER` and `DB_PASSWORD` for a direct read/write
   connection to PostgreSQL 18+. The role needs to create the state table in
   `public` on the first real run and read and write its row afterwards. On
   upgrade from a version without freeze detection, the first real run also
   needs permission to add the nullable `quote_observation` column. The alert
   state stays in its existing format so an older version can still use it.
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
and remove `--dry-run`. Dry-run reads state and previews the check without
migrating the table, writing state, sending alerts, or pinging Healthchecks.
If `quote_observation` exists, dry-run requires permission to read it.
Pass secrets through your environment. Optionally pass
`--env HEALTHCHECKS_PING_URL` to monitor scheduled runs.

Pushover alerts use normal priority (`0`) and expire after 86400 seconds
(24 hours) by default. To change the form field `ttl`, pass
`--env PUSHOVER_TTL_SECONDS=3600` for one hour, for example. Set it to a
positive decimal integer in seconds. Empty, malformed, zero, or negative
values fail the check before delivery, including validation during dry-run.
The setting applies to each send, including retries, and leaves Marketwatch's
pending alert lifetime unchanged.

Schedule `marketwatch check` without overlapping runs. Collect its JSON logs
and treat a nonzero exit as a failed check. Back up `public.marketwatch_state`
to preserve alert state across recovery.

Five identical complete observations in consecutive UTC hours indicate a
possible CoinLore freeze. Each observation compares the USD prices of all
monitored coins and the percentage changes used by their rules. Repeating a
check within the same hour does not advance the count. A change in the values
or monitored set, a missing hour, or incomplete data breaks the series.
Incomplete data still lets rules with valid inputs run and reports the failed
rules. After an incomplete or failed fetch, Marketwatch stores only the UTC
hour of the check in `quote_observation`.

If the current UTC hour precedes the last stored check hour, the check
fails without evaluating rules, sending alerts, or changing stored state.
Pending deliveries wait until the clock catches up.
If the consecutive count overflows, the check fails and leaves stored state unchanged.

Starting with the fifth identical observation, Marketwatch logs
`market_quotes_suspected_frozen`, exits with an error, and sends `/fail` if
Healthchecks is configured. It skips new alert decisions while continuing to
retry or expire pending deliveries. Changed quotes allow normal rule
evaluation to resume.

With Go 1.27.4, run from source with
`go run ./cmd/marketwatch check --config config.yaml --dry-run`.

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
The local Pushover fixture checks the posted default TTL and an override on
retry, verifies normal priority, and checks that invalid values block delivery.
Freeze scenarios use a controlled clock and local HTTP servers to verify the
hourly threshold, clock rollback even after a failed fetch, gaps, retry and
expiry, recovery, counter overflow, Healthchecks `/fail`, schema migration,
and dry-run behavior with restricted column access.
A test source with different coin identifiers verifies that active rules and
pending deliveries survive a source change.
