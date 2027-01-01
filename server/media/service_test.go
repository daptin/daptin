package media

import (
	"context"
	"testing"
	"time"
)

func TestDrainWaitsForMediaDeliveryCleanup(t *testing.T) {
	lifetime, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	s := &Service{lifetime: lifetime, shutdown: shutdown}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	waiting, stop := context.WithCancel(ctx)
	defer stop()
	done, err := s.beginProcess(stop)
	if err != nil {
		t.Fatal(err)
	}
	drained := make(chan error, 1)
	go func() { drained <- s.Drain(ctx) }()
	<-waiting.Done()
	if ctx.Err() != nil {
		t.Fatal("drain did not cancel the pending delivery")
	}
	if _, err := s.beginProcess(stop); err == nil {
		t.Fatal("accepted delivery after quiesce")
	}
	select {
	case <-drained:
		t.Fatal("drained before lock cleanup")
	default:
	}
	done()
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
}
