package wafl

import (
	"fmt"
	"regexp"
	"strings"
)

const MaxRegexLength = 512

// RegexCheck is the outcome of static and RE2 validation of a matches literal.
type RegexCheck struct {
	OK      bool           `json:"ok"`
	Code    DiagnosticCode `json:"code,omitempty"`
	Message string         `json:"message,omitempty"`
}

func hasBackreference(source string) bool {
	for i := 0; i+1 < len(source); i++ {
		if source[i] == '\\' && source[i+1] >= '1' && source[i+1] <= '9' {
			return true
		}
	}
	return false
}

func isUnboundedBraceAt(source string, pos int) bool {
	if pos >= len(source) || source[pos] != '{' {
		return false
	}
	closeIdx := strings.IndexByte(source[pos+1:], '}')
	if closeIdx < 0 {
		return false
	}
	closeIdx += pos + 1
	inner := source[pos+1 : closeIdx]
	if len(inner) < 2 || inner[len(inner)-1] != ',' {
		return false
	}
	for i := 0; i < len(inner)-1; i++ {
		if !isDigit(inner[i]) {
			return false
		}
	}
	return true
}

// AnalyzeRegex performs conservative static analysis for the matches operator
// and enforces the RE2 engine used by the Go runtime.
func AnalyzeRegex(source string) RegexCheck {
	if utf16Len(source) > MaxRegexLength {
		return RegexCheck{
			OK:      false,
			Code:    DiagRegexTooLong,
			Message: fmt.Sprintf("Regular expression is %d characters; the limit is %d.", utf16Len(source), MaxRegexLength),
		}
	}

	if hasBackreference(source) {
		return RegexCheck{
			OK:      false,
			Code:    DiagRegexUnsafe,
			Message: "Backreferences are not supported by the bounded regex engine.",
		}
	}
	if strings.Contains(source, `\k<`) {
		return RegexCheck{
			OK:      false,
			Code:    DiagRegexUnsafe,
			Message: "Named backreferences are not supported by the bounded regex engine.",
		}
	}
	for _, construct := range []string{"(?=", "(?!", "(?<=", "(?<!", "(?>", "(?(", "(?P="} {
		if strings.Contains(source, construct) {
			return RegexCheck{
				OK:      false,
				Code:    DiagRegexUnsafe,
				Message: fmt.Sprintf("Lookaround, atomic groups, and conditionals are not supported (found '%s').", construct),
			}
		}
	}

	// Detect a quantified group whose body already contains an unbounded
	// quantifier: (a+)+, (a*)*, (\w+)*, and friends.
	type frame struct {
		unbounded bool
	}
	stack := []frame{{unbounded: false}}
	inClass := false
	for i := 0; i < len(source); i++ {
		ch := source[i]
		if ch == '\\' {
			i++
			continue
		}
		if inClass {
			if ch == ']' {
				inClass = false
			}
			continue
		}
		if ch == '[' {
			inClass = true
			continue
		}
		if ch == '(' {
			stack = append(stack, frame{})
			continue
		}
		if ch == ')' {
			if len(stack) == 1 {
				break
			}
			group := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			var next byte
			if i+1 < len(source) {
				next = source[i+1]
			}
			quantified := next == '*' || next == '+' || (next == '{' && isUnboundedBraceAt(source, i+1))
			if quantified && group.unbounded {
				return RegexCheck{
					OK:      false,
					Code:    DiagRegexUnsafe,
					Message: "Nested unbounded quantifiers are not allowed (catastrophic backtracking risk).",
				}
			}
			if group.unbounded {
				stack[len(stack)-1].unbounded = true
			}
			continue
		}
		if ch == '*' || ch == '+' {
			stack[len(stack)-1].unbounded = true
			continue
		}
		if ch == '{' && isUnboundedBraceAt(source, i) {
			stack[len(stack)-1].unbounded = true
		}
	}

	if _, err := regexp.Compile(source); err != nil {
		return RegexCheck{
			OK:      false,
			Code:    DiagInvalidRegex,
			Message: fmt.Sprintf("Invalid regular expression: %v", err),
		}
	}

	return RegexCheck{OK: true}
}
