package ingest

import (
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
)

// drainDelay replaces BatchMaxDelay during shutdown.
const drainDelay = 50 * time.Millisecond

// An item is one message waiting to be written.
type item struct {
	entry *loggingpb.LogEntry
	size  int
	// done receives true when the message is finished with and false when it must be
	// redelivered. It has room for the one result, so sending never blocks.
	done chan bool
}

// batchItems groups items into batches until items is closed, then closes batches. Once draining
// is closed it stops waiting for batches to fill up.
func batchItems(config Config, draining <-chan struct{}, items <-chan item, batches chan<- []item) {
	defer close(batches)

	delay := config.BatchMaxDelay
	timer := time.NewTimer(delay)
	timer.Stop()

	var batch []item
	size := 0
	flush := func() {
		timer.Stop()
		if len(batch) > 0 {
			batches <- batch // blocks while every writer is busy
		}
		batch, size = nil, 0
	}

	for {
		select {
		case it, ok := <-items:
			if !ok {
				flush()
				return
			}
			if size+it.size > config.BatchMaxBytes {
				flush()
			}
			if len(batch) == 0 {
				batch = make([]item, 0, config.BatchMaxEntries)
				timer.Reset(delay)
			}
			batch = append(batch, it)
			size += it.size
			if len(batch) >= config.BatchMaxEntries {
				flush()
			}
		case <-timer.C:
			flush()
		case <-draining:
			draining = nil
			delay = drainDelay
			if len(batch) > 0 {
				timer.Reset(delay)
			}
		}
	}
}
