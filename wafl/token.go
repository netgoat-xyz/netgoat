package wafl

// Span is a half-open range into the WAFL source string.
type Span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// TokenKind identifies a lexical token in WAFL 1.0.
type TokenKind string

const (
	TokenIdent      TokenKind = "ident"
	TokenDataset    TokenKind = "dataset"
	TokenString     TokenKind = "string"
	TokenInteger    TokenKind = "integer"
	TokenNumber     TokenKind = "number"
	TokenDuration   TokenKind = "duration"
	TokenIP         TokenKind = "ip"
	TokenCIDR       TokenKind = "cidr"
	TokenTrue       TokenKind = "true"
	TokenFalse      TokenKind = "false"
	TokenNull       TokenKind = "null"
	TokenAnd        TokenKind = "and"
	TokenOr         TokenKind = "or"
	TokenNot        TokenKind = "not"
	TokenIn         TokenKind = "in"
	TokenContains   TokenKind = "contains"
	TokenStartsWith TokenKind = "starts_with"
	TokenEndsWith   TokenKind = "ends_with"
	TokenMatches    TokenKind = "matches"
	TokenIf         TokenKind = "if"
	TokenEq         TokenKind = "eq"
	TokenNe         TokenKind = "ne"
	TokenGt         TokenKind = "gt"
	TokenGe         TokenKind = "ge"
	TokenLt         TokenKind = "lt"
	TokenLe         TokenKind = "le"
	TokenLParen     TokenKind = "lparen"
	TokenRParen     TokenKind = "rparen"
	TokenLBracket   TokenKind = "lbracket"
	TokenRBracket   TokenKind = "rbracket"
	TokenComma      TokenKind = "comma"
	TokenEOF        TokenKind = "eof"
)

// Token is one lexical token. Text preserves the exact source spelling.
type Token struct {
	Kind     TokenKind `json:"kind"`
	Text     string    `json:"text"`
	Start    int       `json:"start"`
	End      int       `json:"end"`
	Value    any       `json:"value,omitempty"`
	HasValue bool      `json:"-"`
}

// Keywords maps reserved identifiers to their token kinds.
var Keywords = map[string]TokenKind{
	"and":         TokenAnd,
	"or":          TokenOr,
	"not":         TokenNot,
	"in":          TokenIn,
	"contains":    TokenContains,
	"starts_with": TokenStartsWith,
	"ends_with":   TokenEndsWith,
	"matches":     TokenMatches,
	"if":          TokenIf,
	"true":        TokenTrue,
	"false":       TokenFalse,
	"null":        TokenNull,
}
