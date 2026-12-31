package wafl

import (
	"context"
	"net"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MaxInspectBody is the maximum request body size inspected by WAFL rules.
const MaxInspectBody = 256 * 1024

// Needs records which request-derived fields a compiled WAFL policy reads. It
// lets the HTTP binding skip expensive work (most importantly, reading the
// request body) when no rule can observe it.
type Needs uint32

const (
	NeedPath Needs = 1 << iota
	NeedQuery
	NeedHeaders
	NeedBody
	NeedTLS
)

func (n Needs) String() string {
	if n == 0 {
		return "none"
	}
	var parts []string
	for _, flag := range []struct {
		bit  Needs
		name string
	}{
		{NeedPath, "path"},
		{NeedQuery, "query"},
		{NeedHeaders, "headers"},
		{NeedBody, "body"},
		{NeedTLS, "tls"},
	} {
		if n&flag.bit != 0 {
			parts = append(parts, flag.name)
		}
	}
	return strings.Join(parts, ",")
}

// ExpressionNeeds returns the request-derived fields an expression reads.
func ExpressionNeeds(expr *Expr) Needs {
	if expr == nil {
		return 0
	}
	var needs Needs
	switch expr.Kind {
	case ExprField:
		switch expr.Path {
		case "request.path":
			needs |= NeedPath
		case "request.query":
			needs |= NeedQuery
		case "request.headers":
			needs |= NeedHeaders
		case "request.body":
			needs |= NeedBody
		case "tls.version":
			needs |= NeedTLS
		}
	case ExprUnary:
		needs |= ExpressionNeeds(expr.Operand)
	case ExprBinary:
		needs |= ExpressionNeeds(expr.Left)
		needs |= ExpressionNeeds(expr.Right)
	case ExprIndex:
		needs |= ExpressionNeeds(expr.Target)
		needs |= ExpressionNeeds(expr.Index)
	}
	return needs
}

// PolicyNeeds returns the union of fields read by enabled rules in a compiled
// policy. Disabled rules are skipped because evaluation skips them.
func PolicyNeeds(policy *CompiledPolicy) Needs {
	if policy == nil || !policy.Enabled {
		return 0
	}
	var needs Needs
	for _, rule := range policy.Rules {
		if !rule.Enabled {
			continue
		}
		needs |= ExpressionNeeds(rule.Expression)
	}
	return needs
}

// Needs returns the request-derived fields read by enabled rules.
func (p *CompiledPolicy) Needs() Needs {
	return PolicyNeeds(p)
}

// RequestMeta carries per-request metadata supplied by the edge agent.
type RequestMeta struct {
	ID        string
	StartedAt time.Time
}

type requestMetaKey struct{}

// WithRequestMeta attaches request metadata to a context.
func WithRequestMeta(ctx context.Context, meta RequestMeta) context.Context {
	return context.WithValue(ctx, requestMetaKey{}, meta)
}

// RequestMetaFromContext returns request metadata attached with
// WithRequestMeta.
func RequestMetaFromContext(ctx context.Context) (RequestMeta, bool) {
	if ctx == nil {
		return RequestMeta{}, false
	}
	meta, ok := ctx.Value(requestMetaKey{}).(RequestMeta)
	return meta, ok
}

// HTTPBindOptions configures BindHTTP.
type HTTPBindOptions struct {
	// RequestID populates request.id. When empty, RequestMetaFromContext is
	// consulted, then a timestamp-derived identifier is generated.
	RequestID string
	// StartedAt populates request.timestamp. Defaults to time.Now().
	StartedAt time.Time
	// ClientIP is the trusted client address. When empty, r.RemoteAddr is used.
	ClientIP string
	// Body is the inspected request body. It is only exposed as request.body
	// when BodyInspected is true; it is capped at MaxInspectBody.
	Body []byte
	// BodyInspected reports that the caller read the body for inspection. A
	// nil body with BodyInspected set is exposed as an empty string.
	BodyInspected bool
}

// BindHTTP binds an *http.Request to a flat WAFL request context.
//
// Paths are normalized the same way the edge runtime treats request paths:
// percent-escapes are decoded leniently, backslashes become slashes, and the
// result is cleaned. Query parameters and headers expose their first value
// (query values are leniently percent-decoded with '+' as space). TLS version
// is reported as "1.0" through "1.3" when available. Optional detector fields
// (attack.*, client.country, client.asn, client.ip.reputation, tls.ja4,
// bot.score) are omitted unless supplied by the caller elsewhere; missing
// fields evaluate as unknown in WAFL.
func BindHTTP(r *http.Request, options HTTPBindOptions) RequestContext {
	meta := RequestMeta{}
	if r != nil {
		meta, _ = RequestMetaFromContext(r.Context())
	}
	startedAt := options.StartedAt
	if startedAt.IsZero() {
		startedAt = meta.StartedAt
	}
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	requestID := options.RequestID
	if requestID == "" {
		requestID = meta.ID
	}
	if requestID == "" {
		requestID = strconv.FormatInt(startedAt.UnixNano(), 10)
	}

	ctx := RequestContext{
		"request.id":        requestID,
		"request.timestamp": startedAt.UnixMilli(),
		"request.method":    "",
		"request.path":      "/",
		"request.query":     map[string]string{},
		"request.host":      "",
		"request.scheme":    "http",
		"request.headers":   map[string]string{},
	}
	if r == nil {
		return ctx
	}

	ctx["request.method"] = r.Method

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if r.URL != nil && r.URL.Scheme != "" {
		scheme = r.URL.Scheme
	}
	ctx["request.scheme"] = scheme

	host := r.Host
	if host == "" && r.URL != nil {
		host = r.URL.Host
	}
	ctx["request.host"] = normalizeHTTPHost(host)

	rawPath := ""
	if r.URL != nil {
		rawPath = r.URL.EscapedPath()
		if rawPath == "" {
			rawPath = r.URL.Path
		}
		if r.URL.RawQuery != "" {
			ctx["request.query"] = parseQueryFirst(r.URL.RawQuery)
		}
	}
	if rawPath == "" {
		rawPath = "/"
	}
	ctx["request.path"] = normalizeRequestPath(rawPath)

	headers := make(map[string]string)
	if len(r.Header) > 0 {
		names := make([]string, 0, len(r.Header))
		for name := range r.Header {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			values := r.Header[name]
			if len(values) == 0 {
				continue
			}
			headers[name] = values[0]
		}
	}
	ctx["request.headers"] = headers

	if r.ContentLength >= 0 {
		ctx["request.size"] = r.ContentLength
	} else if options.BodyInspected {
		ctx["request.size"] = int64(len(options.Body))
	}

	if options.BodyInspected {
		body := options.Body
		if len(body) > MaxInspectBody {
			body = body[:MaxInspectBody]
		}
		ctx["request.body"] = string(body)
	}

	clientIP := strings.TrimSpace(options.ClientIP)
	if clientIP == "" {
		clientIP = remoteHost(r.RemoteAddr)
	}
	if clientIP != "" {
		ctx["client.ip"] = clientIP
	}

	if r.TLS != nil {
		if version := tlsVersionString(r.TLS.Version); version != "" {
			ctx["tls.version"] = version
		}
	}

	return ctx
}

func remoteHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil {
		return host
	}
	return strings.TrimSpace(remoteAddr)
}

func normalizeHTTPHost(host string) string {
	host = strings.TrimSpace(host)
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	host = strings.ToLower(host)
	return strings.TrimSuffix(host, ".")
}

func normalizeRequestPath(rawPath string) string {
	decoded := lenientURLDecode([]byte(rawPath), false)
	for i, c := range decoded {
		if c == '\\' {
			decoded[i] = '/'
		}
	}
	cleaned := string(decoded)
	if cleaned == "" || cleaned[0] != '/' {
		cleaned = "/" + cleaned
	}
	return path.Clean(cleaned)
}

func lenientURLDecode(in []byte, plus bool) []byte {
	need := false
	for i := 0; i < len(in); i++ {
		if in[i] == '%' || (plus && in[i] == '+') {
			need = true
			break
		}
	}
	if !need {
		return in
	}
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); i++ {
		c := in[i]
		if plus && c == '+' {
			out = append(out, ' ')
			continue
		}
		if c == '%' && i+2 < len(in) {
			hi, ok1 := fromHexByte(in[i+1])
			lo, ok2 := fromHexByte(in[i+2])
			if ok1 && ok2 {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func fromHexByte(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func parseQueryFirst(rawQuery string) map[string]string {
	out := make(map[string]string)
	raw := []byte(rawQuery)
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i < len(raw) && raw[i] != '&' {
			continue
		}
		segment := raw[start:i]
		start = i + 1
		if len(segment) == 0 {
			continue
		}
		key, value := segment, []byte{}
		for j, c := range segment {
			if c == '=' {
				key, value = segment[:j], segment[j+1:]
				break
			}
		}
		decodedKey := string(lenientURLDecode(key, true))
		if _, exists := out[decodedKey]; exists {
			continue
		}
		out[decodedKey] = string(lenientURLDecode(value, true))
	}
	return out
}

func tlsVersionString(version uint16) string {
	switch version {
	case 0x0301:
		return "1.0"
	case 0x0302:
		return "1.1"
	case 0x0303:
		return "1.2"
	case 0x0304:
		return "1.3"
	default:
		return ""
	}
}

// QuoteString renders a WAFL string literal with escaping compatible with the
// language's lexer.
func QuoteString(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '/':
			b.WriteByte('/')
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				b.WriteString(`\u`)
				hex := strconv.FormatInt(int64(r), 16)
				for len(hex) < 4 {
					hex = "0" + hex
				}
				b.WriteString(hex)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
