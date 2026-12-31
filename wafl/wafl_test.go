package wafl

import (
	"crypto/tls"
	"net/http"
	"strings"
	"testing"
	"time"
)

func mustChecked(t *testing.T, source string, datasets map[string]DatasetDefinition) *Expr {
	t.Helper()
	parsed := ParseExpression(source)
	for _, d := range parsed.Diagnostics {
		if d.Severity == SeverityError {
			t.Fatalf("parse %q: %s: %s", source, d.Code, d.Message)
		}
	}
	checked := Typecheck(parsed.Expression, TypecheckOptions{Datasets: datasets})
	for _, d := range checked.Diagnostics {
		if d.Severity == SeverityError {
			t.Fatalf("typecheck %q: %s: %s", source, d.Code, d.Message)
		}
	}
	return checked.Typed
}

func evalValue(t *testing.T, source string, context RequestContext, datasets map[string]RuntimeDataset) EvalResult {
	t.Helper()
	var defs map[string]DatasetDefinition
	if len(datasets) > 0 {
		defs = make(map[string]DatasetDefinition, len(datasets))
		for name, dataset := range datasets {
			defs[name] = DatasetDefinition{Name: name, Type: dataset.Type}
		}
	}
	expr := mustChecked(t, source, defs)
	return EvaluateExpression(expr, context, EvalOptions{Datasets: datasets, Trace: true})
}

func errorCodes(diagnostics []Diagnostic) []DiagnosticCode {
	var codes []DiagnosticCode
	for _, d := range diagnostics {
		if d.Severity == SeverityError {
			codes = append(codes, d.Code)
		}
	}
	return codes
}

func containsCode(diagnostics []Diagnostic, code DiagnosticCode) bool {
	for _, d := range diagnostics {
		if d.Severity == SeverityError && d.Code == code {
			return true
		}
	}
	return false
}

func TestLexer(t *testing.T) {
	result := Tokenize(`rate_limit(100, 1m) if client.ip in $trusted and request.path == "/x"`)
	if len(result.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", result.Diagnostics)
	}
	kinds := make(map[TokenKind]bool)
	for _, token := range result.Tokens {
		kinds[token.Kind] = true
	}
	for _, want := range []TokenKind{TokenDuration, TokenDataset, TokenString} {
		if !kinds[want] {
			t.Errorf("missing token kind %s", want)
		}
	}

	if diags := Tokenize(`request.path == "abc`).Diagnostics; !containsCode(diags, DiagUnterminatedString) {
		t.Fatalf("expected UNTERMINATED_STRING, got %+v", diags)
	}
	if diags := Tokenize("client.ip == 999.1.1.1").Diagnostics; !containsCode(diags, DiagInvalidIP) {
		t.Fatalf("expected INVALID_IP, got %+v", diags)
	}
	if diags := Tokenize("request.path == \"\\q\"").Diagnostics; !containsCode(diags, DiagInvalidEscape) {
		t.Fatalf("expected INVALID_ESCAPE, got %+v", diags)
	}
}

func TestParserPrecedenceAndRules(t *testing.T) {
	parsed := ParseExpression("a or b and c")
	if containsCode(parsed.Diagnostics, DiagUnknownField) || len(parsed.Diagnostics) != 0 {
		// a/b/c are valid identifiers, diagnostics happen in the typechecker.
	}
	root := parsed.Expression
	if root == nil || root.Kind != ExprBinary || root.Op != OpOr {
		t.Fatalf("root = %#v, want or", parsed.Expression)
	}
	if root.Right.Kind != ExprBinary || root.Right.Op != OpAnd {
		t.Fatalf("right = %#v, want and", root.Right)
	}

	notExpr := ParseExpression("not a == b").Expression
	if notExpr.Kind != ExprBinary || notExpr.Op != OpEq {
		t.Fatalf("not precedence root = %#v", notExpr)
	}
	if notExpr.Left.Kind != ExprUnary || notExpr.Left.Op != "not" {
		t.Fatalf("not precedence left = %#v", notExpr.Left)
	}

	notIn := ParseExpression("client.ip not in $trusted")
	if len(notIn.Diagnostics) != 0 {
		t.Fatalf("not in diagnostics: %+v", notIn.Diagnostics)
	}
	if notIn.Expression.Kind != ExprBinary || notIn.Expression.Op != OpNotIn {
		t.Fatalf("not in op = %#v", notIn.Expression)
	}

	chained := ParseExpression(`request.method == "GET" == "POST"`)
	if !containsCode(chained.Diagnostics, DiagChainedComparison) {
		t.Fatalf("expected CHAINED_COMPARISON, got %+v", chained.Diagnostics)
	}

	rule := ParseRule("block(403) if attack.sqli == true")
	if len(rule.Diagnostics) != 0 {
		t.Fatalf("rule diagnostics: %+v", rule.Diagnostics)
	}
	if rule.Action == nil || rule.Action.Type != "block" || rule.Action.Status == nil || *rule.Action.Status != 403 {
		t.Fatalf("rule action = %+v", rule.Action)
	}
	if rule.Expression == nil || rule.Expression.Kind != ExprBinary {
		t.Fatalf("rule expression = %+v", rule.Expression)
	}

	redirect := ParseRule(`redirect(301, "https://example.com/") if request.path == "/old"`)
	if len(redirect.Diagnostics) != 0 || redirect.Action == nil || redirect.Action.URL != "https://example.com/" || *redirect.Action.Status != 301 {
		t.Fatalf("redirect rule = %+v (%+v)", redirect.Action, redirect.Diagnostics)
	}

	rateLimit := ParseRule(`rate_limit(100, 1m) if request.path starts_with "/api"`)
	if len(rateLimit.Diagnostics) != 0 || rateLimit.Action == nil || rateLimit.Action.Config == nil {
		t.Fatalf("rate_limit rule = %+v (%+v)", rateLimit.Action, rateLimit.Diagnostics)
	}
	config := rateLimit.Action.Config
	if config.Limit != 100 || config.WindowMs != 60000 || len(config.Key) != 1 || config.Key[0] != "client.ip" || config.ExceedAction != "block" || config.Status == nil || *config.Status != 429 {
		t.Fatalf("rate_limit config = %+v", config)
	}

	if diags := ParseRule("execute if true").Diagnostics; !containsCode(diags, DiagUnsupportedAction) {
		t.Fatalf("expected UNSUPPORTED_ACTION, got %+v", diags)
	}
	if diags := ParseRule("deny if true").Diagnostics; !containsCode(diags, DiagUnknownAction) {
		t.Fatalf("expected UNKNOWN_ACTION, got %+v", diags)
	}
}

func TestTypechecker(t *testing.T) {
	unknownField := Typecheck(ParseExpression(`client.ip.reputaton == "bad"`).Expression, TypecheckOptions{})
	diag := findDiagnostic(unknownField.Diagnostics, DiagUnknownField)
	if diag == nil || diag.Suggestion != "client.ip.reputation" {
		t.Fatalf("UNKNOWN_FIELD diagnostic = %+v", unknownField.Diagnostics)
	}

	cases := []struct {
		source string
		code   DiagnosticCode
	}{
		{`request.method > 3`, DiagTypeMismatch},
		{`client.ip in $nope`, DiagUnknownDataset},
		{`request.path matches request.host`, DiagRegexLiteralRequired},
		{`request.path matches "(a+)+"`, DiagRegexUnsafe},
		{`request.path matches "(?=a)"`, DiagRegexUnsafe},
		{`request.method["x"] == "GET"`, DiagInvalidOperatorForType},
		{`not request.method == "GET"`, DiagTypeMismatch},
	}
	for _, tc := range cases {
		parsed := ParseExpression(tc.source)
		checked := Typecheck(parsed.Expression, TypecheckOptions{})
		all := append(parsed.Diagnostics, checked.Diagnostics...)
		if !containsCode(all, tc.code) {
			t.Errorf("%q: expected %s, got %+v", tc.source, tc.code, all)
		}
	}

	coerced := Typecheck(ParseExpression(`client.ip == "1.2.3.4"`).Expression, TypecheckOptions{})
	if len(errorCodes(coerced.Diagnostics)) != 0 {
		t.Fatalf("IP literal coercion failed: %+v", coerced.Diagnostics)
	}
	if coerced.Typed.Right.LiteralType != TypeIP || coerced.Typed.Right.Type != TypeIP {
		t.Fatalf("right literal not coerced: %+v", coerced.Typed.Right)
	}
}

func findDiagnostic(diagnostics []Diagnostic, code DiagnosticCode) *Diagnostic {
	for i := range diagnostics {
		if diagnostics[i].Code == code {
			return &diagnostics[i]
		}
	}
	return nil
}

func TestEvaluator(t *testing.T) {
	if got := evalValue(t, "attack.sqli == true", RequestContext{}, nil); got.Value != TriUnknown {
		t.Fatalf("unknown result = %s", got.Value)
	}
	// Trace must explain unknown left operand.
	trace := evalValue(t, "attack.sqli == true", RequestContext{}, nil).Trace
	if trace == nil || trace.Reason != "left_unknown" {
		t.Fatalf("trace = %+v", trace)
	}
	if got := evalValue(t, `attack.sqli == true and request.method == "POST"`, RequestContext{"request.method": "GET"}, nil); got.Value != TriFalse {
		t.Fatalf("and false result = %s", got.Value)
	}
	if got := evalValue(t, `attack.sqli == true and request.method == "GET"`, RequestContext{"request.method": "GET"}, nil); got.Value != TriUnknown {
		t.Fatalf("and unknown result = %s", got.Value)
	}
	if got := evalValue(t, `attack.sqli == true or request.method == "GET"`, RequestContext{"request.method": "GET"}, nil); got.Value != TriTrue {
		t.Fatalf("or true result = %s", got.Value)
	}
	if got := evalValue(t, "not (attack.sqli == true)", RequestContext{}, nil); got.Value != TriUnknown {
		t.Fatalf("not unknown result = %s", got.Value)
	}

	if got := evalValue(t, "client.country == null", RequestContext{"client.country": nil}, nil); got.Value != TriTrue {
		t.Fatalf("explicit null = %s", got.Value)
	}
	if got := evalValue(t, "client.country == null", RequestContext{}, nil); got.Value != TriUnknown {
		t.Fatalf("missing null = %s", got.Value)
	}

	ipCases := []struct {
		source  string
		context RequestContext
		want    Tri
	}{
		{"client.ip in 10.0.0.0/8", RequestContext{"client.ip": "10.9.8.7"}, TriTrue},
		{"client.ip in 10.0.0.0/8", RequestContext{"client.ip": "11.0.0.1"}, TriFalse},
		{"client.ip in 2001:db8::/32", RequestContext{"client.ip": "2001:db8:1::5"}, TriTrue},
		{`client.ip == "::1"`, RequestContext{"client.ip": "0:0:0:0:0:0:0:1"}, TriTrue},
		{`client.ip == "::ffff:192.168.1.1"`, RequestContext{"client.ip": "::ffff:c0a8:101"}, TriTrue},
		{`client.ip == "::ffff:192.168.1.1"`, RequestContext{"client.ip": "::ffff:192.168.1.1"}, TriTrue},
		{"client.ip in ::ffff:192.168.1.0/120", RequestContext{"client.ip": "::ffff:192.168.1.9"}, TriTrue},
	}
	for _, tc := range ipCases {
		if got := evalValue(t, tc.source, tc.context, nil); got.Value != tc.want {
			t.Errorf("%q with %v = %s, want %s", tc.source, tc.context, got.Value, tc.want)
		}
	}

	trusted := map[string]RuntimeDataset{
		"trusted": {Type: DatasetIPSet, Values: []string{"192.168.1.5", "10.0.0.1"}},
	}
	if got := evalValue(t, "client.ip in $trusted", RequestContext{"client.ip": "192.168.1.6"}, trusted); got.Value != TriFalse {
		t.Fatalf("ip_set miss = %s", got.Value)
	}
	if got := evalValue(t, "client.ip in $trusted", RequestContext{"client.ip": "192.168.1.5"}, trusted); got.Value != TriTrue {
		t.Fatalf("ip_set hit = %s", got.Value)
	}
	// Declared at compile time, absent at runtime.
	expr := mustChecked(t, "client.ip in $trusted", map[string]DatasetDefinition{"trusted": {Name: "trusted", Type: DatasetIPSet}})
	if got := EvaluateExpression(expr, RequestContext{"client.ip": "192.168.1.5"}, EvalOptions{}); got.Value != TriUnknown {
		t.Fatalf("missing runtime dataset = %s, want unknown", got.Value)
	}

	if got := evalValue(t, `request.path starts_with "/api"`, RequestContext{"request.path": "/api/x"}, nil); got.Value != TriTrue {
		t.Fatal("starts_with failed")
	}
	if got := evalValue(t, `request.path ends_with ".php"`, RequestContext{"request.path": "/a.php"}, nil); got.Value != TriTrue {
		t.Fatal("ends_with failed")
	}
	if got := evalValue(t, `request.path contains "admin"`, RequestContext{"request.path": "/wp-admin/"}, nil); got.Value != TriTrue {
		t.Fatal("contains failed")
	}
	if got := evalValue(t, `request.path matches "^/api/v[0-9]+/"`, RequestContext{"request.path": "/api/v2/x"}, nil); got.Value != TriTrue {
		t.Fatal("regex hit failed")
	}
	if got := evalValue(t, `request.path matches "^/api/v[0-9]+/"`, RequestContext{"request.path": "/api/beta/x"}, nil); got.Value != TriFalse {
		t.Fatal("regex miss failed")
	}
	if got := evalValue(t, `request.headers["user-agent"] contains "curl"`, RequestContext{"request.headers": map[string]any{"User-Agent": "curl/8"}}, nil); got.Value != TriTrue {
		t.Fatal("case-insensitive header lookup failed")
	}
	if got := evalValue(t, `request.query["debug"] == "1"`, RequestContext{"request.query": map[string]any{"debug": "1"}}, nil); got.Value != TriTrue {
		t.Fatal("query lookup failed")
	}
	if got := evalValue(t, "attack.sqli == true", RequestContext{"attack.sqli": map[string]any{"value": true, "confidence": 0.9}}, nil); got.Value != TriTrue {
		t.Fatal("signal unwrap failed")
	}
	if got := evalValue(t, "attack.sqli == true", RequestContext{"attack.sqli": map[string]any{"value": true, "available": false}}, nil); got.Value != TriUnknown {
		t.Fatal("unavailable signal should be unknown")
	}
	if got := evalValue(t, `request.method == "GET" or request.method == "POST" and attack.sqli == true`, RequestContext{"request.method": "POST", "attack.sqli": true}, nil); got.Value != TriTrue {
		t.Fatal("precedence failed")
	}
	if got := evalValue(t, `(request.method == "GET" or request.method == "POST") and attack.sqli == true`, RequestContext{"request.method": "GET"}, nil); got.Value != TriUnknown {
		t.Fatal("parentheses precedence failed")
	}
}

func TestIPAndDurationParsing(t *testing.T) {
	embedded := []string{
		"::ffff:192.168.1.1",
		"0:0:0:0:0:ffff:192.168.1.1",
		"::192.168.1.1",
		"2001:db8::192.168.1.1",
	}
	for _, input := range embedded {
		bytes := ParseIPv6(input)
		if bytes == nil {
			t.Errorf("ParseIPv6(%q) = nil", input)
			continue
		}
		if formatted := FormatIP(bytes); formatted == "" {
			t.Errorf("FormatIP(%q) empty", input)
		}
	}
	if got := FormatIP(ParseIPv6("::ffff:192.168.1.1")); got != "::ffff:c0a8:101" {
		t.Errorf("formatted embedded IPv4 = %q", got)
	}
	if got := FormatIP(ParseIPv6("::1")); got != "::1" {
		t.Errorf("formatted ::1 = %q", got)
	}
	if got := FormatIP(ParseIP("192.168.1.1")); got != "192.168.1.1" {
		t.Errorf("formatted v4 = %q", got)
	}
	if ParseIPv6("::1%eth0") != nil {
		t.Error("zone identifier should be rejected")
	}
	if ParseIPv6("1:2:3:4:5:6:7:8:9") != nil {
		t.Error("too many groups should be rejected")
	}
	if ParseCidr("10.0.0.0/33") != nil {
		t.Error("v4 prefix >32 should be rejected")
	}
	if ParseCidr("::/129") != nil {
		t.Error("v6 prefix >128 should be rejected")
	}
	if cidr := ParseCidr("10.0.0.0/8"); cidr == nil || !IPInCidr(ParseIP("10.255.1.2"), cidr) {
		t.Error("CIDR containment failed")
	}

	if got, ok := ParseDuration("500ms"); !ok || got != 500 {
		t.Errorf("500ms = %v, %v", got, ok)
	}
	if got, ok := ParseDuration("1d"); !ok || got != 86400000 {
		t.Errorf("1d = %v, %v", got, ok)
	}
	if _, ok := ParseDuration("0x"); ok {
		t.Error("invalid duration accepted")
	}
	if FormatDuration(60000) != "1m" || FormatDuration(1500) != "1500ms" {
		t.Errorf("FormatDuration mismatch")
	}
	if got := evalValue(t, "1m > 30s", RequestContext{}, nil); got.Value != TriTrue {
		t.Fatalf("duration comparison = %s", got.Value)
	}
	if got := evalValue(t, "request.size > 1048576", RequestContext{"request.size": 2048}, nil); got.Value != TriFalse {
		t.Fatalf("integer comparison = %s", got.Value)
	}
	if got := evalValue(t, "bot.score >= 0.8", RequestContext{"bot.score": 0.93}, nil); got.Value != TriTrue {
		t.Fatalf("number comparison = %s", got.Value)
	}
}

func basePolicy(overrides func(*PolicyDocument)) PolicyDocument {
	policy := PolicyDocument{
		Name:            "test",
		LanguageVersion: "1.0",
		Enabled:         true,
		Mode:            "enforce",
		DefaultAction:   "allow",
		Rules:           []PolicyRule{},
	}
	if overrides != nil {
		overrides(&policy)
	}
	return policy
}

func compilePolicyOK(t *testing.T, policy PolicyDocument) *CompiledPolicy {
	t.Helper()
	result := CompilePolicy(policy, CompileOptions{})
	for _, d := range result.Diagnostics {
		if d.Severity == SeverityError {
			t.Fatalf("compile policy: %s: %s", d.Code, d.Message)
		}
	}
	if result.Policy == nil {
		t.Fatal("compile policy returned nil policy")
	}
	return result.Policy
}

func TestPolicyCompilation(t *testing.T) {
	duplicate := CompilePolicy(basePolicy(func(p *PolicyDocument) {
		p.Rules = []PolicyRule{
			{ID: "r1", Name: "a", Enabled: true, Priority: 1, Expression: "true", Action: WAFAction{Type: "block"}},
			{ID: "r1", Name: "b", Enabled: true, Priority: 2, Expression: "false", Action: WAFAction{Type: "block"}},
		}
	}), CompileOptions{})
	if !containsCode(duplicate.Diagnostics, DiagDuplicateRuleID) || duplicate.Policy != nil {
		t.Fatalf("duplicate rule IDs not rejected: %+v", duplicate)
	}

	tagged := CompilePolicy(basePolicy(func(p *PolicyDocument) {
		p.Rules = []PolicyRule{
			{ID: "rule_123", Name: "bad", Enabled: true, Priority: 1, Expression: `client.ip.reputaton == "x"`, Action: WAFAction{Type: "block"}},
		}
	}), CompileOptions{})
	diag := findDiagnostic(tagged.Diagnostics, DiagUnknownField)
	if diag == nil || diag.RuleID != "rule_123" || diag.Suggestion != "client.ip.reputation" {
		t.Fatalf("tagged diagnostic = %+v", diag)
	}

	badVersion := CompilePolicy(basePolicy(func(p *PolicyDocument) {
		p.LanguageVersion = "2.0"
	}), CompileOptions{})
	if !containsCode(badVersion.Diagnostics, DiagUnsupportedLanguageVersion) {
		t.Fatalf("expected UNSUPPORTED_LANGUAGE_VERSION, got %+v", badVersion.Diagnostics)
	}

	actionPolicy := CompilePolicy(basePolicy(func(p *PolicyDocument) {
		url := "javascript:alert(1)"
		p.Rules = []PolicyRule{
			{ID: "r1", Name: "bad", Enabled: true, Priority: 1, Expression: "true", Action: WAFAction{Type: "redirect", Status: numberPtr(302), URL: url}},
			{ID: "r2", Name: "bad", Enabled: true, Priority: 1, Expression: "true", Action: WAFAction{Type: "rate_limit", Config: &RateLimitConfig{Limit: 0, WindowMs: 0, Key: []string{"client.ip"}, ExceedAction: "block"}}},
		}
	}), CompileOptions{})
	if !containsCode(actionPolicy.Diagnostics, DiagInvalidRedirectURL) {
		t.Fatalf("missing INVALID_REDIRECT_URL: %+v", actionPolicy.Diagnostics)
	}
	if !containsCode(actionPolicy.Diagnostics, DiagInvalidActionParam) {
		t.Fatalf("missing INVALID_ACTION_PARAM: %+v", actionPolicy.Diagnostics)
	}
	if actionPolicy.Policy != nil {
		t.Fatal("invalid policy should not compile")
	}
}

func TestPolicyEvaluation(t *testing.T) {
	sqliPolicy := basePolicy(func(p *PolicyDocument) {
		p.Rules = []PolicyRule{
			{ID: "r1", Name: "Block SQLi", Enabled: true, Priority: 100, Expression: "attack.sqli == true", Action: WAFAction{Type: "block", Status: numberPtr(403)}},
		}
	})
	compiled := compilePolicyOK(t, sqliPolicy)

	decision := EvaluatePolicy(compiled, RequestContext{"attack.sqli": true}, EvalOptions{})
	if decision.Effect != EffectBlock || !decision.Enforced || len(decision.MatchedRules) != 1 || decision.MatchedRules[0].ID != "r1" {
		t.Fatalf("terminal decision = %+v", decision)
	}
	fallback := EvaluatePolicy(compiled, RequestContext{"attack.sqli": false}, EvalOptions{})
	if fallback.Effect != EffectAllow {
		t.Fatalf("fallback effect = %s", fallback.Effect)
	}
	if _, ok := fallback.Action.(DefaultPolicyAction); !ok {
		t.Fatalf("fallback action = %#v", fallback.Action)
	}

	unknownBlockDefault := compilePolicyOK(t, basePolicy(func(p *PolicyDocument) {
		p.DefaultAction = "block"
		p.Rules = []PolicyRule{{ID: "r1", Name: "sqli", Enabled: true, Priority: 1, Expression: "attack.sqli == true", Action: WAFAction{Type: "allow"}}}
	}))
	if decision := EvaluatePolicy(unknownBlockDefault, RequestContext{}, EvalOptions{}); decision.Effect != EffectBlock {
		t.Fatalf("unknown matched with block default: %+v", decision)
	}

	logThenBlock := compilePolicyOK(t, basePolicy(func(p *PolicyDocument) {
		event := "admin_access"
		p.Rules = []PolicyRule{
			{ID: "log1", Name: "log admin", Enabled: true, Priority: 200, Expression: `request.path starts_with "/admin"`, Action: WAFAction{Type: "log", Event: &event}},
			{ID: "block1", Name: "block admin", Enabled: true, Priority: 100, Expression: `request.path starts_with "/admin"`, Action: WAFAction{Type: "block"}},
		}
	}))
	decision = EvaluatePolicy(logThenBlock, RequestContext{"request.path": "/admin/users"}, EvalOptions{})
	if decision.Effect != EffectBlock || len(decision.Events) != 1 || decision.Events[0].Event == nil || *decision.Events[0].Event != "admin_access" {
		t.Fatalf("log/block decision = %+v", decision)
	}
	if len(decision.MatchedRules) != 2 || decision.MatchedRules[0].ID != "log1" || decision.MatchedRules[1].ID != "block1" {
		t.Fatalf("matched rule order = %+v", decision.MatchedRules)
	}

	priority := compilePolicyOK(t, basePolicy(func(p *PolicyDocument) {
		p.Rules = []PolicyRule{
			{ID: "allow1", Name: "allow api", Enabled: true, Priority: 100, Expression: `request.path starts_with "/api"`, Action: WAFAction{Type: "allow"}},
			{ID: "block1", Name: "block api", Enabled: true, Priority: 200, Expression: `request.path starts_with "/api"`, Action: WAFAction{Type: "block"}},
		}
	}))
	if decision := EvaluatePolicy(priority, RequestContext{"request.path": "/api/x"}, EvalOptions{}); decision.Effect != EffectBlock {
		t.Fatalf("priority decision = %s", decision.Effect)
	}

	tie := compilePolicyOK(t, basePolicy(func(p *PolicyDocument) {
		p.Rules = []PolicyRule{
			{ID: "b", Name: "b", Enabled: true, Priority: 100, Expression: "true", Action: WAFAction{Type: "block"}},
			{ID: "a", Name: "a", Enabled: true, Priority: 100, Expression: "true", Action: WAFAction{Type: "allow"}},
		}
	}))
	if decision := EvaluatePolicy(tie, RequestContext{}, EvalOptions{}); decision.Effect != EffectAllow {
		t.Fatalf("tie decision = %s", decision.Effect)
	}

	disabled := compilePolicyOK(t, basePolicy(func(p *PolicyDocument) {
		p.Rules = []PolicyRule{{ID: "r1", Name: "off", Enabled: false, Priority: 1, Expression: "true", Action: WAFAction{Type: "block"}}}
	}))
	if decision := EvaluatePolicy(disabled, RequestContext{}, EvalOptions{}); decision.Effect != EffectAllow {
		t.Fatalf("disabled rule decision = %s", decision.Effect)
	}
	disabledPolicy := *disabled
	disabledPolicy.Enabled = false
	if decision := EvaluatePolicy(&disabledPolicy, RequestContext{}, EvalOptions{}); decision.Effect != EffectAllow {
		t.Fatalf("disabled policy decision = %s", decision.Effect)
	}

	simulated := compilePolicyOK(t, basePolicy(func(p *PolicyDocument) {
		p.Mode = "simulate"
		p.Rules = sqliPolicy.Rules
	}))
	if decision := EvaluatePolicy(simulated, RequestContext{"attack.sqli": true}, EvalOptions{}); decision.Effect != EffectBlock || decision.Enforced {
		t.Fatalf("simulation decision = %+v", decision)
	}

	rateLimitPolicy := compilePolicyOK(t, basePolicy(func(p *PolicyDocument) {
		p.Rules = []PolicyRule{{
			ID: "rl", Name: "api limit", Enabled: true, Priority: 10,
			Expression: `request.path starts_with "/api"`,
			Action: WAFAction{Type: "rate_limit", Config: &RateLimitConfig{
				Limit: 100, WindowMs: 60000, Key: []string{"client.ip", "request.path"}, ExceedAction: "block", Status: numberPtr(429),
			}},
		}}
	}))
	decision = EvaluatePolicy(rateLimitPolicy, RequestContext{"request.path": "/api/x", "client.ip": "203.0.113.9"}, EvalOptions{})
	if len(decision.RateLimits) != 1 || decision.RateLimits[0].Key != "203.0.113.9|/api/x" || decision.Effect != EffectAllow {
		t.Fatalf("rate limit decision = %+v", decision)
	}
	if key := RateLimitKey(RateLimitConfig{Limit: 1, WindowMs: 1, Key: []string{"client.ip"}, ExceedAction: "block"}, RequestContext{}); key != "-" {
		t.Fatalf("missing rate limit key = %q", key)
	}

	results := SimulatePolicy(compiled, []SimulationRequest{
		{Name: "attack", Context: RequestContext{"attack.sqli": true}},
		{Name: "clean", Context: RequestContext{"attack.sqli": false}},
	}, EvalOptions{})
	if results[0].Decision.Effect != EffectBlock || results[1].Decision.Effect != EffectAllow || results[0].Decision.Trace == nil {
		t.Fatalf("simulation results = %+v", results)
	}
	tracedDecision := EvaluatePolicy(compiled, RequestContext{}, EvalOptions{Trace: true})
	if len(tracedDecision.Trace) == 0 || tracedDecision.Trace[0].Value != "unknown" || tracedDecision.Trace[0].Reason != "left_unknown" {
		t.Fatalf("trace = %+v", tracedDecision.Trace)
	}
}

func TestHTTPBinding(t *testing.T) {
	started := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	req, err := http.NewRequest("POST", "https://Example.COM.:8443/a%2Fb/../c?x=1&x=2&y=a+b%2Fc&bad=%zz", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "Example.COM.:8443"
	req.RemoteAddr = "203.0.113.9:5555"
	req.Header.Set("User-Agent", "curl/8.0")
	req.Header.Add("X-Multi", "first")
	req.Header.Add("X-Multi", "second")
	req.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}

	ctx := BindHTTP(req, HTTPBindOptions{
		RequestID:     "req-1",
		StartedAt:     started,
		ClientIP:      "198.51.100.7",
		Body:          []byte("hello"),
		BodyInspected: true,
	})

	want := map[string]any{
		"request.id":        "req-1",
		"request.timestamp": started.UnixMilli(),
		"request.method":    "POST",
		"request.path":      "/a/c",
		"request.host":      "example.com",
		"request.scheme":    "https",
		"request.body":      "hello",
		"client.ip":         "198.51.100.7",
		"tls.version":       "1.3",
	}
	for key, expected := range want {
		if got := ctx[key]; got != expected {
			t.Errorf("context[%q] = %#v, want %#v", key, got, expected)
		}
	}
	if got := ctx["request.size"]; got != int64(5) {
		t.Errorf("request.size = %#v, want 5", got)
	}
	query, ok := ctx["request.query"].(map[string]string)
	if !ok {
		t.Fatalf("request.query = %#v", ctx["request.query"])
	}
	if query["x"] != "1" || query["y"] != "a b/c" || query["bad"] != "%zz" {
		t.Errorf("query = %#v", query)
	}
	headers, ok := ctx["request.headers"].(map[string]string)
	if !ok {
		t.Fatalf("request.headers = %#v", ctx["request.headers"])
	}
	if headers["User-Agent"] != "curl/8.0" || headers["X-Multi"] != "first" {
		t.Errorf("headers = %#v", headers)
	}

	// Body is omitted unless inspected, TLS version omitted without TLS, and
	// path decoding is lenient.
	plain, _ := http.NewRequest("GET", "http://Example.com/a%2fb", nil)
	plain.RemoteAddr = "192.0.2.4:1234"
	plainCtx := BindHTTP(plain, HTTPBindOptions{StartedAt: started})
	if plainCtx["request.path"] != "/a/b" {
		t.Errorf("plain path = %#v", plainCtx["request.path"])
	}
	if _, exists := plainCtx["request.body"]; exists {
		t.Errorf("body should be omitted when not inspected")
	}
	if _, exists := plainCtx["tls.version"]; exists {
		t.Errorf("tls.version should be omitted without TLS")
	}
	if plainCtx["request.host"] != "example.com" || plainCtx["request.scheme"] != "http" || plainCtx["client.ip"] != "192.0.2.4" {
		t.Errorf("plain context = %#v", plainCtx)
	}
	if plainCtx["request.id"] == "" {
		t.Error("request.id should be generated")
	}

	// Context metadata is used when options omit it.
	metaReq := plain.Clone(WithRequestMeta(plain.Context(), RequestMeta{ID: "meta-id", StartedAt: started}))
	metaCtx := BindHTTP(metaReq, HTTPBindOptions{})
	if metaCtx["request.id"] != "meta-id" || metaCtx["request.timestamp"] != started.UnixMilli() {
		t.Errorf("meta context = %#v", metaCtx)
	}

	// Body cap.
	big := make([]byte, MaxInspectBody+32)
	bigCtx := BindHTTP(plain, HTTPBindOptions{Body: big, BodyInspected: true})
	if body, ok := bigCtx["request.body"].(string); !ok || len(body) != MaxInspectBody {
		t.Errorf("capped body length = %d", len(body))
	}
}

func TestHTTPNeeds(t *testing.T) {
	policy := compilePolicyOK(t, basePolicy(func(p *PolicyDocument) {
		p.Rules = []PolicyRule{
			{ID: "r1", Name: "body", Enabled: true, Priority: 1, Expression: `request.body contains "x"`, Action: WAFAction{Type: "block"}},
			{ID: "r2", Name: "headers", Enabled: true, Priority: 2, Expression: `request.headers["user-agent"] contains "curl"`, Action: WAFAction{Type: "block"}},
			{ID: "r3", Name: "query", Enabled: true, Priority: 3, Expression: `request.query["q"] == "1"`, Action: WAFAction{Type: "block"}},
			{ID: "r4", Name: "tls", Enabled: true, Priority: 4, Expression: `tls.version == "1.3"`, Action: WAFAction{Type: "block"}},
			{ID: "r5", Name: "disabled", Enabled: false, Priority: 5, Expression: `request.path starts_with "/x"`, Action: WAFAction{Type: "block"}},
		}
	}))
	needs := policy.Needs()
	for _, flag := range []Needs{NeedBody, NeedHeaders, NeedQuery, NeedTLS} {
		if needs&flag == 0 {
			t.Errorf("needs %s missing flag %s", needs, flag)
		}
	}
	if needs&NeedPath != 0 {
		t.Errorf("disabled path rule should not set NeedPath: %s", needs)
	}
	if needs.String() == "none" {
		t.Error("Needs.String should list flags")
	}
	disabled := CompiledPolicy{Enabled: false}
	if got := disabled.Needs(); got != 0 {
		t.Errorf("disabled policy needs = %s", got)
	}
}

func TestQuoteString(t *testing.T) {
	quoted := QuoteString("a\"b\\c\nd\x01")
	parsed := ParseExpression("request.path == " + quoted)
	if len(errorCodes(parsed.Diagnostics)) != 0 {
		t.Fatalf("quoted string does not lex: %+v", parsed.Diagnostics)
	}
	literal := parsed.Expression.Right
	if literal == nil || literal.Value != "a\"b\\c\nd\x01" {
		t.Fatalf("round-trip = %#v", literal.Value)
	}
}

func TestValidateRedirectURL(t *testing.T) {
	valid := []string{"https://example.com/", "http://example.com/a?b=1", "https://example.com:8443/x"}
	for _, raw := range valid {
		if problem := ValidateRedirectURL(raw); problem != "" {
			t.Errorf("ValidateRedirectURL(%q) = %q", raw, problem)
		}
	}
	invalid := []string{"javascript:alert(1)", "/relative", "https://user:pass@example.com/", "https://example.com/#frag", "https://example.com/" + strings.Repeat("a", 2050)}
	for _, raw := range invalid {
		if problem := ValidateRedirectURL(raw); problem == "" {
			t.Errorf("ValidateRedirectURL(%q) accepted", raw)
		}
	}
}
