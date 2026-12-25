package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
	"github.com/naufalandya/llm-shadow-router/internal/store"
)

func makeChatResponse(model, content string, promptTok, compTok int) domain.ChatCompletionResponse {
	return domain.ChatCompletionResponse{
		ID:      "chatcmpl-test",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []domain.Choice{{
			Index:        0,
			Message:      domain.ChatMessage{Role: "assistant", Content: content},
			FinishReason: "stop",
		}},
		Usage: domain.Usage{
			PromptTokens:     promptTok,
			CompletionTokens: compTok,
			TotalTokens:      promptTok + compTok,
		},
	}
}

func TestProxy_ZeroBlockingWhenShadowSlowOrFailing(t *testing.T) {
	// Fast primary (~1ms).
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeChatResponse("gpt-4o", "Primary answer.", 100, 20))
	}))
	defer primary.Close()

	// Very slow & failing shadow (500ms sleep + HTTP 500).
	var shadowCalls atomic.Int64
	shadow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shadowCalls.Add(1)
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		http.Error(w, "upstream overloaded", http.StatusInternalServerError)
	}))
	defer shadow.Close()

	cfg := domain.Config{
		WorkerCount:      4,
		QueueSize:        32,
		PrimaryTimeoutMs: 5000,
		DefaultRoute:     "/summarize",
		Routes: []domain.RouteConfig{{
			Name:            "/summarize",
			PrimaryURL:      primary.URL,
			PrimaryModel:    "gpt-4o",
			ShadowURL:       shadow.URL,
			ShadowModel:     "llama-8b",
			SampleRate:      1.0,
			ShadowTimeoutMs: 800,
		}},
	}

	srv, err := NewServer(cfg, store.New(100))
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	proxyTS := httptest.NewServer(srv)
	defer proxyTS.Close()

	client := &http.Client{Timeout: 2 * time.Second}
	payload := `{"model":"gpt-4o","messages":[{"role":"user","content":"Summarize incident 42."}]}`

	// Warm up TCP connection once.
	resp, err := client.Post(proxyTS.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(payload))
	if err != nil {
		t.Fatalf("warmup request failed: %v", err)
	}
	_ = resp.Body.Close()

	// Issue 10 sequential requests and verify none block on the 500ms shadow server.
	for i := 0; i < 10; i++ {
		start := time.Now()
		res, err := client.Post(proxyTS.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(payload))
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		var out domain.ChatCompletionResponse
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			_ = res.Body.Close()
			t.Fatalf("decode failed: %v", err)
		}
		_ = res.Body.Close()

		if res.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK even when shadow returns 500, got %d", res.StatusCode)
		}
		if out.FirstContent() != "Primary answer." {
			t.Fatalf("unexpected primary response: %q", out.FirstContent())
		}
		if elapsed > 50*time.Millisecond {
			t.Fatalf("caller blocked on slow shadow: elapsed=%v (shadow sleeps 500ms)", elapsed)
		}
	}

	// Verify pure recorded proxy overhead p50 is < 2ms (2000us).
	bundle := srv.Store().BuildReport(cfg.Routes)
	if bundle.GlobalProxyOverhead.P50Us >= 2000 {
		t.Fatalf("expected proxy overhead p50 < 2000us, got %.1fus", bundle.GlobalProxyOverhead.P50Us)
	}

	// Drain shadow pool and ensure shadow errors were recorded cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}

	finalReport := srv.Store().BuildReport(cfg.Routes)
	if shadowCalls.Load() == 0 {
		t.Fatalf("expected shadow server to receive async requests")
	}
	if finalReport.Routes[0].ShadowErrorCount == 0 {
		t.Fatalf("expected shadow 500 errors to be tracked in report")
	}
	if finalReport.Routes[0].Recommendation != domain.RecommendationHold {
		t.Fatalf("expected HOLD when shadow fails 100%%, got %s", finalReport.Routes[0].Recommendation)
	}
}

func TestShadowPool_BoundedBackpressureAndNoGoroutineLeaks(t *testing.T) {
	beforeGoroutines := runtime.NumGoroutine()

	block := make(chan struct{})
	var started atomic.Int64
	pool := NewShadowPool(2, 4, func(ctx context.Context, job ShadowJob) {
		started.Add(1)
		select {
		case <-block:
		case <-ctx.Done():
		}
	})

	// Submit burst of 50 jobs into a queue of capacity 4 with 2 blocked workers.
	accepted := 0
	dropped := 0
	for i := 0; i < 50; i++ {
		if pool.Submit(ShadowJob{}) {
			accepted++
		} else {
			dropped++
		}
	}

	if dropped == 0 {
		t.Fatalf("expected backpressure drops under burst load (accepted=%d, dropped=%d)", accepted, dropped)
	}
	if int(pool.Dropped()) != dropped {
		t.Fatalf("pool dropped counter mismatch: %d vs %d", pool.Dropped(), dropped)
	}

	// Unblock workers and cleanly shut down.
	close(block)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := pool.Shutdown(ctx); err != nil {
		t.Fatalf("pool shutdown failed: %v", err)
	}

	if int(pool.Processed()) != accepted {
		t.Fatalf("expected all %d accepted jobs processed, got %d", accepted, pool.Processed())
	}

	// Give runtime scheduler a brief tick to park exited worker goroutines.
	time.Sleep(20 * time.Millisecond)
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > beforeGoroutines+2 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", beforeGoroutines, afterGoroutines)
	}
}

func TestProxy_EndToEndLiveHTTPAndReportsEndpoint(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req domain.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var content string
		switch req.Metadata["route"] {
		case "/classify":
			content = `{"category":"billing","priority":"high","needs_human":false}`
		default:
			content = `{"invoice_id":"INV-900","vendor":"Acme","total_amount":250.5,"tax_exempt":false}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeChatResponse("gpt-4o", content, 300, 60))
	}))
	defer primary.Close()

	var invoiceCount atomic.Int64
	shadow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req domain.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var content string
		switch req.Metadata["route"] {
		case "/classify":
			content = `{"category":"billing","priority":"high","needs_human":false}`
		default:
			// Every second invoice breaks schema (string instead of number + missing tax_exempt).
			if invoiceCount.Add(1)%2 == 0 {
				content = `{"invoice_id":"INV-900","vendor":"Acme","total_amount":"$250.50"}`
			} else {
				content = `{"invoice_id":"INV-900","vendor":"Acme","total_amount":250.5,"tax_exempt":false}`
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeChatResponse("llama-8b", content, 300, 58))
	}))
	defer shadow.Close()

	cfg := domain.Config{
		WorkerCount:      8,
		QueueSize:        128,
		PrimaryTimeoutMs: 5000,
		DefaultRoute:     "/classify",
		Routes: []domain.RouteConfig{
			{
				Name:                 "/classify",
				PrimaryURL:           primary.URL,
				PrimaryModel:         "gpt-4o",
				PrimaryPricing:       domain.ModelPricing{InputCostPer1M: 2.50, OutputCostPer1M: 10.00},
				ShadowURL:            shadow.URL,
				ShadowModel:          "llama-8b",
				ShadowPricing:        domain.ModelPricing{InputCostPer1M: 0.20, OutputCostPer1M: 0.40},
				SampleRate:           1.0,
				ShadowTimeoutMs:      2000,
				MonthlyRequestVolume: 1_000_000,
				Schema: &domain.SchemaSpec{
					EnforceJSON: true,
					Fields: map[string]domain.SchemaFieldSpec{
						"category":    {Type: "string", Required: true, Enum: []string{"billing", "technical"}},
						"priority":    {Type: "string", Required: true},
						"needs_human": {Type: "boolean", Required: true},
					},
				},
			},
			{
				Name:                 "/extract-invoice",
				PrimaryURL:           primary.URL,
				PrimaryModel:         "gpt-4o",
				PrimaryPricing:       domain.ModelPricing{InputCostPer1M: 2.50, OutputCostPer1M: 10.00},
				ShadowURL:            shadow.URL,
				ShadowModel:          "llama-8b",
				ShadowPricing:        domain.ModelPricing{InputCostPer1M: 0.20, OutputCostPer1M: 0.40},
				SampleRate:           1.0,
				ShadowTimeoutMs:      2000,
				MonthlyRequestVolume: 500_000,
				Schema: &domain.SchemaSpec{
					EnforceJSON: true,
					Fields: map[string]domain.SchemaFieldSpec{
						"invoice_id":   {Type: "string", Required: true},
						"vendor":       {Type: "string", Required: true},
						"total_amount": {Type: "number", Required: true},
						"tax_exempt":   {Type: "boolean", Required: true},
					},
				},
			},
		},
	}

	srv, err := NewServer(cfg, store.New(500))
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Fire 20 concurrent requests per route.
	var wg sync.WaitGroup
	for _, routeName := range []string{"/classify", "/extract-invoice"} {
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(rn string) {
				defer wg.Done()
				body, _ := json.Marshal(domain.ChatCompletionRequest{
					Model:    "gpt-4o",
					Messages: []domain.ChatMessage{{Role: "user", Content: "test"}},
					Metadata: map[string]string{"route": rn},
				})
				req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Shadow-Route", rn)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Errorf("request failed: %v", err)
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("expected 200, got %d", resp.StatusCode)
				}
			}(routeName)
		}
	}
	wg.Wait()

	// Drain shadow evaluations cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}

	// Query /health and /v1/reports over HTTP.
	healthResp, err := http.Get(ts.URL + "/health")
	if err != nil || healthResp.StatusCode != http.StatusOK {
		t.Fatalf("health check failed: err=%v", err)
	}
	_ = healthResp.Body.Close()

	repResp, err := http.Get(ts.URL + "/v1/reports")
	if err != nil {
		t.Fatalf("reports request failed: %v", err)
	}
	defer repResp.Body.Close()

	var bundle domain.MigrationReportBundle
	if err := json.NewDecoder(repResp.Body).Decode(&bundle); err != nil {
		t.Fatalf("decode report bundle failed: %v", err)
	}

	if bundle.TotalRequests != 40 {
		t.Fatalf("expected 40 total requests, got %d", bundle.TotalRequests)
	}

	byRoute := make(map[string]domain.RouteMigrationReport)
	for _, r := range bundle.Routes {
		byRoute[r.Route] = r
	}

	if byRoute["/classify"].Recommendation != domain.RecommendationMigrate {
		t.Fatalf("expected /classify MIGRATE, got %s (%s)", byRoute["/classify"].Recommendation, byRoute["/classify"].Rationale)
	}
	if byRoute["/extract-invoice"].Recommendation != domain.RecommendationHold {
		t.Fatalf("expected /extract-invoice HOLD, got %s (%s)", byRoute["/extract-invoice"].Recommendation, byRoute["/extract-invoice"].Rationale)
	}
	if byRoute["/extract-invoice"].SchemaRegressionRate < 0.45 {
		t.Fatalf("expected ~50%% schema regression on /extract-invoice, got %.2f", byRoute["/extract-invoice"].SchemaRegressionRate)
	}
}

func TestRouteMatcher_Precedence(t *testing.T) {
	cfg := domain.Config{
		DefaultRoute: "/summarize",
		Routes: []domain.RouteConfig{
			{Name: "/summarize", PrimaryURL: "http://primary-a", PrimaryModel: "gpt-4o"},
			{Name: "/classify", PrimaryURL: "http://primary-b", PrimaryModel: "gpt-4o-mini"},
			{Name: "/extract-invoice", PrimaryURL: "http://primary-c", PrimaryModel: "gpt-4.1"},
		},
	}
	m, err := NewRouteMatcher(cfg)
	if err != nil {
		t.Fatalf("NewRouteMatcher failed: %v", err)
	}

	reqHTTP := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqHTTP.Header.Set("X-Shadow-Route", "/classify")
	chatReq := domain.ChatCompletionRequest{
		Model:    "gpt-4.1",
		Metadata: map[string]string{"route": "/summarize"},
	}

	// Path param beats header.
	got, ok := m.Match(reqHTTP, chatReq, "extract-invoice")
	if !ok || got.Name != "/extract-invoice" {
		t.Fatalf("expected path param to win, got %q", got.Name)
	}
	// Header beats metadata and model.
	got, ok = m.Match(reqHTTP, chatReq, "")
	if !ok || got.Name != "/classify" {
		t.Fatalf("expected header to win, got %q", got.Name)
	}
	// Metadata beats model.
	reqHTTP.Header.Del("X-Shadow-Route")
	got, ok = m.Match(reqHTTP, chatReq, "")
	if !ok || got.Name != "/summarize" {
		t.Fatalf("expected metadata.route to win, got %q", got.Name)
	}
	// Model beats default.
	chatReq.Metadata = nil
	got, ok = m.Match(reqHTTP, chatReq, "")
	if !ok || got.Name != "/extract-invoice" {
		t.Fatalf("expected primary model match to win, got %q", got.Name)
	}
}
