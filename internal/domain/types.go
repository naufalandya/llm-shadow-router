package domain

import "time"

// MigrationRecommendation is the automated migration gate verdict for a route.
type MigrationRecommendation string

const (
	RecommendationMigrate    MigrationRecommendation = "MIGRATE"
	RecommendationCanaryOnly MigrationRecommendation = "CANARY_ONLY"
	RecommendationHold       MigrationRecommendation = "HOLD"
)

// ModelPricing defines token-level API pricing or amortized self-hosted GPU cost.
type ModelPricing struct {
	ModelName              string  `json:"model_name"`
	InputCostPer1M         float64 `json:"input_cost_per_1m,omitempty"`
	OutputCostPer1M        float64 `json:"output_cost_per_1m,omitempty"`
	SelfHostedGPUHourlyUSD float64 `json:"self_hosted_gpu_hourly_usd,omitempty"`
	EstimatedTokensPerSec  float64 `json:"estimated_tokens_per_sec,omitempty"`
}

// EffectiveInputCostPer1M returns USD per 1M input tokens, falling back to
// amortized self-hosted GPU cost when explicit API pricing is unset.
func (p ModelPricing) EffectiveInputCostPer1M() float64 {
	if p.InputCostPer1M > 0 {
		return p.InputCostPer1M
	}
	return p.amortizedSelfHostedCostPer1M()
}

// EffectiveOutputCostPer1M returns USD per 1M output tokens, falling back to
// amortized self-hosted GPU cost when explicit API pricing is unset.
func (p ModelPricing) EffectiveOutputCostPer1M() float64 {
	if p.OutputCostPer1M > 0 {
		return p.OutputCostPer1M
	}
	return p.amortizedSelfHostedCostPer1M()
}

func (p ModelPricing) amortizedSelfHostedCostPer1M() float64 {
	if p.SelfHostedGPUHourlyUSD <= 0 || p.EstimatedTokensPerSec <= 0 {
		return 0
	}
	tokensPerHour := p.EstimatedTokensPerSec * 3600.0
	return (p.SelfHostedGPUHourlyUSD / tokensPerHour) * 1_000_000.0
}

// SchemaFieldSpec describes a single expected JSON field in model output.
type SchemaFieldSpec struct {
	Type     string   `json:"type"`
	Required bool     `json:"required"`
	Enum     []string `json:"enum,omitempty"`
}

// SchemaSpec defines route-level JSON structural compliance constraints.
type SchemaSpec struct {
	EnforceJSON bool                       `json:"enforce_json"`
	Fields      map[string]SchemaFieldSpec `json:"fields,omitempty"`
}

// RouteConfig binds a logical endpoint to primary and shadow LLM upstreams.
type RouteConfig struct {
	Name                 string       `json:"name"`
	PrimaryURL           string       `json:"primary_url"`
	PrimaryModel         string       `json:"primary_model"`
	PrimaryAPIKey        string       `json:"primary_api_key,omitempty"`
	PrimaryPricing       ModelPricing `json:"primary_pricing"`
	ShadowURL            string       `json:"shadow_url"`
	ShadowModel          string       `json:"shadow_model"`
	ShadowAPIKey         string       `json:"shadow_api_key,omitempty"`
	ShadowPricing        ModelPricing `json:"shadow_pricing"`
	SampleRate           float64      `json:"sample_rate"`
	ShadowTimeoutMs      int          `json:"shadow_timeout_ms"`
	MonthlyRequestVolume int64        `json:"monthly_request_volume"`
	Schema               *SchemaSpec  `json:"schema,omitempty"`
}

// Config is the top-level server configuration.
type Config struct {
	ListenAddr       string        `json:"listen_addr"`
	WorkerCount      int           `json:"worker_count"`
	QueueSize        int           `json:"queue_size"`
	PrimaryTimeoutMs int           `json:"primary_timeout_ms"`
	DefaultRoute     string        `json:"default_route"`
	Routes           []RouteConfig `json:"routes"`
}

// ChatMessage represents a single OpenAI chat message.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// JSONSchemaFormat represents OpenAI's response_format.json_schema payload.
type JSONSchemaFormat struct {
	Name   string         `json:"name,omitempty"`
	Strict bool           `json:"strict,omitempty"`
	Schema map[string]any `json:"schema,omitempty"`
}

// ResponseFormat mirrors OpenAI's response_format field.
type ResponseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *JSONSchemaFormat `json:"json_schema,omitempty"`
}

// ChatCompletionRequest is an OpenAI-compatible chat completion request.
type ChatCompletionRequest struct {
	Model          string            `json:"model"`
	Messages       []ChatMessage     `json:"messages"`
	Temperature    *float64          `json:"temperature,omitempty"`
	MaxTokens      *int              `json:"max_tokens,omitempty"`
	ResponseFormat *ResponseFormat   `json:"response_format,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

// Usage mirrors OpenAI's token accounting object.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Choice represents a single completion choice.
type Choice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason,omitempty"`
}

// ChatCompletionResponse is an OpenAI-compatible chat completion response.
type ChatCompletionResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage"`
}

// FirstContent extracts the primary assistant message content if present.
func (r ChatCompletionResponse) FirstContent() string {
	if len(r.Choices) == 0 {
		return ""
	}
	return r.Choices[0].Message.Content
}

// SchemaValidationResult captures structural compliance check results.
type SchemaValidationResult struct {
	Checked        bool     `json:"checked"`
	Valid          bool     `json:"valid"`
	MalformedJSON  bool     `json:"malformed_json,omitempty"`
	MissingKeys    []string `json:"missing_keys,omitempty"`
	TypeMismatches []string `json:"type_mismatches,omitempty"`
	EnumViolations []string `json:"enum_violations,omitempty"`
}

// ShadowComparison holds the full per-request evaluation between primary and shadow.
type ShadowComparison struct {
	Timestamp         time.Time              `json:"timestamp"`
	Route             string                 `json:"route"`
	PrimaryLatencyUs  int64                  `json:"primary_latency_us"`
	ShadowLatencyUs   int64                  `json:"shadow_latency_us"`
	ProxyOverheadUs   int64                  `json:"proxy_overhead_us"`
	PrimaryStatus     int                    `json:"primary_status"`
	ShadowStatus      int                    `json:"shadow_status"`
	ShadowError       string                 `json:"shadow_error,omitempty"`
	PrimaryUsage      Usage                  `json:"primary_usage"`
	ShadowUsage       Usage                  `json:"shadow_usage"`
	PrimarySchema     SchemaValidationResult `json:"primary_schema"`
	ShadowSchema      SchemaValidationResult `json:"shadow_schema"`
	SemanticAgreement float64                `json:"semantic_agreement"`
	LengthRatio       float64                `json:"length_ratio"`
	KeyParityScore    float64                `json:"key_parity_score"`
	RefusalMismatch   bool                   `json:"refusal_mismatch"`
	PrimaryCostUSD    float64                `json:"primary_cost_usd"`
	ShadowCostUSD     float64                `json:"shadow_cost_usd"`
}

// LatencyPercentiles reports upstream latency percentiles in milliseconds.
type LatencyPercentiles struct {
	Count  int     `json:"count"`
	P50Ms  float64 `json:"p50_ms"`
	P95Ms  float64 `json:"p95_ms"`
	P99Ms  float64 `json:"p99_ms"`
	MeanMs float64 `json:"mean_ms"`
}

// OverheadPercentiles reports pure proxy overhead percentiles in microseconds.
type OverheadPercentiles struct {
	Count  int     `json:"count"`
	P50Us  float64 `json:"p50_us"`
	P95Us  float64 `json:"p95_us"`
	P99Us  float64 `json:"p99_us"`
	MeanUs float64 `json:"mean_us"`
}

// RouteMigrationReport aggregates quality, latency, and FinOps metrics for one route.
type RouteMigrationReport struct {
	Route                      string                  `json:"route"`
	PrimaryModel               string                  `json:"primary_model"`
	ShadowModel                string                  `json:"shadow_model"`
	TotalRequests              int64                   `json:"total_requests"`
	SampledRequests            int64                   `json:"sampled_requests"`
	EvaluatedRequests          int64                   `json:"evaluated_requests"`
	DroppedShadowRequests      int64                   `json:"dropped_shadow_requests"`
	ShadowErrorCount           int64                   `json:"shadow_error_count"`
	ShadowErrorRate            float64                 `json:"shadow_error_rate"`
	PrimaryLatency             LatencyPercentiles      `json:"primary_latency"`
	ShadowLatency              LatencyPercentiles      `json:"shadow_latency"`
	ProxyOverhead              OverheadPercentiles     `json:"proxy_overhead"`
	SchemaCheckedRequests      int64                   `json:"schema_checked_requests"`
	PrimarySchemaPassRate      float64                 `json:"primary_schema_pass_rate"`
	ShadowSchemaPassRate       float64                 `json:"shadow_schema_pass_rate"`
	SchemaRegressionRate       float64                 `json:"schema_regression_rate"`
	AvgSemanticAgreement       float64                 `json:"avg_semantic_agreement"`
	AvgLengthRatio             float64                 `json:"avg_length_ratio"`
	AvgKeyParity               float64                 `json:"avg_key_parity"`
	RefusalMismatchRate        float64                 `json:"refusal_mismatch_rate"`
	ObservedPrimaryCostUSD     float64                 `json:"observed_primary_cost_usd"`
	ObservedShadowCostUSD      float64                 `json:"observed_shadow_cost_usd"`
	MonthlyRequestVolume       int64                   `json:"monthly_request_volume"`
	ProjectedMonthlyPrimaryUSD float64                 `json:"projected_monthly_primary_usd"`
	ProjectedMonthlyShadowUSD  float64                 `json:"projected_monthly_shadow_usd"`
	ProjectedMonthlySavingsUSD float64                 `json:"projected_monthly_savings_usd"`
	SavingsPercent             float64                 `json:"savings_percent"`
	Recommendation             MigrationRecommendation `json:"recommendation"`
	Rationale                  string                  `json:"rationale"`
}

// MigrationReportBundle is the top-level report returned by /v1/reports and benchmark runs.
type MigrationReportBundle struct {
	GeneratedAt                     time.Time              `json:"generated_at"`
	TotalRequests                   int64                  `json:"total_requests"`
	TotalDroppedShadow              int64                  `json:"total_dropped_shadow"`
	GlobalProxyOverhead             OverheadPercentiles    `json:"global_proxy_overhead"`
	TotalProjectedMonthlySavingsUSD float64                `json:"total_projected_monthly_savings_usd"`
	Routes                          []RouteMigrationReport `json:"routes"`
}
