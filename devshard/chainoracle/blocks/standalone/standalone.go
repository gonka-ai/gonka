package standalone

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"common/chainoracle/blocks/server"
	"devshard/chainoracle/blocks/observer"
	"devshard/signing"
)

type Validator struct {
	Signer  *signing.Secp256k1Signer
	Address []byte
	Power   int64
}

type Config struct {
	ChainID            string
	Validators         []Validator
	BlockInterval      time.Duration
	BlockIntervalDelta time.Duration
	InitialHeight      int64
	Seed               int64
	Start              time.Time

	Listener net.Listener
	Addr     string

	ShutdownTimeout time.Duration
}

// See devshard/docs/chainoracle.md#mock-chain.
type Service struct {
	observer *observer.Mock
	srv      *http.Server
	listener net.Listener
	cfg      Config
}

func New(cfg Config) (*Service, error) {
	if cfg.ChainID == "" {
		return nil, errors.New("standalone: empty chain id")
	}
	if len(cfg.Validators) == 0 {
		return nil, errors.New("standalone: at least one validator is required")
	}
	obsValidators := make([]observer.MockValidator, len(cfg.Validators))
	for i, v := range cfg.Validators {
		if v.Signer == nil {
			return nil, fmt.Errorf("standalone: validators[%d] has nil signer", i)
		}
		if len(v.Address) != 20 {
			return nil, fmt.Errorf("standalone: validators[%d] address must be 20 bytes, got %d",
				i, len(v.Address))
		}
		if v.Power <= 0 {
			return nil, fmt.Errorf("standalone: validators[%d] power must be > 0", i)
		}
		obsValidators[i] = observer.MockValidator{
			Signer:  v.Signer,
			Address: append([]byte(nil), v.Address...),
			Power:   v.Power,
		}
	}

	lis := cfg.Listener
	if lis == nil {
		addr := cfg.Addr
		if addr == "" {
			return nil, errors.New("standalone: either Listener or Addr must be set")
		}
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("standalone: listen %s: %w", addr, err)
		}
		lis = l
	}

	mock, err := observer.NewMock(observer.MockConfig{
		ChainID:            cfg.ChainID,
		Validators:         obsValidators,
		BlockInterval:      cfg.BlockInterval,
		BlockIntervalDelta: cfg.BlockIntervalDelta,
		Seed:               cfg.Seed,
		Start:              cfg.Start,
		InitialHeight:      cfg.InitialHeight,
	})
	if err != nil {
		_ = lis.Close()
		return nil, fmt.Errorf("standalone: observer: %w", err)
	}

	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	server.Mount(e.Group(""), mock)

	s := &Service{
		observer: mock,
		srv: &http.Server{
			Handler:           e,
			ReadHeaderTimeout: 5 * time.Second,
		},
		listener: lis,
		cfg:      cfg,
	}
	return s, nil
}

func (s *Service) Addr() string {
	if s == nil || s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

func (s *Service) Observer() *observer.Mock { return s.observer }

// See devshard/docs/chainoracle.md#mock-chain.
func (s *Service) Run(ctx context.Context) error {
	obsErr := make(chan error, 1)
	go func() {
		obsErr <- s.observer.Run(ctx)
	}()

	httpErr := make(chan error, 1)
	go func() {
		err := s.srv.Serve(s.listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		httpErr <- err
	}()

	var gotObs bool
	var gotHTTP bool
	var obsFirst error

	select {
	case <-ctx.Done():
	case err := <-obsErr:
		gotObs = true
		obsFirst = err
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.shutdownHTTP()
			if !gotHTTP {
				<-httpErr
				gotHTTP = true
			}
			return fmt.Errorf("standalone: observer: %w", err)
		}
	case err := <-httpErr:
		gotHTTP = true
		if err != nil {
			s.shutdownHTTP()
			if !gotObs {
				<-obsErr
				gotObs = true
			}
			return fmt.Errorf("standalone: http: %w", err)
		}
	}

	s.shutdownHTTP()

	if !gotObs {
		obsFirst = <-obsErr
		gotObs = true
	}
	if !gotHTTP {
		httpE := <-httpErr
		gotHTTP = true
		if httpE != nil {
			if obsFirst != nil && !errors.Is(obsFirst, context.Canceled) && !errors.Is(obsFirst, context.DeadlineExceeded) {
				return fmt.Errorf("standalone: observer: %w", obsFirst)
			}
			return fmt.Errorf("standalone: http: %w", httpE)
		}
	}

	if obsFirst != nil && !errors.Is(obsFirst, context.Canceled) && !errors.Is(obsFirst, context.DeadlineExceeded) {
		return fmt.Errorf("standalone: observer: %w", obsFirst)
	}
	return nil
}

func (s *Service) shutdownHTTP() {
	timeout := s.cfg.ShutdownTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = s.srv.Shutdown(shutdownCtx)
}

func Run(ctx context.Context, cfg Config) error {
	s, err := New(cfg)
	if err != nil {
		return err
	}
	return s.Run(ctx)
}
