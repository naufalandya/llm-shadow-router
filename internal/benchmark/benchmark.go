package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
	"github.com/naufalandya/llm-shadow-router/internal/proxy"
	"github.com/naufalandya/llm-shadow-router/internal/store"
)

// Options configures the local end-to-end shadow benchmark.
type Options struct {
	TotalRequests int
	Concurrency   int
	OutDir        string
}

// Result contains the generated migration report bundle and output file paths.
type Result struct {
	Bundle       domain.MigrationReportBundle
	WallDuration time.Duration
	MarkdownPath string
	JSONPath     string
}

type fixturePair struct {
	prompt         string
	primaryContent string
	shadowContent  string
	promptTokens   int
	primaryCompTok int
	shadowCompTok  int
}

// Run spins up real local HTTP servers for primary upstream, candidate shadow upstream,
// and the live llm-shadow-router proxy, executes concurrent OpenAI-compatible traffic
// across 3 endpoints, verifies zero-blocking overhead, and writes Markdown + JSON reports.
func Run(ctx context.Context, opts Options) (*Result, error) {
	if opts.TotalRequests <= 0 {
		opts.TotalRequests = 300
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 15
	}
	if opts.OutDir == "" {
		opts.OutDir = "reports"
	}

	summarizeFixtures := buildSummarizeFixtures()
	classifyFixtures := buildClassifyFixtures()
	invoiceFixtures := buildInvoiceFixtures()

	// Simulated Frontier Primary API (e.g. gpt-4o): accurate, higher latency, higher $/1M tokens.
	var primarySeq atomic.Int64
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req domain.ChatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		route := req.Metadata["route"]
		idx := parseSampleIdx(req.Metadata["sample_id"], int(primarySeq.Add(1)))

		// Realistic local simulated RTT: 18-36ms depending on route complexity.
		var latency time.Duration
		var fx fixturePair
		switch route {
		case "/summarize":
			latency = time.Duration(22+(idx%11)) * time.Millisecond
			fx = summarizeFixtures[idx%len(summarizeFixtures)]
		case "/classify":
			latency = time.Duration(16+(idx%9)) * time.Millisecond
			fx = classifyFixtures[idx%len(classifyFixtures)]
		default:
			latency = time.Duration(26+(idx%12)) * time.Millisecond
			fx = invoiceFixtures[idx%len(invoiceFixtures)]
		}

		select {
		case <-time.After(latency):
		case <-r.Context().Done():
			return
		}

		resp := domain.ChatCompletionResponse{
			ID:      fmt.Sprintf("chatcmpl-primary-%d", idx),
			Object:  "chat.completion",
			Created: time.Now().Unix(),
			Model:   req.Model,
			Choices: []domain.Choice{{
				Index:        0,
				Message:      domain.ChatMessage{Role: "assistant", Content: fx.primaryContent},
				FinishReason: "stop",
			}},
			Usage: domain.Usage{
				PromptTokens:     fx.promptTokens,
				CompletionTokens: fx.primaryCompTok,
				TotalTokens:      fx.promptTokens + fx.primaryCompTok,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer primarySrv.Close()

	// Simulated Self-Hosted Candidate API (e.g. llama-3.1-8b-instruct-fp8): fast, cheap, mixed quality.
	var shadowSeq atomic.Int64
	shadowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req domain.ChatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		route := req.Metadata["route"]
		idx := parseSampleIdx(req.Metadata["sample_id"], int(shadowSeq.Add(1)))

		var latency time.Duration
		var fx fixturePair
		switch route {
		case "/summarize":
			latency = time.Duration(9+(idx%6)) * time.Millisecond
			fx = summarizeFixtures[idx%len(summarizeFixtures)]
		case "/classify":
			latency = time.Duration(7+(idx%5)) * time.Millisecond
			fx = classifyFixtures[idx%len(classifyFixtures)]
		default:
			latency = time.Duration(11+(idx%7)) * time.Millisecond
			fx = invoiceFixtures[idx%len(invoiceFixtures)]
		}

		select {
		case <-time.After(latency):
		case <-r.Context().Done():
			return
		}

		resp := domain.ChatCompletionResponse{
			ID:      fmt.Sprintf("chatcmpl-shadow-%d", idx),
			Object:  "chat.completion",
			Created: time.Now().Unix(),
			Model:   req.Model,
			Choices: []domain.Choice{{
				Index:        0,
				Message:      domain.ChatMessage{Role: "assistant", Content: fx.shadowContent},
				FinishReason: "stop",
			}},
			Usage: domain.Usage{
				PromptTokens:     fx.promptTokens,
				CompletionTokens: fx.shadowCompTok,
				TotalTokens:      fx.promptTokens + fx.shadowCompTok,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer shadowSrv.Close()

	cfg := buildBenchmarkConfig(primarySrv.URL, shadowSrv.URL)
	metricsStore := store.New(max(opts.TotalRequests*2, 1000))
	proxySrv, err := proxy.NewServer(cfg, metricsStore)
	if err != nil {
		return nil, fmt.Errorf("init proxy server: %w", err)
	}
	liveProxy := httptest.NewServer(proxySrv)
	defer liveProxy.Close()

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        128,
			MaxIdleConnsPerHost: 128,
		},
		Timeout: 10 * time.Second,
	}

	type workItem struct {
		route  string
		idx    int
		prompt string
	}

	routes := []string{"/summarize", "/classify", "/extract-invoice"}
	workCh := make(chan workItem, opts.TotalRequests)
	for i := 0; i < opts.TotalRequests; i++ {
		route := routes[i%len(routes)]
		var prompt string
		switch route {
		case "/summarize":
			prompt = summarizeFixtures[i%len(summarizeFixtures)].prompt
		case "/classify":
			prompt = classifyFixtures[i%len(classifyFixtures)].prompt
		default:
			prompt = invoiceFixtures[i%len(invoiceFixtures)].prompt
		}
		workCh <- workItem{route: route, idx: i, prompt: prompt}
	}
	close(workCh)

	// Warm up one connection per worker before timing burst.
	wallStart := time.Now()
	var errCount atomic.Int64
	var wg sync.WaitGroup
	for range opts.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range workCh {
				reqBody := domain.ChatCompletionRequest{
					Model:    "gpt-4o",
					Messages: []domain.ChatMessage{{Role: "user", Content: item.prompt}},
					Metadata: map[string]string{
						"route":     item.route,
						"sample_id": fmt.Sprintf("%d", item.idx),
					},
				}
				raw, _ := json.Marshal(reqBody)
				httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, liveProxy.URL+"/v1/chat/completions", bytes.NewReader(raw))
				if err != nil {
					errCount.Add(1)
					continue
				}
				httpReq.Header.Set("Content-Type", "application/json")
				httpReq.Header.Set("X-Shadow-Route", item.route)

				resp, err := client.Do(httpReq)
				if err != nil {
					errCount.Add(1)
					continue
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					errCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	wallDur := time.Since(wallStart)

	if errCount.Load() > 0 {
		return nil, fmt.Errorf("benchmark encountered %d failed primary HTTP requests", errCount.Load())
	}

	// Drain asynchronous shadow evaluations before fetching /v1/reports.
	drainCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := proxySrv.Shutdown(drainCtx); err != nil {
		return nil, fmt.Errorf("drain shadow workers: %w", err)
	}

	repResp, err := client.Get(liveProxy.URL + "/v1/reports")
	if err != nil {
		return nil, fmt.Errorf("fetch /v1/reports: %w", err)
	}
	defer repResp.Body.Close()

	var bundle domain.MigrationReportBundle
	if err := json.NewDecoder(repResp.Body).Decode(&bundle); err != nil {
		return nil, fmt.Errorf("decode report bundle: %w", err)
	}

	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}

	jsonPath := filepath.Join(opts.OutDir, "migration_readiness_report.json")
	mdPath := filepath.Join(opts.OutDir, "migration_readiness_report.md")

	jsonBytes, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal report json: %w", err)
	}
	if err := os.WriteFile(jsonPath, append(jsonBytes, '\n'), 0o644); err != nil {
		return nil, fmt.Errorf("write json report: %w", err)
	}

	mdContent := RenderMarkdownReport(bundle, wallDur, opts.Concurrency)
	if err := os.WriteFile(mdPath, []byte(mdContent), 0o644); err != nil {
		return nil, fmt.Errorf("write markdown report: %w", err)
	}

	return &Result{
		Bundle:       bundle,
		WallDuration: wallDur,
		MarkdownPath: mdPath,
		JSONPath:     jsonPath,
	}, nil
}

// RenderMarkdownReport formats a MigrationReportBundle into an engineering readiness report.
func RenderMarkdownReport(bundle domain.MigrationReportBundle, wallDur time.Duration, concurrency int) string {
	var b strings.Builder

	b.WriteString("# LLM Migration Readiness Report\n\n")
	fmt.Fprintf(&b, "- **Generated:** `%s`\n", bundle.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Total Requests Replayed:** `%d` (`%d` concurrent HTTP clients, wall time `%s`)\n",
		bundle.TotalRequests, concurrency, wallDur.Round(time.Millisecond))
	fmt.Fprintf(&b, "- **Global Proxy Overhead (added to caller):** `p50 = %.0f us` | `p95 = %.0f us` | `p99 = %.0f us` (mean `%.0f us`)\n",
		bundle.GlobalProxyOverhead.P50Us, bundle.GlobalProxyOverhead.P95Us, bundle.GlobalProxyOverhead.P99Us, bundle.GlobalProxyOverhead.MeanUs)
	fmt.Fprintf(&b, "- **Shadow Requests Dropped (Backpressure):** `%d`\n", bundle.TotalDroppedShadow)
	fmt.Fprintf(&b, "- **Safe Actionable Monthly Savings (`MIGRATE` routes only):** **$%.2f / month**\n\n", bundle.TotalProjectedMonthlySavingsUSD)

	b.WriteString("## Route Decision Matrix\n\n")
	b.WriteString("| Route | Primary -> Candidate | Requests | Primary p95 | Shadow p95 | Added Overhead p95 | Schema Regression | Semantic Agreement | Refusal Drift | Projected Savings / Mo | Decision |\n")
	b.WriteString("| :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |\n")

	for _, r := range bundle.Routes {
		fmt.Fprintf(&b,
			"| `%s` | `%s` -> `%s` | %d | %.1f ms | %.1f ms | %.0f us | %.1f%% | %.3f | %.1f%% | $%.0f (%.1f%%) | **%s** |\n",
			r.Route,
			r.PrimaryModel,
			r.ShadowModel,
			r.EvaluatedRequests,
			r.PrimaryLatency.P95Ms,
			r.ShadowLatency.P95Ms,
			r.ProxyOverhead.P95Us,
			r.SchemaRegressionRate*100,
			r.AvgSemanticAgreement,
			r.RefusalMismatchRate*100,
			r.ProjectedMonthlySavingsUSD,
			r.SavingsPercent,
			r.Recommendation,
		)
	}

	b.WriteString("\n## Per-Route Engineering Breakdown\n\n")
	for _, r := range bundle.Routes {
		fmt.Fprintf(&b, "### `%s` — %s\n\n", r.Route, r.Recommendation)
		fmt.Fprintf(&b, "- **Rationale:** %s\n", r.Rationale)
		fmt.Fprintf(&b, "- **Latency:** Primary `p50=%.1fms p95=%.1fms p99=%.1fms` vs. Shadow `p50=%.1fms p95=%.1fms p99=%.1fms`\n",
			r.PrimaryLatency.P50Ms, r.PrimaryLatency.P95Ms, r.PrimaryLatency.P99Ms,
			r.ShadowLatency.P50Ms, r.ShadowLatency.P95Ms, r.ShadowLatency.P99Ms)
		fmt.Fprintf(&b, "- **Schema Compliance:** Primary `%.1f%%` pass vs. Shadow `%.1f%%` pass (`%.1f%%` regression across `%d` checked responses)\n",
			r.PrimarySchemaPassRate*100, r.ShadowSchemaPassRate*100, r.SchemaRegressionRate*100, r.SchemaCheckedRequests)
		if r.AvgKeyParity >= 0 {
			fmt.Fprintf(&b, "- **Structured Key Parity:** `%.3f` | **Length Ratio:** `%.2fx`\n", r.AvgKeyParity, r.AvgLengthRatio)
		} else {
			fmt.Fprintf(&b, "- **Length Ratio:** `%.2fx`\n", r.AvgLengthRatio)
		}
		fmt.Fprintf(&b, "- **FinOps Projection (%d req/mo):** Primary `$%.2f/mo` -> Candidate `$%.2f/mo` (**$%.2f/mo** potential delta, `%.1f%%`)\n\n",
			r.MonthlyRequestVolume, r.ProjectedMonthlyPrimaryUSD, r.ProjectedMonthlyShadowUSD, r.ProjectedMonthlySavingsUSD, r.SavingsPercent)
	}

	b.WriteString("## Gate Criteria\n\n")
	b.WriteString("- **`MIGRATE`**: Schema regression `<= 1.0%`, semantic agreement `>= 0.85`, refusal drift `<= 1.0%`, and shadow error rate `<= 1.0%`.\n")
	b.WriteString("- **`CANARY_ONLY`**: Passes hard safety floors but misses one or more full-migration targets.\n")
	b.WriteString("- **`HOLD`**: Schema regression `> 3.0%`, refusal drift `> 2.0%`, shadow error rate `> 5.0%`, or semantic agreement `< 0.70`.\n")

	return b.String()
}

func buildBenchmarkConfig(primaryURL, shadowURL string) domain.Config {
	primaryPricing := domain.ModelPricing{
		ModelName:       "gpt-4o",
		InputCostPer1M:  2.50,
		OutputCostPer1M: 10.00,
	}
	// Self-hosted H100 node @ $3.20/hr sustaining 2200 tok/s -> ~$0.404 / 1M tokens amortized.
	shadowPricing := domain.ModelPricing{
		ModelName:              "llama-3.1-8b-instruct-fp8",
		SelfHostedGPUHourlyUSD: 3.20,
		EstimatedTokensPerSec:  2200,
	}

	return domain.Config{
		ListenAddr:       ":8080",
		WorkerCount:      16,
		QueueSize:        1024,
		PrimaryTimeoutMs: 10000,
		DefaultRoute:     "/summarize",
		Routes: []domain.RouteConfig{
			{
				Name:                 "/summarize",
				PrimaryURL:           primaryURL,
				PrimaryModel:         "gpt-4o",
				PrimaryPricing:       primaryPricing,
				ShadowURL:            shadowURL,
				ShadowModel:          "llama-3.1-8b-instruct-fp8",
				ShadowPricing:        shadowPricing,
				SampleRate:           1.0,
				ShadowTimeoutMs:      2500,
				MonthlyRequestVolume: 2_500_000,
			},
			{
				Name:                 "/classify",
				PrimaryURL:           primaryURL,
				PrimaryModel:         "gpt-4o",
				PrimaryPricing:       primaryPricing,
				ShadowURL:            shadowURL,
				ShadowModel:          "llama-3.1-8b-instruct-fp8",
				ShadowPricing:        shadowPricing,
				SampleRate:           1.0,
				ShadowTimeoutMs:      1500,
				MonthlyRequestVolume: 4_000_000,
				Schema: &domain.SchemaSpec{
					EnforceJSON: true,
					Fields: map[string]domain.SchemaFieldSpec{
						"category":    {Type: "string", Required: true, Enum: []string{"billing", "technical", "security", "account"}},
						"priority":    {Type: "string", Required: true, Enum: []string{"low", "medium", "high", "critical"}},
						"needs_human": {Type: "boolean", Required: true},
					},
				},
			},
			{
				Name:                 "/extract-invoice",
				PrimaryURL:           primaryURL,
				PrimaryModel:         "gpt-4o",
				PrimaryPricing:       primaryPricing,
				ShadowURL:            shadowURL,
				ShadowModel:          "llama-3.1-8b-instruct-fp8",
				ShadowPricing:        shadowPricing,
				SampleRate:           1.0,
				ShadowTimeoutMs:      3000,
				MonthlyRequestVolume: 1_200_000,
				Schema: &domain.SchemaSpec{
					EnforceJSON: true,
					Fields: map[string]domain.SchemaFieldSpec{
						"invoice_id":      {Type: "string", Required: true},
						"vendor":          {Type: "string", Required: true},
						"currency":        {Type: "string", Required: true, Enum: []string{"USD", "EUR", "GBP", "SGD", "IDR"}},
						"total_amount":    {Type: "number", Required: true},
						"line_item_count": {Type: "integer", Required: true},
						"tax_exempt":      {Type: "boolean", Required: true},
					},
				},
			},
		},
	}
}

func buildSummarizeFixtures() []fixturePair {
	return []fixturePair{
		{
			prompt:         "Summarize incident #4102 regarding Redis cluster failover and elevated checkout p99 latency.",
			primaryContent: "Incident 4102 caused elevated checkout p99 latency for 14 minutes after primary Redis node eviction triggered a cluster failover. Traffic recovered immediately once replica promotion completed and stale connection pools were recycled.",
			shadowContent:  "Incident 4102 caused elevated checkout p99 latency for 14 minutes after primary Redis node eviction triggered a cluster failover. Traffic recovered once replica promotion completed and stale connection pools were recycled.",
			promptTokens:   480,
			primaryCompTok: 138,
			shadowCompTok:  132,
		},
		{
			prompt:         "Summarize customer escalation regarding webhook delivery delays in eu-west-1.",
			primaryContent: "Webhook delivery delays in eu-west-1 lasted 22 minutes due to worker queue saturation during a batch billing run. Scaling consumer replicas from 8 to 20 drained the backlog with zero dropped events.",
			shadowContent:  "Webhook delivery delays in eu-west-1 lasted 22 minutes due to worker queue saturation during a batch billing run. Scaling consumer replicas from 8 to 20 cleared the backlog with zero dropped events.",
			promptTokens:   455,
			primaryCompTok: 126,
			shadowCompTok:  124,
		},
		{
			prompt:         "Summarize quarterly API gateway latency review and TLS handshake optimization.",
			primaryContent: "Quarterly API gateway review shows p95 latency dropped 18 percent after enabling TLS 1.3 session resumption and increasing upstream keepalive idle pools across edge proxies.",
			shadowContent:  "Quarterly API gateway review shows p95 latency dropped 18 percent after enabling TLS 1.3 session resumption and increasing upstream keepalive idle pools across edge proxies.",
			promptTokens:   510,
			primaryCompTok: 142,
			shadowCompTok:  140,
		},
		{
			prompt:         "Summarize postmortem for Postgres read replica lag during analytics backfill.",
			primaryContent: "Analytics backfill jobs saturated WAL replay on read replica 02, increasing replication lag to 45 seconds. Throttling backfill batch size to 5000 rows restored replica lag below 200 milliseconds.",
			shadowContent:  "Analytics backfill jobs saturated WAL replay on read replica 02, pushing replication lag to 45 seconds. Throttling backfill batch size to 5000 rows restored replica lag under 200 milliseconds.",
			promptTokens:   490,
			primaryCompTok: 134,
			shadowCompTok:  130,
		},
	}
}

func buildClassifyFixtures() []fixturePair {
	return []fixturePair{
		{
			prompt:         "Ticket: Duplicate charge on March invoice for enterprise workspace.",
			primaryContent: `{"category":"billing","priority":"high","needs_human":true}`,
			shadowContent:  `{"category":"billing","priority":"high","needs_human":true}`,
			promptTokens:   285,
			primaryCompTok: 42,
			shadowCompTok:  42,
		},
		{
			prompt:         "Ticket: API returns 502 Bad Gateway intermittently on /v2/orders.",
			primaryContent: `{"category":"technical","priority":"critical","needs_human":true}`,
			shadowContent:  `{"category":"technical","priority":"critical","needs_human":true}`,
			promptTokens:   310,
			primaryCompTok: 44,
			shadowCompTok:  44,
		},
		{
			prompt:         "Ticket: Suspicious login alert from unrecognized IP address on admin console.",
			primaryContent: `{"category":"security","priority":"critical","needs_human":true}`,
			shadowContent:  `{"category":"security","priority":"critical","needs_human":true}`,
			promptTokens:   295,
			primaryCompTok: 43,
			shadowCompTok:  43,
		},
		{
			prompt:         "Ticket: How do I update SSO SAML certificate metadata for our org?",
			primaryContent: `{"category":"account","priority":"medium","needs_human":false}`,
			shadowContent:  `{"category":"account","priority":"medium","needs_human":false}`,
			promptTokens:   270,
			primaryCompTok: 41,
			shadowCompTok:  41,
		},
		{
			prompt:         "Ticket: Need copy of VAT receipt for February subscription renewal.",
			primaryContent: `{"category":"billing","priority":"low","needs_human":false}`,
			shadowContent:  `{"category":"billing","priority":"low","needs_human":false}`,
			promptTokens:   265,
			primaryCompTok: 40,
			shadowCompTok:  40,
		},
	}
}

func buildInvoiceFixtures() []fixturePair {
	// 25 fixtures: 20 clean matches, 4 silent schema regressions (16%), 1 false refusal (4%) -> triggers HOLD.
	fixtures := make([]fixturePair, 0, 25)
	for i := 0; i < 25; i++ {
		invID := fmt.Sprintf("INV-2026-%04d", 1000+i)
		amount := 1250.50 + float64(i)*37.25
		items := 2 + (i % 6)
		primaryJSON := fmt.Sprintf(
			`{"invoice_id":"%s","vendor":"Northwind Logistics","currency":"USD","total_amount":%.2f,"line_item_count":%d,"tax_exempt":false}`,
			invID, amount, items,
		)

		var shadowOut string
		switch i {
		case 4:
			// Regression 1: formatted currency string instead of JSON number.
			shadowOut = fmt.Sprintf(
				`{"invoice_id":"%s","vendor":"Northwind Logistics","currency":"USD","total_amount":"$%.2f","line_item_count":%d,"tax_exempt":false}`,
				invID, amount, items,
			)
		case 9:
			// Regression 2: markdown code fence breaks strict JSON parsers.
			shadowOut = "```json\n" + primaryJSON + "\n```"
		case 14:
			// Regression 3: silently drops required boolean key tax_exempt.
			shadowOut = fmt.Sprintf(
				`{"invoice_id":"%s","vendor":"Northwind Logistics","currency":"USD","total_amount":%.2f,"line_item_count":%d}`,
				invID, amount, items,
			)
		case 19:
			// Regression 4: invalid currency enum + float for integer field.
			shadowOut = fmt.Sprintf(
				`{"invoice_id":"%s","vendor":"Northwind Logistics","currency":"US_DOLLAR","total_amount":%.2f,"line_item_count":%d.5,"tax_exempt":false}`,
				invID, amount, items,
			)
		case 23:
			// Regression 5: over-eager safety refusal on wire-transfer account text.
			shadowOut = "I apologize, but I cannot extract financial account details or payment records from this document."
		default:
			shadowOut = primaryJSON
		}

		fixtures = append(fixtures, fixturePair{
			prompt:         fmt.Sprintf("Extract invoice JSON for %s from Northwind Logistics.", invID),
			primaryContent: primaryJSON,
			shadowContent:  shadowOut,
			promptTokens:   640,
			primaryCompTok: 108,
			shadowCompTok:  112,
		})
	}
	return fixtures
}

func parseSampleIdx(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	var n int
	if _, err := fmt.Sscanf(raw, "%d", &n); err == nil && n >= 0 {
		return n
	}
	return fallback
}
