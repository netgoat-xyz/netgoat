package wafl

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Tri is a three-valued logic result. Only TriTrue matches a policy rule.
type Tri int

const (
	TriUnknown Tri = iota
	TriFalse
	TriTrue
)

func (t Tri) String() string {
	switch t {
	case TriTrue:
		return "true"
	case TriFalse:
		return "false"
	default:
		return "unknown"
	}
}

// Bool returns the boolean value and whether the result was known.
func (t Tri) Bool() (bool, bool) {
	switch t {
	case TriTrue:
		return true, true
	case TriFalse:
		return false, true
	default:
		return false, false
	}
}

// TriFromBool converts a boolean to Tri.
func TriFromBool(v bool) Tri {
	if v {
		return TriTrue
	}
	return TriFalse
}

type unknownSentinel struct{}

var unknownValue = unknownSentinel{}

func isUnknown(v any) bool {
	_, ok := v.(unknownSentinel)
	return ok
}

// IPValue is a canonical parsed IP runtime value.
type IPValue struct {
	Kind  string  `json:"kind"`
	Bytes IPBytes `json:"bytes"`
	Text  string  `json:"text"`
}

// CidrValue is a canonical parsed CIDR runtime value.
type CidrValue struct {
	Kind   string  `json:"kind"`
	Bytes  IPBytes `json:"bytes"`
	Prefix int     `json:"prefix"`
	Text   string  `json:"text"`
}

// Signal is a detector or reputation signal. When Available is false, the
// signal is treated as unknown rather than as its underlying value.
type Signal struct {
	Value      any      `json:"value"`
	Confidence *float64 `json:"confidence,omitempty"`
	Source     string   `json:"source,omitempty"`
	Version    string   `json:"version,omitempty"`
	Available  *bool    `json:"available,omitempty"`
}

// RuntimeDataset is a dataset supplied to the evaluator at request time.
type RuntimeDataset struct {
	Type    DatasetType `json:"type"`
	Version int         `json:"version,omitempty"`
	Values  []string    `json:"values"`
}

// RequestContext is a flat map keyed by canonical WAFL field paths.
type RequestContext map[string]any

// TraceNode explains how an expression evaluated.
type TraceNode struct {
	Span     Span         `json:"span"`
	Op       string       `json:"op"`
	Value    string       `json:"value"`
	Reason   string       `json:"reason,omitempty"`
	Children []*TraceNode `json:"children,omitempty"`
}

// EvalOptions configures tracing and runtime datasets.
type EvalOptions struct {
	Trace    bool                      `json:"trace,omitempty"`
	Datasets map[string]RuntimeDataset `json:"datasets,omitempty"`
}

// EvalResult is the three-valued result and optional trace.
type EvalResult struct {
	Value Tri        `json:"value"`
	Trace *TraceNode `json:"trace,omitempty"`
}

const maxMatchInput = 8192

type coerced struct {
	value  any
	reason string
}

func unknownCoerced(reason string) coerced {
	return coerced{value: unknownValue, reason: reason}
}

func isIPValue(value any) (IPValue, bool) {
	switch v := value.(type) {
	case IPValue:
		if v.Kind == "ip" {
			return v, true
		}
	case *IPValue:
		if v != nil && v.Kind == "ip" {
			return *v, true
		}
	}
	return IPValue{}, false
}

func isCIDRValue(value any) (CidrValue, bool) {
	switch v := value.(type) {
	case CidrValue:
		if v.Kind == "cidr" {
			return v, true
		}
	case *CidrValue:
		if v != nil && v.Kind == "cidr" {
			return *v, true
		}
	}
	return CidrValue{}, false
}

// numericFloat normalizes Go/JSON numeric values to float64, matching the
// JavaScript Number model used by the reference evaluator.
func numericFloat(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func isStringMap(raw any) bool {
	switch raw.(type) {
	case map[string]any, map[string]string:
		return true
	default:
		return false
	}
}

func extractSignal(raw any, valueType ValueType) (value any, unavailable bool, isSignal bool) {
	if valueType == TypeStringMap {
		return nil, false, false
	}
	switch s := raw.(type) {
	case Signal:
		if s.Available != nil && !*s.Available {
			return nil, true, true
		}
		return s.Value, false, true
	case *Signal:
		if s == nil {
			return nil, false, false
		}
		if s.Available != nil && !*s.Available {
			return nil, true, true
		}
		return s.Value, false, true
	case map[string]any:
		value, ok := s["value"]
		if !ok {
			return nil, false, false
		}
		if available, ok := s["available"].(bool); ok && !available {
			return nil, true, true
		}
		return value, false, true
	default:
		return nil, false, false
	}
}

func coerce(raw any, valueType ValueType) coerced {
	if raw == nil {
		return coerced{value: nil}
	}
	switch valueType {
	case TypeIP:
		if v, ok := isIPValue(raw); ok {
			return coerced{value: v}
		}
		if text, ok := raw.(string); ok {
			bytes := ParseIP(text)
			if bytes == nil {
				return unknownCoerced("invalid_value")
			}
			return coerced{value: IPValue{Kind: "ip", Bytes: bytes, Text: FormatIP(bytes)}}
		}
		return unknownCoerced("type_mismatch")
	case TypeCIDR:
		if v, ok := isCIDRValue(raw); ok {
			return coerced{value: v}
		}
		if text, ok := raw.(string); ok {
			cidr := ParseCidr(text)
			if cidr == nil {
				return unknownCoerced("invalid_value")
			}
			return coerced{value: CidrValue{Kind: "cidr", Bytes: cidr.Bytes, Prefix: cidr.Prefix, Text: text}}
		}
		return unknownCoerced("type_mismatch")
	case TypeDuration:
		if n, ok := numericFloat(raw); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
			return coerced{value: n}
		}
		if text, ok := raw.(string); ok {
			ms, ok := ParseDuration(text)
			if !ok {
				return unknownCoerced("invalid_value")
			}
			return coerced{value: ms}
		}
		return unknownCoerced("type_mismatch")
	case TypeBoolean:
		if v, ok := raw.(bool); ok {
			return coerced{value: v}
		}
		return unknownCoerced("type_mismatch")
	case TypeInteger:
		if n, ok := numericFloat(raw); ok && !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n {
			return coerced{value: n}
		}
		return unknownCoerced("type_mismatch")
	case TypeNumber:
		if n, ok := numericFloat(raw); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
			return coerced{value: n}
		}
		return unknownCoerced("type_mismatch")
	case TypeString:
		if s, ok := raw.(string); ok {
			return coerced{value: s}
		}
		return unknownCoerced("type_mismatch")
	case TypeStringMap:
		if isStringMap(raw) {
			return coerced{value: raw}
		}
		return unknownCoerced("type_mismatch")
	default:
		return unknownCoerced("unsupported_type")
	}
}

func resolveField(path string, context RequestContext) coerced {
	definition, ok := FieldMap[path]
	if !ok {
		return unknownCoerced("unknown_field")
	}
	raw, ok := context[path]
	if !ok {
		return unknownCoerced("field_missing")
	}
	if value, unavailable, signal := extractSignal(raw, definition.Type); signal {
		if unavailable {
			return unknownCoerced("signal_unavailable")
		}
		return coerce(value, definition.Type)
	}
	return coerce(raw, definition.Type)
}

func toTri(value any) Tri {
	if b, ok := value.(bool); ok {
		if b {
			return TriTrue
		}
		return TriFalse
	}
	return TriUnknown
}

func triValue(value Tri) string {
	switch value {
	case TriTrue:
		return "true"
	case TriFalse:
		return "false"
	default:
		return "unknown"
	}
}

type datasetLookup struct {
	strings map[string]struct{}
	ips     map[string]struct{}
	cidrs   []CidrValue
}

type evalEnv struct {
	context      RequestContext
	datasets     map[string]RuntimeDataset
	trace        bool
	regexCache   map[string]*regexp.Regexp
	datasetCache map[string]*datasetLookup
}

func (env *evalEnv) lookupFor(dataset RuntimeDataset) *datasetLookup {
	if env.datasetCache == nil {
		env.datasetCache = make(map[string]*datasetLookup)
	}
	// Runtime datasets are normally few and immutable during one evaluation.
	// Build on membership callers that need it; callers pass the dataset
	// pointer identity indirectly through their map lookup, so no cross-request
	// cache is retained.
	lookup := &datasetLookup{}
	if dataset.Type == DatasetStringSet {
		lookup.strings = make(map[string]struct{}, len(dataset.Values))
		for _, value := range dataset.Values {
			lookup.strings[value] = struct{}{}
		}
	} else if dataset.Type == DatasetIPSet {
		lookup.ips = make(map[string]struct{}, len(dataset.Values))
		for _, value := range dataset.Values {
			if bytes := ParseIP(value); bytes != nil {
				lookup.ips[hex.EncodeToString(bytes)] = struct{}{}
			}
		}
	} else {
		for _, value := range dataset.Values {
			if cidr := ParseCidr(value); cidr != nil {
				lookup.cidrs = append(lookup.cidrs, CidrValue{
					Kind:   "cidr",
					Bytes:  cidr.Bytes,
					Prefix: cidr.Prefix,
					Text:   value,
				})
			}
		}
	}
	return lookup
}

func (env *evalEnv) membership(value any, dataset RuntimeDataset) coerced {
	lookup := env.lookupFor(dataset)
	if dataset.Type == DatasetStringSet {
		s, ok := value.(string)
		if !ok {
			return unknownCoerced("type_mismatch")
		}
		_, found := lookup.strings[s]
		return coerced{value: found}
	}
	ip, ok := isIPValue(value)
	if !ok {
		return unknownCoerced("type_mismatch")
	}
	if dataset.Type == DatasetIPSet {
		_, found := lookup.ips[hex.EncodeToString(ip.Bytes)]
		return coerced{value: found}
	}
	for _, cidr := range lookup.cidrs {
		if IPInCidr(ip.Bytes, &Cidr{Bytes: cidr.Bytes, Prefix: cidr.Prefix}) {
			return coerced{value: true}
		}
	}
	return coerced{value: false}
}

func compareValues(op string, left, right any) any {
	if isUnknown(left) || isUnknown(right) {
		return unknownValue
	}
	if left == nil || right == nil {
		if op == OpEq {
			return left == nil && right == nil
		}
		if op == OpNe {
			return !(left == nil && right == nil)
		}
		return unknownValue
	}

	equal := func() bool {
		if l, ok := isIPValue(left); ok {
			if r, ok := isIPValue(right); ok {
				return bytes.Equal(l.Bytes, r.Bytes)
			}
			return false
		}
		if l, ok := isCIDRValue(left); ok {
			if r, ok := isCIDRValue(right); ok {
				return l.Prefix == r.Prefix && bytes.Equal(l.Bytes, r.Bytes)
			}
			return false
		}
		switch l := left.(type) {
		case string:
			r, ok := right.(string)
			return ok && l == r
		case bool:
			r, ok := right.(bool)
			return ok && l == r
		case float64:
			r, ok := right.(float64)
			return ok && l == r
		default:
			return false
		}
	}

	switch op {
	case OpEq:
		return equal()
	case OpNe:
		return !equal()
	case OpGt, OpGe, OpLt, OpLe:
		l, lok := left.(float64)
		r, rok := right.(float64)
		if !lok || !rok {
			return unknownValue
		}
		switch op {
		case OpGt:
			return l > r
		case OpGe:
			return l >= r
		case OpLt:
			return l < r
		default:
			return l <= r
		}
	case OpContains:
		l, lok := left.(string)
		r, rok := right.(string)
		return lok && rok && strings.Contains(l, r)
	case OpStartsWith:
		l, lok := left.(string)
		r, rok := right.(string)
		return lok && rok && strings.HasPrefix(l, r)
	case OpEndsWith:
		l, lok := left.(string)
		r, rok := right.(string)
		return lok && rok && strings.HasSuffix(l, r)
	default:
		return unknownValue
	}
}

type nodeResult struct {
	value any
	trace *TraceNode
}

func makeTrace(node *Expr, value any, reason string, children []*TraceNode) *TraceNode {
	op := string(node.Kind)
	if node.Kind == ExprBinary {
		op = node.Op
	}
	var kept []*TraceNode
	for _, child := range children {
		if child != nil {
			kept = append(kept, child)
		}
	}
	trace := &TraceNode{
		Span:   node.Span,
		Op:     op,
		Value:  triValue(toTri(value)),
		Reason: reason,
	}
	if len(kept) > 0 {
		trace.Children = kept
	}
	return trace
}

func (env *evalEnv) evalNode(node *Expr) nodeResult {
	switch node.Kind {
	case ExprLiteral:
		var value any = node.Value
		if node.LiteralType == TypeIP {
			text, _ := node.Value.(string)
			if bytes := ParseIP(text); bytes != nil {
				value = IPValue{Kind: "ip", Bytes: bytes, Text: FormatIP(bytes)}
			} else {
				value = unknownValue
			}
		} else if node.LiteralType == TypeCIDR {
			text, _ := node.Value.(string)
			if cidr := ParseCidr(text); cidr != nil {
				value = CidrValue{Kind: "cidr", Bytes: cidr.Bytes, Prefix: cidr.Prefix, Text: text}
			} else {
				value = unknownValue
			}
		}
		var trace *TraceNode
		if env.trace {
			trace = makeTrace(node, value, "", nil)
		}
		return nodeResult{value: value, trace: trace}

	case ExprField:
		resolved := resolveField(node.Path, env.context)
		var trace *TraceNode
		if env.trace {
			trace = makeTrace(node, resolved.value, resolved.reason, nil)
		}
		return nodeResult{value: resolved.value, trace: trace}

	case ExprDataset:
		if dataset, ok := env.datasets[node.Name]; ok {
			var trace *TraceNode
			if env.trace {
				trace = makeTrace(node, true, "", nil)
			}
			return nodeResult{value: dataset, trace: trace}
		}
		var trace *TraceNode
		if env.trace {
			trace = makeTrace(node, unknownValue, "dataset_unavailable", nil)
		}
		return nodeResult{value: unknownValue, trace: trace}

	case ExprIndex:
		target := env.evalNode(node.Target)
		index := env.evalNode(node.Index)
		if isUnknown(target.value) || isUnknown(index.value) {
			var trace *TraceNode
			if env.trace {
				trace = makeTrace(node, unknownValue, "index_unavailable", nil)
			}
			return nodeResult{value: unknownValue, trace: trace}
		}
		indexText, ok := index.value.(string)
		if !ok {
			var trace *TraceNode
			if env.trace {
				trace = makeTrace(node, unknownValue, "index_unavailable", nil)
			}
			return nodeResult{value: unknownValue, trace: trace}
		}
		found := false
		var raw any
		if node.Target.Kind == ExprField && node.Target.Path == "request.headers" {
			raw, found = lookupStringMapFold(target.value, indexText)
		} else {
			raw, found = lookupStringMap(target.value, indexText)
		}
		var resolved coerced
		if !found {
			resolved = unknownCoerced("field_missing")
		} else {
			resolved = coerce(raw, TypeString)
		}
		var trace *TraceNode
		if env.trace {
			trace = makeTrace(node, resolved.value, resolved.reason, nil)
		}
		return nodeResult{value: resolved.value, trace: trace}

	case ExprUnary:
		operand := env.evalNode(node.Operand)
		tri := toTri(operand.value)
		var value any
		if tri == TriUnknown {
			value = unknownValue
		} else {
			value = !(tri == TriTrue)
		}
		var trace *TraceNode
		if env.trace {
			var children []*TraceNode
			if operand.trace != nil {
				children = []*TraceNode{operand.trace}
			}
			trace = makeTrace(node, value, "", children)
		}
		return nodeResult{value: value, trace: trace}

	case ExprBinary:
		return env.evalBinary(node)

	case ExprError:
		var trace *TraceNode
		if env.trace {
			trace = makeTrace(node, unknownValue, "parse_error", nil)
		}
		return nodeResult{value: unknownValue, trace: trace}
	}
	return nodeResult{value: unknownValue}
}

func lookupStringMap(target any, key string) (any, bool) {
	switch m := target.(type) {
	case map[string]any:
		v, ok := m[key]
		return v, ok
	case map[string]string:
		v, ok := m[key]
		return v, ok
	default:
		return nil, false
	}
}

func lookupStringMapFold(target any, wanted string) (any, bool) {
	lowerWanted := strings.ToLower(wanted)
	switch m := target.(type) {
	case map[string]any:
		if v, ok := m[wanted]; ok {
			return v, true
		}
		keys := make([]string, 0, len(m))
		for key := range m {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if strings.ToLower(key) == lowerWanted {
				return m[key], true
			}
		}
	case map[string]string:
		if v, ok := m[wanted]; ok {
			return v, true
		}
		keys := make([]string, 0, len(m))
		for key := range m {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if strings.ToLower(key) == lowerWanted {
				return m[key], true
			}
		}
	}
	return nil, false
}

func (env *evalEnv) evalBinary(node *Expr) nodeResult {
	op := node.Op

	if op == OpAnd || op == OpOr {
		left := env.evalNode(node.Left)
		leftTri := toTri(left.value)
		if op == OpAnd && leftTri == TriFalse {
			var trace *TraceNode
			if env.trace {
				var children []*TraceNode
				if left.trace != nil {
					children = []*TraceNode{left.trace}
				}
				trace = makeTrace(node, false, "short_circuit", children)
			}
			return nodeResult{value: false, trace: trace}
		}
		if op == OpOr && leftTri == TriTrue {
			var trace *TraceNode
			if env.trace {
				var children []*TraceNode
				if left.trace != nil {
					children = []*TraceNode{left.trace}
				}
				trace = makeTrace(node, true, "short_circuit", children)
			}
			return nodeResult{value: true, trace: trace}
		}

		right := env.evalNode(node.Right)
		rightTri := toTri(right.value)
		var value any
		if op == OpAnd {
			if leftTri == TriFalse || rightTri == TriFalse {
				value = false
			} else if leftTri == TriUnknown || rightTri == TriUnknown {
				value = unknownValue
			} else {
				value = true
			}
		} else {
			if leftTri == TriTrue || rightTri == TriTrue {
				value = true
			} else if leftTri == TriUnknown || rightTri == TriUnknown {
				value = unknownValue
			} else {
				value = false
			}
		}
		var trace *TraceNode
		if env.trace {
			trace = makeTrace(node, value, "", []*TraceNode{left.trace, right.trace})
		}
		return nodeResult{value: value, trace: trace}
	}

	if op == OpIn || op == OpNotIn {
		left := env.evalNode(node.Left)
		if isUnknown(left.value) {
			var trace *TraceNode
			if env.trace {
				var children []*TraceNode
				if left.trace != nil {
					children = []*TraceNode{left.trace}
				}
				trace = makeTrace(node, unknownValue, "left_unknown", children)
			}
			return nodeResult{value: unknownValue, trace: trace}
		}

		var matched coerced
		if node.Right.Kind == ExprDataset {
			if dataset, ok := env.datasets[node.Right.Name]; ok {
				matched = env.membership(left.value, dataset)
			} else {
				matched = unknownCoerced("dataset_unavailable")
			}
		} else {
			right := env.evalNode(node.Right)
			if isUnknown(right.value) {
				var trace *TraceNode
				if env.trace {
					trace = makeTrace(node, unknownValue, "right_unknown", nil)
				}
				return nodeResult{value: unknownValue, trace: trace}
			}
			if cidr, ok := isCIDRValue(right.value); ok {
				if ip, ok := isIPValue(left.value); ok {
					matched = coerced{value: IPInCidr(ip.Bytes, &Cidr{Bytes: cidr.Bytes, Prefix: cidr.Prefix})}
				} else {
					matched = coerced{value: false}
				}
			} else {
				matched = coerced{value: false}
			}
		}

		value := matched.value
		if op == OpNotIn && !isUnknown(value) {
			if b, ok := value.(bool); ok {
				value = !b
			}
		}
		var trace *TraceNode
		if env.trace {
			var children []*TraceNode
			if left.trace != nil {
				children = []*TraceNode{left.trace}
			}
			trace = makeTrace(node, value, matched.reason, children)
		}
		return nodeResult{value: value, trace: trace}
	}

	if op == OpMatches {
		left := env.evalNode(node.Left)
		right := env.evalNode(node.Right)
		if isUnknown(left.value) || isUnknown(right.value) {
			var trace *TraceNode
			if env.trace {
				trace = makeTrace(node, unknownValue, "operand_unknown", nil)
			}
			return nodeResult{value: unknownValue, trace: trace}
		}
		leftText, lok := left.value.(string)
		pattern, rok := right.value.(string)
		if !lok || !rok {
			var trace *TraceNode
			if env.trace {
				trace = makeTrace(node, unknownValue, "type_mismatch", nil)
			}
			return nodeResult{value: unknownValue, trace: trace}
		}
		if utf16Len(leftText) > maxMatchInput {
			var trace *TraceNode
			if env.trace {
				trace = makeTrace(node, unknownValue, "input_too_long", nil)
			}
			return nodeResult{value: unknownValue, trace: trace}
		}
		if env.regexCache == nil {
			env.regexCache = make(map[string]*regexp.Regexp)
		}
		regex, ok := env.regexCache[pattern]
		if !ok {
			compiled, err := regexp.Compile(pattern)
			if err != nil {
				var trace *TraceNode
				if env.trace {
					trace = makeTrace(node, unknownValue, "invalid_regex", nil)
				}
				return nodeResult{value: unknownValue, trace: trace}
			}
			regex = compiled
			env.regexCache[pattern] = regex
		}
		value := regex.MatchString(leftText)
		var trace *TraceNode
		if env.trace {
			trace = makeTrace(node, value, "", nil)
		}
		return nodeResult{value: value, trace: trace}
	}

	left := env.evalNode(node.Left)
	right := env.evalNode(node.Right)
	value := compareValues(op, left.value, right.value)
	reason := ""
	if isUnknown(left.value) {
		reason = "left_unknown"
	} else if isUnknown(right.value) {
		reason = "right_unknown"
	}
	var trace *TraceNode
	if env.trace {
		trace = makeTrace(node, value, reason, []*TraceNode{left.trace, right.trace})
	}
	return nodeResult{value: value, trace: trace}
}

// EvaluateExpression evaluates a typed WAFL expression against a flat request
// context using three-valued logic.
func EvaluateExpression(expression *Expr, context RequestContext, options EvalOptions) EvalResult {
	env := &evalEnv{
		context:    context,
		datasets:   options.Datasets,
		trace:      options.Trace,
		regexCache: map[string]*regexp.Regexp{},
	}
	result := env.evalNode(expression)
	return EvalResult{Value: toTri(result.value), Trace: result.trace}
}

// FormatContextString renders a request-context value the way JavaScript's
// String() does for the scalar values used in rate-limit keys.
func FormatContextString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	case float64:
		if math.IsNaN(v) {
			return "NaN"
		}
		if math.IsInf(v, 1) {
			return "Infinity"
		}
		if math.IsInf(v, -1) {
			return "-Infinity"
		}
		if math.Trunc(v) == v && v >= -1e21 && v <= 1e21 {
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	default:
		if n, ok := numericFloat(value); ok {
			return FormatContextString(n)
		}
		return ""
	}
}
