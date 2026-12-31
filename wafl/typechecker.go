package wafl

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
)

// FieldDefinition describes one canonical request-context field.
type FieldDefinition struct {
	Path        string    `json:"path"`
	Type        ValueType `json:"type"`
	Phase       string    `json:"phase"`
	Nullable    bool      `json:"nullable"`
	Description string    `json:"description"`
}

type fieldSchema struct {
	LanguageVersion string            `json:"languageVersion"`
	Fields          []FieldDefinition `json:"fields"`
}

//go:embed schema/fields.json
var fieldSchemaJSON []byte

// LanguageVersion is the WAFL language version implemented by this package.
var LanguageVersion string

// FIELDS is the canonical field registry in schema order.
var FIELDS []FieldDefinition

// FieldMap indexes field definitions by field path.
var FieldMap map[string]FieldDefinition

var fieldPaths []string

func init() {
	var schema fieldSchema
	if err := json.Unmarshal(fieldSchemaJSON, &schema); err != nil {
		panic("wafl: invalid embedded fields schema: " + err.Error())
	}
	LanguageVersion = schema.LanguageVersion
	FIELDS = schema.Fields
	FieldMap = make(map[string]FieldDefinition, len(FIELDS))
	fieldPaths = make([]string, 0, len(FIELDS))
	for _, field := range FIELDS {
		FieldMap[field.Path] = field
		fieldPaths = append(fieldPaths, field.Path)
	}
}

// DatasetType is a compile-time dataset type.
type DatasetType string

const (
	DatasetIPSet     DatasetType = "ip_set"
	DatasetStringSet DatasetType = "string_set"
	DatasetCIDRSet   DatasetType = "cidr_set"
)

// DatasetDefinition declares a dataset available to an expression.
type DatasetDefinition struct {
	Name string      `json:"name"`
	Type DatasetType `json:"type"`
}

// TypecheckOptions configures dataset resolution.
type TypecheckOptions struct {
	Datasets map[string]DatasetDefinition `json:"datasets,omitempty"`
}

var setTypes = map[ValueType]bool{
	TypeStringSet: true,
	TypeIPSet:     true,
	TypeCIDRSet:   true,
	TypeStringMap: true,
}

func isNumericType(t ValueType) bool {
	return t == TypeInteger || t == TypeNumber || t == TypeDuration
}

func isComparable(left, right ValueType) bool {
	if left == TypeDuration || right == TypeDuration {
		return left == TypeDuration && right == TypeDuration
	}
	return (left == TypeInteger || left == TypeNumber) && (right == TypeInteger || right == TypeNumber)
}

func isStringLiteral(node *Expr) bool {
	if node == nil || node.Kind != ExprLiteral || node.LiteralType != TypeString {
		return false
	}
	_, ok := node.Value.(string)
	return ok
}

func coerceLiteral(node *Expr, target ValueType) *Expr {
	if !isStringLiteral(node) {
		return nil
	}
	value := node.Value.(string)
	switch target {
	case TypeIP:
		if ParseIP(value) == nil {
			return nil
		}
	case TypeCIDR:
		if ParseCidr(value) == nil {
			return nil
		}
	default:
		return nil
	}
	copy := *node
	copy.Type = target
	copy.LiteralType = target
	return &copy
}

func typeError(bag *DiagnosticBag, message string, span Span) ValueType {
	bag.Error(DiagTypeMismatch, message, span)
	return TypeInvalid
}

func checkBinary(node *Expr, bag *DiagnosticBag, options TypecheckOptions) *Expr {
	left := checkExpr(node.Left, bag, options)
	right := checkExpr(node.Right, bag, options)

	if left.Type == TypeIP && isStringLiteral(right) {
		if coerced := coerceLiteral(right, TypeIP); coerced != nil {
			right = coerced
		} else {
			bag.Error(DiagInvalidIP, fmt.Sprintf("'%s' is not a valid IP address.", right.Value), right.Span)
		}
	}
	if left.Type == TypeCIDR && isStringLiteral(right) {
		if coerced := coerceLiteral(right, TypeCIDR); coerced != nil {
			right = coerced
		} else {
			bag.Error(DiagInvalidCIDR, fmt.Sprintf("'%s' is not a valid CIDR block.", right.Value), right.Span)
		}
	}
	if right.Type == TypeIP && isStringLiteral(left) {
		if coerced := coerceLiteral(left, TypeIP); coerced != nil {
			left = coerced
		}
	}
	if right.Type == TypeCIDR && isStringLiteral(left) {
		if coerced := coerceLiteral(left, TypeCIDR); coerced != nil {
			left = coerced
		}
	}

	resultType := resultTypeForBinary(node.Op, left, right, node, bag)
	copy := *node
	copy.Left = left
	copy.Right = right
	copy.Type = resultType
	return &copy
}

func resultTypeForBinary(op string, left, right *Expr, node *Expr, bag *DiagnosticBag) ValueType {
	l := left.Type
	r := right.Type
	if l == TypeInvalid || r == TypeInvalid {
		return TypeInvalid
	}

	mismatch := func() ValueType {
		return typeError(bag, fmt.Sprintf("Operator '%s' cannot be applied to %s and %s.", op, l, r), node.Span)
	}

	if op == OpAnd || op == OpOr {
		if l != TypeBoolean || r != TypeBoolean {
			return mismatch()
		}
		return TypeBoolean
	}

	if op == OpEq || op == OpNe {
		if l == TypeNull && r == TypeNull {
			bag.Warning(DiagNullComparison, "Comparing null to null is always true; did you mean a field comparison?", node.Span)
			return TypeBoolean
		}
		if l == TypeNull || r == TypeNull {
			return TypeBoolean
		}
		if setTypes[l] || setTypes[r] {
			return typeError(bag, fmt.Sprintf("Operator '%s' cannot compare collection types (%s, %s).", op, l, r), node.Span)
		}
		if l == r {
			return TypeBoolean
		}
		if isComparable(l, r) {
			return TypeBoolean
		}
		return mismatch()
	}

	if op == OpGt || op == OpGe || op == OpLt || op == OpLe {
		if !isComparable(l, r) {
			return typeError(bag, fmt.Sprintf("Operator '%s' requires two numbers or two durations, found %s and %s.", op, l, r), node.Span)
		}
		return TypeBoolean
	}

	if op == OpContains || op == OpStartsWith || op == OpEndsWith {
		if l != TypeString || r != TypeString {
			return typeError(bag, fmt.Sprintf("Operator '%s' requires two strings, found %s and %s.", op, l, r), node.Span)
		}
		return TypeBoolean
	}

	if op == OpMatches {
		if l != TypeString || r != TypeString {
			return typeError(bag, fmt.Sprintf("Operator 'matches' requires two strings, found %s and %s.", l, r), node.Span)
		}
		if right.Kind != ExprLiteral {
			bag.Error(DiagRegexLiteralRequired, "The right operand of 'matches' must be a string literal so the expression can be precompiled.", right.Span)
			return TypeInvalid
		}
		pattern, ok := right.Value.(string)
		if !ok {
			bag.Error(DiagRegexLiteralRequired, "The right operand of 'matches' must be a string literal so the expression can be precompiled.", right.Span)
			return TypeInvalid
		}
		check := AnalyzeRegex(pattern)
		if !check.OK {
			bag.Error(check.Code, check.Message, right.Span)
			return TypeInvalid
		}
		return TypeBoolean
	}

	if op == OpIn || op == OpNotIn {
		if l == TypeIP && (r == TypeIPSet || r == TypeCIDRSet || r == TypeCIDR) {
			return TypeBoolean
		}
		if l == TypeString && r == TypeStringSet {
			return TypeBoolean
		}
		return typeError(bag, fmt.Sprintf("Operator '%s' cannot test %s against %s. Allowed: ip in ip_set/cidr_set/cidr, string in string_set.", op, l, r), node.Span)
	}

	return mismatch()
}

func checkExpr(node *Expr, bag *DiagnosticBag, options TypecheckOptions) *Expr {
	if node == nil {
		bag.Error(DiagTypeMismatch, "Missing expression.", Span{})
		return &Expr{Kind: ExprError, Type: TypeInvalid}
	}
	switch node.Kind {
	case ExprError:
		copy := *node
		copy.Type = TypeInvalid
		return &copy

	case ExprLiteral:
		copy := *node
		copy.Type = copy.LiteralType
		return &copy

	case ExprField:
		definition, ok := FieldMap[node.Path]
		if !ok {
			bag.ErrorWithSuggestion(
				DiagUnknownField,
				fmt.Sprintf("Unknown field: %s", node.Path),
				node.Span,
				Closest(node.Path, fieldPaths),
			)
			copy := *node
			copy.Type = TypeInvalid
			return &copy
		}
		copy := *node
		copy.Type = definition.Type
		return &copy

	case ExprDataset:
		definition, ok := options.Datasets[node.Name]
		if !ok {
			keys := make([]string, 0, len(options.Datasets))
			for key := range options.Datasets {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			bag.ErrorWithSuggestion(
				DiagUnknownDataset,
				fmt.Sprintf("Unknown dataset: $%s", node.Name),
				node.Span,
				Closest(node.Name, keys),
			)
			copy := *node
			copy.Type = TypeInvalid
			return &copy
		}
		copy := *node
		copy.Type = ValueType(definition.Type)
		return &copy

	case ExprUnary:
		operand := checkExpr(node.Operand, bag, options)
		copy := *node
		copy.Operand = operand
		copy.Type = TypeBoolean
		if operand.Type != TypeInvalid && operand.Type != TypeBoolean {
			bag.ErrorWithSuggestion(
				DiagTypeMismatch,
				fmt.Sprintf("'not' requires a boolean, found %s.", operand.Type),
				node.Span,
				"Wrap the comparison in parentheses: not (a == b)",
			)
			copy.Type = TypeInvalid
			return &copy
		}
		return &copy

	case ExprIndex:
		target := checkExpr(node.Target, bag, options)
		index := checkExpr(node.Index, bag, options)
		copy := *node
		copy.Target = target
		copy.Index = index
		copy.Type = TypeString
		if target.Type != TypeInvalid && target.Type != TypeStringMap {
			bag.Error(
				DiagInvalidOperatorForType,
				fmt.Sprintf("Only request.headers and request.query can be indexed; found %s.", target.Type),
				node.Span,
			)
			copy.Type = TypeInvalid
			return &copy
		}
		if index.Type != TypeInvalid && index.Type != TypeString {
			bag.Error(DiagTypeMismatch, "Index expressions must be strings.", node.Index.Span)
			copy.Type = TypeInvalid
			return &copy
		}
		return &copy

	case ExprBinary:
		return checkBinary(node, bag, options)
	}

	return &Expr{Kind: ExprError, Type: TypeInvalid}
}

// TypecheckResult is the typed expression plus all diagnostics.
type TypecheckResult struct {
	Typed       *Expr        `json:"typed"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// Typecheck resolves field and dataset types and validates operators.
func Typecheck(expression *Expr, options TypecheckOptions) TypecheckResult {
	var bag DiagnosticBag
	typed := checkExpr(expression, &bag, options)
	return TypecheckResult{Typed: typed, Diagnostics: bag.All()}
}
