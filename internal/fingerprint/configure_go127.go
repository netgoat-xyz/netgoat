//go:build go1.27

package fingerprint

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"

	"golang.org/x/net/http2"
)

// Go 1.27 lets net/http terminate TLS and serve HTTP/2 through a connection
// wrapper that exposes HandshakeContext and ConnectionState. This preserves the
// standard server's graceful HTTP/2 lifecycle while capturing decrypted reads.
func prepareTLSConnection(connection *tls.Conn, state *Connection) net.Conn {
	return &http2CaptureConn{Conn: connection, connection: state}
}

func (c *http2CaptureConn) HandshakeContext(ctx context.Context) error {
	return c.Conn.(*tls.Conn).HandshakeContext(ctx)
}

func ConfigureHTTP2(server *http.Server, _ *TLSListener) error {
	return http2.ConfigureServer(server, &http2.Server{})
}
