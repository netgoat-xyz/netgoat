package wafl

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// SupportedLanguageVersion is the WAFL language version understood by this
// package.
const SupportedLanguageVersion = "1.0"

// PolicyRule is one rule in a policy document.
type PolicyRule struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Enabled     bool      `json:"enabled"`
	Priority    float64   `json:"priority"`
	Expression  string    `json:"expression"`
	Action      WAFAction `json:"action"`
	Tags        []string  `json:"tags,omitempty"`
}

// PolicyDocument is the portable JSON policy format.
type PolicyDocument struct {
	Name            string       `json:"name"`
	Language        string       `json:"language,omitempty"`
	LanguageVersion string       `json:"languageVersion"`
	Enabled         bool         `json:"enabled"`
	Mode            string       `json:"mode"`
	DefaultAction   string       `json:"defaultAction"`
	Rules           []PolicyRule `json:"rules"`
}

// CompiledRule is a policy rule with a parsed, type-checked expression.
type CompiledRule struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Enabled     bool      `json:"enabled"`
	Priority    float64   `json:"priority"`
	Expression  *Expr     `json:"expression"`
	Action      WAFAction `json:"action"`
	Tags        []string  `json:"tags,omitempty"`
}

// CompiledPolicy is a policy with every rule expression compiled.
type CompiledPolicy struct {
	Name            string         `json:"name"`
	Language        string         `json:"language,omitempty"`
	LanguageVersion string         `json:"languageVersion"`
	Enabled         bool           `json:"enabled"`
	Mode            string         `json:"mode"`
	DefaultAction   string         `json:"defaultAction"`
	Rules           []CompiledRule `json:"rules"`
}

// CompileOptions configures policy compilation.
type CompileOptions struct {
	TypecheckOptions
	// TagRuleIDs attaches the rule id to diagnostics. It defaults to true;
	// set it to false to retain raw parser/typechecker diagnostics.
	TagRuleIDs *bool
}

// CompileResult carries the compiled policy or diagnostics.
type CompileResult struct {
	Policy      *CompiledPolicy `json:"policy,omitempty"`
	Diagnostics []Diagnostic    `json:"diagnostics"`
}

var rateLimitKeys = map[string]bool{
	"client.ip":    true,
	"request.path": true,
	"request.host": true,
}

func numberIsInteger(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v
}

func validStatusCode(status *float64) bool {
	if status == nil {
		return true
	}
	return numberIsInteger(*status) && *status >= 400 && *status <= 599
}

// ValidateAction validates a structured policy action and returns diagnostics.
func ValidateAction(action WAFAction, span Span) []Diagnostic {
	var bag DiagnosticBag

	switch action.Type {
	case "allow":
		// no parameters
	case "block":
		if action.Status != nil && !validStatusCode(action.Status) {
			bag.Error(DiagInvalidActionParam, "block status must be an integer between 400 and 599.", span)
		}
	case "challenge":
		if action.Challenge != "managed" && action.Challenge != "js" {
			bag.Error(DiagInvalidActionParam, "challenge must be 'managed' or 'js'.", span)
		}
	case "log":
		if action.Event != nil && utf16Len(*action.Event) > 64 {
			bag.Error(DiagInvalidActionParam, "log event must be a string of at most 64 characters.", span)
		}
	case "redirect":
		statusOK := action.Status != nil && (*action.Status == 301 || *action.Status == 302 || *action.Status == 307 || *action.Status == 308)
		if !statusOK {
			bag.Error(DiagInvalidActionParam, "redirect status must be 301, 302, 307, or 308.", span)
		}
		if problem := ValidateRedirectURL(action.URL); problem != "" {
			bag.Error(DiagInvalidRedirectURL, problem, span)
		}
	case "rate_limit":
		if action.Config == nil {
			bag.Error(DiagInvalidActionParam, "rate_limit requires a config.", span)
			break
		}
		config := action.Config
		if !numberIsInteger(config.Limit) || config.Limit < 1 {
			bag.Error(DiagInvalidActionParam, "rate_limit.limit must be a positive integer.", span)
		}
		if math.IsNaN(config.WindowMs) || math.IsInf(config.WindowMs, 0) || config.WindowMs < 1 {
			bag.Error(DiagInvalidActionParam, "rate_limit.windowMs must be a positive duration.", span)
		}
		if len(config.Key) == 0 {
			bag.Error(DiagInvalidActionParam, "rate_limit.key must contain at least one key field.", span)
		} else {
			for _, key := range config.Key {
				if !rateLimitKeys[key] {
					bag.Error(DiagInvalidActionParam, fmt.Sprintf("Unsupported rate_limit key '%s'.", key), span)
				}
			}
		}
		if config.ExceedAction != "block" && config.ExceedAction != "challenge" {
			bag.Error(DiagInvalidActionParam, "rate_limit.exceedAction must be 'block' or 'challenge'.", span)
		}
		if config.Status != nil && !validStatusCode(config.Status) {
			bag.Error(DiagInvalidActionParam, "rate_limit.status must be an integer between 400 and 599.", span)
		}
	default:
		bag.Error(DiagUnsupportedAction, fmt.Sprintf("Action '%s' is not supported.", action.Type), span)
	}

	return bag.All()
}

// CompilePolicy parses and type-checks every rule in a policy document.
func CompilePolicy(policy PolicyDocument, options CompileOptions) CompileResult {
	var bag DiagnosticBag

	if policy.LanguageVersion != SupportedLanguageVersion {
		bag.Error(
			DiagUnsupportedLanguageVersion,
			fmt.Sprintf("Unsupported language version '%s'; this build supports %s.", policy.LanguageVersion, SupportedLanguageVersion),
			Span{},
		)
		return CompileResult{Diagnostics: bag.All()}
	}

	if policy.DefaultAction != "allow" && policy.DefaultAction != "block" {
		bag.Error(DiagInvalidPolicy, "defaultAction must be 'allow' or 'block'.", Span{})
	}

	tagRuleIDs := options.TagRuleIDs == nil || *options.TagRuleIDs
	seen := make(map[string]bool, len(policy.Rules))
	rules := make([]CompiledRule, 0, len(policy.Rules))

	for _, rule := range policy.Rules {
		if seen[rule.ID] {
			bag.ErrorForRule(DiagDuplicateRuleID, fmt.Sprintf("Duplicate rule id '%s'.", rule.ID), Span{}, rule.ID)
			continue
		}
		seen[rule.ID] = true

		if !numberIsInteger(rule.Priority) {
			bag.ErrorForRule(DiagInvalidPolicy, fmt.Sprintf("Rule '%s' priority must be an integer.", rule.ID), Span{}, rule.ID)
		}

		parsed := ParseExpression(rule.Expression)
		checked := Typecheck(parsed.Expression, options.TypecheckOptions)

		pushDiagnostic := func(d Diagnostic) {
			if tagRuleIDs {
				d.RuleID = rule.ID
			}
			bag.Push(d)
		}
		for _, d := range parsed.Diagnostics {
			pushDiagnostic(d)
		}
		for _, d := range checked.Diagnostics {
			pushDiagnostic(d)
		}
		for _, d := range ValidateAction(rule.Action, Span{}) {
			pushDiagnostic(d)
		}

		rules = append(rules, CompiledRule{
			ID:          rule.ID,
			Name:        rule.Name,
			Description: rule.Description,
			Enabled:     rule.Enabled,
			Priority:    rule.Priority,
			Expression:  checked.Typed,
			Action:      rule.Action,
			Tags:        rule.Tags,
		})
	}

	if bag.HasErrors() {
		return CompileResult{Diagnostics: bag.All()}
	}

	return CompileResult{
		Policy: &CompiledPolicy{
			Name:            policy.Name,
			Language:        policy.Language,
			LanguageVersion: policy.LanguageVersion,
			Enabled:         policy.Enabled,
			Mode:            policy.Mode,
			DefaultAction:   policy.DefaultAction,
			Rules:           rules,
		},
		Diagnostics: bag.All(),
	}
}

// MatchedRule describes a rule whose expression evaluated to true.
type MatchedRule struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Action WAFAction `json:"action"`
}

// SecurityEvent is an emitted log or rate-limit event.
type SecurityEvent struct {
	RuleID   string    `json:"ruleId"`
	RuleName string    `json:"ruleName"`
	Action   WAFAction `json:"action"`
	Event    *string   `json:"event,omitempty"`
}

// RateLimitDirective tells the edge runtime to enforce a rate limit.
type RateLimitDirective struct {
	Key    string           `json:"key"`
	Config *RateLimitConfig `json:"config"`
}

// PolicyEffect is the resulting action name.
type PolicyEffect string

const (
	EffectAllow     PolicyEffect = "allow"
	EffectBlock     PolicyEffect = "block"
	EffectChallenge PolicyEffect = "challenge"
	EffectRedirect  PolicyEffect = "redirect"
	EffectLog       PolicyEffect = "log"
	EffectRateLimit PolicyEffect = "rate_limit"
)

// DefaultPolicyAction is the synthetic action used when no rule decides.
type DefaultPolicyAction struct {
	Type   string `json:"type"`
	Action string `json:"action"`
}

// PolicyDecision is the result of evaluating a compiled policy.
type PolicyDecision struct {
	Effect       PolicyEffect         `json:"effect"`
	Action       any                  `json:"action"`
	Enforced     bool                 `json:"enforced"`
	MatchedRules []MatchedRule        `json:"matchedRules"`
	Events       []SecurityEvent      `json:"events"`
	RateLimits   []RateLimitDirective `json:"rateLimits"`
	Trace        []*TraceNode         `json:"trace,omitempty"`
}

func defaultDecision(policy *CompiledPolicy) PolicyDecision {
	return PolicyDecision{
		Effect:       PolicyEffect(policy.DefaultAction),
		Action:       DefaultPolicyAction{Type: "default", Action: policy.DefaultAction},
		Enforced:     policy.Mode == "enforce",
		MatchedRules: []MatchedRule{},
		Events:       []SecurityEvent{},
		RateLimits:   []RateLimitDirective{},
	}
}

// RateLimitKey derives the rate-limiting partition key from context fields.
func RateLimitKey(config RateLimitConfig, context RequestContext) string {
	parts := make([]string, len(config.Key))
	for i, key := range config.Key {
		parts[i] = rateLimitKeyPart(key, context)
	}
	return strings.Join(parts, "|")
}

func rateLimitKeyPart(path string, context RequestContext) string {
	raw, ok := context[path]
	if !ok || raw == nil {
		return "-"
	}

	// Unwrap signal-like values and explicit { value: ... } objects, matching
	// the TypeScript reference's `"value" in raw` handling.
	switch v := raw.(type) {
	case Signal:
		return stringifyKeyValue(v.Value)
	case *Signal:
		if v == nil {
			return "-"
		}
		return stringifyKeyValue(v.Value)
	case map[string]any:
		if value, ok := v["value"]; ok {
			return stringifyKeyValue(value)
		}
		return "[object Object]"
	}
	return stringifyKeyValue(raw)
}

func stringifyKeyValue(value any) string {
	if value == nil {
		return "-"
	}
	switch v := value.(type) {
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	case IPValue:
		if v.Text != "" {
			return v.Text
		}
		return FormatIP(v.Bytes)
	case *IPValue:
		if v == nil {
			return "-"
		}
		if v.Text != "" {
			return v.Text
		}
		return FormatIP(v.Bytes)
	case CidrValue:
		if v.Text != "" {
			return v.Text
		}
		return FormatCidr(&Cidr{Bytes: v.Bytes, Prefix: v.Prefix})
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = stringifyKeyValue(item)
		}
		return strings.Join(parts, ",")
	default:
		if _, ok := numericFloat(value); ok {
			return FormatContextString(value)
		}
		return "[object Object]"
	}
}

// RuleEvalObserver receives each evaluated enabled rule and the time spent
// evaluating its expression. It is used by edge runtimes to collect per-rule
// statistics without duplicating policy evaluation semantics.
type RuleEvalObserver func(rule CompiledRule, result EvalResult, elapsed time.Duration)

// EvaluatePolicy evaluates a compiled policy against a request context. Rules
// run in descending priority; ties are broken by ascending rule id.
func EvaluatePolicy(policy *CompiledPolicy, context RequestContext, options EvalOptions) PolicyDecision {
	return evaluatePolicy(policy, context, options, nil)
}

// EvaluatePolicyWithObserver behaves like EvaluatePolicy and additionally
// invokes observer after evaluating each enabled rule.
func EvaluatePolicyWithObserver(policy *CompiledPolicy, context RequestContext, options EvalOptions, observer RuleEvalObserver) PolicyDecision {
	return evaluatePolicy(policy, context, options, observer)
}

func evaluatePolicy(policy *CompiledPolicy, context RequestContext, options EvalOptions, observer RuleEvalObserver) PolicyDecision {
	if policy == nil || !policy.Enabled {
		if policy == nil {
			return defaultDecision(&CompiledPolicy{DefaultAction: "block", Mode: "enforce"})
		}
		return defaultDecision(policy)
	}

	rules := make([]CompiledRule, 0, len(policy.Rules))
	for _, rule := range policy.Rules {
		if rule.Enabled {
			rules = append(rules, rule)
		}
	}
	sort.SliceStable(rules, func(i, j int) bool {
		if rules[i].Priority != rules[j].Priority {
			return rules[i].Priority > rules[j].Priority
		}
		return rules[i].ID < rules[j].ID
	})

	matchedRules := []MatchedRule{}
	events := []SecurityEvent{}
	rateLimits := []RateLimitDirective{}
	var traces []*TraceNode

	for _, rule := range rules {
		started := time.Now()
		result := EvaluateExpression(rule.Expression, context, options)
		if observer != nil {
			observer(rule, result, time.Since(started))
		}
		if result.Trace != nil {
			traces = append(traces, result.Trace)
		}
		if result.Value != TriTrue {
			continue
		}

		matchedRules = append(matchedRules, MatchedRule{
			ID:     rule.ID,
			Name:   rule.Name,
			Action: rule.Action,
		})

		switch rule.Action.Type {
		case "log":
			events = append(events, SecurityEvent{
				RuleID:   rule.ID,
				RuleName: rule.Name,
				Action:   rule.Action,
				Event:    rule.Action.Event,
			})
			continue
		case "rate_limit":
			if rule.Action.Config != nil {
				rateLimits = append(rateLimits, RateLimitDirective{
					Key:    RateLimitKey(*rule.Action.Config, context),
					Config: rule.Action.Config,
				})
			} else {
				rateLimits = append(rateLimits, RateLimitDirective{Config: rule.Action.Config})
			}
			events = append(events, SecurityEvent{
				RuleID:   rule.ID,
				RuleName: rule.Name,
				Action:   rule.Action,
			})
			continue
		}

		if IsTerminal(rule.Action) {
			decision := PolicyDecision{
				Effect:       PolicyEffect(rule.Action.Type),
				Action:       rule.Action,
				Enforced:     policy.Mode == "enforce",
				MatchedRules: matchedRules,
				Events:       events,
				RateLimits:   rateLimits,
			}
			if options.Trace {
				decision.Trace = traces
			}
			return decision
		}
	}

	decision := defaultDecision(policy)
	decision.MatchedRules = matchedRules
	decision.Events = events
	decision.RateLimits = rateLimits
	if options.Trace {
		decision.Trace = traces
	}
	return decision
}

// SimulationRequest is one request to evaluate during policy simulation.
type SimulationRequest struct {
	Name    string         `json:"name,omitempty"`
	Context RequestContext `json:"context"`
}

// SimulationResult is the decision and trace for a simulated request.
type SimulationResult struct {
	Name     string         `json:"name,omitempty"`
	Decision PolicyDecision `json:"decision"`
}

// SimulatePolicy evaluates a policy for several requests with tracing enabled.
func SimulatePolicy(policy *CompiledPolicy, requests []SimulationRequest, options EvalOptions) []SimulationResult {
	results := make([]SimulationResult, 0, len(requests))
	traceOptions := options
	traceOptions.Trace = true
	for _, request := range requests {
		results = append(results, SimulationResult{
			Name:     request.Name,
			Decision: EvaluatePolicy(policy, request.Context, traceOptions),
		})
	}
	return results
}
