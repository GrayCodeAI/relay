# Benchmarks

`go run ./internal/bench` measures what Relay adds to a request and what a
client sees when a provider fails. The providers are simulated in the same
process, so it needs no key, sends nothing out, and says nothing about real
models. `-json` prints the same figures for a script.

Three paths ask the same simulated provider, which sends its first token after
50 ms and then 20 chunks 5 ms apart:

- **direct**: a plain HTTP client, without Relay
- **embedded**: `Engine.Stream`
- **gateway**: a plain HTTP client through `relay/httpapi`

Compare paths within one run only: client, gateway and provider share the
machine, and whatever else it does moves all three. The figures are medians of
the rounds, which alternate between the paths.

## Results of 2026-12-23

Linux, i7-13620H (16 threads), Go 1.27.5, 3 rounds, on a shared machine with a
load average of 11 to 18. "Before" is commit 369422d, run minutes earlier.

| 250 requests at once | direct | embedded, before | embedded | gateway, before | gateway |
|---|---|---|---|---|---|
| Requests per second | 1562 | 1092 | 1428 | 886 | 1412 |
| First token, median (ms) | 50.8 | 65.7 | 51.6 | 100.1 | 54.3 |
| First token, 99th percentile (ms) | 52.5 | 169.9 | 91.7 | 268.5 | 88.3 |

No request failed on any path. One at a time, Relay adds about 1 ms to the
first token.

| The chosen provider | Before | Now |
|---|---|---|
| answers 429, 500 or 503, or drops the connection | another one answers after 1.8 to 4.4 s and 4 to 8 failed calls | after 0.15 to 0.41 s and 1 or 2 failed calls |
| answers 402 (out of credit) | another one answers at once | the same |
| answers 401 (key refused) | error, no other provider is tried | the same |
| breaks off mid-answer | error after the partial answer, nothing is sent twice | the same |

The model list used here has 11 models. Before, Relay parsed it for every
request, so a longer list cost more.
