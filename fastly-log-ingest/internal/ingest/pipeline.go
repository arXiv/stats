package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"golang.org/x/time/rate"
)

// ErrShutdownTimeout means some messages were not acked in time. Pub/Sub redelivers them.
var ErrShutdownTimeout = errors.New("shutdown took too long")

// Pipeline receives messages, converts them, and writes them to Cloud Logging in batches. A
// message is acked only after its entry has been written.
//
//	Receive -> handle (one goroutine per message) -> batchItems -> writers
//	              ^------------- result for each message --------------'
type Pipeline struct {
	Stats Stats

	config     Config
	subscriber *pubsub.Subscriber
	api        LogAPI
	converter  Converter
	items      chan item
	skips      rate.Sometimes // limits the warnings about skipped messages
}

// New sets the subscriber's receive settings from config.
func New(config Config, subscriber *pubsub.Subscriber, api LogAPI) *Pipeline {
	subscriber.ReceiveSettings.MaxOutstandingMessages = config.MaxOutstandingMessages
	subscriber.ReceiveSettings.MaxOutstandingBytes = config.MaxOutstandingBytes
	// Extend each lease a little at a time, so the messages of a VM that dies are redelivered
	// within seconds. 10 seconds is the shortest allowed.
	subscriber.ReceiveSettings.MaxDurationPerAckExtension = 10 * time.Second
	// ReceiveSettings.ShutdownOptions stays unset on purpose. With a timeout set, Receive can
	// return before the last acks are sent (pubsub v2.10.0). Run has its own time limit.

	return &Pipeline{
		config:     config,
		subscriber: subscriber,
		api:        api,
		converter:  Converter{ProjectID: config.ProjectID, MaxValueChars: config.MaxValueChars},
		items:      make(chan item, config.BatchMaxEntries),
		skips:      rate.Sometimes{Interval: time.Second},
	}
}

// Run works until ctx is done or the subscription fails. It then finishes the messages it already
// has, for at most the shutdown timeout. Run can be called once.
func (p *Pipeline) Run(ctx context.Context) error {
	reportCtx, stopReport := context.WithCancel(context.Background())
	var reporting sync.WaitGroup
	reporting.Go(func() { p.Stats.report(reportCtx, p.config.ReportPeriod, int64(p.config.MaxOutstandingMessages)) })
	defer reporting.Wait()
	defer stopReport()

	draining, startDraining := context.WithCancel(ctx)
	defer startDraining()
	writeCtx, abandonWrites := context.WithCancel(context.Background())
	defer abandonWrites()

	batches := make(chan []item)
	go batchItems(p.config, draining.Done(), p.items, batches)
	w := &writer{
		api:        p.api,
		logName:    fmt.Sprintf("projects/%s/logs/%s", p.config.ProjectID, p.config.LogID),
		timeout:    p.config.WriteTimeout,
		retryLimit: p.config.WriteRetryLimit,
		stats:      &p.Stats,
		draining:   draining.Done(),
		rejections: rate.Sometimes{Interval: time.Second},
	}
	for range p.config.Writers {
		go func() {
			for batch := range batches {
				w.write(writeCtx, batch)
			}
		}()
	}

	received := make(chan error, 1)
	go func() {
		// Receive reports a failed subscription only after every callback has returned, and those
		// may be waiting on writes that are being retried. The callbacks' context is canceled as
		// soon as it fails.
		var watch sync.Once
		received <- p.subscriber.Receive(ctx, func(callbackCtx context.Context, m *pubsub.Message) {
			watch.Do(func() { context.AfterFunc(callbackCtx, startDraining) })
			p.handle(m)
		})
	}()

	select {
	case err := <-received:
		close(p.items)
		return err
	case <-draining.Done():
	}

	if ctx.Err() == nil {
		slog.Error("The subscription failed")
	}
	slog.Info("Shutting down", "outstanding", p.Stats.Outstanding.Load())
	start := time.Now()
	// Abandon writes that hang a little before the limit, to leave time for sending the acks and
	// nacks of the rest.
	defer time.AfterFunc(p.config.ShutdownTimeout*3/4, abandonWrites).Stop()
	select {
	case err := <-received: // every callback has returned and every ack is sent
		close(p.items)
		slog.Info("Shutdown finished", "seconds", time.Since(start).Seconds())
		return err
	case <-time.After(p.config.ShutdownTimeout):
		return fmt.Errorf("%w: %d messages not acked", ErrShutdownTimeout, p.Stats.Outstanding.Load())
	}
}

// handle returns when the message's entry has been written, because the Pub/Sub client requires
// the ack inside the callback. It must always ack or nack: the client keeps extending the lease
// of a message that gets neither.
func (p *Pipeline) handle(m *pubsub.Message) {
	p.Stats.Received.Add(1)
	p.Stats.Outstanding.Add(1)
	defer p.Stats.Outstanding.Add(-1)

	entry, err := p.converter.Convert(m.Data)
	if err != nil {
		p.Stats.Skipped.Add(1)
		p.skips.Do(func() { slog.Warn("Skipping a message", "error", err, "message_id", m.ID) })
		m.Ack()
		return
	}
	if p.config.DropShield && isShield(entry) {
		p.Stats.Filtered.Add(1)
		m.Ack()
		return
	}

	// In query results, Cloud Logging hides entries with the same insert ID and timestamp. That
	// covers a message that is delivered twice.
	entry.InsertId = m.ID
	it := item{entry: entry, size: sizeOf(entry), done: make(chan bool, 1)}
	p.items <- it
	if <-it.done {
		m.Ack()
	} else {
		m.Nack()
	}
}
