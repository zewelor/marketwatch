# Marketwatch

Marketwatch checks CoinLore cryptocurrency prices in USD and sends Pushover
alerts. Each run checks once and exits. PostgreSQL remembers active alerts,
pending deliveries, the last check hour, and any current series of identical quotes.

## Run

1. Copy [config/example.yaml](config/example.yaml) to `config.yaml` and set your
   thresholds.
2. Set the database variables below for a container-accessible PostgreSQL 18+ instance.
3. Preview a check with Docker (Linux amd64/arm64):

```sh
docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
  --env DB_HOST --env DB_NAME --env DB_USER --env DB_PASSWORD \
  --env DB_PORT --env DB_SSLMODE \
  --mount "type=bind,src=$PWD/config.yaml,dst=/config/config.yaml,readonly" \
  ghcr.io/zewelor/marketwatch:latest check --dry-run
```

To send alerts, remove `--dry-run` and add `--env PUSHOVER_APP_TOKEN` and
`--env PUSHOVER_USER_KEY`. Pass secrets through the environment.

### Environment variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `DB_HOST`, `DB_NAME` | Required | PostgreSQL host and database |
| `DB_USER`, `DB_PASSWORD` | Required | PostgreSQL credentials |
| `DB_PORT` | `5432` | PostgreSQL port |
| `DB_SSLMODE` | `require` | TLS mode (`disable` for local use without TLS) |
| `PUSHOVER_APP_TOKEN`, `PUSHOVER_USER_KEY` | Required for sends | Pushover credentials |
| `PUSHOVER_TTL_SECONDS` | `86400` (24 h) | Alert lifetime in seconds (positive integer) |
| `HEALTHCHECKS_PING_URL` | Off | Healthchecks URL for scheduled runs |
| `MARKETWATCH_CONFIG` | `/config/config.yaml` | Rules file (`--config`) |
| `MARKETWATCH_DRY_RUN` | `false` | Preview only (`--dry-run`) |

Dry runs validate TTL and read state, including `quote_observation` if present.
They skip migrations, writes, alerts and Healthchecks pings.

### Running checks

The PostgreSQL role needs read/write access to `public.marketwatch_state`,
permission to create it on first use and permission to add `quote_observation`
when upgrading from versions without freeze detection.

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

To run from source with Go installed, use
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

Once Pushover accepts a notification, Marketwatch allows up to five seconds
to save that result in PostgreSQL, even if it receives SIGTERM. If the save
fails or the process is killed before the commit, the next check may send
the notification again.

## Verify locally

Install Go at or above the minimum in [go.mod](go.mod), Docker Compose,
`flock`, and `mise`. [mise.toml](mise.toml) selects the latest releases of `just` and `droast`. [.tool-versions](.tool-versions)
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
Pushover tests cover normal priority, default TTL, retry overrides and invalid TTLs.
An end-to-end test cancels a check immediately after Pushover accepts a
notification and verifies that the next check sends only the remaining alerts.
Freeze scenarios use a controlled clock and local HTTP servers to verify the
hourly threshold, clock rollback even after a failed fetch, gaps, retry and
expiry, recovery, counter overflow, Healthchecks `/fail`, schema migration,
and dry-run behavior with restricted column access.
A test source with different coin identifiers verifies that active rules and
pending deliveries survive a source change.
