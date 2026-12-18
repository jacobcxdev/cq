# Evaluating adaptive reset decisions

The Codex proxy samples valid local plans and successfully published shared
plans. The active planner remains authoritative. A single background worker
may skip observations when busy. Neither the check command nor a request
waits for a comparison.

## Replaying a workload

Run the following from the repository root with a local workload cache.

```sh
CQ_REPLAY_WORKLOAD_DIR="$HOME/Library/Caches/cq/workload-v1" \
  go test -race -count=1 ./internal/aggregate -run TestHistoricalWorkloadReplay -v
```

The test uses hourly Codex active time as a demand proxy. It requires
all twelve five-minute buckets in each hour, and only uses earlier
observations for forecasting. It applies three assumed quota costs to
three synthetic two-account portfolios at six-hour intervals. Both
accounts start empty. The 24-hour and 72-hour trials overlap. Totals
describe the simulated trials and cannot be interpreted as time saved
by a particular user.

Each trial freezes the initial redemption order and serves the same
offered demand through the quota simulator. Eligibility, depletion,
refill clocks, and expiry margins apply at event time. Projected dates
do not trigger early redemption. The replay does not assume compliance
with pace recommendations or reproduce continuous live replanning.

The test compares the current planner, shadow candidate, a planner with
future demand supplied, earliest expiry, both possible depletion-only
orders with hindsight, and a variant of the
[24-hour shortcut](https://github.com/achimala/waiting-for-tibo/blob/053917b60112b9199ea42472d6f5587d01d7138c/analysis/policy.py).
The shortcut can leave active work blocked intentionally. The best of
the two orders only bounds the depletion-only comparison.

## Decision limits

The shadow search considers up to eight accounts and two to eight
credits. It uses the accepted reserve constraints and compares alternative
account priorities for otherwise eligible redemptions. Six or more
recent consumption-to-forecast ratios supply three demand scenarios.
Explicit demand hints retain their rates. The ordinary forecast is
also checked independently. At one, three, and seven days every tested
path must preserve coverage and useful expiries. If equally served work
would leave fewer banked points and less combined headroom, retain the
original order. Rank surviving choices by weekly expected shortfall,
gap duration, worst gap, expired credits, discarded quota, and remaining
banked capacity. Retain the original plan on ties.

A separate rolling comparison scores global reset probabilities over
up to 84 completed daily windows. It fits from earlier confirmed events
only. Empirical, log-normal, and recency-weighted models compete on the
older two thirds. The winner must beat both zero probability and a
constant rate on both partitions, with sufficient history at the current
age. If qualified, the simulator places a possible surprise at the midpoint
of the coming day. A scheduled global reset suppresses that scenario.
Speculation never changes reported supply.

## Local evidence

The proxy keeps up to 128 reported global reset events in
`codex-shadow-globals.json` under the CQ cache. Up to 168 rotating
`codex-shadow-NNN.json` files of at most 64 KiB each contain hourly
snapshots of pseudonymised inputs, forecast errors, planned orders,
and deterministic projected objectives. Aliases change at process restart.
Compare stored orders directly because alias sorting can change tie breaks.
Observed consumption cannot measure blocked demand. Use independent
future observations before considering any change to live authority.
