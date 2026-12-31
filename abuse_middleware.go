package main

import (
	"net/http"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"
	"netgoat.xyz/agent/internal/abuse"
	"netgoat.xyz/agent/internal/config"
	"netgoat.xyz/agent/internal/metrics"
)

// abuseMiddleware applies bounded behavioral detection outside ServeMux path
// cleaning while leaving metrics endpoints and their access controls untouched.
// It also owns per-request access logging and metrics accounting so requests
// rejected here are still observable.
func abuseMiddleware(next http.Handler, cfg *config.Config, runtime *trafficRuntime, recorder *metrics.Recorder) http.Handler {
	if runtime == nil {
		runtime = &trafficRuntime{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state := runtime.Load()
		if serveMetricsRequest(w, r, state, recorder) {
			return
		}

		started := time.Now()
		primeClientIP(r)

		if state.metricsOn && recorder != nil {
			recorder.RecordRequest()
			metricWriter := metrics.WrapResponseWriter(w)
			w = metricWriter
			defer func() {
				recorder.RecordResponse(metricWriter.Status(), metricWriter.BytesWritten(), time.Since(started))
			}()
		}
		if cfg != nil && cfg.AccessLogEnabled() {
			access := &accessLogWriter{ResponseWriter: w}
			w = access
			defer func() {
				logAccess(cfg, r, access.Status(), access.bytes, time.Since(started))
			}()
		}

		if detector := state.abuseDetector; detector != nil {
			clientIP := getClientIP(r)
			if blocked, retryAfter := detector.Check(clientIP); blocked {
				writeAbuseBlock(w, r, recorder, retryAfter)
				return
			}
			if abuse.SuspiciousRequest(r) {
				if blocked, retryAfter := detector.Record(clientIP, abuse.SignalSuspiciousPath); blocked {
					writeAbuseBlock(w, r, recorder, retryAfter)
					return
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}

func writeAbuseBlock(w http.ResponseWriter, r *http.Request, recorder *metrics.Recorder, retryAfter time.Duration) {
	seconds := retryAfterSeconds(retryAfter)
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.Header().Set("Cache-Control", "no-store")
	if recorder != nil {
		recorder.RecordAbuseBlock()
		recorder.RecordBlocked("abuse")
	}
	log.Warn().
		Str("client", getClientIP(r)).
		Str("method", r.Method).
		Str("host", r.Host).
		Str("path", r.URL.Path).
		Int("retry_after", seconds).
		Msg("Request blocked by abuse detection")
	http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
}

func retryAfterSeconds(retryAfter time.Duration) int {
	if retryAfter <= 0 {
		return 1
	}
	seconds := int((retryAfter + time.Second - 1) / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func recordAbuseSignal(detector *abuse.Detector, clientIP string, signal abuse.Signal) {
	if detector == nil {
		return
	}
	detector.Record(clientIP, signal)
}
