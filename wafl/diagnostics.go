package wafl

import "unicode/utf16"

// DiagnosticCode is a stable, public diagnostic identifier. Never repurpose or
// rename an existing code.
type DiagnosticCode string

const (
	DiagSyntaxError                DiagnosticCode = "SYNTAX_ERROR"
	DiagUnexpectedToken            DiagnosticCode = "UNEXPECTED_TOKEN"
	DiagUnterminatedString         DiagnosticCode = "UNTERMINATED_STRING"
	DiagInvalidEscape              DiagnosticCode = "INVALID_ESCAPE"
	DiagInvalidNumber              DiagnosticCode = "INVALID_NUMBER"
	DiagInvalidIP                  DiagnosticCode = "INVALID_IP"
	DiagInvalidCIDR                DiagnosticCode = "INVALID_CIDR"
	DiagInvalidDuration            DiagnosticCode = "INVALID_DURATION"
	DiagExpressionTooLong          DiagnosticCode = "EXPRESSION_TOO_LONG"
	DiagNestingTooDeep             DiagnosticCode = "NESTING_TOO_DEEP"
	DiagChainedComparison          DiagnosticCode = "CHAINED_COMPARISON"
	DiagUnknownField               DiagnosticCode = "UNKNOWN_FIELD"
	DiagUnknownDataset             DiagnosticCode = "UNKNOWN_DATASET"
	DiagUnknownAction              DiagnosticCode = "UNKNOWN_ACTION"
	DiagUnsupportedAction          DiagnosticCode = "UNSUPPORTED_ACTION"
	DiagInvalidActionParam         DiagnosticCode = "INVALID_ACTION_PARAM"
	DiagInvalidRedirectURL         DiagnosticCode = "INVALID_REDIRECT_URL"
	DiagTypeMismatch               DiagnosticCode = "TYPE_MISMATCH"
	DiagInvalidOperatorForType     DiagnosticCode = "INVALID_OPERATOR_FOR_TYPE"
	DiagRegexLiteralRequired       DiagnosticCode = "REGEX_LITERAL_REQUIRED"
	DiagInvalidRegex               DiagnosticCode = "INVALID_REGEX"
	DiagRegexUnsafe                DiagnosticCode = "REGEX_UNSAFE"
	DiagRegexTooLong               DiagnosticCode = "REGEX_TOO_LONG"
	DiagNullComparison             DiagnosticCode = "NULL_COMPARISON"
	DiagDuplicateRuleID            DiagnosticCode = "DUPLICATE_RULE_ID"
	DiagInvalidPolicy              DiagnosticCode = "INVALID_POLICY"
	DiagUnsupportedLanguageVersion DiagnosticCode = "UNSUPPORTED_LANGUAGE_VERSION"
	DiagEdgeRuntimeUnsupported     DiagnosticCode = "EDGE_RUNTIME_UNSUPPORTED"
)

// Severity is "error" or "warning".
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Diagnostic describes one parser, type-checker, or policy validation issue.
type Diagnostic struct {
	Code       DiagnosticCode `json:"code"`
	Message    string         `json:"message"`
	Severity   Severity       `json:"severity"`
	Span       Span           `json:"span"`
	RuleID     string         `json:"ruleId,omitempty"`
	Suggestion string         `json:"suggestion,omitempty"`
}

// DiagnosticBag accumulates diagnostics in emission order.
type DiagnosticBag struct {
	items []Diagnostic
}

func (b *DiagnosticBag) Error(code DiagnosticCode, message string, span Span) {
	b.items = append(b.items, Diagnostic{
		Code:     code,
		Message:  message,
		Severity: SeverityError,
		Span:     span,
	})
}

func (b *DiagnosticBag) ErrorWithSuggestion(code DiagnosticCode, message string, span Span, suggestion string) {
	b.items = append(b.items, Diagnostic{
		Code:       code,
		Message:    message,
		Severity:   SeverityError,
		Span:       span,
		Suggestion: suggestion,
	})
}

func (b *DiagnosticBag) ErrorForRule(code DiagnosticCode, message string, span Span, ruleID string) {
	b.items = append(b.items, Diagnostic{
		Code:     code,
		Message:  message,
		Severity: SeverityError,
		Span:     span,
		RuleID:   ruleID,
	})
}

func (b *DiagnosticBag) Warning(code DiagnosticCode, message string, span Span) {
	b.items = append(b.items, Diagnostic{
		Code:     code,
		Message:  message,
		Severity: SeverityWarning,
		Span:     span,
	})
}

func (b *DiagnosticBag) Push(d Diagnostic) {
	b.items = append(b.items, d)
}

func (b *DiagnosticBag) All() []Diagnostic {
	return append([]Diagnostic(nil), b.items...)
}

func (b *DiagnosticBag) HasErrors() bool {
	for _, d := range b.items {
		if d.Severity == SeverityError {
			return true
		}
	}
	return false
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// Levenshtein computes the UTF-16 code-unit edit distance, matching the
// JavaScript reference implementation.
func Levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	ar := utf16.Encode([]rune(a))
	br := utf16.Encode([]rune(b))
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	prev := make([]int, len(br)+1)
	curr := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		curr[0] = i
		ca := ar[i-1]
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ca == br[j-1] {
				cost = 0
			}
			a1 := prev[j] + 1
			b1 := curr[j-1] + 1
			c1 := prev[j-1] + cost
			if b1 < a1 {
				a1 = b1
			}
			if c1 < a1 {
				a1 = c1
			}
			curr[j] = a1
		}
		prev, curr = curr, prev
	}
	return prev[len(br)]
}

// Closest returns the nearest candidate within a conservative edit distance,
// or the empty string when no candidate qualifies. Ties go to the first
// candidate, matching the TypeScript reference.
func Closest(word string, candidates []string) string {
	best := ""
	bestDistance := int(^uint(0) >> 1)
	for _, candidate := range candidates {
		d := Levenshtein(word, candidate)
		if d < bestDistance {
			bestDistance = d
			best = candidate
		}
	}
	if best == "" && len(candidates) == 0 {
		return ""
	}
	threshold := int(float64(utf16Len(word)) * 0.34)
	if threshold < 2 {
		threshold = 2
	}
	if bestDistance <= threshold {
		return best
	}
	return ""
}
