package server

import (
	"errors"
	"net"
	"net/http"

	"github.com/labstack/echo/v4"
	"golang.org/x/net/http2"

	"devshard/transport"
)

func H2CServer() *http2.Server {
	return &http2.Server{MaxConcurrentStreams: transport.DefaultH2MaxConcurrentStreams}
}

// See README.md, "Cleartext HTTP/2".
func ConfigureCleartextHTTP2(srv *http.Server) error {
	if srv == nil {
		return errors.New("nil http server")
	}
	if srv.Protocols == nil {
		srv.Protocols = new(http.Protocols)
	}
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	return http2.ConfigureServer(srv, H2CServer())
}

func EnableH2C(e *echo.Echo) {
	if e == nil {
		return
	}
	if err := ConfigureCleartextHTTP2(e.Server); err != nil {
		e.Logger.Error(err)
	}
}

func StartH2C(e *echo.Echo, address string) error {
	if e == nil {
		return errors.New("nil echo")
	}
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	e.Listener = ln
	e.Server.Addr = address
	e.Server.ErrorLog = e.StdLogger
	e.Server.Handler = e
	if err := ConfigureCleartextHTTP2(e.Server); err != nil {
		_ = ln.Close()
		return err
	}
	return e.Server.Serve(ln)
}
