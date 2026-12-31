//go:build !go1.27

package fingerprint

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"

	"golang.org/x/net/http2"
)

// Go 1.25 and 1.26 require the listener to return an exact *tls.Conn. Capture
// is therefore installed at the legacy HTTP/2 ALPN handoff after the handshake.
func prepareTLSConnection(connection *tls.Conn, _ *Connection) net.Conn {
	return connection
}

func ConfigureHTTP2(server *http.Server, listener *TLSListener) error {
	h2Server := &http2.Server{}
	if err := http2.ConfigureServer(server, h2Server); err != nil {
		return err
	}
	server.TLSNextProto[http2.NextProtoTLS] = func(base *http.Server, tlsConnection *tls.Conn, handler http.Handler) {
		var ctx context.Context
		type baseContexter interface{ BaseContext() context.Context }
		if provider, ok := handler.(baseContexter); ok {
			ctx = provider.BaseContext()
		}
		connection, ok := listener.connection(tlsConnection)
		if !ok {
			h2Server.ServeConn(tlsConnection, &http2.ServeConnOpts{Context: ctx, Handler: handler, BaseConfig: base})
			return
		}
		h2Server.ServeConn(&http2CaptureConn{Conn: tlsConnection, connection: connection}, &http2.ServeConnOpts{
			Context: ctx, Handler: handler, BaseConfig: base,
		})
	}
	return nil
}
