# Architecture — `llm-shadow-router`

`llm-shadow-router` is an OpenAI-compatible HTTP reverse proxy that forwards live production traffic to a primary LLM upstream with zero shadow-path blocking, replays a configurable sample asynchronously to a candidate model, and produces automated FinOps and quality migration verdicts (`MIGRATE`, `CANARY_ONLY`, `HOLD`).

## 1. Layer Boundaries & Dependency Graph

Package boundaries are enforced via AST import tests in [`internal/domain/arch_test.go`](../internal/domain/arch_test.go):

| Layer | Packages | Responsibilities | Allowed Internal Dependencies |
|---|---|---|---|
| **Domain** | `internal/domain` | OpenAI wire types, route/server configs, pricing calculators, schema specs, comparison & report models | None (stdlib `time` only; zero `net/http`, `os/exec`, `os`) |
| **Evaluation Engine** | `internal/evaluator` | Strict JSON schema validator (`json.Decoder.UseNumber()`), n-gram semantic agreement, refusal mismatch detector, token/GPU cost & migration gate classifier | `internal/domain` only (zero `net/http`, `os/exec`, `os`) |
| **Telemetry Store** | `internal/store` | Concurrency-safe per-route rolling ring buffers, exact latency/overhead percentiles, report aggregation | `internal/domain`, `internal/evaluator` (zero `net/http`, `os/exec`) |
| **Proxy & Pool** | `internal/proxy` | Route matcher, isolated primary/shadow `http.Transport` clients, bounded drop-on-full `ShadowPool`, HTTP server | `internal/domain`, `internal/evaluator`, `internal/store` |
| **Benchmark & CLI** | `internal/benchmark`, `cmd/llm-shadow-router` | Live local `httptest` 300-request benchmark suite, report renderer, CLI (`serve`, `benchmark`, `version`) | All internal packages |

## 2. Zero-Blocking Request & Shadow Replay Pipeline

```mermaid
flowchart LR
    Client["Client / OpenAI SDK"] -->|POST /v1/chat/completions| Server["proxy.Server"]
    Server --> Matcher["proxy.RouteMatcher<br/>(path -> header -> metadata -> model -> default)"]
    Matcher --> PrimaryClient["Primary http.Client<br/>(dedicated http.Transport)"]
    PrimaryClient --> Primary["Primary Upstream"]
    Primary --> Server
    Server -->|Immediate HTTP response| Client

    Server -.->|Sampled & non-blocking select| Pool["proxy.ShadowPool<br/>(fixed workers + bounded chan)"]
    Pool -.->|Queue full| Drop["Increment dropped_shadow_requests"]
    Pool --> ShadowClient["Shadow http.Client<br/>(dedicated Transport + shadow_timeout_ms)"]
    ShadowClient --> Shadow["Candidate Upstream"]
    Shadow --> Eval["evaluator<br/>(Schema + Semantic + Refusal + FinOps)"]
    Eval --> Store["store.MetricsStore<br/>(bounded ring buffer)"]
    Store --> Reports["GET /v1/reports"]
```

## 3. Reliability & Quality Invariants

- **Hot-Path Latency Isolation:** The primary response is flushed to the caller before shadow evaluation runs. Shadow upstream timeouts, HTTP 5xx bursts, or connection resets cannot delay or fail production traffic.
- **Bounded Memory & Goroutine Count:** `ShadowPool` uses a fixed worker count and fixed buffered channel (`queue_size`). Under sustained backpressure, `Submit` executes a non-blocking `select` with a `default` branch that immediately sheds excess shadow samples and increments atomic `dropped_shadow_requests`.
- **Isolated Connection Pools:** Primary and shadow upstreams use separate `http.Transport` instances (`MaxIdleConns: 256`, `MaxIdleConnsPerHost: 128`) so a saturated shadow upstream cannot exhaust primary sockets.
- **Strict Numerical & Structural Validation:** JSON responses are decoded with `UseNumber()` to distinguish integers from floats, reject markdown-fenced JSON or formatted currency strings, and enforce required keys and enum sets from both route schemas and OpenAI `response_format`.
- **Conservative Migration Gates:** `HOLD` triggers automatically when schema regression exceeds `3.0%`, refusal drift exceeds `2.0%`, shadow error rate exceeds `5.0%`, or semantic agreement falls below `0.70`; `MIGRATE` requires schema regression `<= 1.0%`, semantic agreement `>= 0.85`, refusal drift `<= 1.0%`, and shadow error rate `<= 1.0%`.
- **Bounded Payload Buffering:** Request and upstream response bodies are capped at 10 MiB (`maxRequestBodyBytes`, `maxResponseBodyBytes`).

## 4. Operational Trade-Offs

| Area | Design Choice | Trade-Off & Mitigation |
|---|---|---|
| **Streaming (`stream: true`)** | Buffered request/response proxy for exact JSON schema & token usage evaluation | Simplifies deterministic evaluation and shadow payload cloning; streaming SSE pass-through is not currently multiplexed and should be routed separately or buffered. |
| **Semantic Agreement** | Deterministic lexical/n-gram + JSON key parity + refusal heuristics | Zero external model-as-a-judge cost or latency; catches structural drift and refusal spikes reliably, but subtle factual regressions on open-ended prose should be paired with offline domain evals. |
| **Metrics Retention** | Fixed-capacity in-memory rolling ring buffer (`store.MetricsStore`) | Bounded RAM and lock-light exact percentile calculation; historical time-series across process restarts require scraping `/v1/reports` into an external telemetry backend. |
| **Shadow Cost** | Duplicate inference calls to candidate upstreams | Bounded explicitly via per-route `sample_rate` (`0.0`–`1.0`) and `shadow_timeout_ms`. |
