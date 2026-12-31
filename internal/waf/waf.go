package waf

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"netgoat.xyz/wafl"
)

const (
	ruleBodyTooLarge   = "request-body-inspection-limit"
	ruleBodyReadFailed = "request-body-read-failed"
)

var (
	errInspectBodyTooLarge = errors.New("request body exceeds WAF inspection limit")
	errInspectBodyUnread   = errors.New("request body could not be read for WAF inspection")
)

// RuleStat reports evaluation counters for one compiled WAFL rule.
type RuleStat struct {
	Name    string
	Samples uint64
	TotalNs uint64
	AvgNs   uint64
}

type ruleCounter struct {
	samples atomic.Uint64
	totalNs atomic.Uint64
}

type compiled struct {
	policy    *wafl.CompiledPolicy
	needs     wafl.Needs
	counters  []ruleCounter
	ruleIndex map[string]int
}

// Engine evaluates an immutable, precompiled WAFL policy. Reload builds a full
// replacement before publishing it, so requests never observe partial updates.
type Engine struct {
	state atomic.Pointer[compiled]
}

func NewEngine() *Engine {
	engine := &Engine{}
	engine.state.Store(&compiled{})
	return engine
}

// Reload compiles all database rules into one WAFL policy and atomically swaps
// it into service. The previous policy remains active if compilation fails.
func (e *Engine) Reload(db *sql.DB) error {
	if db == nil {
		return errors.New("reload WAF policy: database is nil")
	}
	rows, err := db.Query("SELECT id, name, expression, action, priority FROM waf_rules ORDER BY priority DESC, id ASC")
	if err != nil {
		return err
	}
	defer rows.Close()

	var rules []wafl.PolicyRule
	for rows.Next() {
		var (
			id         int64
			name       string
			expression string
			action     string
			priority   int
		)
		if err := rows.Scan(&id, &name, &expression, &action, &priority); err != nil {
			return err
		}
		if !ValidAction(action) {
			return fmt.Errorf("compile WAF rule %q: unsupported action %q", name, action)
		}
		waflAction, err := actionForDBRule(action)
		if err != nil {
			return fmt.Errorf("compile WAF rule %q: %w", name, err)
		}
		rules = append(rules, wafl.PolicyRule{
			// Zero-pad IDs so WAFL's lexicographic rule-id tie-break matches
			// ascending numeric SQLite id order.
			ID:         fmt.Sprintf("%020d", id),
			Name:       name,
			Enabled:    true,
			Priority:   float64(priority),
			Expression: expression,
			Action:     waflAction,
		})
	}
	if err := rows.Err(); err != nil {
		return err
	}

	result := wafl.CompilePolicy(wafl.PolicyDocument{
		Name:            "database-waf",
		LanguageVersion: wafl.SupportedLanguageVersion,
		Enabled:         true,
		Mode:            "enforce",
		DefaultAction:   "allow",
		Rules:           rules,
	}, wafl.CompileOptions{})
	if err := diagnosticsError(result.Diagnostics); err != nil {
		return fmt.Errorf("compile WAF policy: %w", err)
	}
	if result.Policy == nil {
		return errors.New("compile WAF policy: no policy produced")
	}
	for _, rule := range result.Policy.Rules {
		if rule.Expression == nil || rule.Expression.Type != wafl.TypeBoolean {
			found := wafl.TypeInvalid
			if rule.Expression != nil {
				found = rule.Expression.Type
			}
			return fmt.Errorf("compile WAF rule %q: TYPE_MISMATCH: rule expression must evaluate to a boolean, found %s", rule.Name, found)
		}
	}

	next := &compiled{
		policy:    result.Policy,
		needs:     result.Policy.Needs(),
		counters:  make([]ruleCounter, len(result.Policy.Rules)),
		ruleIndex: make(map[string]int, len(result.Policy.Rules)),
	}
	for i, rule := range result.Policy.Rules {
		next.ruleIndex[rule.ID] = i
	}
	e.state.Store(next)
	return nil
}

func actionForDBRule(action string) (wafl.WAFAction, error) {
	switch strings.ToUpper(strings.TrimSpace(action)) {
	case "ALLOW":
		return wafl.WAFAction{Type: "allow"}, nil
	case "BLOCK", "DROP":
		// DROP was a legacy edge action; WAFL's fail-closed block action has the
		// same edge semantics.
		return wafl.WAFAction{Type: "block"}, nil
	case "LOG":
		return wafl.WAFAction{Type: "log"}, nil
	case "CHALLENGE":
		return wafl.WAFAction{Type: "challenge", Challenge: "managed"}, nil
	default:
		return wafl.WAFAction{}, fmt.Errorf("unsupported action %q", action)
	}
}

// ValidAction reports whether action has a defined, fail-safe evaluation
// behavior. Unknown values are rejected during snapshot/reload instead of
// silently bypassing a matching rule.
func ValidAction(action string) bool {
	switch strings.ToUpper(strings.TrimSpace(action)) {
	case "ALLOW", "BLOCK", "LOG", "DROP", "CHALLENGE":
		return true
	default:
		return false
	}
}

// ValidateExpression verifies that expression is a valid WAFL 1.0 boolean
// expression with no named datasets.
func ValidateExpression(expression string) error {
	parsed := wafl.ParseExpression(expression)
	diagnostics := append([]wafl.Diagnostic(nil), parsed.Diagnostics...)
	checked := wafl.Typecheck(parsed.Expression, wafl.TypecheckOptions{})
	diagnostics = append(diagnostics, checked.Diagnostics...)
	if err := diagnosticsError(diagnostics); err != nil {
		return err
	}
	if checked.Typed == nil {
		return errors.New("TYPE_MISMATCH: rule expression must evaluate to a boolean")
	}
	if checked.Typed.Type != wafl.TypeBoolean {
		return fmt.Errorf("TYPE_MISMATCH: rule expression must evaluate to a boolean, found %s", checked.Typed.Type)
	}
	return nil
}

func diagnosticsError(diagnostics []wafl.Diagnostic) error {
	var parts []string
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity != wafl.SeverityError {
			continue
		}
		label := string(diagnostic.Code)
		if diagnostic.RuleID != "" {
			label = diagnostic.RuleID + ": " + label
		}
		parts = append(parts, label+": "+diagnostic.Message)
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, "; "))
}

// Check evaluates the current precompiled policy for a request.
func (e *Engine) Check(r *http.Request, debugLogs bool) (bool, string) {
	return e.CheckWithClientIP(r, "", debugLogs)
}

// CheckWithClientIP evaluates the current policy with a trusted client address.
func (e *Engine) CheckWithClientIP(r *http.Request, clientIP string, debugLogs bool) (bool, string) {
	if e == nil || r == nil {
		return false, ""
	}
	state := e.state.Load()
	if state == nil || state.policy == nil || len(state.policy.Rules) == 0 {
		return false, ""
	}
	ip := strings.TrimSpace(clientIP)
	if ip == "" {
		ip, _, _ = net.SplitHostPort(r.RemoteAddr)
		if ip == "" {
			ip = r.RemoteAddr
		}
	}

	needsBody := state.needs&wafl.NeedBody != 0
	var body []byte
	if needsBody {
		var err error
		body, err = readInspectableBody(r)
		if err != nil {
			if debugLogs {
				log.Debug().Err(err).Msg("WAF body inspection failed closed")
			}
			if errors.Is(err, errInspectBodyTooLarge) {
				return true, ruleBodyTooLarge
			}
			return true, ruleBodyReadFailed
		}
	}

	bound := wafl.BindHTTP(r, wafl.HTTPBindOptions{
		ClientIP:      ip,
		Body:          body,
		BodyInspected: needsBody,
	})
	decision := wafl.EvaluatePolicyWithObserver(state.policy, bound, wafl.EvalOptions{}, func(rule wafl.CompiledRule, _ wafl.EvalResult, elapsed time.Duration) {
		index, ok := state.ruleIndex[rule.ID]
		if !ok || index < 0 || index >= len(state.counters) {
			return
		}
		ns := elapsed.Nanoseconds()
		if ns < 0 {
			ns = 0
		}
		state.counters[index].samples.Add(1)
		state.counters[index].totalNs.Add(uint64(ns))
	})
	ruleName := decisionRuleName(decision)
	if debugLogs {
		log.Debug().
			Str("rule", ruleName).
			Str("effect", string(decision.Effect)).
			Bool("enforced", decision.Enforced).
			Msg("WAFL policy evaluation")
	}
	switch decision.Effect {
	case wafl.EffectAllow:
		return false, ruleName
	case wafl.EffectBlock, wafl.EffectChallenge, wafl.EffectRedirect:
		return true, ruleName
	default:
		return false, ""
	}
}

func decisionRuleName(decision wafl.PolicyDecision) string {
	if len(decision.MatchedRules) == 0 {
		return ""
	}
	last := decision.MatchedRules[len(decision.MatchedRules)-1]
	if decision.Effect == wafl.EffectAllow && !wafl.IsTerminal(last.Action) {
		return ""
	}
	return last.Name
}

// readInspectableBody reads the complete request body only when it fits within
// the inspection limit. Oversized or unreadable bodies fail closed instead of
// being silently truncated, and successful reads restore the full body for the
// upstream proxy (including GetBody for safe retries).
func readInspectableBody(r *http.Request) ([]byte, error) {
	if r == nil || r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	maxBytes := int64(wafl.MaxInspectBody)
	if r.ContentLength > maxBytes {
		_ = r.Body.Close()
		return nil, errInspectBodyTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	closeErr := r.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errInspectBodyUnread, err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%w: %v", errInspectBodyUnread, closeErr)
	}
	if int64(len(data)) > maxBytes {
		return nil, errInspectBodyTooLarge
	}
	bodyCopy := append([]byte(nil), data...)
	r.Body = io.NopCloser(bytes.NewReader(bodyCopy))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bodyCopy)), nil
	}
	return bodyCopy, nil
}

// Stats returns per-rule evaluation counters for the active policy.
func (e *Engine) Stats() []RuleStat {
	if e == nil {
		return nil
	}
	state := e.state.Load()
	if state == nil || state.policy == nil {
		return nil
	}
	out := make([]RuleStat, len(state.policy.Rules))
	for i, rule := range state.policy.Rules {
		stat := RuleStat{Name: rule.Name}
		if i < len(state.counters) {
			stat.Samples = state.counters[i].samples.Load()
			stat.TotalNs = state.counters[i].totalNs.Load()
			if stat.Samples > 0 {
				stat.AvgNs = stat.TotalNs / stat.Samples
			}
		}
		out[i] = stat
	}
	return out
}
