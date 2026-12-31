package metrics

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxTrackedErrors = 128

type Recorder struct {
	started int64

	requests     atomic.Uint64
	responses    atomic.Uint64
	blocked      atomic.Uint64
	abuseBlocks  atomic.Uint64
	cacheHits    atomic.Uint64
	proxyErrors  atomic.Uint64
	bytesWritten atomic.Uint64
	latencyNanos atomic.Uint64

	mu       sync.Mutex
	statuses map[int]uint64
	blocks   map[string]uint64
	errors   map[string]*ErrorInfo
}

type ErrorInfo struct {
	Kind     string    `json:"kind"`
	Message  string    `json:"message"`
	Count    uint64    `json:"count"`
	LastSeen time.Time `json:"last_seen"`
}

type Snapshot struct {
	StartedAt        time.Time         `json:"started_at"`
	UptimeSeconds    int64             `json:"uptime_seconds"`
	Requests         uint64            `json:"requests"`
	Responses        uint64            `json:"responses"`
	Blocked          uint64            `json:"blocked"`
	AbuseBlocks      uint64            `json:"abuse_blocks"`
	CacheHits        uint64            `json:"cache_hits"`
	ProxyErrors      uint64            `json:"proxy_errors"`
	BytesWritten     uint64            `json:"bytes_written"`
	AverageLatencyMs float64           `json:"average_latency_ms"`
	StatusCodes      map[string]uint64 `json:"status_codes"`
	BlockReasons     map[string]uint64 `json:"block_reasons"`
	ErrorStatusCodes map[string]uint64 `json:"error_status_codes"`
	RecentErrors     []ErrorInfo       `json:"recent_errors"`
}

func NewRecorder() *Recorder {
	return &Recorder{
		started:  time.Now().Unix(),
		statuses: make(map[int]uint64),
		blocks:   make(map[string]uint64),
		errors:   make(map[string]*ErrorInfo),
	}
}

func (r *Recorder) RecordRequest() {
	r.requests.Add(1)
}

func (r *Recorder) RecordResponse(status int, bytes int64, duration time.Duration) {
	if status == 0 {
		status = http.StatusOK
	}
	r.responses.Add(1)
	if bytes > 0 {
		r.bytesWritten.Add(uint64(bytes))
	}
	if duration > 0 {
		r.latencyNanos.Add(uint64(duration))
	}

	r.mu.Lock()
	r.statuses[status]++
	if status >= 400 {
		r.recordErrorLocked("http", strconv.Itoa(status))
	}
	r.mu.Unlock()
}

func (r *Recorder) RecordBlocked(reason string) {
	if reason == "" {
		reason = "blocked"
	}
	r.blocked.Add(1)

	r.mu.Lock()
	r.blocks[reason]++
	r.mu.Unlock()
}

func (r *Recorder) RecordAbuseBlock() {
	r.abuseBlocks.Add(1)
}

func (r *Recorder) RecordCacheHit() {
	r.cacheHits.Add(1)
}

func (r *Recorder) RecordProxyError(err error) {
	r.proxyErrors.Add(1)
	r.mu.Lock()
	r.recordErrorLocked("proxy", safeProxyErrorMessage(err))
	r.mu.Unlock()
}

// safeProxyErrorMessage maps proxy failures to fixed, credential-free labels.
// Raw transport errors frequently embed upstream URLs, credentials, private
// hostnames, ports, and query strings; those are surfaced through metrics and
// telemetry and must never be stored there.
func safeProxyErrorMessage(err error) string {
	if err == nil {
		return "upstream proxy failed"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "upstream request timed out"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "upstream request timed out"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return "upstream closed connection unexpectedly"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return "upstream request timed out"
	case strings.Contains(lower, "connection refused"):
		return "upstream connection refused"
	case strings.Contains(lower, "connection reset") || strings.Contains(lower, "broken pipe"):
		return "upstream connection reset"
	case strings.Contains(lower, "no such host") || strings.Contains(lower, "server misbehaving") ||
		strings.Contains(lower, "name resolution"):
		return "upstream DNS lookup failed"
	case strings.Contains(lower, "tls") || strings.Contains(lower, "x509") || strings.Contains(lower, "certificate"):
		return "upstream TLS handshake failed"
	case strings.Contains(lower, "redirect"):
		return "upstream redirect rejected"
	case strings.Contains(lower, "protocol"):
		return "upstream protocol error"
	case strings.Contains(lower, "eof"):
		return "upstream closed connection unexpectedly"
	default:
		return "upstream proxy failed"
	}
}

func (r *Recorder) Snapshot() Snapshot {
	started := time.Unix(r.started, 0)
	responses := r.responses.Load()
	avgLatency := 0.0
	if responses > 0 {
		avgLatency = float64(r.latencyNanos.Load()) / float64(responses) / float64(time.Millisecond)
	}

	r.mu.Lock()
	statuses := make(map[string]uint64, len(r.statuses))
	for code, count := range r.statuses {
		statuses[strconv.Itoa(code)] = count
	}
	blocks := make(map[string]uint64, len(r.blocks))
	for reason, count := range r.blocks {
		blocks[reason] = count
	}
	errorStatuses := make(map[string]uint64)
	errors := make([]ErrorInfo, 0, len(r.errors))
	for _, info := range r.errors {
		copied := *info
		errors = append(errors, copied)
		if copied.Kind == "http" {
			errorStatuses[copied.Message] += copied.Count
		}
	}
	r.mu.Unlock()

	sort.Slice(errors, func(i, j int) bool {
		return errors[i].LastSeen.After(errors[j].LastSeen)
	})
	if len(errors) > 8 {
		errors = errors[:8]
	}

	return Snapshot{
		StartedAt:        started,
		UptimeSeconds:    int64(time.Since(started).Seconds()),
		Requests:         r.requests.Load(),
		Responses:        responses,
		Blocked:          r.blocked.Load(),
		AbuseBlocks:      r.abuseBlocks.Load(),
		CacheHits:        r.cacheHits.Load(),
		ProxyErrors:      r.proxyErrors.Load(),
		BytesWritten:     r.bytesWritten.Load(),
		AverageLatencyMs: avgLatency,
		StatusCodes:      statuses,
		BlockReasons:     blocks,
		ErrorStatusCodes: errorStatuses,
		RecentErrors:     errors,
	}
}

func setMetricsResponseHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
}

func denyMetricsRequest(w http.ResponseWriter) {
	setMetricsResponseHeaders(w)
	http.Error(w, "Forbidden", http.StatusForbidden)
}

func (r *Recorder) ServeJSON(w http.ResponseWriter, req *http.Request, access *AccessControl) {
	if access == nil || !access.Allow(req) {
		denyMetricsRequest(w)
		return
	}
	setMetricsResponseHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(r.Snapshot())
}

func (r *Recorder) ServePrometheus(w http.ResponseWriter, req *http.Request, access *AccessControl) {
	if access == nil || !access.Allow(req) {
		denyMetricsRequest(w)
		return
	}
	setMetricsResponseHeaders(w)
	snap := r.Snapshot()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")

	fmt.Fprintf(w, "netgoat_requests_total %d\n", snap.Requests)
	fmt.Fprintf(w, "netgoat_responses_total %d\n", snap.Responses)
	fmt.Fprintf(w, "netgoat_blocked_total %d\n", snap.Blocked)
	fmt.Fprintf(w, "netgoat_abuse_blocks_total %d\n", snap.AbuseBlocks)
	fmt.Fprintf(w, "netgoat_cache_hits_total %d\n", snap.CacheHits)
	fmt.Fprintf(w, "netgoat_proxy_errors_total %d\n", snap.ProxyErrors)
	fmt.Fprintf(w, "netgoat_bytes_written_total %d\n", snap.BytesWritten)
	fmt.Fprintf(w, "netgoat_average_latency_ms %.3f\n", snap.AverageLatencyMs)

	codes := sortedKeys(snap.StatusCodes)
	for _, code := range codes {
		fmt.Fprintf(w, "netgoat_responses_by_status_total{code=%q} %d\n", code, snap.StatusCodes[code])
	}
	reasons := sortedKeys(snap.BlockReasons)
	for _, reason := range reasons {
		fmt.Fprintf(w, "netgoat_blocks_by_reason_total{reason=%q} %d\n", reason, snap.BlockReasons[reason])
	}
}

func sortedKeys(m map[string]uint64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (r *Recorder) recordErrorLocked(kind, message string) {
	if message == "" {
		message = "unknown error"
	}
	message = compact(message, 180)
	key := kind + ":" + message
	info, ok := r.errors[key]
	if !ok && len(r.errors) >= maxTrackedErrors {
		key = kind + ":other"
		message = "other errors"
		info, ok = r.errors[key]
	}
	if !ok {
		info = &ErrorInfo{Kind: kind, Message: message}
		r.errors[key] = info
	}
	info.Count++
	info.LastSeen = time.Now()
}

func compact(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	return s[:max-1] + "..."
}

type ResponseWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func WrapResponseWriter(w http.ResponseWriter) *ResponseWriter {
	return &ResponseWriter{ResponseWriter: w}
}

func (w *ResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *ResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *ResponseWriter) Status() int {
	return w.status
}

func (w *ResponseWriter) BytesWritten() int64 {
	return w.bytes
}

func (w *ResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *ResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hijacker.Hijack()
}

func (w *ResponseWriter) Push(target string, opts *http.PushOptions) error {
	pusher, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, opts)
}

func (w *ResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
