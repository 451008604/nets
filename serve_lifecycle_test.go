package nets

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xtaci/kcp-go/v5"
)

type pausedWebSocketUpgrade struct {
	http.ResponseWriter
	hijacked chan<- struct{}
	resume   <-chan struct{}
}

func (w pausedWebSocketUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	close(w.hijacked)
	<-w.resume
	return conn, rw, err
}

func TestWebSocketShutdownDuringUpgrade(t *testing.T) {
	r := testServerManager(t, nil)
	ws := r.GetServerWS().(*serverWS)
	scope := newServeScope(r.ConnManager())
	opened := make(chan IConnection, 1)
	r.ConnManager().SetConnOpened(func(conn IConnection) { opened <- conn })
	local, peer := net.Pipe()
	defer peer.Close()
	scope.add(t.Context(), newConnectionTCP(ws, local))
	existing := await(t, opened)

	hijacked, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	handler := ws.handler(scope)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		handler.ServeHTTP(pausedWebSocketUpgrade{w, hijacked, resume}, req)
	}))
	defer httpServer.Close()
	defer unblock()
	dialed := make(chan error, 1)
	go func() {
		dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
		conn, response, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(httpServer.URL, "http"), nil)
		if response != nil {
			response.Body.Close()
		}
		if conn != nil {
			conn.Close()
		}
		dialed <- err
	}()
	await(t, hijacked)
	done := make(chan struct{})
	go func() { scope.closeAndWait(); close(done) }()
	// Closure of the existing session proves shutdown has sealed admission.
	await(t, existing.ConnCtx().Done())
	select {
	case <-done:
		t.Fatal("shutdown returned during a hijacked upgrade")
	default:
	}
	unblock()
	if err := await(t, dialed); err != nil {
		t.Fatal(err)
	}
	await(t, done)
	select {
	case <-opened:
		t.Fatal("upgrade opened a session after shutdown")
	default:
	}
	if n := r.ConnManager().Len(); n != 0 {
		t.Fatalf("shutdown left %d connection(s)", n)
	}
}

func TestCanceledServeRejectsAdmissionBeforeCleanup(t *testing.T) {
	r := testServerManager(t, nil)
	scope := newServeScope(r.ConnManager())
	defer scope.closeAndWait()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	local, peer := net.Pipe()
	defer peer.Close()
	conn := newConnectionTCP(r.GetServerTCP(), local)
	scope.add(ctx, conn)
	if !conn.IsClose() || r.ConnManager().Len() != 0 {
		t.Fatal("canceled Serve registered a new connection")
	}
}

func TestStandaloneServeWaitsForOwnConnections(t *testing.T) {
	for _, protocol := range []string{"tcp", "ws", "kcp"} {
		t.Run(protocol, func(t *testing.T) {
			port := availablePort(t, protocol == "kcp")
			conf := ServerConf{Address: "127.0.0.1", Port: port}
			r := testServerManager(t, func(app *AppConf) { app.ServerTCP, app.ServerWS, app.ServerKCP = conf, conf, conf })
			server := r.GetServerTCP()
			switch protocol {
			case "ws":
				server = r.GetServerWS()
			case "kcp":
				server = r.GetServerKCP()
			}
			opened := make(chan IConnection, 2)
			r.ConnManager().SetConnOpened(func(conn IConnection) { opened <- conn })

			// A connection on the same manager and server object belongs to a different admission.
			local, peer := net.Pipe()
			defer peer.Close()
			if !r.ConnManager().TryAdd(newConnectionTCP(server, local)) {
				t.Fatal("unrelated connection rejected")
			}
			unrelated := await(t, opened)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- server.(ManagedServer).Serve(ctx) }()
			address := net.JoinHostPort(conf.Address, strconv.Itoa(port))
			client := retry(t, func() (net.Conn, error) {
				switch protocol {
				case "tcp":
					return net.DialTimeout("tcp", address, time.Second)
				case "kcp":
					conn, err := kcp.Dial(address)
					if err != nil {
						return nil, err
					}
					// A KCP listener accepts a session when its first datagram arrives.
					if _, err := conn.Write(r.config.DataPack.Pack(&Message{Id: 1})); err != nil {
						conn.Close()
						return nil, err
					}
					return conn, nil
				}
				dialer := websocket.Dialer{HandshakeTimeout: time.Second}
				ws, response, err := dialer.DialContext(ctx, "ws://"+address, nil)
				if response != nil {
					response.Body.Close()
				}
				if err != nil {
					return nil, err
				}
				return ws.NetConn(), nil
			})
			defer client.Close()
			own := await(t, opened)
			closing, release := make(chan struct{}), make(chan struct{})
			releaseHook := sync.OnceFunc(func() { close(release) })
			defer releaseHook()
			r.ConnManager().SetConnClosed(func(conn IConnection) {
				if conn == own {
					close(closing)
					<-release
				}
			})
			cancel()
			select {
			case <-closing:
			case err := <-result:
				t.Fatalf("Serve returned before its connection closed: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("Serve did not close its connection")
			}
			select {
			case err := <-result:
				t.Fatalf("Serve returned while the close hook was running: %v", err)
			case <-time.After(10 * time.Millisecond):
			}
			releaseHook()
			if err := await(t, result); err != nil {
				t.Fatal(err)
			}
			if _, ok := r.ConnManager().Get(own.GetConnId()); ok {
				t.Fatal("Serve returned with its connection still registered")
			}
			if conn, ok := r.ConnManager().Get(unrelated.GetConnId()); !ok || conn.IsClose() {
				t.Fatal("Serve stopped an unrelated connection")
			}
			if protocol == "kcp" {
				return // UDP sessions have no peer EOF.
			}
			if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("peer did not observe closure: %v", err)
			}
		})
	}
}
