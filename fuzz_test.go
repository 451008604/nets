package nets

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// fuzzMaxPackSize is small so the fuzzer reaches the size limit quickly.
const fuzzMaxPackSize = 256

func fuzzFrame(id uint16, payload []byte) []byte {
	frame := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint16(frame[0:2], id)
	binary.LittleEndian.PutUint16(frame[2:4], uint16(len(payload)))
	copy(frame[4:], payload)
	return frame
}

// FuzzDataPackUnPack feeds arbitrary bytes to the frame decoder that every
// TCP/KCP/WebSocket packet passes through.
func FuzzDataPackUnPack(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1})
	f.Add(fuzzFrame(1001, []byte("hello")))
	f.Add(fuzzFrame(0, nil))
	f.Add([]byte{1, 0, 0xff, 0xff})
	f.Add(fuzzFrame(7, bytes.Repeat([]byte{'x'}, fuzzMaxPackSize)))
	f.Add(append(fuzzFrame(1, []byte("a")), fuzzFrame(2, []byte("b"))...))
	pack := &dataPack{maxPackSize: fuzzMaxPackSize}
	f.Fuzz(func(t *testing.T, data []byte) {
		msg, err := pack.UnPackWithError(data)
		if len(data) < 4 {
			if !errors.Is(err, ErrInvalidMessage) || msg != nil {
				t.Fatalf("short input accepted: msg=%v err=%v", msg, err)
			}
			return
		}
		size := int(binary.LittleEndian.Uint16(data[2:4]))
		if size > fuzzMaxPackSize {
			if !errors.Is(err, ErrInvalidMessage) || msg != nil {
				t.Fatalf("oversized frame accepted: size=%d err=%v", size, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("valid header rejected: %v", err)
		}
		defer PutMessage(msg)
		if msg.GetMsgId() != binary.LittleEndian.Uint16(data[0:2]) || int(msg.GetDataLen()) != size {
			t.Fatalf("header decoded wrong: id=%d len=%d", msg.GetMsgId(), msg.GetDataLen())
		}
		if len(data) < 4+size {
			if msg.GetData() != nil {
				t.Fatal("incomplete body must not be attached")
			}
			return
		}
		if !bytes.Equal(msg.GetData(), data[4:4+size]) {
			t.Fatal("body decoded wrong")
		}
		repacked, err := pack.PackWithError(msg)
		if err != nil || !bytes.Equal(repacked, data[:4+size]) {
			t.Fatalf("re-pack mismatch: err=%v", err)
		}
	})
}

// FuzzDataPackRoundTrip checks that every payload within the limit survives
// Pack followed by UnPack, and every payload above it is rejected.
func FuzzDataPackRoundTrip(f *testing.F) {
	f.Add(uint16(0), []byte{})
	f.Add(uint16(1001), []byte("payload"))
	f.Add(uint16(65535), bytes.Repeat([]byte{0xff}, fuzzMaxPackSize+1))
	pack := &dataPack{maxPackSize: fuzzMaxPackSize}
	f.Fuzz(func(t *testing.T, id uint16, payload []byte) {
		packed, err := pack.PackWithError(&Message{Id: id, Data: payload})
		if len(payload) > fuzzMaxPackSize {
			if !errors.Is(err, ErrInvalidMessage) {
				t.Fatalf("oversized payload packed: %v", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		msg, err := pack.UnPackWithError(packed)
		if err != nil {
			t.Fatal(err)
		}
		defer PutMessage(msg)
		if msg.GetMsgId() != id || !bytes.Equal(msg.GetData(), payload) {
			t.Fatalf("round trip changed message: id=%d", msg.GetMsgId())
		}
	})
}

// FuzzMessageDecode feeds arbitrary bytes to the HTTP envelope decoder in both
// codecs. Decoded envelopes must keep a uint16 ID and re-encode stably.
func FuzzMessageDecode(f *testing.F) {
	wire, _ := proto.Marshal(&Message{Id: 1001, Data: []byte("payload")})
	f.Add(false, wire)
	f.Add(false, []byte{0x08, 0x80, 0x80, 0x04}) // msg_id = 65536
	f.Add(false, []byte{0x12, 0xff})             // truncated bytes field
	f.Add(true, []byte(`{"msg_id":1001,"data":"cGF5bG9hZA=="}`))
	f.Add(true, []byte(`{"msg_id":70000}`))
	f.Add(true, []byte(`{"data":"!!"}`))
	codecs := map[bool]*ConnectionBase{}
	for _, useJSON := range []bool{false, true} {
		codecs[useJSON] = &ConnectionBase{manager: testServerManager(f, func(app *AppConf) { app.ProtocolIsJson = useJSON })}
	}
	f.Fuzz(func(t *testing.T, useJSON bool, data []byte) {
		codec := codecs[useJSON]
		decoded := &Message{}
		if err := codec.ByteToProtocol(data, decoded); err != nil {
			return
		}
		if !useJSON && decoded.wireID > 65535 {
			t.Fatalf("protobuf accepted msg_id %d", decoded.wireID)
		}
		encoded, err := codec.marshal(decoded)
		if err != nil {
			t.Fatalf("decoded envelope cannot be re-encoded: %v", err)
		}
		again := &Message{}
		if err := codec.ByteToProtocol(encoded, again); err != nil {
			t.Fatalf("re-encoded envelope rejected: %v", err)
		}
		if again.Id != decoded.Id || !bytes.Equal(again.Data, decoded.Data) {
			t.Fatalf("envelope unstable: %+v != %+v", again, decoded)
		}
	})
}

// countCompleteFrames is the reference parser for FuzzStreamReader.
func countCompleteFrames(data []byte, maxPackSize int) int {
	count := 0
	for len(data) >= 4 {
		size := int(binary.LittleEndian.Uint16(data[2:4]))
		if size > maxPackSize || len(data) < 4+size {
			break
		}
		count++
		data = data[4+size:]
	}
	return count
}

// FuzzStreamReader drives the real stream reader with an arbitrary byte stream.
// It must never panic or hang, and must dispatch exactly the complete frames
// that precede the first malformed or truncated one.
func FuzzStreamReader(f *testing.F) {
	valid := func(useJSON bool) []byte {
		codec := &ConnectionBase{manager: testServerManager(f, func(app *AppConf) { app.ProtocolIsJson = useJSON })}
		frame, err := codec.pack(1, wrapperspb.String("echo"))
		if err != nil {
			f.Fatal(err)
		}
		return frame
	}
	f.Add(false, append(valid(false), valid(false)...))
	f.Add(true, valid(true))
	f.Add(true, fuzzFrame(1, []byte("not json")))
	f.Add(false, append(fuzzFrame(0, []byte{1, 2}), 0xff))
	f.Add(false, []byte{1, 0, 0xff, 0xff})

	var dispatched atomic.Int32
	managers := map[bool]*ServerManager{}
	for _, useJSON := range []bool{false, true} {
		r := testServerManager(f, func(app *AppConf) {
			app.ProtocolIsJson = useJSON
			app.MaxPackSize = fuzzMaxPackSize
		})
		r.MsgHandler().SetFilter(func(IConnection, IMessage) bool { dispatched.Add(1); return true })
		r.MsgHandler().AddRouter(1, func() proto.Message { return &wrapperspb.StringValue{} }, func(IConnection, proto.Message) {})
		managers[useJSON] = r
	}
	f.Fuzz(func(t *testing.T, useJSON bool, data []byte) {
		r := managers[useJSON]
		dispatched.Store(0)
		server, client := net.Pipe()
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			_, _ = client.Write(data)
			_ = client.Close()
		}()
		conn := newConnectionTCP(r.GetServerTCP(), server).(*connectionTCP)
		for conn.StartReader() {
		}
		_ = server.Close() // Unblocks the writer when the reader stopped early.
		<-writerDone
		conn.tasks.Wait()
		conn.Close()
		if got, want := int(dispatched.Load()), countCompleteFrames(data, fuzzMaxPackSize); got != want {
			t.Fatalf("dispatched %d frames, want %d", got, want)
		}
	})
}
