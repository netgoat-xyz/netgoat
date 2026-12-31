package wafl

import (
	"fmt"
	"math"
	"net/url"
	"strings"
)

const MaxNestingDepth = 64

const (
	precOr      = 1
	precAnd     = 2
	precCompare = 3
	precNot     = 4
)

// ActionNames lists all action names understood by the parser, including the
// deliberately unsupported execute action.
var ActionNames = []string{"allow", "block", "challenge", "log", "redirect", "rate_limit", "execute"}

func binaryPrecedence(token, next Token) int {
	switch token.Kind {
	case TokenOr:
		return precOr
	case TokenAnd:
		return precAnd
	case TokenEq, TokenNe, TokenGt, TokenGe, TokenLt, TokenLe,
		TokenContains, TokenStartsWith, TokenEndsWith, TokenMatches, TokenIn:
		return precCompare
	case TokenNot:
		if next.Kind == TokenIn {
			return precCompare
		}
		return -1
	default:
		return -1
	}
}

func tokenToBinaryOp(token Token) string {
	switch token.Kind {
	case TokenOr:
		return OpOr
	case TokenAnd:
		return OpAnd
	case TokenEq:
		return OpEq
	case TokenNe:
		return OpNe
	case TokenGt:
		return OpGt
	case TokenGe:
		return OpGe
	case TokenLt:
		return OpLt
	case TokenLe:
		return OpLe
	case TokenContains:
		return OpContains
	case TokenStartsWith:
		return OpStartsWith
	case TokenEndsWith:
		return OpEndsWith
	case TokenMatches:
		return OpMatches
	case TokenIn:
		return OpIn
	default:
		return ""
	}
}

func isComparison(op string) bool {
	return op != OpAnd && op != OpOr
}

func isIntegerNumber(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v
}

type parser struct {
	tokens   []Token
	position int
	bag      *DiagnosticBag
	maxDepth int
}

func newParser(tokens []Token, bag *DiagnosticBag) *parser {
	return &parser{tokens: tokens, bag: bag, maxDepth: MaxNestingDepth}
}

func (p *parser) peek(offset int) Token {
	idx := p.position + offset
	if idx >= len(p.tokens) {
		idx = len(p.tokens) - 1
	}
	if idx < 0 {
		idx = 0
	}
	return p.tokens[idx]
}

func (p *parser) next() Token {
	token := p.peek(0)
	if token.Kind != TokenEOF {
		p.position++
	}
	return token
}

func (p *parser) expect(kind TokenKind, message string) Token {
	token := p.peek(0)
	if token.Kind == kind {
		return p.next()
	}
	p.bag.Error(DiagUnexpectedToken, message, Span{Start: token.Start, End: token.End})
	return token
}

func (p *parser) parseExpression(minPrecedence, depth int) *Expr {
	if depth > p.maxDepth {
		token := p.peek(0)
		p.bag.Error(
			DiagNestingTooDeep,
			fmt.Sprintf("Expression nesting exceeds the limit of %d.", p.maxDepth),
			Span{Start: token.Start, End: token.End},
		)
		return &Expr{Kind: ExprError, Span: Span{Start: token.Start, End: token.End}}
	}

	left := p.parseUnary(depth)

	for {
		token := p.peek(0)
		precedence := binaryPrecedence(token, p.peek(1))
		if precedence == -1 || precedence < minPrecedence {
			break
		}

		var op string
		var opEnd int
		if token.Kind == TokenNot {
			p.next()
			inToken := p.next()
			op = OpNotIn
			opEnd = inToken.End
		} else {
			p.next()
			op = tokenToBinaryOp(token)
			opEnd = token.End
		}

		if left.Kind == ExprBinary && isComparison(left.Op) && isComparison(op) {
			p.bag.Error(
				DiagChainedComparison,
				"Chained comparisons are ambiguous. Use parentheses and explicit 'and'.",
				Span{Start: token.Start, End: opEnd},
			)
		}

		right := p.parseExpression(precedence+1, depth+1)
		left = &Expr{
			Kind:  ExprBinary,
			Op:    op,
			Left:  left,
			Right: right,
			Span:  Span{Start: left.Span.Start, End: right.Span.End},
		}
	}

	return left
}

func (p *parser) parseUnary(depth int) *Expr {
	token := p.peek(0)
	if token.Kind == TokenNot {
		p.next()
		operand := p.parseExpression(precNot, depth+1)
		return &Expr{
			Kind:    ExprUnary,
			Op:      "not",
			Operand: operand,
			Span:    Span{Start: token.Start, End: operand.Span.End},
		}
	}
	return p.parsePostfix(depth)
}

func (p *parser) parsePostfix(depth int) *Expr {
	target := p.parsePrimary(depth)
	for p.peek(0).Kind == TokenLBracket {
		open := p.next()
		index := p.parseExpression(0, depth+1)
		closeTok := p.expect(TokenRBracket, "Expected ']' after index expression.")
		end := open.End
		if closeTok.Kind == TokenRBracket {
			end = closeTok.End
		}
		target = &Expr{
			Kind:   ExprIndex,
			Target: target,
			Index:  index,
			Span:   Span{Start: target.Span.Start, End: end},
		}
	}
	return target
}

func (p *parser) parsePrimary(depth int) *Expr {
	token := p.peek(0)
	switch token.Kind {
	case TokenString:
		p.next()
		v, _ := token.Value.(string)
		return &Expr{Kind: ExprLiteral, Value: v, LiteralType: TypeString, Span: Span{Start: token.Start, End: token.End}}
	case TokenInteger:
		p.next()
		v, _ := token.Value.(float64)
		return &Expr{Kind: ExprLiteral, Value: v, LiteralType: TypeInteger, Span: Span{Start: token.Start, End: token.End}}
	case TokenNumber:
		p.next()
		v, _ := token.Value.(float64)
		return &Expr{Kind: ExprLiteral, Value: v, LiteralType: TypeNumber, Span: Span{Start: token.Start, End: token.End}}
	case TokenDuration:
		p.next()
		v, _ := token.Value.(float64)
		return &Expr{Kind: ExprLiteral, Value: v, LiteralType: TypeDuration, Span: Span{Start: token.Start, End: token.End}}
	case TokenIP:
		p.next()
		return &Expr{Kind: ExprLiteral, Value: token.Text, LiteralType: TypeIP, Span: Span{Start: token.Start, End: token.End}}
	case TokenCIDR:
		p.next()
		return &Expr{Kind: ExprLiteral, Value: token.Text, LiteralType: TypeCIDR, Span: Span{Start: token.Start, End: token.End}}
	case TokenTrue:
		p.next()
		return &Expr{Kind: ExprLiteral, Value: true, LiteralType: TypeBoolean, Span: Span{Start: token.Start, End: token.End}}
	case TokenFalse:
		p.next()
		return &Expr{Kind: ExprLiteral, Value: false, LiteralType: TypeBoolean, Span: Span{Start: token.Start, End: token.End}}
	case TokenNull:
		p.next()
		return &Expr{Kind: ExprLiteral, Value: nil, LiteralType: TypeNull, Span: Span{Start: token.Start, End: token.End}}
	case TokenIdent:
		p.next()
		return &Expr{Kind: ExprField, Path: token.Text, Span: Span{Start: token.Start, End: token.End}}
	case TokenDataset:
		p.next()
		name, _ := token.Value.(string)
		if name == "" {
			name = strings.TrimPrefix(token.Text, "$")
		}
		return &Expr{Kind: ExprDataset, Name: name, Span: Span{Start: token.Start, End: token.End}}
	case TokenLParen:
		p.next()
		inner := p.parseExpression(0, depth+1)
		p.expect(TokenRParen, "Expected ')' to close the group.")
		return inner
	default:
		p.next()
		found := "end of input"
		if token.Kind != TokenEOF {
			found = "'" + token.Text + "'"
		}
		p.bag.Error(
			DiagUnexpectedToken,
			fmt.Sprintf("Expected an expression, found %s.", found),
			Span{Start: token.Start, End: token.End},
		)
		return &Expr{Kind: ExprError, Span: Span{Start: token.Start, End: token.End}}
	}
}

// ParseResult is the result of parsing a WAFL expression.
type ParseResult struct {
	Expression  *Expr        `json:"expression"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// ParseExpression parses a WAFL expression.
func ParseExpression(source string) ParseResult {
	lexed := Tokenize(source)
	var bag DiagnosticBag
	for _, d := range lexed.Diagnostics {
		bag.Push(d)
	}
	p := newParser(lexed.Tokens, &bag)
	expression := p.parseExpression(0, 0)
	if p.peek(0).Kind != TokenEOF {
		token := p.peek(0)
		bag.Error(
			DiagUnexpectedToken,
			fmt.Sprintf("Unexpected token '%s' after expression.", token.Text),
			Span{Start: token.Start, End: token.End},
		)
	}
	return ParseResult{Expression: expression, Diagnostics: bag.All()}
}

// ParsedRule is the parsed shorthand form action if expression.
type ParsedRule struct {
	Action      *WAFAction   `json:"action,omitempty"`
	Expression  *Expr        `json:"expression,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// ValidateRedirectURL returns an empty string when raw is a valid absolute
// http(s) redirect URL without credentials or a fragment, otherwise a message.
func ValidateRedirectURL(raw string) string {
	if utf16Len(raw) > 2048 {
		return "Redirect URL is longer than 2048 characters."
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" {
		return "Redirect URL must be an absolute URL."
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "Redirect URL must use http or https."
	}
	if parsed.Host == "" || parsed.Opaque != "" {
		return "Redirect URL must be an absolute URL."
	}
	if parsed.User != nil {
		username := parsed.User.Username()
		password, hasPassword := parsed.User.Password()
		if username != "" || (hasPassword && password != "") {
			return "Redirect URL must not contain credentials."
		}
	}
	if parsed.Fragment != "" || parsed.RawFragment != "" {
		return "Redirect URL must not contain a fragment."
	}
	return ""
}

func actionNameKnown(name string) bool {
	for _, candidate := range ActionNames {
		if candidate == name {
			return true
		}
	}
	return false
}

// ParseRule parses the editor shorthand `action[(params)] if condition`.
func ParseRule(source string) ParsedRule {
	lexed := Tokenize(source)
	var bag DiagnosticBag
	for _, d := range lexed.Diagnostics {
		bag.Push(d)
	}
	p := newParser(lexed.Tokens, &bag)
	first := p.peek(0)
	if first.Kind != TokenIdent {
		bag.Error(
			DiagUnexpectedToken,
			"A rule must start with an action such as block or allow.",
			Span{Start: first.Start, End: first.End},
		)
		return ParsedRule{Diagnostics: bag.All()}
	}
	name := first.Text
	if !actionNameKnown(name) {
		bag.ErrorWithSuggestion(
			DiagUnknownAction,
			fmt.Sprintf("Unknown action '%s'.", name),
			Span{Start: first.Start, End: first.End},
			Closest(name, ActionNames),
		)
		return ParsedRule{Diagnostics: bag.All()}
	}
	p.next()

	if name == "execute" {
		bag.Error(
			DiagUnsupportedAction,
			"'execute' is deliberately unsupported: WAFL policies cannot execute arbitrary code.",
			Span{Start: first.Start, End: first.End},
		)
		return ParsedRule{Diagnostics: bag.All()}
	}

	var args []Token
	if p.peek(0).Kind == TokenLParen {
		p.next()
		for p.peek(0).Kind != TokenRParen && p.peek(0).Kind != TokenEOF {
			args = append(args, p.next())
			if p.peek(0).Kind == TokenComma {
				p.next()
			} else {
				break
			}
		}
		p.expect(TokenRParen, "Expected ')' after action parameters.")
	}

	ifToken := p.expect(TokenIf, "Expected 'if' between the action and the condition.")
	var expression *Expr
	if ifToken.Kind == TokenIf {
		expression = p.parseExpression(0, 0)
	}
	if p.peek(0).Kind != TokenEOF {
		token := p.peek(0)
		bag.Error(
			DiagUnexpectedToken,
			fmt.Sprintf("Unexpected token '%s' after rule.", token.Text),
			Span{Start: token.Start, End: token.End},
		)
	}

	actionSpan := Span{Start: first.Start, End: first.End}
	if len(args) > 0 {
		actionSpan.End = args[len(args)-1].End
	}
	action := buildAction(name, args, actionSpan, &bag)
	return ParsedRule{Action: action, Expression: expression, Diagnostics: bag.All()}
}

func buildAction(name string, args []Token, span Span, bag *DiagnosticBag) *WAFAction {
	noArgs := func() bool {
		if len(args) > 0 {
			bag.Error(DiagInvalidActionParam, fmt.Sprintf("Action '%s' does not accept parameters.", name), span)
			return false
		}
		return true
	}

	switch name {
	case "allow":
		if noArgs() {
			return &WAFAction{Type: "allow"}
		}
		return nil

	case "block":
		if len(args) == 0 {
			return &WAFAction{Type: "block"}
		}
		status := math.NaN()
		if args[0].Kind == TokenInteger {
			status, _ = args[0].Value.(float64)
		}
		if len(args) != 1 || !isIntegerNumber(status) || status < 400 || status > 599 {
			bag.Error(DiagInvalidActionParam, "block() accepts one status code between 400 and 599.", span)
			return nil
		}
		return &WAFAction{Type: "block", Status: numberPtr(status)}

	case "challenge":
		if len(args) == 0 {
			return &WAFAction{Type: "challenge", Challenge: "managed"}
		}
		token := args[0]
		mode := token.Text
		if token.Kind == TokenString {
			mode, _ = token.Value.(string)
		}
		if len(args) != 1 || (mode != "managed" && mode != "js") {
			bag.Error(DiagInvalidActionParam, "challenge() accepts 'managed' or 'js'.", span)
			return nil
		}
		return &WAFAction{Type: "challenge", Challenge: mode}

	case "log":
		if len(args) == 0 {
			return &WAFAction{Type: "log"}
		}
		event := ""
		isString := args[0].Kind == TokenString
		if isString {
			event, _ = args[0].Value.(string)
		}
		if len(args) != 1 || !isString || utf16Len(event) > 64 {
			bag.Error(DiagInvalidActionParam, "log() accepts one string of at most 64 characters.", span)
			return nil
		}
		return &WAFAction{Type: "log", Event: stringPtr(event)}

	case "redirect":
		status := math.NaN()
		if len(args) > 0 && args[0].Kind == TokenInteger {
			status, _ = args[0].Value.(float64)
		}
		urlText := ""
		hasURL := false
		if len(args) > 1 && args[1].Kind == TokenString {
			urlText, _ = args[1].Value.(string)
			hasURL = true
		}
		validStatus := status == 301 || status == 302 || status == 307 || status == 308
		if len(args) != 2 || !validStatus || !hasURL {
			bag.Error(DiagInvalidActionParam, "redirect() requires a status (301, 302, 307, 308) and a URL.", span)
			return nil
		}
		if problem := ValidateRedirectURL(urlText); problem != "" {
			bag.Error(DiagInvalidRedirectURL, problem, span)
			return nil
		}
		return &WAFAction{Type: "redirect", Status: numberPtr(status), URL: urlText}

	case "rate_limit":
		limit := math.NaN()
		if len(args) > 0 && args[0].Kind == TokenInteger {
			limit, _ = args[0].Value.(float64)
		}
		windowMs := math.NaN()
		if len(args) > 1 && args[1].Kind == TokenDuration {
			windowMs, _ = args[1].Value.(float64)
		}
		if len(args) != 2 || !isIntegerNumber(limit) || limit < 1 || math.IsNaN(windowMs) || math.IsInf(windowMs, 0) || windowMs < 1 {
			bag.Error(DiagInvalidActionParam, "rate_limit() requires a positive integer limit and a duration window, e.g. rate_limit(100, 1m).", span)
			return nil
		}
		return &WAFAction{
			Type: "rate_limit",
			Config: &RateLimitConfig{
				Limit:        limit,
				WindowMs:     windowMs,
				Key:          []string{"client.ip"},
				ExceedAction: "block",
				Status:       numberPtr(429),
			},
		}

	default:
		return nil
	}
}
