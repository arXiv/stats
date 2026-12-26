package ingest

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/googleapis/gax-go/v2"
	"golang.org/x/time/rate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	firstBackoff = 250 * time.Millisecond
	maxBackoff   = 30 * time.Second
)

// LogAPI is the part of the Cloud Logging client that is used.
type LogAPI interface {
	WriteLogEntries(context.Context, *loggingpb.WriteLogEntriesRequest, ...gax.CallOption) (*loggingpb.WriteLogEntriesResponse, error)
}

type writer struct {
	api        LogAPI
	logName    string
	timeout    time.Duration
	retryLimit time.Duration
	stats      *Stats
	draining   <-chan struct{} // closed at shutdown: stop retrying

	rejections rate.Sometimes // limits the warnings about rejected entries
}

// write sends a batch and reports a result to every item in it. Canceling ctx abandons the write.
func (w *writer) write(ctx context.Context, batch []item) {
	w.writeUntil(ctx, batch, time.Now().Add(w.retryLimit))
}

func (w *writer) writeUntil(ctx context.Context, batch []item, giveUp time.Time) {
	backoff := firstBackoff
	for {
		err := w.call(ctx, batch)
		if err == nil {
			w.stats.Written.Add(int64(len(batch)))
			finish(batch, true)
			return
		}

		if failed := entryErrors(err); failed != nil {
			// Every entry that is not listed was written.
			if batch = w.settle(batch, failed); len(batch) == 0 {
				return
			}
		} else if status.Code(err) == codes.InvalidArgument {
			// Nothing was written, and the API did not say which entry is bad.
			if len(batch) == 1 {
				w.reject(batch[0], err)
				return
			}
			half := len(batch) / 2
			w.writeUntil(ctx, batch[:half], giveUp)
			w.writeUntil(ctx, batch[half:], giveUp)
			return
		}
		// Anything else is retried and never dropped. That includes errors such as
		// PERMISSION_DENIED: someone has to fix those, and the messages must survive until then.

		wait := backoff/2 + rand.N(backoff/2)
		if time.Now().Add(wait).After(giveUp) || !w.sleep(ctx, wait) {
			slog.Error("Giving a batch back to Pub/Sub", "entries", len(batch), "error", err)
			w.stats.Nacked.Add(int64(len(batch)))
			finish(batch, false)
			return
		}
		slog.Warn("Retrying a write", "entries", len(batch), "error", err)
		w.stats.Retried.Add(int64(len(batch)))
		backoff = min(backoff*2, maxBackoff)
	}
}

func (w *writer) call(ctx context.Context, batch []item) error {
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	entries := make([]*loggingpb.LogEntry, len(batch))
	for i, it := range batch {
		entries[i] = it.entry
	}
	_, err := w.api.WriteLogEntries(ctx, &loggingpb.WriteLogEntriesRequest{
		LogName:        w.logName,
		Entries:        entries,
		PartialSuccess: true,
	})
	return err
}

// entryErrors returns the errors for single entries, by index, or nil if there are none.
func entryErrors(err error) map[int32]codes.Code {
	s, _ := status.FromError(err)
	for _, detail := range s.Details() {
		if partial, ok := detail.(*loggingpb.WriteLogEntriesPartialErrors); ok && len(partial.LogEntryErrors) > 0 {
			failed := make(map[int32]codes.Code, len(partial.LogEntryErrors))
			for i, entryStatus := range partial.LogEntryErrors {
				failed[i] = codes.Code(entryStatus.Code)
			}
			return failed
		}
	}
	return nil
}

// settle finishes the entries that were written or can never be, and returns those to try again.
func (w *writer) settle(batch []item, failed map[int32]codes.Code) []item {
	var again []item
	for i, it := range batch {
		code, bad := failed[int32(i)]
		switch {
		case !bad:
			w.stats.Written.Add(1)
			it.done <- true
		case code == codes.InvalidArgument:
			w.reject(it, status.Error(code, "entry rejected"))
		default:
			again = append(again, it)
		}
	}
	return again
}

// reject drops an entry that the API will never accept.
func (w *writer) reject(it item, err error) {
	w.stats.Rejected.Add(1)
	w.rejections.Do(func() {
		slog.Error("Cloud Logging rejected an entry", "error", err, "insert_id", it.entry.InsertId, "timestamp", it.entry.Timestamp.AsTime())
	})
	it.done <- true
}

// sleep returns false if shutdown starts first.
func (w *writer) sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-w.draining:
		return false
	case <-ctx.Done():
		return false
	}
}

func finish(batch []item, ok bool) {
	for _, it := range batch {
		it.done <- ok
	}
}
