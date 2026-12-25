package benchmark

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
)

func TestRunBenchmark_ProducesExpectedDecisionsAndReports(t *testing.T) {
	outDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := Run(ctx, Options{
		TotalRequests: 75,
		Concurrency:   10,
		OutDir:        outDir,
	})
	if err != nil {
		t.Fatalf("benchmark.Run failed: %v", err)
	}

	if res.Bundle.TotalRequests != 75 {
		t.Fatalf("expected 75 requests, got %d", res.Bundle.TotalRequests)
	}
	if res.Bundle.GlobalProxyOverhead.P50Us >= 2000 {
		t.Fatalf("expected proxy overhead p50 < 2000us, got %.1fus", res.Bundle.GlobalProxyOverhead.P50Us)
	}

	byRoute := make(map[string]domain.RouteMigrationReport)
	for _, r := range res.Bundle.Routes {
		byRoute[r.Route] = r
	}

	if byRoute["/summarize"].Recommendation != domain.RecommendationMigrate {
		t.Fatalf("expected /summarize MIGRATE, got %s (%s)", byRoute["/summarize"].Recommendation, byRoute["/summarize"].Rationale)
	}
	if byRoute["/classify"].Recommendation != domain.RecommendationMigrate {
		t.Fatalf("expected /classify MIGRATE, got %s (%s)", byRoute["/classify"].Recommendation, byRoute["/classify"].Rationale)
	}
	if byRoute["/extract-invoice"].Recommendation != domain.RecommendationHold {
		t.Fatalf("expected /extract-invoice HOLD, got %s (%s)", byRoute["/extract-invoice"].Recommendation, byRoute["/extract-invoice"].Rationale)
	}

	if _, err := os.Stat(res.MarkdownPath); err != nil {
		t.Fatalf("markdown report missing: %v", err)
	}
	if _, err := os.Stat(res.JSONPath); err != nil {
		t.Fatalf("json report missing: %v", err)
	}
}
