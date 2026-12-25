package evaluator

import (
	"fmt"
	"strings"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
)

// CalculateRequestCost computes exact USD spend for a single completion based on token usage.
func CalculateRequestCost(usage domain.Usage, pricing domain.ModelPricing) float64 {
	inputUSD := (float64(usage.PromptTokens) / 1_000_000.0) * pricing.EffectiveInputCostPer1M()
	outputUSD := (float64(usage.CompletionTokens) / 1_000_000.0) * pricing.EffectiveOutputCostPer1M()
	return inputUSD + outputUSD
}

// ProjectMonthlySpend extrapolates observed per-request average spend to monthly traffic volume.
func ProjectMonthlySpend(observedCost float64, sampleCount int64, monthlyVolume int64) float64 {
	if sampleCount <= 0 || monthlyVolume <= 0 {
		return 0
	}
	avgCostPerReq := observedCost / float64(sampleCount)
	return avgCostPerReq * float64(monthlyVolume)
}

// DecideMigration populates Recommendation and Rationale on a RouteMigrationReport
// using strict production safety gates for schema regression, semantic agreement,
// refusal drift, and shadow error rate.
func DecideMigration(r *domain.RouteMigrationReport) {
	if r.EvaluatedRequests == 0 {
		r.Recommendation = domain.RecommendationHold
		r.Rationale = "Insufficient shadow samples evaluated (0 completed comparisons)."
		return
	}

	var holdReasons []string
	if r.ShadowErrorRate > 0.05 {
		holdReasons = append(holdReasons, fmt.Sprintf("shadow error rate %.1f%% exceeds 5.0%% gate", r.ShadowErrorRate*100))
	}
	if r.SchemaRegressionRate > 0.03 {
		holdReasons = append(holdReasons, fmt.Sprintf("schema regression %.1f%% exceeds 3.0%% gate", r.SchemaRegressionRate*100))
	}
	if r.RefusalMismatchRate > 0.02 {
		holdReasons = append(holdReasons, fmt.Sprintf("refusal drift %.1f%% exceeds 2.0%% gate", r.RefusalMismatchRate*100))
	}
	if r.AvgSemanticAgreement < 0.70 {
		holdReasons = append(holdReasons, fmt.Sprintf("semantic agreement %.3f below 0.70 floor", r.AvgSemanticAgreement))
	}

	if len(holdReasons) > 0 {
		r.Recommendation = domain.RecommendationHold
		r.Rationale = "Blocked: " + strings.Join(holdReasons, "; ") + "."
		return
	}

	if r.SchemaRegressionRate <= 0.01 &&
		r.AvgSemanticAgreement >= 0.85 &&
		r.RefusalMismatchRate <= 0.01 &&
		r.ShadowErrorRate <= 0.01 {
		r.Recommendation = domain.RecommendationMigrate
		r.Rationale = fmt.Sprintf(
			"Passes all gates (schema regression %.2f%% <= 1.0%%, agreement %.3f >= 0.85, refusal drift %.2f%% <= 1.0%%).",
			r.SchemaRegressionRate*100,
			r.AvgSemanticAgreement,
			r.RefusalMismatchRate*100,
		)
		return
	}

	var canaryNotes []string
	if r.SchemaRegressionRate > 0.01 {
		canaryNotes = append(canaryNotes, fmt.Sprintf("schema regression %.2f%% (target <= 1.0%%)", r.SchemaRegressionRate*100))
	}
	if r.AvgSemanticAgreement < 0.85 {
		canaryNotes = append(canaryNotes, fmt.Sprintf("agreement %.3f (target >= 0.85)", r.AvgSemanticAgreement))
	}
	if r.RefusalMismatchRate > 0.01 {
		canaryNotes = append(canaryNotes, fmt.Sprintf("refusal drift %.2f%% (target <= 1.0%%)", r.RefusalMismatchRate*100))
	}
	if r.ShadowErrorRate > 0.01 {
		canaryNotes = append(canaryNotes, fmt.Sprintf("shadow error rate %.2f%% (target <= 1.0%%)", r.ShadowErrorRate*100))
	}

	r.Recommendation = domain.RecommendationCanaryOnly
	r.Rationale = "Borderline quality; limit to narrow canary: " + strings.Join(canaryNotes, "; ") + "."
}
