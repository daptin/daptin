package rtc

import (
	"context"
	"testing"
	"time"

	"github.com/daptin/daptin/server/resource"
)

func TestDataEnvelopeRejectsIdentityAndRoutingOverrides(t *testing.T) {
	for _, frame := range []string{`{"id":"1","type":"action","user":"admin"}`, `{"id":"1","type":"action","action":"shell"}`, `{"id":"1","type":"file.start","path":"/tmp/file"}`, `{"type":"message","data":true}`, `{"id":"1","type":"message"} {}`, `null`} {
		if _, err := decodeDataFrame([]byte(frame)); err == nil {
			t.Errorf("accepted %s", frame)
		}
	}
	frame, err := decodeDataFrame([]byte(`{"id":"observation","type":"action","attributes":{"question":"review"}}`))
	if err != nil || frame.Attributes["question"] != "review" {
		t.Fatalf("valid input: %+v %v", frame, err)
	}
}
func TestDataLossyQueueIsBoundedAndLeaseFailsClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	zero := uint16(0)
	p := &peer{service: &Service{store: resource.NewRTCService(nil, false, 0, 0, 0)}, validUntil: time.Now().Add(time.Second)}
	d := &dataChannel{p: p, ctx: ctx, cancel: cancel, binding: resource.RTCDataBinding{MaxRetransmits: &zero}, validUntil: time.Now().Add(time.Second), out: make(chan dataOutput, 16)}
	for i := 0; i < 16; i++ {
		if err := d.enqueue(ctx, []byte("sample"), true, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.enqueue(ctx, []byte("overflow"), true, false); err == nil || len(d.out) != 16 || ctx.Err() != nil {
		t.Fatal("lossy overflow was unbounded or closed channel")
	}
	d.validUntil = time.Now().Add(-time.Second)
	if d.allowed() {
		t.Fatal("stale binding was permitted")
	}
	if err := d.enqueue(ctx, []byte("revoked"), true, false); err == nil {
		t.Fatal("expired lease accepted outgoing data")
	}
}
func TestFileChunkRejectsWrongTransferSequenceAndPayload(t *testing.T) {
	d := &dataChannel{file: &fileBuffer{info: resource.RTCFile{Reference: "00000000-0000-0000-0000-000000000001", Size: 12}}}
	for _, data := range [][]byte{nil, make([]byte, 21), make([]byte, 22), make([]byte, 21+fileChunkSize+1)} {
		if err := d.chunk(context.Background(), data); err == nil {
			t.Fatal("invalid chunk accepted")
		}
	}
	valid := make([]byte, 22)
	valid[0] = 1
	valid[16] = 1
	valid[20] = 1
	if err := d.chunk(context.Background(), valid); err == nil {
		t.Fatal("out of order chunk accepted")
	}
	valid[20] = 0
	if err := d.chunk(context.Background(), valid); err == nil {
		t.Fatal("short non-final chunk accepted")
	}
	if d.file.data.Len() != 0 || d.file.next != 0 {
		t.Fatal("invalid chunk changed staging")
	}
}
