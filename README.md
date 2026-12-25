# llm-shadow-router

Zero-latency OpenAI-compatible shadow-replay proxy, JSON schema drift evaluator, and LLM migration FinOps engine written in pure Go (zero external dependencies).

## The Problem

Engineering teams stay locked into expensive frontier LLM APIs because evaluating smaller or self-hosted candidate models (e.g., quantized Llama/Qwen on vLLM or SGLang) on offline benchmarks does not reflect live production prompts. Running ad-hoc A/B tests on live users risks silent JSON parser crashes, unexpected refusals, and broken downstream pipelines—while synchronous dual-calling doubles tail latency whenever a candidate cluster stalls.

`llm-shadow-router` sits in front of your OpenAI-compatible endpoints, forwards production traffic to your primary model immediately, and replays a configurable sample to candidate models asynchronously on a bounded worker pool. It quantifies schema compliance drift, semantic agreement, refusal mismatch, latency percentiles, and amortized GPU FinOps savings per route—then emits an automated `MIGRATE`, `CANARY_ONLY`, or `HOLD` gate.

## How It Works

```mermaid
flowchart LR
    Client["App / OpenAI SDK"] -->|POST /v1/chat/completions| Proxy["llm-shadow-router"]
    Proxy -->|Immediate forward| Primary["Primary Upstream (e.g. gpt-4o)"]
    Primary -->|Response + Usage| Proxy
    Proxy -->|Unblocked HTTP response| Client

    Proxy -.->|"Non-blocking enqueue (drop-on-full)"| Queue["Bounded Shadow Queue"]
    Queue --> Workers["Fixed Worker Pool"]
    Workers -->|Timeout-isolated replay| Shadow["Candidate Upstream (e.g. llama-3.1-8b-fp8)"]
    Shadow --> Eval["Schema + Semantic + FinOps Evaluator"]
    Eval --> Store["Rolling Percentile Store"]
    Store --> Report["GET /v1/reports"]
```

### Non-Blocking Backpressure Design

- **Zero hot-path waiting:** The primary upstream response is written to the caller before shadow replay is dispatched. Slow or failing shadow upstreams (including timeouts and HTTP 5xx bursts) cannot fail or delay production responses.
- **Bounded worker pool with drop-on-full shedding:** Shadow jobs enter a fixed-size buffered channel via a non-blocking `select`. If the candidate model falls behind under a traffic spike, excess shadow samples are dropped and counted (`dropped_shadow_requests`) rather than leaking goroutines or growing memory.
- **Isolated HTTP pools & timeouts:** Primary and shadow upstreams use separate `http.Transport` connection pools and independent per-route timeouts (`shadow_timeout_ms`).
- **Strict schema & drift gates:** Validates both route-level schemas and OpenAI `response_format` (`json_object` / `json_schema`) using `json.Decoder.UseNumber()` to catch subtle regressions (currency strings instead of numbers, floats for integers, markdown-fenced JSON, missing required keys, enum drift).

## Real Local Benchmark Output

Run `go run ./cmd/llm-shadow-router benchmark` to spin up real local primary (`gpt-4o` pricing: `$2.50/$10.00` per 1M tokens) and candidate (`llama-3.1-8b-instruct-fp8` self-hosted H100 amortized at `$3.20/hr` @ `2,200 tok/s` ≈ `$0.404` per 1M tokens) HTTP servers and push **300 concurrent live HTTP requests** (`15` concurrent clients) through the proxy.

Observed output from [reports/migration_readiness_report.md](reports/migration_readiness_report.md) (wall time `586ms`, `0` dropped shadow jobs, global added proxy overhead `p95 = 522 us`, `p99 = 729 us`, `mean = 53 us`):

| Route | Primary -> Candidate | Primary p95 | Shadow p95 | Added Overhead p95 | Schema Regression | Semantic Agreement | Refusal Drift | Projected Savings / Mo | Decision |
| :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |
| `/summarize` | `gpt-4o` -> `llama-3.1-8b-instruct-fp8` | 32.4 ms | 12.8 ms | 529 us | 0.0% | 0.969 | 0.0% | $5,777 (90.3%) | **MIGRATE** |
| `/classify` | `gpt-4o` -> `llama-3.1-8b-instruct-fp8` | 23.8 ms | 11.6 ms | 509 us | 0.0% | 1.000 | 0.0% | $4,002 (88.3%) | **MIGRATE** |
| `/extract-invoice` | `gpt-4o` -> `llama-3.1-8b-instruct-fp8` | 37.6 ms | 17.4 ms | 517 us | 20.0% | 0.952 | 4.0% | $2,851 (88.7%) | **HOLD** |

- **Safe Actionable Monthly Savings (`MIGRATE` routes only):** **$9,778.49 / month** across `/summarize` and `/classify`.
- **Why `/extract-invoice` was blocked:** Even though lexical similarity remained high (`0.952`), strict JSON validation caught `20.0%` silent schema regressions (formatted currency strings, markdown fences, dropped boolean fields, invalid enums) and `4.0%` refusal drift—preventing a production parser outage.

### Migration Gate Rules

- **`MIGRATE`**: Schema regression `<= 1.0%`, semantic agreement `>= 0.85`, refusal drift `<= 1.0%`, shadow error rate `<= 1.0%`.
- **`CANARY_ONLY`**: Clears hard safety floors but misses one or more full-migration thresholds.
- **`HOLD`**: Schema regression `> 3.0%`, refusal drift `> 2.0%`, shadow error rate `> 5.0%`, or semantic agreement `< 0.70`.

## Quickstart & Configuration

Requires **Go 1.25+**. No external dependencies or build tooling required.

### 1. Run Tests & Local Benchmark

```bash
go vet ./...
go test -race -v ./...

# Run live 300-request local HTTP benchmark and regenerate reports/
go run ./cmd/llm-shadow-router benchmark --requests 300 --concurrency 15 --out-dir reports
```

### 2. Build & Run the Proxy Server

```bash
go build -o llm-shadow-router ./cmd/llm-shadow-router
./llm-shadow-router serve --config configs/routes.example.json --listen :8080
```

### 3. Send OpenAI-Compatible Traffic & Inspect Reports

Routes are matched in precedence order: path parameter (`/v1/routes/{route}/chat/completions`), `X-Shadow-Route` header, request `metadata.route`, primary `model`, or `default_route`.

```bash
curl -s http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $OPENAI_API_KEY" \
  -H "X-Shadow-Route: /classify" \
  -d '{
    "model": "gpt-4o",
    "messages": [{"role": "user", "content": "Ticket: Duplicate charge on March invoice."}]
  }'

# Live rolling percentiles, schema drift, and FinOps migration verdicts
curl -s http://localhost:8080/v1/reports

# Proxy health and shadow worker queue depth/drops
curl -s http://localhost:8080/health
```

### Route Configuration (`configs/routes.example.json`)

Each route configures primary/shadow upstreams, sampling rate (`0.0`–`1.0`), timeout isolation, optional JSON schema enforcement, and either token-level API pricing (`input_cost_per_1m`, `output_cost_per_1m`) or amortized self-hosted GPU pricing (`self_hosted_gpu_hourly_usd`, `estimated_tokens_per_sec`).

See [configs/routes.example.json](configs/routes.example.json) for a complete multi-route configuration.

## Repository Structure

```text
├── cmd/llm-shadow-router/   # CLI entrypoint (serve, benchmark, version)
├── configs/                 # Example multi-route JSON configuration
├── internal/
│   ├── domain/              # OpenAI wire types, pricing, schemas, and report models
│   ├── evaluator/           # JSON schema validator, n-gram agreement, refusal & FinOps engine
│   ├── proxy/               # Non-blocking HTTP reverse proxy, route matcher, bounded shadow pool
│   ├── store/               # Concurrency-safe rolling ring buffer & exact percentile aggregator
│   └── benchmark/           # Live httptest multi-route benchmark runner & report renderer
└── reports/                 # Generated migration_readiness_report.{md,json}
```

## Documentation

- Architecture, layer boundaries, and operational trade-offs: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
- Security model and vulnerability reporting: [SECURITY.md](SECURITY.md)

## License

MIT — see [LICENSE](LICENSE).
