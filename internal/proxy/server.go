package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
	"github.com/naufalandya/llm-shadow-router/internal/evaluator"
	"github.com/naufalandya/llm-shadow-router/internal/store"
)

const (
	maxRequestBodyBytes  = 10 << 20 // 10 MiB
	maxResponseBodyBytes = 10 << 20 // 10 MiB
)

// Server is a zero-blocking OpenAI-compatible HTTP reverse proxy with asynchronous shadow replay.
type Server struct {
	cfg           domain.Config
	matcher       *RouteMatcher
	store         *store.MetricsStore
	pool          *ShadowPool
	primaryClient *http.Client
	shadowClient  *http.Client
	mux           *http.ServeMux
	startedAt     time.Time
}

// NewServer initializes the reverse proxy, isolated HTTP connection pools, and shadow worker pool.
func NewServer(cfg domain.Config, metricsStore *store.MetricsStore) (*Server, error) {
	matcher, err := NewRouteMatcher(cfg)
	if err != nil {
		return nil, err
	}
	if metricsStore == nil {
		metricsStore = store.New(10000)
	}

	primaryTimeout := time.Duration(cfg.PrimaryTimeoutMs) * time.Millisecond
	if primaryTimeout <= 0 {
		primaryTimeout = 30 * time.Second
	}

	newTransport := func() *http.Transport {
		return &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 128,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		}
	}

	s := &Server{
		cfg:     cfg,
		matcher: matcher,
		store:   metricsStore,
		primaryClient: &http.Client{
			Transport: newTransport(),
			Timeout:   primaryTimeout,
		},
		shadowClient: &http.Client{
			Transport: newTransport(),
		},
		mux:       http.NewServeMux(),
		startedAt: time.Now().UTC(),
	}

	s.pool = NewShadowPool(cfg.WorkerCount, cfg.QueueSize, s.executeShadowJob)

	s.mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		s.handleChatCompletions(w, r, "")
	})
	s.mux.HandleFunc("POST /v1/routes/{route}/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		s.handleChatCompletions(w, r, r.PathValue("route"))
	})
	s.mux.HandleFunc("GET /v1/reports", s.handleReports)
	s.mux.HandleFunc("GET /health", s.handleHealth)

	return s, nil
}

// ServeHTTP delegates to the internal ServeMux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Shutdown drains asynchronous shadow workers and closes idle upstream connections.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.pool.Shutdown(ctx)
	s.primaryClient.CloseIdleConnections()
	s.shadowClient.CloseIdleConnections()
	return err
}

// Pool exposes the underlying ShadowPool for inspection in tests and benchmarks.
func (s *Server) Pool() *ShadowPool {
	return s.pool
}

// Store exposes the underlying MetricsStore.
func (s *Server) Store() *store.MetricsStore {
	return s.store
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	resp := map[string]any{
		"status":         "ok",
		"uptime_seconds": int64(time.Since(s.startedAt).Seconds()),
		"routes":         len(s.matcher.Routes()),
		"shadow_queue": map[string]any{
			"depth":     s.pool.QueueDepth(),
			"capacity":  s.pool.QueueCapacity(),
			"processed": s.pool.Processed(),
			"dropped":   s.pool.Dropped(),
		},
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleReports(w http.ResponseWriter, _ *http.Request) {
	bundle := s.store.BuildReport(s.matcher.Routes())
	writeJSON(w, http.StatusOK, bundle)
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request, pathRoute string) {
	reqStart := time.Now()

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(rawBody) > maxRequestBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 10 MiB limit")
		return
	}

	var parsedReq domain.ChatCompletionRequest
	if err := json.Unmarshal(rawBody, &parsedReq); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON chat completion payload")
		return
	}

	route, ok := s.matcher.Match(r, parsedReq, pathRoute)
	if !ok {
		writeError(w, http.StatusNotFound, "no matching route configured")
		return
	}

	primaryBody, err := rewriteModel(rawBody, route.PrimaryModel)
	if err != nil {
		primaryBody = rawBody
	}

	upstreamReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, route.PrimaryURL, bytes.NewReader(primaryBody))
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to construct primary upstream request")
		return
	}
	upstreamReq.Header.Set("Content-Type", "application/json")
	if route.PrimaryAPIKey != "" {
		upstreamReq.Header.Set("Authorization", "Bearer "+route.PrimaryAPIKey)
	} else if auth := r.Header.Get("Authorization"); auth != "" {
		upstreamReq.Header.Set("Authorization", auth)
	}

	upstreamStart := time.Now()
	upstreamResp, err := s.primaryClient.Do(upstreamReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("primary upstream error: %v", err))
		return
	}
	defer upstreamResp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(upstreamResp.Body, maxResponseBodyBytes))
	upstreamDur := time.Since(upstreamStart)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to read primary upstream response")
		return
	}

	// Copy primary response immediately to caller before any shadow dispatch work.
	if ct := upstreamResp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.Header().Set("X-Shadow-Route", route.Name)
	w.WriteHeader(upstreamResp.StatusCode)
	_, _ = w.Write(respBody)

	totalDur := time.Since(reqStart)
	proxyOverheadUs := max((totalDur - upstreamDur).Microseconds(), 0)
	primaryLatUs := upstreamDur.Microseconds()

	sampled := route.ShadowURL != "" &&
		upstreamResp.StatusCode >= 200 &&
		upstreamResp.StatusCode < 300 &&
		shouldSample(route.SampleRate)

	s.store.RecordPrimary(route.Name, primaryLatUs, proxyOverheadUs, sampled)

	if sampled {
		job := ShadowJob{
			Route:            route,
			RawRequestBody:   rawBody,
			ParsedRequest:    parsedReq,
			AuthHeader:       r.Header.Get("Authorization"),
			PrimaryStatus:    upstreamResp.StatusCode,
			PrimaryBody:      respBody,
			PrimaryLatencyUs: primaryLatUs,
			ProxyOverheadUs:  proxyOverheadUs,
		}
		if !s.pool.Submit(job) {
			s.store.RecordShadowDropped(route.Name)
		}
	}
}

func (s *Server) executeShadowJob(poolCtx context.Context, job ShadowJob) {
	timeout := time.Duration(job.Route.ShadowTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 3 * time.Second
	}

	ctx, cancel := context.WithTimeout(poolCtx, timeout)
	defer cancel()

	var primaryResp domain.ChatCompletionResponse
	_ = json.Unmarshal(job.PrimaryBody, &primaryResp)

	shadowPayload, err := rewriteModel(job.RawRequestBody, job.Route.ShadowModel)
	if err != nil {
		shadowPayload = job.RawRequestBody
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, job.Route.ShadowURL, bytes.NewReader(shadowPayload))
	if err != nil {
		cmp := evaluator.EvaluatePair(
			job.Route, job.ParsedRequest, primaryResp, domain.ChatCompletionResponse{},
			job.PrimaryStatus, 0, fmt.Sprintf("request build failed: %v", err),
			job.PrimaryLatencyUs, 0, job.ProxyOverheadUs,
		)
		s.store.RecordComparison(cmp)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if job.Route.ShadowAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+job.Route.ShadowAPIKey)
	} else if job.AuthHeader != "" {
		req.Header.Set("Authorization", job.AuthHeader)
	}

	shadowStart := time.Now()
	resp, err := s.shadowClient.Do(req)
	if err != nil {
		shadowLatUs := time.Since(shadowStart).Microseconds()
		cmp := evaluator.EvaluatePair(
			job.Route, job.ParsedRequest, primaryResp, domain.ChatCompletionResponse{},
			job.PrimaryStatus, 0, err.Error(),
			job.PrimaryLatencyUs, shadowLatUs, job.ProxyOverheadUs,
		)
		s.store.RecordComparison(cmp)
		return
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	shadowLatUs := time.Since(shadowStart).Microseconds()
	if readErr != nil {
		cmp := evaluator.EvaluatePair(
			job.Route, job.ParsedRequest, primaryResp, domain.ChatCompletionResponse{},
			job.PrimaryStatus, resp.StatusCode, fmt.Sprintf("read error: %v", readErr),
			job.PrimaryLatencyUs, shadowLatUs, job.ProxyOverheadUs,
		)
		s.store.RecordComparison(cmp)
		return
	}

	var shadowResp domain.ChatCompletionResponse
	var shadowErr string
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		shadowErr = fmt.Sprintf("shadow upstream returned HTTP %d", resp.StatusCode)
	} else if err := json.Unmarshal(body, &shadowResp); err != nil {
		shadowErr = fmt.Sprintf("invalid shadow JSON response: %v", err)
	}

	cmp := evaluator.EvaluatePair(
		job.Route, job.ParsedRequest, primaryResp, shadowResp,
		job.PrimaryStatus, resp.StatusCode, shadowErr,
		job.PrimaryLatencyUs, shadowLatUs, job.ProxyOverheadUs,
	)
	s.store.RecordComparison(cmp)
}

func rewriteModel(rawBody []byte, targetModel string) ([]byte, error) {
	if strings.TrimSpace(targetModel) == "" {
		return rawBody, nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return nil, err
	}
	encodedModel, err := json.Marshal(targetModel)
	if err != nil {
		return nil, err
	}
	payload["model"] = encodedModel
	return json.Marshal(payload)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "proxy_error",
		},
	})
}
