package proxy

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
)

// RouteMatcher resolves an incoming OpenAI chat request to a configured RouteConfig.
type RouteMatcher struct {
	byName       map[string]domain.RouteConfig
	byModel      map[string]domain.RouteConfig
	defaultRoute *domain.RouteConfig
	ordered      []domain.RouteConfig
}

// NewRouteMatcher constructs a fast lookup table for configured routes.
func NewRouteMatcher(cfg domain.Config) (*RouteMatcher, error) {
	if len(cfg.Routes) == 0 {
		return nil, fmt.Errorf("config must declare at least one route")
	}

	m := &RouteMatcher{
		byName:  make(map[string]domain.RouteConfig, len(cfg.Routes)*2),
		byModel: make(map[string]domain.RouteConfig, len(cfg.Routes)),
		ordered: make([]domain.RouteConfig, len(cfg.Routes)),
	}
	copy(m.ordered, cfg.Routes)

	for _, r := range cfg.Routes {
		if r.Name == "" {
			return nil, fmt.Errorf("route name cannot be empty")
		}
		if r.PrimaryURL == "" {
			return nil, fmt.Errorf("route %q must set primary_url", r.Name)
		}
		norm := normalizeRouteName(r.Name)
		m.byName[r.Name] = r
		m.byName[norm] = r
		if r.PrimaryModel != "" {
			if _, exists := m.byModel[r.PrimaryModel]; !exists {
				m.byModel[r.PrimaryModel] = r
			}
		}
	}

	if cfg.DefaultRoute != "" {
		if r, ok := m.lookupName(cfg.DefaultRoute); ok {
			rc := r
			m.defaultRoute = &rc
		}
	}
	if m.defaultRoute == nil {
		rc := cfg.Routes[0]
		m.defaultRoute = &rc
	}
	return m, nil
}

// Match selects the route using path parameter -> X-Shadow-Route header ->
// request metadata.route -> primary model -> default route.
func (m *RouteMatcher) Match(r *http.Request, req domain.ChatCompletionRequest, pathRoute string) (domain.RouteConfig, bool) {
	if pathRoute != "" {
		if rc, ok := m.lookupName(pathRoute); ok {
			return rc, true
		}
	}

	if hdr := strings.TrimSpace(r.Header.Get("X-Shadow-Route")); hdr != "" {
		if rc, ok := m.lookupName(hdr); ok {
			return rc, true
		}
	}

	if req.Metadata != nil {
		if metaRoute := strings.TrimSpace(req.Metadata["route"]); metaRoute != "" {
			if rc, ok := m.lookupName(metaRoute); ok {
				return rc, true
			}
		}
	}

	if req.Model != "" {
		if rc, ok := m.byModel[req.Model]; ok {
			return rc, true
		}
	}

	if m.defaultRoute != nil {
		return *m.defaultRoute, true
	}
	return domain.RouteConfig{}, false
}

// Routes returns a copy of configured routes in deterministic order.
func (m *RouteMatcher) Routes() []domain.RouteConfig {
	out := make([]domain.RouteConfig, len(m.ordered))
	copy(out, m.ordered)
	return out
}

func (m *RouteMatcher) lookupName(name string) (domain.RouteConfig, bool) {
	if rc, ok := m.byName[name]; ok {
		return rc, true
	}
	if rc, ok := m.byName[normalizeRouteName(name)]; ok {
		return rc, true
	}
	return domain.RouteConfig{}, false
}

func normalizeRouteName(name string) string {
	trimmed := strings.TrimSpace(name)
	trimmed = strings.TrimPrefix(trimmed, "/")
	return strings.ToLower(trimmed)
}

func shouldSample(rate float64) bool {
	if rate <= 0 {
		return false
	}
	if rate >= 1 {
		return true
	}
	return rand.Float64() < rate
}
