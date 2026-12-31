package wafl

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const MaxExpressionLength = 8192

func isDigit(ch byte) bool {
	return ch >= '0' && ch <= '9'
}

func isIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isIdentPart(ch byte) bool {
	return isIdentStart(ch) || isDigit(ch)
}

func isHex(ch byte) bool {
	return isDigit(ch) || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
}

func parseDecimalNumber(text string) float64 {
	v, err := strconv.ParseFloat(text, 64)
	if err != nil && v == 0 {
		return 0
	}
	return v
}

// TokenizeResult is the result of tokenizing a WAFL expression.
type TokenizeResult struct {
	Tokens      []Token      `json:"tokens"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// Tokenize converts a WAFL expression or rule into tokens. It never panics on
// malformed input: malformed input produces diagnostics and parser recovery.
func Tokenize(source string) TokenizeResult {
	var bag DiagnosticBag
	tokens := make([]Token, 0, 32)

	if utf16Len(source) > MaxExpressionLength {
		bag.Error(
			DiagExpressionTooLong,
			fmt.Sprintf("Expression is %d characters; the limit is %d.", utf16Len(source), MaxExpressionLength),
			Span{Start: 0, End: len(source)},
		)
	}

	push := func(kind TokenKind, start, end int) {
		tokens = append(tokens, Token{Kind: kind, Text: source[start:end], Start: start, End: end})
	}
	pushValue := func(kind TokenKind, start, end int, value any) {
		tokens = append(tokens, Token{Kind: kind, Text: source[start:end], Start: start, End: end, Value: value, HasValue: true})
	}

	i := 0
	for i < len(source) {
		ch := source[i]

		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			i++
			continue
		}

		// Strings -------------------------------------------------------
		if ch == '"' {
			start := i
			i++
			var value strings.Builder
			closed := false
			for i < len(source) {
				c := source[i]
				if c == '"' {
					i++
					closed = true
					break
				}
				if c == '\\' {
					escStart := i
					i++
					if i >= len(source) {
						break
					}
					e := source[i]
					switch e {
					case '"':
						value.WriteByte('"')
						i++
					case '\\':
						value.WriteByte('\\')
						i++
					case '/':
						value.WriteByte('/')
						i++
					case 'b':
						value.WriteByte('\b')
						i++
					case 'f':
						value.WriteByte('\f')
						i++
					case 'n':
						value.WriteByte('\n')
						i++
					case 'r':
						value.WriteByte('\r')
						i++
					case 't':
						value.WriteByte('\t')
						i++
					case 'u':
						hexEnd := i + 5
						if hexEnd > len(source) {
							hexEnd = len(source)
						}
						hex := ""
						if i+5 <= len(source) {
							hex = source[i+1 : i+5]
						}
						valid := len(hex) == 4
						if valid {
							for j := 0; j < 4; j++ {
								if !isHex(hex[j]) {
									valid = false
									break
								}
							}
						}
						if !valid {
							bag.Error(
								DiagInvalidEscape,
								fmt.Sprintf("Invalid unicode escape \\u%s.", hex),
								Span{Start: escStart, End: hexEnd},
							)
							i++
						} else {
							n, _ := strconv.ParseUint(hex, 16, 16)
							// Combine UTF-16 surrogate pairs into one Unicode
							// scalar so Go strings match the JS string value.
							if n >= 0xD800 && n <= 0xDBFF && i+11 <= len(source) && source[i+5] == '\\' && source[i+6] == 'u' {
								lowHex := source[i+7 : i+11]
								lowValid := true
								for j := 0; j < 4; j++ {
									if !isHex(lowHex[j]) {
										lowValid = false
										break
									}
								}
								if lowValid {
									low, _ := strconv.ParseUint(lowHex, 16, 16)
									if low >= 0xDC00 && low <= 0xDFFF {
										combined := 0x10000 + ((n - 0xD800) << 10) + (low - 0xDC00)
										value.WriteRune(rune(combined))
										i += 11
										break
									}
								}
							}
							value.WriteRune(rune(n))
							i += 5
						}
					default:
						bag.Error(
							DiagInvalidEscape,
							fmt.Sprintf("Unsupported escape sequence \\%c.", e),
							Span{Start: escStart, End: i + 1},
						)
						value.WriteByte(e)
						i++
					}
					continue
				}
				_, size := utf8.DecodeRuneInString(source[i:])
				if size <= 0 {
					size = 1
				}
				value.WriteString(source[i : i+size])
				i += size
			}
			if !closed {
				bag.Error(DiagUnterminatedString, "Unterminated string literal.", Span{Start: start, End: len(source)})
			}
			pushValue(TokenString, start, i, value.String())
			continue
		}

		// Datasets ------------------------------------------------------
		if ch == '$' {
			start := i
			i++
			if i >= len(source) || !isIdentStart(source[i]) {
				bag.Error(DiagSyntaxError, "Expected a dataset name after '$'.", Span{Start: start, End: i})
				continue
			}
			nameStart := i
			for i < len(source) && isIdentPart(source[i]) {
				i++
			}
			pushValue(TokenDataset, start, i, source[nameStart:i])
			continue
		}

		// IPv6 / IPv6 CIDR (before identifiers and numbers) ------------
		if ch == ':' || isHex(ch) {
			end := i
			for end < len(source) {
				c := source[end]
				if isHex(c) || c == ':' || c == '.' || c == '/' {
					end++
				} else {
					break
				}
			}
			candidate := source[i:end]
			if strings.Contains(candidate, ":") {
				slash := strings.IndexByte(candidate, '/')
				address := candidate
				if slash >= 0 {
					address = candidate[:slash]
				}
				bytes := ParseIPv6(address)
				if bytes != nil {
					if slash >= 0 {
						prefixText := candidate[slash+1:]
						valid := len(prefixText) >= 1 && len(prefixText) <= 3
						prefix := 0
						if valid {
							for j := 0; j < len(prefixText); j++ {
								if !isDigit(prefixText[j]) {
									valid = false
									break
								}
							}
						}
						if valid {
							prefix, _ = strconv.Atoi(prefixText)
							if prefix > 128 {
								valid = false
							}
						}
						if !valid {
							bag.Error(
								DiagInvalidCIDR,
								fmt.Sprintf("Invalid IPv6 CIDR '%s'.", candidate),
								Span{Start: i, End: end},
							)
						} else {
							pushValue(TokenCIDR, i, end, candidate)
						}
					} else {
						pushValue(TokenIP, i, end, candidate)
					}
					i = end
					continue
				}
				if ch == ':' || isDigit(ch) {
					bag.Error(DiagInvalidIP, fmt.Sprintf("Invalid IPv6 address '%s'.", candidate), Span{Start: i, End: end})
					i = end
					continue
				}
			}
		}

		// Durations -----------------------------------------------------
		if isDigit(ch) {
			rest := source[i:]
			// DURATION_RE = /^(\d+)(ms|s|m|h|d)(?![A-Za-z0-9_])/
			digitEnd := 0
			for digitEnd < len(rest) && isDigit(rest[digitEnd]) {
				digitEnd++
			}
			if digitEnd > 0 {
				suffixLen := 0
				if strings.HasPrefix(rest[digitEnd:], "ms") {
					suffixLen = 2
				} else if digitEnd < len(rest) {
					switch rest[digitEnd] {
					case 's', 'm', 'h', 'd':
						suffixLen = 1
					}
				}
				if suffixLen > 0 {
					after := digitEnd + suffixLen
					if after >= len(rest) || !isIdentPart(rest[after]) {
						textLen := after
						text := rest[:textLen]
						if ms, ok := ParseDuration(text); !ok {
							bag.Error(
								DiagInvalidDuration,
								fmt.Sprintf("Duration '%s' is out of range.", text),
								Span{Start: i, End: i + textLen},
							)
						} else {
							pushValue(TokenDuration, i, i+textLen, ms)
						}
						i += textLen
						continue
					}
				}
			}

			// IPv4 / CIDR -----------------------------------------------
			if text, octets, prefix, ok := matchIPv4Prefix(rest); ok {
				after := len(rest) > len(text) && isIdentPart(rest[len(text)])
				if !after {
					base := text
					if slash := strings.IndexByte(text, '/'); slash >= 0 {
						base = text[:slash]
					}
					octetsOK := true
					for _, o := range octets {
						n, _ := strconv.Atoi(o)
						if n > 255 {
							octetsOK = false
							break
						}
					}
					cidrOK := true
					if prefix != "" {
						n, _ := strconv.Atoi(prefix)
						if n > 32 {
							cidrOK = false
						}
					}
					validBase := ParseIPv4(base) != nil
					if validBase && octetsOK && cidrOK {
						if prefix != "" {
							if parsed := ParseCidr(text); parsed != nil {
								pushValue(TokenCIDR, i, i+len(text), text)
							} else {
								bag.Error(DiagInvalidCIDR, fmt.Sprintf("Invalid CIDR '%s'.", text), Span{Start: i, End: i + len(text)})
							}
						} else {
							pushValue(TokenIP, i, i+len(text), text)
						}
						i += len(text)
						continue
					}
					bag.Error(DiagInvalidIP, fmt.Sprintf("Invalid IPv4 address '%s'.", text), Span{Start: i, End: i + len(text)})
					i += len(text)
					continue
				}
			}

			// Numbers ---------------------------------------------------
			if dot := strings.IndexByte(rest, '.'); dot > 0 {
				if isAllDigits(rest[:dot]) && dot+1 < len(rest) && isDigit(rest[dot+1]) {
					end := dot + 1
					for end < len(rest) && isDigit(rest[end]) {
						end++
					}
					text := rest[:end]
					pushValue(TokenNumber, i, i+end, parseDecimalNumber(text))
					i += end
					continue
				}
			}
			end := 0
			for end < len(rest) && isDigit(rest[end]) {
				end++
			}
			text := rest[:end]
			pushValue(TokenInteger, i, i+end, parseDecimalNumber(text))
			i += end
			continue
		}

		// Identifiers / keywords ---------------------------------------
		if isIdentStart(ch) {
			start := i
			i++
			for i < len(source) && isIdentPart(source[i]) {
				i++
			}
			for i+1 < len(source) && source[i] == '.' && isIdentStart(source[i+1]) {
				i++
				for i < len(source) && isIdentPart(source[i]) {
					i++
				}
			}
			text := source[start:i]
			if keyword, ok := Keywords[text]; ok {
				push(keyword, start, i)
			} else {
				pushValue(TokenIdent, start, i, text)
			}
			continue
		}

		// Punctuation and operators ------------------------------------
		if i+1 < len(source) {
			two := source[i : i+2]
			switch two {
			case "==":
				push(TokenEq, i, i+2)
				i += 2
				continue
			case "!=":
				push(TokenNe, i, i+2)
				i += 2
				continue
			case ">=":
				push(TokenGe, i, i+2)
				i += 2
				continue
			case "<=":
				push(TokenLe, i, i+2)
				i += 2
				continue
			}
		}

		switch ch {
		case '>':
			push(TokenGt, i, i+1)
			i++
			continue
		case '<':
			push(TokenLt, i, i+1)
			i++
			continue
		case '(':
			push(TokenLParen, i, i+1)
			i++
			continue
		case ')':
			push(TokenRParen, i, i+1)
			i++
			continue
		case '[':
			push(TokenLBracket, i, i+1)
			i++
			continue
		case ']':
			push(TokenRBracket, i, i+1)
			i++
			continue
		case ',':
			push(TokenComma, i, i+1)
			i++
			continue
		}

		r, size := utf8.DecodeRuneInString(source[i:])
		if size <= 0 {
			size = 1
			r = rune(source[i])
		}
		bag.Error(DiagSyntaxError, fmt.Sprintf("Unexpected character '%c'.", r), Span{Start: i, End: i + size})
		i += size
	}

	tokens = append(tokens, Token{Kind: TokenEOF, Text: "", Start: len(source), End: len(source)})
	return TokenizeResult{Tokens: tokens, Diagnostics: bag.All()}
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) {
			return false
		}
	}
	return true
}

// matchIPv4Prefix matches
// ^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(?:\/(\d{1,2}))?
func matchIPv4Prefix(rest string) (text string, octets [4]string, prefix string, ok bool) {
	pos := 0
	for g := 0; g < 4; g++ {
		start := pos
		n := 0
		for pos < len(rest) && n < 3 && isDigit(rest[pos]) {
			pos++
			n++
		}
		if n == 0 {
			return "", octets, "", false
		}
		octets[g] = rest[start:pos]
		if g < 3 {
			if pos >= len(rest) || rest[pos] != '.' {
				return "", octets, "", false
			}
			pos++
		}
	}
	end := pos
	if pos < len(rest) && rest[pos] == '/' {
		p := pos + 1
		n := 0
		for p < len(rest) && n < 2 && isDigit(rest[p]) {
			p++
			n++
		}
		if n > 0 {
			prefix = rest[pos+1 : p]
			end = p
		}
	}
	return rest[:end], octets, prefix, true
}
