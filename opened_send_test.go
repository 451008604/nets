package nets

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestOpenedHookSendsPastQueueCapacity(t *testing.T) {
	m := testServerManager(t, func(conf *AppConf) { conf.MaxMsgChanLen = 1 })
	server, peer := net.Pipe()
	defer peer.Close()
	c := newConnectionTCP(m.GetServerTCP(), server).(*connectionTCP)
	t.Cleanup(c.Close)

	const count = 3
	msg := wrapperspb.String("opened")
	var want []byte
	for i := range count {
		frame, err := c.pack(int32(i+1), msg)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, frame...)
	}
	opened := make(chan error, 1)
	finishOpening := make(chan struct{})
	received := make(chan struct{}, 1)
	m.messages.SetFilter(func(IConnection, IMessage) bool {
		received <- struct{}{}
		return false
	})
	m.connections.SetConnOpened(func(conn IConnection) {
		for i := range count {
			if err := conn.(ContextSender).SendMsgWithContext(conn.ConnCtx(), int32(i+1), msg); err != nil {
				opened <- err
				return
			}
		}
		opened <- nil
		select {
		case <-finishOpening:
		case <-conn.ConnCtx().Done():
		}
	})

	if err := peer.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if !m.connections.TryAdd(c) {
		t.Fatal("connection rejected")
	}
	got := make([]byte, len(want))
	if n, err := io.ReadFull(peer, got); err != nil {
		t.Fatalf("read %d of %d bytes sent by the opened hook: %v", n, len(want), err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("received frames %x, want %x", got, want)
	}
	if err := await(t, opened); err != nil {
		t.Fatalf("opened hook could not enqueue all messages: %v", err)
	}

	// net.Pipe completes a write only when the other end reads it.
	request := m.config.DataPack.Pack(&Message{Id: 4})
	if err := peer.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := peer.Write(request); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("write while the opened hook was running: wrote %d bytes, error %v", n, err)
	}
	close(finishOpening)
	if err := peer.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write(request); err != nil {
		t.Fatal(err)
	}
	await(t, received)
}
