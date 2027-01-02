package adminface

import (
	"context"
	"net"
	"net/http"
	"time"

	"devshard/testenv/gatewayphase"
	"devshard/testenv/mockchain/store"

	"github.com/labstack/echo/v4"
)

type Server struct {
	echo *echo.Echo
}

func NewServer(st *store.Store, advancer EpochAdvancer, escrowPub EscrowPublisher) *Server {
	e := echo.New()
	e.HideBanner = true
	Mount(e.Group(""), st, advancer, escrowPub)
	phase := &phaseOverride{}
	MountPhase(e.Group(""), phase)
	gatewayphase.Mount(e.Group(""), gatewayphase.Config{
		Live: func() gatewayphase.Config {
			epoch := st.GetEpoch()
			current := gatewayphase.Config{
				BlockHeight:         st.GetBlockHeight(),
				EpochIndex:          epoch.Index,
				PoCStartBlockHeight: epoch.PocStartBlockHeight,
			}
			current.Phase, current.ConfirmationPoCActive, current.Participants = phase.read(st)
			return current
		},
	})
	return &Server{echo: e}
}

func (s *Server) Serve(ctx context.Context, addr string) error {
	if s == nil || s.echo == nil {
		return nil
	}
	s.echo.Server.BaseContext = func(net.Listener) context.Context { return ctx }
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.echo.Shutdown(shCtx)
	}()
	if err := s.echo.Start(addr); err != nil && err != http.ErrServerClosed {
		return err
	}
	return ctx.Err()
}

func (s *Server) Group() *echo.Group {
	return s.echo.Group("")
}

func (s *Server) Handler() http.Handler {
	if s == nil {
		return nil
	}
	return s.echo
}
