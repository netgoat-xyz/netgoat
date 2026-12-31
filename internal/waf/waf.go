package waf

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/rs/zerolog/log"
	"netgoat.xyz/wafscript"
)

const (
	ruleBodyTooLarge   = "request-body-inspection-limit"
	ruleBodyReadFailed = "request-body-read-failed"
)

var (
	errInspectBodyTooLarge = errors.New("request body exceeds WAF inspection limit")
	errInspectBodyUnread   = errors.New("request body could not be read for WAF inspection")
)

type compiled struct {
	prog *wafscript.Program
}

// Engine evaluates an immutable, precompiled WAFScript program. Reload builds
// a full replacement before publishing it, so requests never observe partial updates.
type Engine struct {
	state atomic.Pointer[compiled]
}

func NewEngine() *Engine {
	engine := &Engine{}
	engine.state.Store(&compiled{prog: emptyProgram()})
	return engine
}

func emptyProgram() *wafscript.Program {
	prog, err := wafscript.CompileRules(nil)
	if err != nil {
		return nil
	}
	return prog
}

// Reload compiles all database rules into one WAFScript program and atomically
// swaps it into service. The previous program remains active if compile fails.
func (e *Engine) Reload(db *sql.DB) error {
	rows, err := db.Query("SELECT name, expression, action, priority FROM waf_rules ORDER BY priority DESC, id ASC")
	if err != nil {
		return err
	}
	defer rows.Close()

	var rules []wafscript.RuleInput
	for rows.Next() {
		var name, expression, action string
		var priority int
		if err := rows.Scan(&name, &expression, &action, &priority); err != nil {
			return err
		}
		action = strings.ToUpper(strings.TrimSpace(action))
		if !ValidAction(action) {
			return fmt.Errorf("compile WAF rule %q: unsupported action %q", name, action)
		}
		rules = append(rules, wafscript.RuleInput{
			Name:     name,
			When:     expression,
			Action:   action,
			Priority: priority,
			// Compile database rules at the latest phase so every supported
			// request field remains available. Program.Needs still controls
			// whether the body is read; string heuristics over rule source
			// cannot reliably determine that.
			Phase: "request_body",
		})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	prog, err := wafscript.CompileRules(rules)
	if err != nil {
		return err
	}
	e.state.Store(&compiled{prog: prog})
	return nil
}

// ValidAction reports whether action has a defined, fail-safe evaluation
// behavior. Unknown values are rejected during snapshot/reload instead of
// silently bypassing a matching rule.
func ValidAction(action string) bool {
	switch strings.ToUpper(strings.TrimSpace(action)) {
	case "ALLOW", "BLOCK", "LOG", "DROP", "CHALLENGE":
		return true
	default:
		return false
	}
}

// ValidateExpression verifies that a rule is a boolean WAFScript when clause.
func ValidateExpression(expression string) error {
	return wafscript.ValidateWhen(expression)
}

// Check evaluates the current precompiled program for a request.
func (e *Engine) Check(r *http.Request, debugLogs bool) (bool, string) {
	return e.CheckWithClientIP(r, "", debugLogs)
}

// CheckWithClientIP evaluates the current program with a trusted client address.
func (e *Engine) CheckWithClientIP(r *http.Request, clientIP string, debugLogs bool) (bool, string) {
	if e == nil || r == nil {
		return false, ""
	}
	state := e.state.Load()
	if state == nil || state.prog == nil {
		return false, ""
	}
	// A program compiled from zero rules contains only opHalt, so Eval can
	// never do more than return ActionNone with Failed=false. Short-circuit
	// before BindHTTP so an instance without WAF rules pays nothing per
	// request, which is the common case for deployments that never author
	// rules. This is behaviourally identical, not a weakening: there is no
	// rule that could match.
	if state.prog.RuleCount() == 0 {
		return false, ""
	}
	ip := strings.TrimSpace(clientIP)
	if ip == "" {
		ip, _, _ = net.SplitHostPort(r.RemoteAddr)
		if ip == "" {
			ip = r.RemoteAddr
		}
	}
	var body []byte
	if state.prog.Needs()&wafscript.NeedBody != 0 {
		var err error
		body, err = readInspectableBody(r)
		if err != nil {
			if debugLogs {
				log.Debug().Err(err).Msg("WAF body inspection failed closed")
			}
			if errors.Is(err, errInspectBodyTooLarge) {
				return true, ruleBodyTooLarge
			}
			return true, ruleBodyReadFailed
		}
	}
	bound := wafscript.BindHTTP(r, body, ip, state.prog.Needs())
	res := state.prog.Eval(bound)
	if debugLogs {
		log.Debug().Str("rule", res.Rule).Str("action", res.Action.String()).Bool("failed", res.Failed).Msg("WAFScript evaluation")
	}
	switch res.Action {
	case wafscript.ActionAllow:
		return false, res.Rule
	case wafscript.ActionBlock, wafscript.ActionDrop, wafscript.ActionChallenge:
		return true, res.Rule
	default:
		if res.Failed {
			return true, res.Rule
		}
		return false, ""
	}
}

// readInspectableBody reads the complete request body only when it fits within
// the inspection limit. Oversized or unreadable bodies fail closed instead of
// being silently truncated, and successful reads restore the full body for the
// upstream proxy (including GetBody for safe retries).
func readInspectableBody(r *http.Request) ([]byte, error) {
	if r == nil || r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	maxBytes := int64(wafscript.MaxInspectBody)
	if r.ContentLength > maxBytes {
		_ = r.Body.Close()
		return nil, errInspectBodyTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	closeErr := r.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errInspectBodyUnread, err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%w: %v", errInspectBodyUnread, closeErr)
	}
	if int64(len(data)) > maxBytes {
		return nil, errInspectBodyTooLarge
	}
	bodyCopy := append([]byte(nil), data...)
	r.Body = io.NopCloser(bytes.NewReader(bodyCopy))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bodyCopy)), nil
	}
	return bodyCopy, nil
}

func (e *Engine) Stats() []wafscript.RuleStat {
	if e == nil {
		return nil
	}
	state := e.state.Load()
	if state == nil || state.prog == nil {
		return nil
	}
	return state.prog.Stats()
}
