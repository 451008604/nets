package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHTTPClientReadExitsAfterWriteFailure(t *testing.T) {
	failure := errors.New("injected HTTP failure")
	for _, stage := range []string{"post", "response-body"} {
		t.Run(stage, func(t *testing.T) {
			client := NewHTTPClient("http://example.test/")
			client.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				if stage == "post" {
					return nil, failure
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(failure))}, nil
			})
			started := make(chan struct{})
			exited := make(chan error, 1)
			go func() {
				close(started)
				_, err := client.Read(make([]byte, 16))
				exited <- err
			}()
			<-started
			if err := client.Write(1, []byte("hello")); !errors.Is(err, failure) {
				t.Fatalf("Write = %v, want injected failure", err)
			}
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-exited:
				if !errors.Is(err, net.ErrClosed) {
					t.Fatalf("Read = %v, want closed client", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Read still blocked after Write failed and Close returned")
			}
		})
	}
}

func TestHTTPClientResponseHandoff(t *testing.T) {
	for _, action := range []string{"read", "close"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := NewHTTPClient("http://example.test/")
				defer client.Close()
				client.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("reply"))}, nil
				})
				result := make(chan error, 1)
				go func() { result <- client.Write(1, nil) }()
				synctest.Wait()
				if action == "close" {
					client.Close()
					if err := <-result; !errors.Is(err, net.ErrClosed) {
						t.Fatalf("Write = %v, want closed client", err)
					}
					return
				}
				buf := make([]byte, 16)
				n, err := client.Read(buf)
				if err != nil || string(buf[:n]) != "reply" {
					t.Fatalf("Read = %q, %v", buf[:n], err)
				}
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestHTTPSAndWSSUseIndependentTLSNegotiation(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/ws" {
			w.Write([]byte("ok"))
			return
		}
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		kind, data, err := conn.ReadMessage()
		if err == nil {
			conn.WriteMessage(kind, data)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	original := clientTLSConfig
	clientTLSConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer func() { clientTLSConfig = original }()

	// net/http configures ALPN when its first request starts. A later WebSocket
	// client must still negotiate HTTP/1.1 using the same trust settings.
	https := NewHTTPClient(server.URL)
	defer https.Close()
	response, err := https.client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.ProtoMajor != 2 {
		t.Fatal("HTTP/2 setup was not exercised")
	}
	wss, err := NewWSClient("wss" + server.URL[len("https"):] + "/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer wss.Close()
	wss.conn.SetReadDeadline(time.Now().Add(time.Second))
	if state := wss.conn.UnderlyingConn().(*tls.Conn).ConnectionState(); len(state.VerifiedChains) == 0 || (state.NegotiatedProtocol != "" && state.NegotiatedProtocol != "http/1.1") {
		t.Fatalf("unexpected WSS TLS negotiation: %+v", state)
	}
	if err := wss.Write(1001, []byte("echo")); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 128)
	n, err := wss.Read(buffer)
	if err != nil {
		t.Fatal(err)
	}
	message := unpack(buffer[:n])
	if message == nil || message.Id != 1001 || string(message.Data) != "echo" {
		t.Fatal("WSS echo did not survive mixed TLS negotiation")
	}
}
