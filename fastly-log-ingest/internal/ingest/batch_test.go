package ingest

import (
	"testing"
	"testing/synctest"
	"time"
)

type batcherTest struct {
	items    chan item
	batches  chan []item
	draining chan struct{}
}

func startBatcher(entries, bytes int, delay time.Duration) batcherTest {
	b := batcherTest{make(chan item), make(chan []item, 10), make(chan struct{})}
	go batchItems(Config{BatchMaxEntries: entries, BatchMaxBytes: bytes, BatchMaxDelay: delay}, b.draining, b.items, b.batches)
	return b
}

func (b batcherTest) send(sizes ...int) {
	for _, size := range sizes {
		b.items <- item{size: size}
	}
}

// next returns the size of the next batch and how long it took to arrive.
func (b batcherTest) next() (int, time.Duration) {
	start := time.Now()
	return len(<-b.batches), time.Since(start)
}

func TestBatchClosesOnCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBatcher(3, 1000, time.Hour)
		b.send(1, 1, 1, 1)
		if n, waited := b.next(); n != 3 || waited != 0 {
			t.Errorf("got %d entries after %v, want 3 at once", n, waited)
		}
		close(b.items)
		if n, _ := b.next(); n != 1 {
			t.Errorf("got %d entries at the end, want the 1 left over", n)
		}
		if _, open := <-b.batches; open {
			t.Error("batches should be closed")
		}
	})
}

func TestBatchClosesOnBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBatcher(100, 10, time.Hour)
		b.send(4, 4, 4, 50, 1) // 50 is over the limit alone, and still has to go
		for _, want := range []int{2, 1, 1} {
			if n, waited := b.next(); n != want || waited != 0 {
				t.Errorf("got %d entries after %v, want %d at once", n, waited, want)
			}
		}
		close(b.items)
		b.next()
	})
}

func TestBatchClosesOnTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBatcher(100, 1000, time.Second)
		for range 2 { // the timer has to work for later batches too
			b.send(1)
			time.Sleep(600 * time.Millisecond)
			b.send(1) // must not extend the wait
			if n, waited := b.next(); n != 2 || waited != 400*time.Millisecond {
				t.Errorf("got %d entries after %v more, want 2 after 400ms", n, waited)
			}
		}
		close(b.items)
	})
}

func TestBatchDoesNotWaitDuringShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBatcher(100, 1000, time.Hour)
		b.send(1)
		close(b.draining)
		if _, waited := b.next(); waited > drainDelay {
			t.Errorf("open batch took %v", waited)
		}
		b.send(1)
		if _, waited := b.next(); waited > drainDelay {
			t.Errorf("later batch took %v", waited)
		}
		close(b.items)
	})
}
