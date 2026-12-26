package ingest

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Stats counts messages since the start.
type Stats struct {
	Received atomic.Int64
	Written  atomic.Int64
	Skipped  atomic.Int64 // could not be converted to a log entry; acked
	Filtered atomic.Int64 // dropped by the shield filter; acked
	Rejected atomic.Int64 // refused by Cloud Logging; acked
	Retried  atomic.Int64 // entries in write calls that were tried again
	Nacked   atomic.Int64 // given back to Pub/Sub

	Outstanding atomic.Int64 // received and not yet acked or nacked
}

// report logs the counts for each period until ctx is done, and the totals at the end.
func (s *Stats) report(ctx context.Context, period time.Duration, limit int64) {
	counters := []struct {
		name  string
		value *atomic.Int64
	}{
		{"received", &s.Received}, {"written", &s.Written}, {"skipped", &s.Skipped}, {"filtered", &s.Filtered},
		{"rejected", &s.Rejected}, {"retried", &s.Retried}, {"nacked", &s.Nacked},
	}
	previous := make([]int64, len(counters))
	last := time.Now()
	wasFull := false

	log := func(message string, since []int64) {
		attrs := []any{"outstanding", s.Outstanding.Load()}
		for i, c := range counters {
			now := c.value.Load()
			attrs = append(attrs, c.name, now-since[i])
			previous[i] = now
		}
		slog.Info(message, attrs...)
	}

	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log("Totals", make([]int64, len(counters)))
			return
		case now := <-ticker.C:
			written := s.Written.Load() - previous[1]
			log("Counts for the period", previous)
			slog.Info("Rate", "written_per_sec", int(float64(written)/now.Sub(last).Seconds()))
			last = now

			full := s.Outstanding.Load() >= limit*95/100
			if full && wasFull {
				slog.Warn("Outstanding messages stay at the limit: writing is slower than receiving", "limit", limit)
			}
			wasFull = full
		}
	}
}
