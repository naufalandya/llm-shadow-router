package evaluator

import (
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
)

var refusalPhrases = []string{
	"i cannot",
	"i can't",
	"i am unable to",
	"i'm unable to",
	"as an ai",
	"i apologize, but i cannot",
	"sorry, i can't",
	"sorry, i cannot",
	"cannot fulfill this request",
	"cannot assist with",
	"i must decline",
}

// Tokenize splits text into lowercase alphanumeric tokens.
func Tokenize(text string) []string {
	var tokens []string
	var buf strings.Builder

	flush := func() {
		if buf.Len() > 0 {
			tokens = append(tokens, buf.String())
			buf.Reset()
		}
	}

	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

// CosineSimilarityNGram computes cosine similarity over normalized unigram + bigram term vectors.
func CosineSimilarityNGram(a, b string) float64 {
	ta := Tokenize(a)
	tb := Tokenize(b)

	if len(ta) == 0 && len(tb) == 0 {
		return 1.0
	}
	if len(ta) == 0 || len(tb) == 0 {
		return 0.0
	}

	va := buildNGramVector(ta)
	vb := buildNGramVector(tb)

	var dot, normA, normB float64
	for k, wa := range va {
		normA += wa * wa
		if wb, ok := vb[k]; ok {
			dot += wa * wb
		}
	}
	for _, wb := range vb {
		normB += wb * wb
	}

	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 0.0
	}
	sim := dot / denom
	if sim > 1.0 {
		sim = 1.0
	}
	if sim < 0.0 {
		sim = 0.0
	}
	return sim
}

func buildNGramVector(tokens []string) map[string]float64 {
	vec := make(map[string]float64, len(tokens)*2)
	for i, tok := range tokens {
		vec["1:"+tok] += 1.0
		if i+1 < len(tokens) {
			vec["2:"+tok+"_"+tokens[i+1]] += 0.5
		}
	}
	return vec
}

// ComputeLengthRatio returns shadow/primary character length ratio.
func ComputeLengthRatio(primary, shadow string) float64 {
	pLen := len([]rune(strings.TrimSpace(primary)))
	sLen := len([]rune(strings.TrimSpace(shadow)))
	if pLen == 0 && sLen == 0 {
		return 1.0
	}
	if pLen == 0 {
		return float64(sLen)
	}
	return float64(sLen) / float64(pLen)
}

// DetectRefusal checks whether an LLM output exhibits a standard refusal pattern.
func DetectRefusal(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	for _, phrase := range refusalPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// EvaluatePair runs schema compliance, semantic similarity, refusal drift, key parity,
// and FinOps unit-cost calculations on a primary/shadow response pair.
func EvaluatePair(
	route domain.RouteConfig,
	req domain.ChatCompletionRequest,
	primaryResp domain.ChatCompletionResponse,
	shadowResp domain.ChatCompletionResponse,
	primaryStatus int,
	shadowStatus int,
	shadowErr string,
	primaryLatencyUs int64,
	shadowLatencyUs int64,
	proxyOverheadUs int64,
) domain.ShadowComparison {
	cmp := domain.ShadowComparison{
		Timestamp:        time.Now().UTC(),
		Route:            route.Name,
		PrimaryLatencyUs: primaryLatencyUs,
		ShadowLatencyUs:  shadowLatencyUs,
		ProxyOverheadUs:  proxyOverheadUs,
		PrimaryStatus:    primaryStatus,
		ShadowStatus:     shadowStatus,
		ShadowError:      shadowErr,
		PrimaryUsage:     primaryResp.Usage,
		ShadowUsage:      shadowResp.Usage,
		KeyParityScore:   -1,
		PrimaryCostUSD:   CalculateRequestCost(primaryResp.Usage, route.PrimaryPricing),
	}

	schemaSpec := EffectiveSchema(route.Schema, req.ResponseFormat)
	primaryText := primaryResp.FirstContent()
	cmp.PrimarySchema = ValidateSchema(primaryText, schemaSpec)

	if shadowErr != "" || shadowStatus < 200 || shadowStatus >= 300 {
		if schemaSpec != nil && (schemaSpec.EnforceJSON || len(schemaSpec.Fields) > 0) {
			cmp.ShadowSchema = domain.SchemaValidationResult{Checked: true, Valid: false}
		}
		return cmp
	}

	shadowText := shadowResp.FirstContent()
	cmp.ShadowSchema = ValidateSchema(shadowText, schemaSpec)
	cmp.SemanticAgreement = CosineSimilarityNGram(primaryText, shadowText)
	cmp.LengthRatio = ComputeLengthRatio(primaryText, shadowText)
	cmp.KeyParityScore = ComputeKeyParity(primaryText, shadowText)
	cmp.RefusalMismatch = DetectRefusal(primaryText) != DetectRefusal(shadowText)
	cmp.ShadowCostUSD = CalculateRequestCost(shadowResp.Usage, route.ShadowPricing)

	return cmp
}
