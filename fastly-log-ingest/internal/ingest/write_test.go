package ingest

import (
	"context"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/googleapis/gax-go/v2"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// apiFunc is a LogAPI that gets the insert IDs of each call.
type apiFunc func(ctx context.Context, ids []string) error

func (f apiFunc) WriteLogEntries(ctx context.Context, r *loggingpb.WriteLogEntriesRequest, _ ...gax.CallOption) (*loggingpb.WriteLogEntriesResponse, error) {
	return &loggingpb.WriteLogEntriesResponse{}, f(ctx, insertIDs(r))
}

func insertIDs(r *loggingpb.WriteLogEntriesRequest) []string {
	ids := make([]string, len(r.Entries))
	for i, entry := range r.Entries {
		ids[i] = entry.InsertId
	}
	return ids
}

// partialError is the error for a batch in which only the entries in failed were not written.
func partialError(failed map[int32]codes.Code) error {
	details := &loggingpb.WriteLogEntriesPartialErrors{LogEntryErrors: map[int32]*statuspb.Status{}}
	var last codes.Code
	for i, code := range failed {
		details.LogEntryErrors[i] = &statuspb.Status{Code: int32(code)}
		last = code
	}
	s, err := status.New(last, "some entries failed").WithDetails(details)
	if err != nil {
		panic(err)
	}
	return s.Err()
}

// writeTest writes a batch of n entries, with IDs "0", "1" and so on, and returns whether each one
// was acked.
func writeTest(ctx context.Context, n int, draining chan struct{}, api apiFunc) ([]bool, *Stats) {
	stats := &Stats{}
	w := &writer{api: api, timeout: 30 * time.Second, retryLimit: time.Minute, stats: stats, draining: draining}
	batch := make([]item, n)
	for i := range batch {
		batch[i] = item{entry: &loggingpb.LogEntry{InsertId: strconv.Itoa(i)}, done: make(chan bool, 1)}
	}
	w.write(ctx, batch)
	acked := make([]bool, n)
	for i, it := range batch {
		acked[i] = <-it.done // in synctest, a missing result fails the test as a deadlock
	}
	return acked, stats
}

func count(values []bool, want bool) (n int) {
	for _, value := range values {
		if value == want {
			n++
		}
	}
	return n
}

func TestWriteRetriesTransientErrors(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Internal} {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			acked, stats := writeTest(t.Context(), 3, nil, func(context.Context, []string) error {
				if calls++; calls < 3 {
					return status.Error(code, "try later")
				}
				return nil
			})
			if count(acked, true) != 3 || calls != 3 || stats.Written.Load() != 3 {
				t.Errorf("%v: acked %v after %d calls, %d written", code, acked, calls, stats.Written.Load())
			}
		})
	}
}

// Losing the permission to write must not lose messages.
func TestWriteNacksWhenRetriesRunOut(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.PermissionDenied, codes.Unauthenticated, codes.NotFound} {
		synctest.Test(t, func(t *testing.T) {
			start, calls := time.Now(), 0
			acked, stats := writeTest(t.Context(), 3, nil, func(context.Context, []string) error {
				calls++
				return status.Error(code, "down")
			})
			if count(acked, false) != 3 || stats.Nacked.Load() != 3 || stats.Rejected.Load() != 0 {
				t.Errorf("%v: acked %v, want all nacked", code, acked)
			}
			// The wait before a nack is what stops messages from going round in a tight loop.
			if waited := time.Since(start); waited < 15*time.Second || waited > time.Minute || calls > 20 {
				t.Errorf("%v: gave up after %v and %d calls", code, waited, calls)
			}
		})
	}
}

func TestWritePartialSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls [][]string
		acked, stats := writeTest(t.Context(), 5, nil, func(_ context.Context, ids []string) error {
			calls = append(calls, ids)
			if len(calls) == 1 {
				return partialError(map[int32]codes.Code{1: codes.InvalidArgument, 3: codes.Unavailable})
			}
			return nil
		})
		if count(acked, true) != 5 {
			t.Errorf("acked %v, want all: the rejected entry can never be written", acked)
		}
		if len(calls) != 2 || len(calls[1]) != 1 || calls[1][0] != "3" {
			t.Errorf("calls %v, want only entry 3 to be sent again", calls)
		}
		if stats.Rejected.Load() != 1 || stats.Written.Load() != 4 {
			t.Errorf("%d rejected, %d written; want 1 and 4", stats.Rejected.Load(), stats.Written.Load())
		}
	})
}

func TestWriteFindsBadEntryWithoutDetails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		written, calls := map[string]int{}, 0
		acked, stats := writeTest(t.Context(), 1000, nil, func(_ context.Context, ids []string) error {
			calls++
			for _, id := range ids {
				if id == "617" {
					return status.Error(codes.InvalidArgument, "something is wrong")
				}
			}
			for _, id := range ids {
				written[id]++
			}
			return nil
		})
		if count(acked, true) != 1000 || len(written) != 999 || stats.Rejected.Load() != 1 {
			t.Errorf("%d acked, %d written, %d rejected", count(acked, true), len(written), stats.Rejected.Load())
		}
		if calls > 25 {
			t.Errorf("%d calls to find one bad entry", calls)
		}
	})
}

func TestWriteStopsRetryingAtShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		draining := make(chan struct{})
		time.AfterFunc(5*time.Second, func() { close(draining) })
		start := time.Now()
		acked, _ := writeTest(t.Context(), 2, draining, func(context.Context, []string) error {
			return status.Error(codes.Unavailable, "down")
		})
		if waited := time.Since(start); count(acked, false) != 2 || waited != 5*time.Second {
			t.Errorf("acked %v after %v, want nacks as soon as shutdown starts", acked, waited)
		}
	})
}

func TestWriteTimesOutHungCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		acked, _ := writeTest(t.Context(), 1, nil, func(ctx context.Context, _ []string) error {
			if calls++; calls > 1 {
				return nil
			}
			<-ctx.Done()
			return status.FromContextError(ctx.Err()).Err()
		})
		if !acked[0] || calls != 2 {
			t.Errorf("acked %v after %d calls, want a retry", acked, calls)
		}
	})
}
