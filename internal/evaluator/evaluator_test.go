package evaluator

import (
	"math"
	"testing"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
)

func TestValidateSchema_CatchesMissingWrongTypeAndMalformed(t *testing.T) {
	spec := &domain.SchemaSpec{
		EnforceJSON: true,
		Fields: map[string]domain.SchemaFieldSpec{
			"invoice_id":      {Type: "string", Required: true},
			"total_amount":    {Type: "number", Required: true},
			"line_item_count": {Type: "integer", Required: true},
			"tax_exempt":      {Type: "boolean", Required: true},
			"currency":        {Type: "string", Required: true, Enum: []string{"USD", "EUR"}},
		},
	}

	t.Run("valid json object", func(t *testing.T) {
		payload := `{"invoice_id":"INV-101","total_amount":1420.50,"line_item_count":4,"tax_exempt":false,"currency":"USD"}`
		res := ValidateSchema(payload, spec)
		if !res.Checked || !res.Valid {
			t.Fatalf("expected valid schema result, got %+v", res)
		}
	})

	t.Run("malformed json wrapped in markdown", func(t *testing.T) {
		payload := "```json\n{\"invoice_id\":\"INV-101\"}\n```"
		res := ValidateSchema(payload, spec)
		if !res.Checked || res.Valid || !res.MalformedJSON {
			t.Fatalf("expected malformed JSON failure, got %+v", res)
		}
	})

	t.Run("missing key wrong type and enum violation", func(t *testing.T) {
		payload := `{"invoice_id":"INV-101","total_amount":"$1,420.50","line_item_count":4.5,"currency":"JPY"}`
		res := ValidateSchema(payload, spec)
		if res.Valid {
			t.Fatalf("expected invalid result, got %+v", res)
		}
		if len(res.MissingKeys) != 1 || res.MissingKeys[0] != "tax_exempt" {
			t.Fatalf("expected missing tax_exempt, got %v", res.MissingKeys)
		}
		if len(res.TypeMismatches) != 2 {
			t.Fatalf("expected 2 type mismatches (total_amount string, line_item_count float), got %v", res.TypeMismatches)
		}
		if len(res.EnumViolations) != 1 {
			t.Fatalf("expected 1 enum violation for JPY, got %v", res.EnumViolations)
		}
	})
}

func TestSchemaFromResponseFormat_OpenAIJSONSchema(t *testing.T) {
	rf := &domain.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &domain.JSONSchemaFormat{
			Name: "ticket_classification",
			Schema: map[string]any{
				"type":     "object",
				"required": []any{"category", "priority"},
				"properties": map[string]any{
					"category": map[string]any{
						"type": "string",
						"enum": []any{"billing", "technical"},
					},
					"priority": map[string]any{
						"type": "string",
					},
				},
			},
		},
	}

	spec := EffectiveSchema(nil, rf)
	if spec == nil || !spec.EnforceJSON || len(spec.Fields) != 2 {
		t.Fatalf("unexpected extracted schema: %+v", spec)
	}

	res := ValidateSchema(`{"category":"invalid","priority":"high"}`, spec)
	if res.Valid || len(res.EnumViolations) != 1 {
		t.Fatalf("expected enum violation from response_format schema, got %+v", res)
	}
}

func TestCosineSimilarityAndRefusalAndKeyParity(t *testing.T) {
	simHigh := CosineSimilarityNGram(
		"The database failover completed in 42 seconds after primary disk saturation.",
		"Database failover finished in 42 seconds following primary disk saturation.",
	)
	if simHigh < 0.70 {
		t.Fatalf("expected high cosine similarity, got %.3f", simHigh)
	}

	simLow := CosineSimilarityNGram(
		"The database failover completed in 42 seconds.",
		"I apologize, but I cannot assist with this request.",
	)
	if simLow > 0.25 {
		t.Fatalf("expected low cosine similarity, got %.3f", simLow)
	}

	if !DetectRefusal("I apologize, but I cannot fulfill this request.") {
		t.Fatalf("expected refusal detection")
	}
	if DetectRefusal(`{"category":"billing","priority":"high","needs_human":false}`) {
		t.Fatalf("unexpected refusal detection on clean JSON")
	}

	parityFull := ComputeKeyParity(`{"a":1,"b":{"c":2}}`, `{"a":9,"b":{"c":3}}`)
	if math.Abs(parityFull-1.0) > 1e-9 {
		t.Fatalf("expected key parity 1.0, got %.3f", parityFull)
	}

	parityPartial := ComputeKeyParity(`{"a":1,"b":2}`, `{"a":1,"c":3}`)
	if math.Abs(parityPartial-(1.0/3.0)) > 1e-9 {
		t.Fatalf("expected key parity 0.333, got %.3f", parityPartial)
	}
}

func TestFinOpsCostAndSavingsMath(t *testing.T) {
	// Frontier API pricing: $2.50 / 1M input, $10.00 / 1M output.
	primaryPricing := domain.ModelPricing{
		ModelName:       "gpt-4o",
		InputCostPer1M:  2.50,
		OutputCostPer1M: 10.00,
	}
	usage := domain.Usage{
		PromptTokens:     1000,
		CompletionTokens: 500,
		TotalTokens:      1500,
	}

	// Expected: (1000/1e6)*2.50 + (500/1e6)*10.00 = 0.0025 + 0.0050 = 0.0075 USD.
	primaryCost := CalculateRequestCost(usage, primaryPricing)
	if math.Abs(primaryCost-0.0075) > 1e-9 {
		t.Fatalf("expected primary cost 0.0075, got %.9f", primaryCost)
	}

	// Self-hosted GPU amortization: $3.60/hr at 2500 tok/s = 9,000,000 tok/hr = $0.40 / 1M tokens.
	shadowPricing := domain.ModelPricing{
		ModelName:              "llama-3.1-8b-fp8",
		SelfHostedGPUHourlyUSD: 3.60,
		EstimatedTokensPerSec:  2500,
	}
	if math.Abs(shadowPricing.EffectiveInputCostPer1M()-0.40) > 1e-9 {
		t.Fatalf("expected amortized $0.40/1M, got %.6f", shadowPricing.EffectiveInputCostPer1M())
	}

	// Expected: (1500/1e6)*0.40 = 0.0006 USD.
	shadowCost := CalculateRequestCost(usage, shadowPricing)
	if math.Abs(shadowCost-0.0006) > 1e-9 {
		t.Fatalf("expected shadow cost 0.0006, got %.9f", shadowCost)
	}

	// Projected over 1,000,000 monthly requests from 100 observed samples:
	monthlyPrimary := ProjectMonthlySpend(primaryCost*100, 100, 1_000_000)
	monthlyShadow := ProjectMonthlySpend(shadowCost*100, 100, 1_000_000)
	savings := monthlyPrimary - monthlyShadow
	if math.Abs(monthlyPrimary-7500.0) > 1e-6 || math.Abs(monthlyShadow-600.0) > 1e-6 || math.Abs(savings-6900.0) > 1e-6 {
		t.Fatalf("unexpected monthly projections: primary=%.2f shadow=%.2f savings=%.2f", monthlyPrimary, monthlyShadow, savings)
	}
}

func TestDecideMigration_DecisionMatrix(t *testing.T) {
	tests := []struct {
		name   string
		report domain.RouteMigrationReport
		want   domain.MigrationRecommendation
	}{
		{
			name: "summarize ready to migrate",
			report: domain.RouteMigrationReport{
				Route:                "/summarize",
				EvaluatedRequests:    100,
				SchemaRegressionRate: 0.0,
				AvgSemanticAgreement: 0.91,
				RefusalMismatchRate:  0.0,
				ShadowErrorRate:      0.0,
			},
			want: domain.RecommendationMigrate,
		},
		{
			name: "classify ready to migrate at boundary",
			report: domain.RouteMigrationReport{
				Route:                "/classify",
				EvaluatedRequests:    100,
				SchemaRegressionRate: 0.01,
				AvgSemanticAgreement: 0.85,
				RefusalMismatchRate:  0.01,
				ShadowErrorRate:      0.01,
			},
			want: domain.RecommendationMigrate,
		},
		{
			name: "borderline agreement triggers canary only",
			report: domain.RouteMigrationReport{
				Route:                "/rewrite",
				EvaluatedRequests:    100,
				SchemaRegressionRate: 0.0,
				AvgSemanticAgreement: 0.79,
				RefusalMismatchRate:  0.0,
				ShadowErrorRate:      0.0,
			},
			want: domain.RecommendationCanaryOnly,
		},
		{
			name: "extract-invoice high schema regression triggers hold",
			report: domain.RouteMigrationReport{
				Route:                "/extract-invoice",
				EvaluatedRequests:    100,
				SchemaRegressionRate: 0.16,
				AvgSemanticAgreement: 0.88,
				RefusalMismatchRate:  0.0,
				ShadowErrorRate:      0.0,
			},
			want: domain.RecommendationHold,
		},
		{
			name: "refusal drift triggers hold",
			report: domain.RouteMigrationReport{
				Route:                "/support-chat",
				EvaluatedRequests:    100,
				SchemaRegressionRate: 0.0,
				AvgSemanticAgreement: 0.90,
				RefusalMismatchRate:  0.04,
				ShadowErrorRate:      0.0,
			},
			want: domain.RecommendationHold,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := tc.report
			DecideMigration(&rep)
			if rep.Recommendation != tc.want {
				t.Fatalf("got %s, want %s (rationale: %s)", rep.Recommendation, tc.want, rep.Rationale)
			}
			if rep.Rationale == "" {
				t.Fatalf("expected non-empty rationale")
			}
		})
	}
}

func TestEvaluatePair_EndToEndComparison(t *testing.T) {
	route := domain.RouteConfig{
		Name:           "/extract-invoice",
		PrimaryPricing: domain.ModelPricing{InputCostPer1M: 2.50, OutputCostPer1M: 10.00},
		ShadowPricing:  domain.ModelPricing{InputCostPer1M: 0.25, OutputCostPer1M: 0.50},
		Schema: &domain.SchemaSpec{
			EnforceJSON: true,
			Fields: map[string]domain.SchemaFieldSpec{
				"invoice_id":   {Type: "string", Required: true},
				"total_amount": {Type: "number", Required: true},
			},
		},
	}

	req := domain.ChatCompletionRequest{Model: "gpt-4o"}
	primaryResp := domain.ChatCompletionResponse{
		Choices: []domain.Choice{{Message: domain.ChatMessage{Role: "assistant", Content: `{"invoice_id":"INV-1","total_amount":99.5}`}}},
		Usage:   domain.Usage{PromptTokens: 500, CompletionTokens: 100, TotalTokens: 600},
	}
	shadowResp := domain.ChatCompletionResponse{
		Choices: []domain.Choice{{Message: domain.ChatMessage{Role: "assistant", Content: `{"invoice_id":"INV-1","total_amount":"$99.50"}`}}},
		Usage:   domain.Usage{PromptTokens: 500, CompletionTokens: 100, TotalTokens: 600},
	}

	cmp := EvaluatePair(route, req, primaryResp, shadowResp, 200, 200, "", 25000, 10000, 180)
	if !cmp.PrimarySchema.Valid || cmp.ShadowSchema.Valid {
		t.Fatalf("expected primary valid and shadow invalid, got primary=%+v shadow=%+v", cmp.PrimarySchema, cmp.ShadowSchema)
	}
	if cmp.KeyParityScore != 1.0 {
		t.Fatalf("expected key parity 1.0, got %.3f", cmp.KeyParityScore)
	}
	if cmp.PrimaryCostUSD <= cmp.ShadowCostUSD {
		t.Fatalf("expected primary cost > shadow cost, got %.6f vs %.6f", cmp.PrimaryCostUSD, cmp.ShadowCostUSD)
	}
}
