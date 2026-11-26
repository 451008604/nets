package nets

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Run with: go test -run '^$' -bench . -benchmem

const benchEchoID = 1001

var benchSizes = []int{64, 1024, 4096}

func BenchmarkDataPack(b *testing.B) {
	pack := &dataPack{maxPackSize: 4096}
	for _, size := range benchSizes {
		msg := &Message{Id: benchEchoID, Data: bytes.Repeat([]byte{'x'}, size)}
		frame, err := pack.PackWithError(msg)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("Pack/size=%d", size), func(b *testing.B) {
			b.SetBytes(int64(len(frame)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := pack.PackWithError(msg); err != nil {
					b.Fatal(err)
				}
			}
		})
		// UnPack only decodes the header and aliases the body, so it reports no throughput.
		b.Run(fmt.Sprintf("UnPack/size=%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				decoded, err := pack.UnPackWithError(frame)
				if err != nil {
					b.Fatal(err)
				}
				PutMessage(decoded)
			}
		})
	}
}

func benchCodecs(b *testing.B) map[string]*ConnectionBase {
	codecs := map[string]*ConnectionBase{}
	for name, useJSON := range map[string]bool{"json": true, "protobuf": false} {
		codecs[name] = &ConnectionBase{manager: testServerManager(b, func(app *AppConf) { app.ProtocolIsJson = useJSON })}
	}
	return codecs
}

// BenchmarkCodec measures business-message encoding plus framing, the work done per SendMsg.
func BenchmarkCodec(b *testing.B) {
	payload := wrapperspb.String(string(bytes.Repeat([]byte{'x'}, 256)))
	codecs := benchCodecs(b)
	for _, name := range []string{"json", "protobuf"} {
		codec := codecs[name]
		frame, err := codec.pack(benchEchoID, payload)
		if err != nil {
			b.Fatal(err)
		}
		body := frame[4:]
		b.Run("Encode/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := codec.pack(benchEchoID, payload); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("Decode/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := codec.ByteToProtocol(body, &wrapperspb.StringValue{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkWorkerPoolSubmit(b *testing.B) {
	pool := NewWorkerPool(0, 1024)
	b.Cleanup(pool.Stop)
	var done sync.WaitGroup
	task := func() { done.Done() }
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			done.Add(1)
			if err := pool.Submit(task); err != nil {
				b.Error(err)
				done.Done()
			}
		}
	})
	done.Wait()
}

// startEchoServer starts a TCP server whose route 1001 echoes the request.
func startEchoServer(b *testing.B, useJSON bool) (string, *ConnectionBase) {
	port := availablePort(b, false)
	r := testServerManager(b, func(app *AppConf) {
		app.ProtocolIsJson = useJSON
		app.WorkerPoolSize, app.WorkerTaskMaxLen, app.MaxMsgChanLen = 0, 1024, 1024
		app.ServerTCP = ServerConf{Address: "127.0.0.1", Port: port}
	})
	r.MsgHandler().AddRouter(benchEchoID, func() proto.Message { return &wrapperspb.StringValue{} }, func(conn IConnection, msg proto.Message) { conn.SendMsg(benchEchoID, msg) })
	startTestServer(b, r, r.GetServerTCP())
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn := retry(b, func() (net.Conn, error) { return net.DialTimeout("tcp", address, 100*time.Millisecond) })
	conn.Close()
	return address, &ConnectionBase{manager: r}
}

// echoOnce writes one frame and reads one framed response.
func echoOnce(conn net.Conn, frame, head, body []byte) error {
	if _, err := conn.Write(frame); err != nil {
		return err
	}
	if _, err := io.ReadFull(conn, head); err != nil {
		return err
	}
	size := int(binary.LittleEndian.Uint16(head[2:4]))
	if size > len(body) {
		return fmt.Errorf("response too large: %d", size)
	}
	_, err := io.ReadFull(conn, body[:size])
	return err
}

// BenchmarkTCPEcho measures request/response round trips on one persistent connection.
func BenchmarkTCPEcho(b *testing.B) {
	for name, useJSON := range map[string]bool{"json": true, "protobuf": false} {
		b.Run(name, func(b *testing.B) {
			address, codec := startEchoServer(b, useJSON)
			frame, err := codec.pack(benchEchoID, wrapperspb.String("echo"))
			if err != nil {
				b.Fatal(err)
			}
			conn, err := net.Dial("tcp", address)
			if err != nil {
				b.Fatal(err)
			}
			defer conn.Close()
			head, body := make([]byte, 4), make([]byte, 4096)
			b.ReportAllocs()
			for b.Loop() {
				if err := echoOnce(conn, frame, head, body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkTCPConnect measures new connections per second: each operation dials,
// completes one echo and closes, with GOMAXPROCS concurrent clients.
func BenchmarkTCPConnect(b *testing.B) {
	address, codec := startEchoServer(b, false)
	frame, err := codec.pack(benchEchoID, wrapperspb.String("echo"))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		head, body := make([]byte, 4), make([]byte, 4096)
		for pb.Next() {
			conn, err := net.Dial("tcp", address)
			if err != nil {
				b.Error(err)
				return
			}
			err = echoOnce(conn, frame, head, body)
			conn.Close()
			if err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "conns/s")
}
