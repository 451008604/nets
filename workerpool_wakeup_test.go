package nets

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type cancelOnWorkerRetry struct {
	context.Context
	cancel context.CancelFunc
	armed  <-chan struct{}
	chosen *atomic.Bool
}

func (c cancelOnWorkerRetry) Err() error {
	// 两个提交者都开始等待后，最先收到通知的提交者取消自己的任务。
	select {
	case <-c.armed:
		if c.chosen.CompareAndSwap(false, true) {
			c.cancel()
		}
	default:
	}
	return c.Context.Err()
}

func TestWorkerPoolWakesAnotherSubmitterAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := NewWorkerPool(1, 1)
		defer pool.Stop()
		firstStarted := make(chan struct{})
		firstGate, secondGate := make(chan struct{}), make(chan struct{})
		releaseFirst := sync.OnceFunc(func() { close(firstGate) })
		releaseSecond := sync.OnceFunc(func() { close(secondGate) })
		defer releaseFirst()
		defer releaseSecond()
		if err := pool.Submit(func() {
			close(firstStarted)
			<-firstGate
		}); err != nil {
			t.Fatal(err)
		}
		<-firstStarted
		if err := pool.Submit(func() { <-secondGate }); err != nil {
			t.Fatal(err)
		}

		type submission struct {
			id  int
			err error
		}
		armed := make(chan struct{})
		results := make(chan submission, 2)
		ran := make(chan int, 2)
		var chosen atomic.Bool
		for id := range 2 {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				waiting := cancelOnWorkerRetry{Context: ctx, cancel: cancel, armed: armed, chosen: &chosen}
				err := pool.SubmitCtx(waiting, func() { ran <- id })
				results <- submission{id: id, err: err}
			}()
		}
		synctest.Wait()
		if len(results) != 0 {
			t.Fatal("submission returned before the queue gained space")
		}
		close(armed)
		releaseFirst()
		synctest.Wait()

		if len(results) != 2 {
			t.Fatalf("%d of 2 submissions returned with %d queued tasks", len(results), pool.Pending())
		}
		canceled, accepted := <-results, <-results
		if canceled.err == nil {
			canceled, accepted = accepted, canceled
		}
		if !errors.Is(canceled.err, context.Canceled) || accepted.err != nil {
			t.Fatalf("submissions returned %v and %v, want one cancellation and one success", canceled.err, accepted.err)
		}

		releaseSecond()
		synctest.Wait()
		if len(ran) != 1 {
			t.Fatalf("%d submitted tasks ran, want 1", len(ran))
		}
		if id := <-ran; id != accepted.id {
			t.Fatalf("task %d ran, want accepted task %d", id, accepted.id)
		}
	})
}

func TestStoppedWorkerPoolRejectsSubmission(t *testing.T) {
	pool := newStoppedWorkerPool(2, 3)
	task := func() { t.Error("stopped pool ran a task") }
	if err := pool.Submit(task); !errors.Is(err, ErrPoolClosed) {
		t.Errorf("Submit returned %v, want ErrPoolClosed", err)
	}
	if err := pool.SubmitWithWorker(task, -1); !errors.Is(err, ErrPoolClosed) {
		t.Errorf("SubmitWithWorker returned %v, want ErrPoolClosed", err)
	}
	if pool.TrySubmit(task) || pool.TrySubmitWithWorker(task, -1) {
		t.Error("stopped pool accepted a nonblocking submission")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := pool.SubmitCtx(ctx, task); !errors.Is(err, context.Canceled) {
		t.Errorf("SubmitCtx returned %v, want context cancellation", err)
	}
	if err := pool.SubmitWithWorkerCtx(ctx, nil, -1); !errors.Is(err, ErrInvalidTask) {
		t.Errorf("SubmitWithWorkerCtx with nil task returned %v, want ErrInvalidTask", err)
	}

	pool.Stop()
	pool.Stop()
	want := WorkerPoolStats{Capacity: 2, TotalSubmitted: 3}
	if got := pool.Stats(); got != want {
		t.Errorf("stopped pool stats = %+v, want %+v", got, want)
	}
}
