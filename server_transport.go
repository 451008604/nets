package nets

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Each Serve call owns its accepted connections, even when several calls share a manager.
type serveScope struct {
	manager *ConnectionManager
	mu      sync.Mutex
	active  map[IConnection]struct{}
	wg      sync.WaitGroup
}

func newServeScope(manager *ConnectionManager) *serveScope {
	return &serveScope{manager: manager, active: make(map[IConnection]struct{})}
}

// HTTP shutdown stops tracking a hijacked socket before Upgrade returns.
func (s *serveScope) beginUpgrade() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return false
	}
	s.wg.Add(1)
	return true
}

func (s *serveScope) add(ctx context.Context, conn IConnection) {
	s.mu.Lock()
	// Cancellation may happen during an upgrade, before asynchronous cleanup starts.
	if ctx.Err() != nil || s.active == nil {
		s.mu.Unlock()
		conn.Close()
		return
	}
	s.active[conn] = struct{}{}
	s.wg.Add(1)
	s.mu.Unlock()
	finished := func() {
		s.mu.Lock()
		delete(s.active, conn)
		s.mu.Unlock()
		s.wg.Done()
	}
	if !s.manager.tryAdd(conn, finished) {
		finished()
	}
}

func (s *serveScope) closeAndWait() {
	s.mu.Lock()
	// Detach the map so concurrent completions cannot change this snapshot.
	active := s.active
	s.active = nil
	s.mu.Unlock()
	for conn := range active {
		conn.Close()
	}
	s.wg.Wait()
}

func serveConnections(ctx context.Context, listener net.Listener, factory func(net.Conn) IConnection, manager *ConnectionManager) error {
	scope := newServeScope(manager)
	defer scope.closeAndWait()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); <-ctx.Done(); _ = listener.Close() }()
	defer func() { cancel(); _ = listener.Close(); <-done }()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			_ = conn.Close()
			continue
		}
		scope.add(ctx, factory(conn))
	}
}

func serveHTTP(ctx context.Context, r *ServerManager, protocol string, conf ServerConf, handler http.Handler) error {
	if conf.Port == 0 || ctx.Err() != nil {
		return nil
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(conf.Address, strconv.Itoa(conf.Port)))
	if err != nil {
		return err
	}
	defer listener.Close()
	warnIfPlaintext(r.config.Logger, protocol, conf)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timeout := time.Duration(r.config.AppConf.ConnRWTimeOut) * time.Second
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: timeout, ReadTimeout: timeout, WriteTimeout: timeout, IdleTimeout: timeout,
		MaxHeaderBytes: maxHTTPHeaderBytes,
		ErrorLog:       slog.NewLogLogger(r.config.Logger.Handler(), slog.LevelError),
		BaseContext:    func(net.Listener) context.Context { return ctx },
	}
	shutdownDone := make(chan error, 1)
	go func() {
		<-ctx.Done()
		// Request cancellation is immediate; Shutdown still waits for handlers to return.
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
		defer shutdownCancel()
		err := server.Shutdown(shutdownCtx)
		if err != nil {
			err = errors.Join(err, server.Close())
		}
		shutdownDone <- err
	}()
	if conf.TLSCertPath != "" {
		err = server.ServeTLS(listener, conf.TLSCertPath, conf.TLSKeyPath)
	} else {
		err = server.Serve(listener)
	}
	cancel()
	shutdownErr := <-shutdownDone
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return errors.Join(err, shutdownErr)
}
