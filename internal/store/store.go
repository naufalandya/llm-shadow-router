package store

import (
	"math"
	"slices"
	"sync"
	"time"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
	"github.com/naufalandya/llm-shadow-router/internal/evaluator"
)

const defaultRingCapacity = 10000

// ringBuffer is a bounded circular buffer for int64 latency samples (microseconds).
type ringBuffer struct {
	data []int64
	cap  int
	next int
	full bool
}

func newRingBuffer(capacity int) *ringBuffer {
	if capacity <= 0 {
		capacity = defaultRingCapacity
	}
	return &ringBuffer{
		data: make([]int64, 0, capacity),
		cap:  capacity,
	}
}

func (r *ringBuffer) add(v int64) {
	if len(r.data) < r.cap {
		r.data = append(r.data, v)
		if len(r.data) == r.cap {
			r.full = true
			r.next = 0
		}
		return
	}
	r.data[r.next] = v
	r.next = (r.next + 1) % r.cap
}

func (r *ringBuffer) snapshot() []int64 {
	out := make([]int64, len(r.data))
	copy(out, r.data)
	return out
}

type routeBucket struct {
	totalRequests         int64
	sampledRequests       int64
	evaluatedRequests     int64
	droppedShadowRequests int64
	shadowErrorCount      int64

	primaryLatUs *ringBuffer
	shadowLatUs  *ringBuffer
	overheadUs   *ringBuffer

	schemaCheckedCount    int64
	primarySchemaPass     int64
	shadowSchemaPass      int64
	schemaRegressionCount int64

	successfulShadowCount int64
	sumSemanticAgreement  float64
	sumLengthRatio        float64
	sumKeyParity          float64
	keyParityCount        int64
	refusalMismatchCount  int64

	observedPrimaryCostUSD float64
	observedShadowCostUSD  float64
}

func newRouteBucket(capacity int) *routeBucket {
	return &routeBucket{
		primaryLatUs: newRingBuffer(capacity),
		shadowLatUs:  newRingBuffer(capacity),
		overheadUs:   newRingBuffer(capacity),
	}
}

// MetricsStore is a concurrency-safe rolling aggregator for latency, quality, and FinOps metrics.
type MetricsStore struct {
	mu           sync.RWMutex
	ringCapacity int
	routes       map[string]*routeBucket
	globalOverUs *ringBuffer
}

// New creates a MetricsStore with the given per-route rolling sample capacity.
func New(ringCapacity int) *MetricsStore {
	if ringCapacity <= 0 {
		ringCapacity = defaultRingCapacity
	}
	return &MetricsStore{
		ringCapacity: ringCapacity,
		routes:       make(map[string]*routeBucket),
		globalOverUs: newRingBuffer(ringCapacity * 4),
	}
}

func (s *MetricsStore) bucketLocked(route string) *routeBucket {
	b, ok := s.routes[route]
	if !ok {
		b = newRouteBucket(s.ringCapacity)
		s.routes[route] = b
	}
	return b
}

// RecordPrimary records latency and proxy overhead for a completed primary request.
func (s *MetricsStore) RecordPrimary(route string, primaryLatencyUs, proxyOverheadUs int64, sampled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b := s.bucketLocked(route)
	b.totalRequests++
	if sampled {
		b.sampledRequests++
	}
	b.primaryLatUs.add(primaryLatencyUs)
	b.overheadUs.add(proxyOverheadUs)
	s.globalOverUs.add(proxyOverheadUs)
}

// RecordShadowDropped increments the backpressure drop counter when the shadow queue is full.
func (s *MetricsStore) RecordShadowDropped(route string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b := s.bucketLocked(route)
	b.droppedShadowRequests++
}

// RecordComparison records the result of an asynchronous shadow evaluation.
func (s *MetricsStore) RecordComparison(cmp domain.ShadowComparison) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b := s.bucketLocked(cmp.Route)
	b.evaluatedRequests++
	b.observedPrimaryCostUSD += cmp.PrimaryCostUSD

	if cmp.ShadowLatencyUs > 0 {
		b.shadowLatUs.add(cmp.ShadowLatencyUs)
	}

	if cmp.PrimarySchema.Checked || cmp.ShadowSchema.Checked {
		b.schemaCheckedCount++
		if cmp.PrimarySchema.Valid {
			b.primarySchemaPass++
		}
		if cmp.ShadowSchema.Valid {
			b.shadowSchemaPass++
		}
		if cmp.PrimarySchema.Valid && !cmp.ShadowSchema.Valid {
			b.schemaRegressionCount++
		}
	}

	if cmp.ShadowError != "" || cmp.ShadowStatus < 200 || cmp.ShadowStatus >= 300 {
		b.shadowErrorCount++
		return
	}

	b.successfulShadowCount++
	b.observedShadowCostUSD += cmp.ShadowCostUSD
	b.sumSemanticAgreement += cmp.SemanticAgreement
	b.sumLengthRatio += cmp.LengthRatio
	if cmp.KeyParityScore >= 0 {
		b.sumKeyParity += cmp.KeyParityScore
		b.keyParityCount++
	}
	if cmp.RefusalMismatch {
		b.refusalMismatchCount++
	}
}

// BuildReport compiles exact rolling percentiles, FinOps projections, and migration verdicts.
func (s *MetricsStore) BuildReport(routeConfigs []domain.RouteConfig) domain.MigrationReportBundle {
	s.mu.RLock()
	defer s.mu.RUnlock()

	bundle := domain.MigrationReportBundle{
		GeneratedAt:         time.Now().UTC(),
		GlobalProxyOverhead: computeOverheadPercentiles(s.globalOverUs.snapshot()),
		Routes:              make([]domain.RouteMigrationReport, 0, len(routeConfigs)),
	}

	seen := make(map[string]bool, len(routeConfigs))
	for _, cfg := range routeConfigs {
		seen[cfg.Name] = true
		b := s.routes[cfg.Name]
		rep := buildRouteReport(cfg, b)
		bundle.TotalRequests += rep.TotalRequests
		bundle.TotalDroppedShadow += rep.DroppedShadowRequests
		if rep.Recommendation == domain.RecommendationMigrate && rep.ProjectedMonthlySavingsUSD > 0 {
			bundle.TotalProjectedMonthlySavingsUSD += rep.ProjectedMonthlySavingsUSD
		}
		bundle.Routes = append(bundle.Routes, rep)
	}

	// Include any dynamic routes observed outside static routeConfigs.
	var extraNames []string
	for name := range s.routes {
		if !seen[name] {
			extraNames = append(extraNames, name)
		}
	}
	slices.Sort(extraNames)
	for _, name := range extraNames {
		b := s.routes[name]
		rep := buildRouteReport(domain.RouteConfig{Name: name}, b)
		bundle.TotalRequests += rep.TotalRequests
		bundle.TotalDroppedShadow += rep.DroppedShadowRequests
		if rep.Recommendation == domain.RecommendationMigrate && rep.ProjectedMonthlySavingsUSD > 0 {
			bundle.TotalProjectedMonthlySavingsUSD += rep.ProjectedMonthlySavingsUSD
		}
		bundle.Routes = append(bundle.Routes, rep)
	}

	return bundle
}

func buildRouteReport(cfg domain.RouteConfig, b *routeBucket) domain.RouteMigrationReport {
	rep := domain.RouteMigrationReport{
		Route:                cfg.Name,
		PrimaryModel:         cfg.PrimaryModel,
		ShadowModel:          cfg.ShadowModel,
		MonthlyRequestVolume: cfg.MonthlyRequestVolume,
		AvgKeyParity:         -1,
	}

	if b == nil {
		evaluator.DecideMigration(&rep)
		return rep
	}

	rep.TotalRequests = b.totalRequests
	rep.SampledRequests = b.sampledRequests
	rep.EvaluatedRequests = b.evaluatedRequests
	rep.DroppedShadowRequests = b.droppedShadowRequests
	rep.ShadowErrorCount = b.shadowErrorCount
	rep.PrimaryLatency = computeLatencyPercentiles(b.primaryLatUs.snapshot())
	rep.ShadowLatency = computeLatencyPercentiles(b.shadowLatUs.snapshot())
	rep.ProxyOverhead = computeOverheadPercentiles(b.overheadUs.snapshot())
	rep.SchemaCheckedRequests = b.schemaCheckedCount
	rep.ObservedPrimaryCostUSD = b.observedPrimaryCostUSD
	rep.ObservedShadowCostUSD = b.observedShadowCostUSD

	if b.evaluatedRequests > 0 {
		rep.ShadowErrorRate = float64(b.shadowErrorCount) / float64(b.evaluatedRequests)
	}

	if b.schemaCheckedCount > 0 {
		rep.PrimarySchemaPassRate = float64(b.primarySchemaPass) / float64(b.schemaCheckedCount)
		rep.ShadowSchemaPassRate = float64(b.shadowSchemaPass) / float64(b.schemaCheckedCount)
		rep.SchemaRegressionRate = float64(b.schemaRegressionCount) / float64(b.schemaCheckedCount)
	} else if b.evaluatedRequests > 0 {
		rep.PrimarySchemaPassRate = 1.0
		rep.ShadowSchemaPassRate = 1.0
		rep.SchemaRegressionRate = 0.0
	}

	if b.successfulShadowCount > 0 {
		n := float64(b.successfulShadowCount)
		rep.AvgSemanticAgreement = b.sumSemanticAgreement / n
		rep.AvgLengthRatio = b.sumLengthRatio / n
		rep.RefusalMismatchRate = float64(b.refusalMismatchCount) / n
	}

	if b.keyParityCount > 0 {
		rep.AvgKeyParity = b.sumKeyParity / float64(b.keyParityCount)
	}

	if b.evaluatedRequests > 0 && cfg.MonthlyRequestVolume > 0 {
		rep.ProjectedMonthlyPrimaryUSD = evaluator.ProjectMonthlySpend(
			b.observedPrimaryCostUSD,
			b.evaluatedRequests,
			cfg.MonthlyRequestVolume,
		)
		if b.successfulShadowCount > 0 {
			rep.ProjectedMonthlyShadowUSD = evaluator.ProjectMonthlySpend(
				b.observedShadowCostUSD,
				b.successfulShadowCount,
				cfg.MonthlyRequestVolume,
			)
			rep.ProjectedMonthlySavingsUSD = rep.ProjectedMonthlyPrimaryUSD - rep.ProjectedMonthlyShadowUSD
			if rep.ProjectedMonthlyPrimaryUSD > 0 {
				rep.SavingsPercent = (rep.ProjectedMonthlySavingsUSD / rep.ProjectedMonthlyPrimaryUSD) * 100.0
			}
		}
	}

	evaluator.DecideMigration(&rep)
	return rep
}

func computeLatencyPercentiles(samplesUs []int64) domain.LatencyPercentiles {
	if len(samplesUs) == 0 {
		return domain.LatencyPercentiles{}
	}
	slices.Sort(samplesUs)
	var sum float64
	for _, v := range samplesUs {
		sum += float64(v)
	}
	return domain.LatencyPercentiles{
		Count:  len(samplesUs),
		P50Ms:  percentileSorted(samplesUs, 0.50) / 1000.0,
		P95Ms:  percentileSorted(samplesUs, 0.95) / 1000.0,
		P99Ms:  percentileSorted(samplesUs, 0.99) / 1000.0,
		MeanMs: (sum / float64(len(samplesUs))) / 1000.0,
	}
}

func computeOverheadPercentiles(samplesUs []int64) domain.OverheadPercentiles {
	if len(samplesUs) == 0 {
		return domain.OverheadPercentiles{}
	}
	slices.Sort(samplesUs)
	var sum float64
	for _, v := range samplesUs {
		sum += float64(v)
	}
	return domain.OverheadPercentiles{
		Count:  len(samplesUs),
		P50Us:  percentileSorted(samplesUs, 0.50),
		P95Us:  percentileSorted(samplesUs, 0.95),
		P99Us:  percentileSorted(samplesUs, 0.99),
		MeanUs: sum / float64(len(samplesUs)),
	}
}

// percentileSorted computes exact nearest-rank linear-interpolated percentile on sorted values.
func percentileSorted(sorted []int64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return float64(sorted[0])
	}
	rank := p * float64(n-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		return float64(sorted[lo])
	}
	frac := rank - float64(lo)
	return float64(sorted[lo])*(1.0-frac) + float64(sorted[hi])*frac
}
