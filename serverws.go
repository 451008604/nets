package nets

import (
	"context"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

type serverWS struct {
	manager        *ServerManager
	serverName, ip string
	port           int
}

func (m *ServerManager) GetServerWS() IServer {
	conf := m.config.AppConf.ServerWS
	return &serverWS{m, m.config.AppConf.AppName + "_ws", conf.Address, conf.Port}
}
func GetServerWS() IServer                       { return getDefaultServerManager().GetServerWS() }
func (s *serverWS) managerOwner() *ServerManager { return s.manager }
func (s *serverWS) GetServerName() string        { return s.serverName }
func (s *serverWS) handler(scope *serveScope) http.Handler {
	upgrade := websocket.Upgrader{
		ReadBufferSize: int(s.manager.config.AppConf.MaxPackSize), WriteBufferSize: 64 * 1024,
		HandshakeTimeout: time.Duration(s.manager.config.AppConf.ConnRWTimeOut) * time.Second,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		if s.manager.IsClose() || req.Context().Err() != nil || !scope.beginUpgrade() {
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		defer scope.wg.Done()
		conn, err := upgrade.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		scope.add(req.Context(), NewConnectionWS(s, conn))
	})
	return mux
}
func (s *serverWS) Start() {
	if err := s.Serve(s.manager.ctx); err != nil {
		s.manager.config.Logger.Error("WebSocket server failed", "err", err)
	}
}
func (s *serverWS) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	scope := newServeScope(s.manager.connections)
	// Hijacked connections can close while HTTP drains its remaining requests.
	closed := make(chan struct{})
	context.AfterFunc(ctx, func() {
		scope.closeAndWait()
		close(closed)
	})
	defer func() {
		cancel()
		<-closed
	}()
	return serveHTTP(ctx, s.manager, "WebSocket", s.manager.config.AppConf.ServerWS, s.handler(scope))
}
