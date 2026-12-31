// Package fingerprint computes a connection-local TLS/HTTP stack class.
//
// A stack class identifies a client implementation, not a person. Values are
// deliberately kept on the terminated connection's context and must not be
// forwarded to an origin or persisted as an account, cookie, or IP identity.
package fingerprint

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"net"
	"net/http"
	"strings"
	"sync"
)

type contextKey struct{}

// Connection holds the fingerprint state for one TLS connection.
type Connection struct {
	mu sync.RWMutex

	hello        *clientHello
	h2           h2Fingerprint
	sessionNonce string
	logged       bool
}

// MarkLogged reports true once per connection. It keeps high-request-count
// HTTP/2 sessions from generating the same stack-class log on every stream.
func (c *Connection) MarkLogged() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logged {
		return false
	}
	c.logged = true
	return true
}

func newConnection() (*Connection, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return &Connection{sessionNonce: base64.RawURLEncoding.EncodeToString(nonce[:])}, nil
}

func (c *Connection) setHello(hello *clientHello) {
	if c == nil || hello == nil {
		return
	}
	c.mu.Lock()
	c.hello = hello
	c.mu.Unlock()
}

func (c *Connection) feedHTTP2(data []byte) {
	if c == nil || len(data) == 0 {
		return
	}
	c.mu.Lock()
	c.h2.feed(data)
	c.mu.Unlock()
}

// FromContext returns the fingerprint state installed by TLSListener.
func FromContext(ctx context.Context) (*Connection, bool) {
	connection, ok := ctx.Value(contextKey{}).(*Connection)
	return connection, ok && connection != nil
}

// Eligible reports whether the request came directly through this agent's TLS
// terminator. Cloudflare-origin requests are intentionally excluded: their TLS
// hello describes Cloudflare, not the browser or bot that contacted it.
func Eligible(r *http.Request, behindCloudflare bool) bool {
	if r == nil || r.TLS == nil || behindCloudflare || strings.TrimSpace(r.Header.Get("CF-Connecting-IP")) != "" {
		return false
	}
	_, ok := FromContext(r.Context())
	return ok
}

// StackClass returns the opaque v1 tuple for a directly terminated request.
func StackClass(r *http.Request, behindCloudflare bool) (string, bool) {
	if !Eligible(r, behindCloudflare) {
		return "", false
	}
	connection, _ := FromContext(r.Context())
	return connection.stackClass(r.TLS.NegotiatedProtocol)
}

// SessionBinding adds an agent-minted per-connection nonce to the stack class.
// It is suitable for binding short-lived work, but is not a user identity.
func SessionBinding(r *http.Request, behindCloudflare bool) (string, bool) {
	if !Eligible(r, behindCloudflare) {
		return "", false
	}
	connection, _ := FromContext(r.Context())
	stack, ok := connection.stackClass(r.TLS.NegotiatedProtocol)
	if !ok {
		return "", false
	}
	connection.mu.RLock()
	nonce := connection.sessionNonce
	connection.mu.RUnlock()
	if nonce == "" {
		return "", false
	}
	return stack + "|" + nonce, true
}

func (c *Connection) stackClass(negotiatedProtocol string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.hello == nil || c.hello.ja4 == "" {
		return "", false
	}
	h2 := "-"
	if negotiatedProtocol == "h2" {
		if !c.h2.complete {
			return "", false
		}
		h2 = c.h2.String()
	}
	return c.hello.ja4 + "|" + h2 + "|" + strings.Join(c.hello.alpn, ","), true
}

// BrowserStackMismatch returns true only for a browser claim that conflicts
// with data observed at the terminating connection. It deliberately makes no
// judgment about native clients: User-Agent strings never increase work by
// themselves.
func BrowserStackMismatch(r *http.Request, behindCloudflare bool) bool {
	if !Eligible(r, behindCloudflare) || !claimsBrowser(r.UserAgent()) {
		return false
	}
	connection, _ := FromContext(r.Context())
	connection.mu.RLock()
	defer connection.mu.RUnlock()
	if connection.hello == nil || connection.hello.ja4 == "" {
		return true
	}
	hasHTTPProtocol := false
	for _, protocol := range connection.hello.alpn {
		if protocol == "h2" || protocol == "http/1.1" {
			hasHTTPProtocol = true
			break
		}
	}
	if !hasHTTPProtocol {
		return true
	}
	return r.TLS != nil && r.TLS.NegotiatedProtocol == "h2" && !connection.h2.complete
}

func claimsBrowser(userAgent string) bool {
	ua := strings.ToLower(userAgent)
	return strings.Contains(ua, "mozilla/") && (strings.Contains(ua, "chrome/") || strings.Contains(ua, "firefox/") || strings.Contains(ua, "safari/"))
}

// TLSListener wraps accepted sockets in tls.Server while retaining the raw
// ClientHello parser below crypto/tls. Accept itself never waits for client
// bytes, so a slow hello cannot block unrelated accepts.
type TLSListener struct {
	net.Listener
	config *tls.Config
	conns  sync.Map // map[*tls.Conn]*Connection
}

func NewTLSListener(listener net.Listener, config *tls.Config) *TLSListener {
	return &TLSListener{Listener: listener, config: config}
}

func (l *TLSListener) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	connection, err := newConnection()
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	recorder := &clientHelloConn{Conn: raw, connection: connection}
	tlsConnection := tls.Server(recorder, l.config)
	servedConnection := prepareTLSConnection(tlsConnection, connection)
	l.conns.Store(servedConnection, connection)
	return servedConnection, nil
}

func (l *TLSListener) connection(conn net.Conn) (*Connection, bool) {
	connection, ok := l.conns.Load(conn)
	if !ok {
		return nil, false
	}
	return connection.(*Connection), true
}

// InstallContextHooks composes the listener's context and cleanup hooks with
// any hooks already installed on server.
func (l *TLSListener) InstallContextHooks(server *http.Server) {
	previousContext := server.ConnContext
	server.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		if previousContext != nil {
			ctx = previousContext(ctx, conn)
		}
		if connection, ok := l.connection(conn); ok {
			ctx = context.WithValue(ctx, contextKey{}, connection)
		}
		return ctx
	}

	previousState := server.ConnState
	server.ConnState = func(conn net.Conn, state http.ConnState) {
		if previousState != nil {
			previousState(conn, state)
		}
		if state == http.StateClosed || state == http.StateHijacked {
			l.conns.Delete(conn)
		}
	}
}
