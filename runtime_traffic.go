package main

import (
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"netgoat.xyz/agent/internal/abuse"
	"netgoat.xyz/agent/internal/config"
	"netgoat.xyz/agent/internal/metrics"
	"netgoat.xyz/agent/internal/policy"
	"netgoat.xyz/agent/internal/traffic"
)

// trafficRuntimeState is immutable once published. Replacing it lets stream
// updates retune bounded request controls without data races in the hot path.
type trafficRuntimeState struct {
	cache         policy.CacheSettings
	bandwidth     policy.BandwidthSettings
	rateLimiter   *traffic.RateLimiter
	rateLimitKey  string
	requestQueue  *traffic.Queue
	abuseDetector *abuse.Detector
	metricsOn     bool
	metricsPath   string
	metricsAccess *metrics.AccessControl
}

func newAbuseDetector(cfg *config.Config) (*abuse.Detector, error) {
	if cfg == nil || !cfg.AbuseDetectionEnabled() {
		return nil, nil
	}
	return abuse.New(abuse.Config{
		WindowSeconds:        cfg.AbuseDetection.WindowSeconds,
		Threshold:            cfg.AbuseDetection.Threshold,
		BlockSeconds:         cfg.AbuseDetection.BlockSeconds,
		MaxBlockSeconds:      cfg.AbuseDetection.MaxBlockSeconds,
		RepeatOffenseSeconds: cfg.AbuseDetection.RepeatOffenseSeconds,
		MaxTrackedClients:    cfg.AbuseDetection.MaxTrackedClients,
		Allowlist:            cfg.AbuseDetection.Allowlist,
	})
}

func newMetricsAccessControl(cfg *config.Config) (*metrics.AccessControl, error) {
	if cfg == nil {
		return metrics.NewAccessControl(nil, "", false)
	}
	return metrics.NewAccessControl(cfg.MetricsAllowedCIDRs(), cfg.MetricsToken(), cfg.Metrics.Public)
}

type trafficRuntime struct {
	state atomic.Pointer[trafficRuntimeState]
}

func newTrafficRuntime(cfg *config.Config) *trafficRuntime {
	runtime := &trafficRuntime{}
	runtime.Update(cfg)
	return runtime
}

func defaultMetricsAccessControl() *metrics.AccessControl {
	control, err := metrics.NewAccessControl(nil, "", false)
	if err != nil {
		return nil
	}
	return control
}

func (r *trafficRuntime) Load() *trafficRuntimeState {
	if r == nil {
		return &trafficRuntimeState{
			cache:         policy.DefaultCacheSettings(),
			bandwidth:     policy.DefaultBandwidthSettings(),
			metricsPath:   "/__netgoat/metrics",
			metricsAccess: defaultMetricsAccessControl(),
		}
	}
	if state := r.state.Load(); state != nil {
		return state
	}
	return &trafficRuntimeState{
		cache:         policy.DefaultCacheSettings(),
		bandwidth:     policy.DefaultBandwidthSettings(),
		metricsPath:   "/__netgoat/metrics",
		metricsAccess: defaultMetricsAccessControl(),
	}
}

// Update atomically publishes components constructed from one config snapshot.
// The values are normalized here so malformed or partially specified control
// plane settings cannot create an unbounded runtime object.
func (r *trafficRuntime) Update(cfg *config.Config) {
	if r == nil {
		return
	}
	state := &trafficRuntimeState{
		cache:         policy.DefaultCacheSettings(),
		bandwidth:     policy.DefaultBandwidthSettings(),
		metricsPath:   "/__netgoat/metrics",
		metricsAccess: defaultMetricsAccessControl(),
	}
	if cfg == nil {
		r.state.Store(state)
		return
	}

	cacheSettings, err := policy.ResolveCache(policy.CacheSettings{
		Enabled:      cfg.Cache.Enabled,
		TTLSeconds:   cfg.Cache.TTLSeconds,
		MaxEntries:   cfg.Cache.MaxEntries,
		MaxBodyBytes: cfg.Cache.MaxBodyBytes,
	}, nil)
	if err == nil {
		state.cache = cacheSettings
	}

	bandwidthSettings, err := policy.ResolveBandwidth(policy.BandwidthSettings{
		Enabled:        cfg.Bandwidth.Enabled,
		BytesPerSecond: cfg.Bandwidth.BytesPerSecond,
		BurstBytes:     cfg.Bandwidth.BurstBytes,
		Key:            policy.KeyMode(cfg.Bandwidth.Key),
	}, nil)
	if err == nil {
		state.bandwidth = bandwidthSettings
	}

	if cfg.RateLimit.Enabled {
		state.rateLimiter = traffic.NewRateLimiter(cfg.RateLimit.RequestsPerMinute, cfg.RateLimit.Burst)
		state.rateLimitKey = cfg.RateLimit.Key
	}
	if cfg.RequestQueue.Enabled {
		timeout := time.Duration(ifZeroInt(cfg.RequestQueue.TimeoutSeconds, 5)) * time.Second
		state.requestQueue = traffic.NewQueue(cfg.RequestQueue.MaxConcurrent, cfg.RequestQueue.MaxQueued, timeout)
	}
	if detector, detectorErr := newAbuseDetector(cfg); detectorErr != nil {
		// Invalid live allowlist entries fail closed by disabling abuse
		// detection until a valid snapshot arrives. Startup config validation
		// rejects the same mistake fatally before serving traffic.
		log.Error().Err(detectorErr).Msg("Invalid abuse detection configuration; abuse detection disabled")
	} else {
		state.abuseDetector = detector
	}
	state.metricsOn = cfg.Metrics.Enabled
	if path, valid := metricsEndpointPath(cfg.Metrics.Path); valid {
		state.metricsPath = path
	}
	if access, accessErr := newMetricsAccessControl(cfg); accessErr == nil {
		state.metricsAccess = access
	} else {
		// Fail closed: an invalid live update denies metrics instead of
		// silently retaining or opening access.
		state.metricsAccess = nil
	}

	r.state.Store(state)
}
