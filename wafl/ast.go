package wafl

// ValueType is a WAFL logical type. string_map is an internal indexable type
// used only by request.headers and request.query. invalid is a type-checker
// recovery marker and is never produced at runtime.
type ValueType string

const (
	TypeBoolean   ValueType = "boolean"
	TypeString    ValueType = "string"
	TypeInteger   ValueType = "integer"
	TypeNumber    ValueType = "number"
	TypeIP        ValueType = "ip"
	TypeCIDR      ValueType = "cidr"
	TypeDuration  ValueType = "duration"
	TypeStringSet ValueType = "string_set"
	TypeIPSet     ValueType = "ip_set"
	TypeCIDRSet   ValueType = "cidr_set"
	TypeStringMap ValueType = "string_map"
	TypeNull      ValueType = "null"
	TypeInvalid   ValueType = "invalid"
)

// ExprKind identifies an AST node.
type ExprKind string

const (
	ExprLiteral ExprKind = "literal"
	ExprField   ExprKind = "field"
	ExprDataset ExprKind = "dataset"
	ExprUnary   ExprKind = "unary"
	ExprBinary  ExprKind = "binary"
	ExprIndex   ExprKind = "index"
	ExprError   ExprKind = "error"
)

// Binary operator spellings.
const (
	OpOr         = "or"
	OpAnd        = "and"
	OpEq         = "=="
	OpNe         = "!="
	OpGt         = ">"
	OpGe         = ">="
	OpLt         = "<"
	OpLe         = "<="
	OpContains   = "contains"
	OpStartsWith = "starts_with"
	OpEndsWith   = "ends_with"
	OpMatches    = "matches"
	OpIn         = "in"
	OpNotIn      = "not in"
)

// Expr is a WAFL expression node. Parse produces nodes with Type empty; the
// type checker returns a typed copy with Type populated.
type Expr struct {
	Kind        ExprKind  `json:"kind"`
	Span        Span      `json:"span"`
	Value       any       `json:"value,omitempty"`
	LiteralType ValueType `json:"literalType,omitempty"`
	Path        string    `json:"path,omitempty"`
	Name        string    `json:"name,omitempty"`
	Op          string    `json:"op,omitempty"`
	Operand     *Expr     `json:"operand,omitempty"`
	Left        *Expr     `json:"left,omitempty"`
	Right       *Expr     `json:"right,omitempty"`
	Target      *Expr     `json:"target,omitempty"`
	Index       *Expr     `json:"index,omitempty"`
	Type        ValueType `json:"type,omitempty"`
}

// RateLimitConfig is the structured configuration of a rate_limit action.
type RateLimitConfig struct {
	Limit        float64  `json:"limit"`
	WindowMs     float64  `json:"windowMs"`
	Key          []string `json:"key"`
	ExceedAction string   `json:"exceedAction"`
	Status       *float64 `json:"status,omitempty"`
	Burst        *float64 `json:"burst,omitempty"`
}

// WAFAction is a structured WAFL action. Type is one of allow, block,
// challenge, log, redirect, or rate_limit. The unsupported execute action is
// never represented by a successfully parsed rule.
type WAFAction struct {
	Type      string           `json:"type"`
	Status    *float64         `json:"status,omitempty"`
	Challenge string           `json:"challenge,omitempty"`
	Event     *string          `json:"event,omitempty"`
	URL       string           `json:"url,omitempty"`
	Config    *RateLimitConfig `json:"config,omitempty"`
}

// Terminal action names after which policy evaluation stops.
var TerminalActions = map[string]bool{
	"allow":     true,
	"block":     true,
	"challenge": true,
	"redirect":  true,
}

// IsTerminal reports whether action stops policy evaluation.
func IsTerminal(action WAFAction) bool {
	return TerminalActions[action.Type]
}

func numberPtr(v float64) *float64 {
	return &v
}

func stringPtr(v string) *string {
	return &v
}
