// Package abuse tracks per-client suspicious behavior and temporarily blocks
// clients whose weighted score crosses a configured threshold.
//
// State is deliberately process-local and bounded. A restart clears blocks and
// scores, which is preferable to persisting attacker-controlled state or
// letting the tracking map grow without limit.
package abuse

import (
	"container/list"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	DefaultWindowSeconds         = 60
	DefaultThreshold             = 20
	DefaultBlockSeconds          = 300
	DefaultMaxBlockSeconds       = 3600
	DefaultRepeatOffenseSeconds  = 1800
	DefaultMaxTrackedClients     = 4096
	MinWindowSeconds             = 5
	MaxWindowSeconds             = 3600
	MinThreshold                 = 1
	MaxThreshold                 = 1000
	MinBlockSeconds              = 1
	MaxBlockSecondsLimit         = 86400
	MinMaxBlockSeconds           = 1
	MaxMaxBlockSeconds           = 604800
	MinRepeatOffenseSeconds      = 60
	MaxRepeatOffenseSeconds      = 604800
	MinMaxTrackedClients         = 1
	MaxMaxTrackedClients         = 1000000
	maxNormalizedClientKeyLength = 256
	maxOffenseCount              = 30
)

// Signal is a category of suspicious request outcome. Weights are fixed so a
// control-plane update cannot configure one outcome to be meaningless.
type Signal string

const (
	SignalSuspiciousPath   Signal = "suspicious_path"
	SignalHoneypot         Signal = "honeypot"
	SignalAttack           Signal = "attack"
	SignalAuthFailure      Signal = "auth_failure"
	SignalRateLimit        Signal = "rate_limit"
	SignalForbidden        Signal = "forbidden"
	SignalNotFound         Signal = "not_found"
	SignalChallengeFailure Signal = "challenge_failure"
)

// Weight returns the fixed score contribution for a signal. Unknown signals
// have weight zero and are ignored by Detector.Record.
func Weight(signal Signal) int {
	switch signal {
	case SignalSuspiciousPath:
		return 5
	case SignalHoneypot:
		return 15
	case SignalAttack:
		return 8
	case SignalAuthFailure:
		return 4
	case SignalRateLimit:
		return 6
	case SignalForbidden:
		return 2
	case SignalNotFound:
		return 1
	case SignalChallengeFailure:
		return 3
	default:
		return 0
	}
}

// Config is the serializable abuse-detection policy. Durations are seconds so
// the same shape maps directly to YAML and JSON control-plane documents.
type Config struct {
	WindowSeconds        int      `json:"window_seconds" yaml:"window_seconds"`
	Threshold            int      `json:"threshold" yaml:"threshold"`
	BlockSeconds         int      `json:"block_seconds" yaml:"block_seconds"`
	MaxBlockSeconds      int      `json:"max_block_seconds" yaml:"max_block_seconds"`
	RepeatOffenseSeconds int      `json:"repeat_offense_seconds" yaml:"repeat_offense_seconds"`
	MaxTrackedClients    int      `json:"max_tracked_clients" yaml:"max_tracked_clients"`
	Allowlist            []string `json:"allowlist" yaml:"allowlist"`
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		WindowSeconds:        DefaultWindowSeconds,
		Threshold:            DefaultThreshold,
		BlockSeconds:         DefaultBlockSeconds,
		MaxBlockSeconds:      DefaultMaxBlockSeconds,
		RepeatOffenseSeconds: DefaultRepeatOffenseSeconds,
		MaxTrackedClients:    DefaultMaxTrackedClients,
		Allowlist:            []string{},
	}
}

// NormalizeConfig applies defaults and clamps bounded numeric fields. Invalid
// allowlist entries are left for New to reject so startup validation remains
// explicit rather than silently dropping an operator's mistake.
func NormalizeConfig(cfg Config) Config {
	cfg.WindowSeconds = clampInt(cfg.WindowSeconds, DefaultWindowSeconds, MinWindowSeconds, MaxWindowSeconds)
	cfg.Threshold = clampInt(cfg.Threshold, DefaultThreshold, MinThreshold, MaxThreshold)
	cfg.BlockSeconds = clampInt(cfg.BlockSeconds, DefaultBlockSeconds, MinBlockSeconds, MaxBlockSecondsLimit)
	cfg.MaxBlockSeconds = clampInt(cfg.MaxBlockSeconds, DefaultMaxBlockSeconds, MinMaxBlockSeconds, MaxMaxBlockSeconds)
	if cfg.MaxBlockSeconds < cfg.BlockSeconds {
		cfg.MaxBlockSeconds = cfg.BlockSeconds
	}
	cfg.RepeatOffenseSeconds = clampInt(cfg.RepeatOffenseSeconds, DefaultRepeatOffenseSeconds, MinRepeatOffenseSeconds, MaxRepeatOffenseSeconds)
	cfg.MaxTrackedClients = clampInt(cfg.MaxTrackedClients, DefaultMaxTrackedClients, MinMaxTrackedClients, MaxMaxTrackedClients)
	if len(cfg.Allowlist) == 0 {
		cfg.Allowlist = []string{}
	} else {
		cfg.Allowlist = append([]string(nil), cfg.Allowlist...)
	}
	return cfg
}

func clampInt(value, fallback, minimum, maximum int) int {
	if value == 0 {
		return fallback
	}
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

// ValidateAllowlist rejects malformed prefixes. Entries may be exact IPv4 or
// IPv6 addresses or CIDR prefixes.
func ValidateAllowlist(entries []string) error {
	_, err := parseAllowlist(entries)
	return err
}

func parseAllowlist(entries []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(entries))
	seen := make(map[netip.Prefix]struct{}, len(entries))
	for _, raw := range entries {
		value := strings.TrimSpace(raw)
		if value == "" {
			return nil, errors.New("abuse detection allowlist entry cannot be empty")
		}
		var prefix netip.Prefix
		if strings.Contains(value, "/") {
			parsed, err := netip.ParsePrefix(value)
			if err != nil || parsed.Addr().Zone() != "" {
				return nil, fmt.Errorf("invalid abuse detection allowlist prefix %q", raw)
			}
			if parsed.Addr().Is4In6() {
				if parsed.Bits() < 96 {
					return nil, fmt.Errorf("invalid IPv4-mapped abuse detection allowlist prefix %q", raw)
				}
				parsed = netip.PrefixFrom(parsed.Addr().Unmap(), parsed.Bits()-96)
			}
			prefix = parsed.Masked()
		} else {
			addr, err := netip.ParseAddr(value)
			if err != nil || addr.Zone() != "" {
				return nil, fmt.Errorf("invalid abuse detection allowlist address %q", raw)
			}
			addr = addr.Unmap()
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if _, duplicate := seen[prefix]; duplicate {
			continue
		}
		seen[prefix] = struct{}{}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

type event struct {
	at     time.Time
	weight int
}

type clientState struct {
	key          string
	events       []event
	blockedUntil time.Time
	offenseCount int
	lastOffense  time.Time
	lruElement   *list.Element
}

// Detector is a bounded, concurrency-safe weighted scorer. A nil *Detector is
// ready to use and treats every client as allowed.
type Detector struct {
	window        time.Duration
	threshold     int
	blockDuration time.Duration
	maxBlock      time.Duration
	repeatWindow  time.Duration
	maxTracked    int
	allowlist     []netip.Prefix
	now           func() time.Time
	mu            sync.Mutex
	clients       map[string]*clientState
	order         *list.List
}

// New builds a detector from cfg. Numeric fields are normalized; the allowlist
// is validated and malformed entries return an error.
func New(cfg Config) (*Detector, error) {
	return newDetector(cfg, time.Now)
}

func newDetector(cfg Config, clock func() time.Time) (*Detector, error) {
	prefixes, err := parseAllowlist(cfg.Allowlist)
	if err != nil {
		return nil, err
	}
	normalized := NormalizeConfig(cfg)
	if clock == nil {
		clock = time.Now
	}
	return &Detector{
		window:        time.Duration(normalized.WindowSeconds) * time.Second,
		threshold:     normalized.Threshold,
		blockDuration: time.Duration(normalized.BlockSeconds) * time.Second,
		maxBlock:      time.Duration(normalized.MaxBlockSeconds) * time.Second,
		repeatWindow:  time.Duration(normalized.RepeatOffenseSeconds) * time.Second,
		maxTracked:    normalized.MaxTrackedClients,
		allowlist:     prefixes,
		now:           clock,
		clients:       make(map[string]*clientState),
		order:         list.New(),
	}, nil
}

// Check reports whether a client is currently blocked and, if so, how long
// remains. It never increases a score or extends a block.
func (d *Detector) Check(client string) (bool, time.Duration) {
	if d == nil {
		return false, 0
	}
	key, addr, ok := d.clientKey(client)
	if !ok || d.isAllowlisted(addr) {
		return false, 0
	}
	now := d.now()

	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.clients[key]
	if state == nil {
		return false, 0
	}
	d.touchLocked(state)
	if now.Before(state.blockedUntil) {
		return true, state.blockedUntil.Sub(now)
	}
	return false, 0
}

// Record adds one signal to a client's sliding window and returns whether the
// client is blocked and for how long. While a block is active this returns the
// remaining time without adding score or extending the block. Allowlisted
// clients are never tracked or blocked.
func (d *Detector) Record(client string, signal Signal) (bool, time.Duration) {
	if d == nil {
		return false, 0
	}
	weight := Weight(signal)
	if weight <= 0 {
		return false, 0
	}
	key, addr, ok := d.clientKey(client)
	if !ok || d.isAllowlisted(addr) {
		return false, 0
	}
	now := d.now()

	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.clients[key]
	if state == nil {
		state = d.addLocked(key)
	} else {
		d.touchLocked(state)
	}

	if now.Before(state.blockedUntil) {
		return true, state.blockedUntil.Sub(now)
	}

	cutoff := now.Add(-d.window)
	kept := state.events[:0]
	score := 0
	for _, item := range state.events {
		if now.Sub(item.at) < d.window && !item.at.Before(cutoff) {
			kept = append(kept, item)
			score += item.weight
		}
	}
	if len(kept) == 0 {
		state.events = nil
	} else {
		state.events = kept
	}

	score += weight
	if score >= d.threshold {
		state.events = nil
		duration := d.nextBlockDurationLocked(state, now)
		state.blockedUntil = now.Add(duration)
		return true, duration
	}
	state.events = append(state.events, event{at: now, weight: weight})
	return false, 0
}

func (d *Detector) clientKey(client string) (string, netip.Addr, bool) {
	value := strings.TrimSpace(client)
	if value == "" {
		return "", netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(value); err == nil && addr.Zone() == "" {
		addr = addr.Unmap()
		return addr.String(), addr, true
	}
	if len(value) > maxNormalizedClientKeyLength {
		value = value[:maxNormalizedClientKeyLength]
	}
	return value, netip.Addr{}, true
}

func (d *Detector) isAllowlisted(addr netip.Addr) bool {
	if !addr.IsValid() || len(d.allowlist) == 0 {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range d.allowlist {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func (d *Detector) addLocked(key string) *clientState {
	for len(d.clients) >= d.maxTracked {
		oldest := d.order.Back()
		if oldest == nil {
			break
		}
		evicted, _ := oldest.Value.(*clientState)
		d.order.Remove(oldest)
		if evicted != nil {
			delete(d.clients, evicted.key)
		}
	}
	state := &clientState{key: key}
	state.lruElement = d.order.PushFront(state)
	d.clients[key] = state
	return state
}

func (d *Detector) touchLocked(state *clientState) {
	if state != nil && state.lruElement != nil {
		d.order.MoveToFront(state.lruElement)
	}
}

func (d *Detector) nextBlockDurationLocked(state *clientState, now time.Time) time.Duration {
	if state.offenseCount > 0 && now.Sub(state.lastOffense) > d.repeatWindow {
		state.offenseCount = 0
	}
	if state.offenseCount < maxOffenseCount {
		state.offenseCount++
	}
	duration := d.blockDuration
	for step := 1; step < state.offenseCount && duration < d.maxBlock; step++ {
		if duration > d.maxBlock/2 {
			duration = d.maxBlock
			break
		}
		duration *= 2
	}
	if duration > d.maxBlock {
		duration = d.maxBlock
	}
	if duration < d.blockDuration {
		duration = d.blockDuration
	}
	state.lastOffense = now
	return duration
}

// trackedClients reports the current LRU occupancy for tests and diagnostics.
func (d *Detector) trackedClients() int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.clients)
}
