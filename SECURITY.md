# Security Policy

## Scope

`llm-shadow-router` is an OpenAI-compatible HTTP shadow-replay proxy, schema drift evaluator, and FinOps migration engine.

### In-Scope Vulnerability Classes

- Denial-of-service or hot-path blocking caused by malformed requests, slow/hostile shadow upstreams, or unbounded memory/goroutine growth.
- Cross-route credential leakage (e.g., forwarding a primary upstream `Authorization` header or API key to an unintended shadow upstream).
- Request smuggling, header injection, or body-limit bypasses in `internal/proxy`.
- Determinism or panic bugs in JSON schema validation (`internal/evaluator`).

### Operational Hardening Requirements

- **Isolate Upstream Credentials:** Configure separate `primary_api_key` and `shadow_api_key` values per route (injected via environment/secret manager rather than committed to git). Never forward production API keys to untrusted third-party candidate endpoints.
- **Restrict Telemetry Endpoints:** `/v1/reports` and `/health` are unauthenticated by design; restrict them to internal networks or behind an authenticated gateway.
- **Data Privacy in Shadow Replay:** Sampled production prompts are replicated to configured candidate upstreams. Ensure candidate models comply with your PII/data-residency policies before setting `sample_rate > 0`.
- **TLS & Timeouts:** Terminate TLS in front of `llm-shadow-router` and use `https://` URLs with strict `primary_timeout_ms` and `shadow_timeout_ms` bounds for remote upstreams.

## Reporting a Vulnerability

Please do **not** open a public GitHub issue for security vulnerabilities.

1. Use GitHub's **Private Vulnerability Reporting** ("Report a vulnerability" under the repository's **Security** tab), or contact the repository maintainer privately.
2. Include a minimal reproduction (route config with redacted keys, HTTP request, and observed behavior).
3. Expect an initial acknowledgment within 3 business days and coordinated disclosure once a fix is verified.
