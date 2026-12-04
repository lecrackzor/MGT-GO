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
  MGT-028's fallback (derive the basis from `ES_SPX.spot - SPX.spot`, flag a
  roll when the daily mean basis steps more than 5 points) is the only route
  left, and it is still to be written.
- No basis number is recorded here, because none is in the payload and a
  guessed one would be wrong. If a basis is wanted in this doc, compute it from
  a day where both `ES_SPX` and `SPX` were collected, and say which day.
