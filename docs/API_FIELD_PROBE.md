# Gexbot `classic_zero` field probe

MGT-027. Captured live from `GET https://api.gexbot.com/v2/{ticker}/classic/zero`
with the app's own API key and the real `internal/api` client.

- **Captured:** 2026-12-04T01:14:42Z (2026-12-03 19:14:42 CST)
- **Tickers:** `ES_SPX`, `NQ_NDX` (both futures; `ES_SPX` tracks ES, `NQ_NDX` tracks NQ)
- **Reproduce:** `go run ./cmd/quote-probe -keys -tickers ES_SPX,NQ_NDX`

## Answer: is there a contract, expiry or basis field?

**No. UNVERIFIED becomes VERIFIED-negative.** Neither response contains a
contract, expiry, settlement, roll, basis or series/root field. The only
identifiers are `ticker` (the string the request was made with, e.g. `ES_SPX`)
and `timestamp` (a Unix seconds number). There is nothing that names which
quarterly contract the levels were computed for, and no field that carries a
basis to the cash index. Any basis therefore has to be derived by the app
(`ES_SPX.spot - SPX.spot`). MGT-028 plans exactly that and is not yet
implemented; the payload gives it nothing to read.

## Exact key list

Both tickers returned the same **15 vendor keys**. The dump prints 16 because
the app's client adds `_response_time` to every decoded response; it is marked
`(client-added)` below and is not part of the vendor payload.

| # | Key | JSON type | Notes |
|---|---|---|---|
| 1 | `delta_risk_reversal` | number | |
| 2 | `major_neg_oi` | number | |
| 3 | `major_neg_vol` | number | |
| 4 | `major_pos_oi` | number | |
| 5 | `major_pos_vol` | number | |
| 6 | `max_priors` | array | 6 rows, each `[price, value]` (2 numbers) |
| 7 | `min_dte` | number | |
| 8 | `sec_min_dte` | number | |
| 9 | `spot` | number | |
| 10 | `strikes` | array | `ES_SPX` 104 rows, `NQ_NDX` 133 rows; each row `[strike, gex1, gex2, [5 numbers]]` |
| 11 | `sum_gex_oi` | number | |
| 12 | `sum_gex_vol` | number | |
| 13 | `ticker` | string | echoes the request's ticker |
| 14 | `timestamp` | number | Unix seconds (the vendor's sample time) |
| 15 | `zero_gamma` | number | |
| — | `_response_time` | number | **client-added**, seconds the HTTP call took |

`strikes` and `max_priors` are positional arrays of numbers, not objects, so
they contribute no nested keys. A nested-key search for
`contract,expir,basis,settle,roll,month,symbol,series` matched nothing in either
response.

## What this means for the futures work

- MGT-027's probe is answered: the vendor does not expose a contract field, so
  MGT-028's fallback is the route taken. `mgt-audit` now derives the basis from
  `futures.spot - cash.spot` and flags a day `possible_roll` when the daily mean
  moves more than 5 points from the previous day that had a basis.
- No basis number comes from the payload (there is none to read), so the audit
  derives it. Measured with `mgt-audit` on the archived sessions where both legs
  exist:

  | Session | Pair | Mean basis | Min / max | Shared rows |
  |---|---|---|---|---|
  | 2026-12-01 | ES_SPX / SPX | **10.3029** | 8.40 / 11.69 | 14,155 |
  | 2026-12-02 | ES_SPX / SPX | **10.8749** | 8.99 / 12.99 | 23,374 |
  | 2026-12-01 | NQ_NDX / NDX | 40.9802 | 32.10 / 53.14 | 14,103 |
  | 2026-12-02 | NQ_NDX / NDX | 41.4787 | 28.04 / 49.44 | 23,360 |

  The day-over-day move was +0.57 (ES) and +0.50 (NQ), both under the 5-point
  `possible_roll` threshold, so neither 12-01 nor 12-02 is flagged.
