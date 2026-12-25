# LLM Migration Readiness Report

- **Generated:** `2026-12-25T20:00:20Z`
- **Total Requests Replayed:** `300` (`15` concurrent HTTP clients, wall time `586ms`)
- **Global Proxy Overhead (added to caller):** `p50 = 0 us` | `p95 = 522 us` | `p99 = 729 us` (mean `53 us`)
- **Shadow Requests Dropped (Backpressure):** `0`
- **Safe Actionable Monthly Savings (`MIGRATE` routes only):** **$9778.49 / month**

## Route Decision Matrix

| Route | Primary -> Candidate | Requests | Primary p95 | Shadow p95 | Added Overhead p95 | Schema Regression | Semantic Agreement | Refusal Drift | Projected Savings / Mo | Decision |
| :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| `/summarize` | `gpt-4o` -> `llama-3.1-8b-instruct-fp8` | 100 | 32.4 ms | 12.8 ms | 529 us | 0.0% | 0.969 | 0.0% | $5777 (90.3%) | **MIGRATE** |
| `/classify` | `gpt-4o` -> `llama-3.1-8b-instruct-fp8` | 100 | 23.8 ms | 11.6 ms | 509 us | 0.0% | 1.000 | 0.0% | $4002 (88.3%) | **MIGRATE** |
| `/extract-invoice` | `gpt-4o` -> `llama-3.1-8b-instruct-fp8` | 100 | 37.6 ms | 17.4 ms | 517 us | 20.0% | 0.952 | 4.0% | $2851 (88.7%) | **HOLD** |

## Per-Route Engineering Breakdown

### `/summarize` — MIGRATE

- **Rationale:** Passes all gates (schema regression 0.00% <= 1.0%, agreement 0.969 >= 0.85, refusal drift 0.00% <= 1.0%).
- **Latency:** Primary `p50=27.6ms p95=32.4ms p99=32.9ms` vs. Shadow `p50=11.2ms p95=12.8ms p99=12.9ms`
- **Schema Compliance:** Primary `100.0%` pass vs. Shadow `100.0%` pass (`0.0%` regression across `0` checked responses)
- **Length Ratio:** `0.98x`
- **FinOps Projection (2500000 req/mo):** Primary `$6398.44/mo` -> Candidate `$621.46/mo` (**$5776.97/mo** potential delta, `90.3%`)

### `/classify` — MIGRATE

- **Rationale:** Passes all gates (schema regression 0.00% <= 1.0%, agreement 1.000 >= 0.85, refusal drift 0.00% <= 1.0%).
- **Latency:** Primary `p50=20.4ms p95=23.8ms p99=24.0ms` vs. Shadow `p50=9.4ms p95=11.6ms p99=12.1ms`
- **Schema Compliance:** Primary `100.0%` pass vs. Shadow `100.0%` pass (`0.0%` regression across `100` checked responses)
- **Structured Key Parity:** `1.000` | **Length Ratio:** `1.00x`
- **FinOps Projection (4000000 req/mo):** Primary `$4530.00/mo` -> Candidate `$528.48/mo` (**$4001.52/mo** potential delta, `88.3%`)

### `/extract-invoice` — HOLD

- **Rationale:** Blocked: schema regression 20.0% exceeds 3.0% gate; refusal drift 4.0% exceeds 2.0% gate.
- **Latency:** Primary `p50=33.2ms p95=37.6ms p99=38.3ms` vs. Shadow `p50=14.2ms p95=17.4ms p99=17.7ms`
- **Schema Compliance:** Primary `100.0%` pass vs. Shadow `80.0%` pass (`20.0%` regression across `100` checked responses)
- **Structured Key Parity:** `0.913` | **Length Ratio:** `0.99x`
- **FinOps Projection (1200000 req/mo):** Primary `$3216.00/mo` -> Candidate `$364.61/mo` (**$2851.39/mo** potential delta, `88.7%`)

## Gate Criteria

- **`MIGRATE`**: Schema regression `<= 1.0%`, semantic agreement `>= 0.85`, refusal drift `<= 1.0%`, and shadow error rate `<= 1.0%`.
- **`CANARY_ONLY`**: Passes hard safety floors but misses one or more full-migration targets.
- **`HOLD`**: Schema regression `> 3.0%`, refusal drift `> 2.0%`, shadow error rate `> 5.0%`, or semantic agreement `< 0.70`.
