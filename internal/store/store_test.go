package store

import (
	"math"
	"sync"
	"testing"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
)

func TestStore_PercentilesAndRollingWindow(t *testing.T) {
	s := New(100)
	for i := 1; i <= 100; i++ {
		// Record 1ms..100ms (1000us..100000us) and 10us..1000us overhead.
		s.RecordPrimary("/summarize", int64(i*1000), int64(i*10), true)
	}

	routes := []domain.RouteConfig{{Name: "/summarize", PrimaryModel: "gpt-4o", ShadowModel: "llama-8b"}}
	rep := s.BuildReport(routes)
	if len(rep.Routes) != 1 {
		t.Fatalf("expected 1 route, got %d", len(rep.Routes))
	}
	lat := rep.Routes[0].PrimaryLatency
	if lat.Count != 100 {
		t.Fatalf("expected count 100, got %d", lat.Count)
	}
	if math.Abs(lat.P50Ms-50.5) > 0.1 {
		t.Fatalf("expected P50 ~50.5ms, got %.2fms", lat.P50Ms)
	}
	if math.Abs(lat.P95Ms-95.05) > 0.1 {
		t.Fatalf("expected P95 ~95.05ms, got %.2fms", lat.P95Ms)
	}
	if math.Abs(lat.P99Ms-99.01) > 0.1 {
		t.Fatalf("expected P99 ~99.01ms, got %.2fms", lat.P99Ms)
	}
	if math.Abs(rep.Routes[0].ProxyOverhead.P50Us-505.0) > 1.0 {
		t.Fatalf("expected overhead P50 ~505us, got %.2fus", rep.Routes[0].ProxyOverhead.P50Us)
	}

	// Verify ring buffer overwrites oldest samples when full.
	for i := 0; i < 100; i++ {
		s.RecordPrimary("/summarize", 2000, 50, false)
	}
	rep2 := s.BuildReport(routes)
	if rep2.Routes[0].PrimaryLatency.Count != 100 {
		t.Fatalf("expected bounded count 100, got %d", rep2.Routes[0].PrimaryLatency.Count)
	}
	if math.Abs(rep2.Routes[0].PrimaryLatency.P99Ms-2.0) > 1e-6 {
		t.Fatalf("expected ring buffer overwrite to 2.0ms, got %.2fms", rep2.Routes[0].PrimaryLatency.P99Ms)
	}
}

func TestStore_ConcurrentSafety(t *testing.T) {
	s := New(500)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				s.RecordPrimary("/classify", 15000, 120, true)
				s.RecordComparison(domain.ShadowComparison{
					Route:             "/classify",
					PrimaryStatus:     200,
					ShadowStatus:      200,
					ShadowLatencyUs:   8000,
					SemanticAgreement: 0.93,
					LengthRatio:       1.0,
					KeyParityScore:    1.0,
					PrimarySchema:     domain.SchemaValidationResult{Checked: true, Valid: true},
					ShadowSchema:      domain.SchemaValidationResult{Checked: true, Valid: true},
					PrimaryCostUSD:    0.002,
					ShadowCostUSD:     0.0002,
				})
			}
		}()
	}
	wg.Wait()

	routes := []domain.RouteConfig{{
		Name:                 "/classify",
		PrimaryModel:         "gpt-4o",
		ShadowModel:          "llama-8b",
		MonthlyRequestVolume: 1_000_000,
	}}
	bundle := s.BuildReport(routes)
	r := bundle.Routes[0]
	if r.TotalRequests != 1600 || r.EvaluatedRequests != 1600 {
		t.Fatalf("expected 1600 requests/evals, got %d/%d", r.TotalRequests, r.EvaluatedRequests)
	}
	if r.Recommendation != domain.RecommendationMigrate {
		t.Fatalf("expected MIGRATE, got %s (%s)", r.Recommendation, r.Rationale)
	}
}
