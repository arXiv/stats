package ingest

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	logging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/pubsub/v2/pstest"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	testTopic        = "projects/test-project/topics/t"
	testSubscription = "projects/test-project/subscriptions/s"
)

// fakeLogging is a Cloud Logging server. The tests reach it over gRPC with the real client, so
// that error details arrive as they do from the real one.
type fakeLogging struct {
	loggingpb.UnimplementedLoggingServiceV2Server
	onWrite func(ctx context.Context, r *loggingpb.WriteLogEntriesRequest) error // may be nil

	mu      sync.Mutex
	entries map[string]*loggingpb.LogEntry // written, by insert ID
	copies  int
	calls   int
	logName string
}

func (f *fakeLogging) WriteLogEntries(ctx context.Context, r *loggingpb.WriteLogEntriesRequest) (*loggingpb.WriteLogEntriesResponse, error) {
	var err error
	if f.onWrite != nil {
		err = f.onWrite(ctx, r)
	}
	failed := entryErrors(err)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.logName = r.LogName
	for i, entry := range r.Entries {
		if _, bad := failed[int32(i)]; err == nil || (failed != nil && !bad) {
			f.entries[entry.InsertId] = entry
			f.copies++
		}
	}
	return &loggingpb.WriteLogEntriesResponse{}, err
}

func dial(t *testing.T, addr string) option.ClientOption {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return option.WithGRPCConn(conn)
}

type harness struct {
	pubsub   *pstest.Server
	logging  *fakeLogging
	pipeline *Pipeline
}

func newHarness(t *testing.T, change func(*Config), onWrite func(context.Context, *loggingpb.WriteLogEntriesRequest) error) *harness {
	t.Helper()
	config, err := load(map[string]string{
		"PROJECT_ID": "test-project", "SUBSCRIPTION_ID": "s", "LOGGER_NAME": "test_log",
		"BATCH_MAX_ENTRIES": "100", "BATCH_MAX_DELAY": "50ms", "WRITERS": "4", "MAX_OUTSTANDING_MESSAGES": "1000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(&config)
	}

	pubsubServer := pstest.NewServer()
	t.Cleanup(func() { pubsubServer.Close() })
	client, err := pubsub.NewClient(t.Context(), config.ProjectID, dial(t, pubsubServer.Addr))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.TopicAdminClient.CreateTopic(t.Context(), &pubsubpb.Topic{Name: testTopic}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.SubscriptionAdminClient.CreateSubscription(t.Context(), &pubsubpb.Subscription{
		Name: testSubscription, Topic: testTopic, AckDeadlineSeconds: 60,
	}); err != nil {
		t.Fatal(err)
	}

	fake := &fakeLogging{onWrite: onWrite, entries: map[string]*loggingpb.LogEntry{}}
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	loggingpb.RegisterLoggingServiceV2Server(server, fake)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	loggingClient, err := logging.NewClient(t.Context(), dial(t, listener.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	loggingClient.CallOptions.WriteLogEntries = nil

	return &harness{pubsubServer, fake, New(config, client.Subscriber(config.SubscriptionID), loggingClient)}
}

func (h *harness) publish(messages ...[]byte) []string {
	ids := make([]string, len(messages))
	for i, data := range messages {
		ids[i] = h.pubsub.Publish(testTopic, data, nil)
	}
	return ids
}

// run starts the pipeline. The function it returns shuts it down and gives Run's result.
func (h *harness) run() (shutdown func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- h.pipeline.Run(ctx) }()
	return func() error {
		cancel()
		return <-result
	}
}

func (h *harness) acked() map[string]bool {
	acked := map[string]bool{}
	for _, m := range h.pubsub.Messages() {
		if m.Acks > 0 {
			acked[m.ID] = true
		}
	}
	return acked
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func message(n int) []byte {
	return fmt.Appendf(nil, `{"timestamp":"2026-01-02T03:04:05Z", "status":200, "path":"/%d", "fastly_is_edge":%t}`, n, n%2 == 0)
}

func messages(n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = message(i)
	}
	return out
}

func TestPipelineWritesFixturesAndAcksEverything(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, nil)
	var data [][]byte
	for _, f := range fixtures(t) {
		if len(f.Data) > 0 { // Pub/Sub does not accept an empty message
			data = append(data, f.Data)
		}
	}
	h.publish(data...)
	want := len(convertible(t))

	shutdown := h.run()
	waitFor(t, "acks", func() bool { return len(h.acked()) == len(data) })
	if err := shutdown(); err != nil {
		t.Fatal(err)
	}
	if len(h.logging.entries) != want || h.logging.copies != want {
		t.Errorf("%d entries written, %d with copies, want %d", len(h.logging.entries), h.logging.copies, want)
	}
	if skipped := int(h.pipeline.Stats.Skipped.Load()); skipped != len(data)-want {
		t.Errorf("%d skipped, want %d", skipped, len(data)-want)
	}
	if h.logging.logName != "projects/test-project/logs/test_log" {
		t.Errorf("log name = %s", h.logging.logName)
	}
}

func TestPipelineShieldFilter(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *Config) { c.DropShield = true }, nil)
	ids := h.publish(messages(10)...)
	shutdown := h.run()
	waitFor(t, "acks", func() bool { return len(h.acked()) == 10 })
	if err := shutdown(); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if _, written := h.logging.entries[id]; written != (i%2 == 0) {
			t.Errorf("message %d (edge %t): written = %t", i, i%2 == 0, written)
		}
	}
	if n := h.pipeline.Stats.Filtered.Load(); n != 5 {
		t.Errorf("%d filtered, want 5", n)
	}
}

func TestPipelinePartialErrorOverGRPC(t *testing.T) {
	t.Parallel()
	bad := make(chan string, 1)
	h := newHarness(t, nil, func(_ context.Context, r *loggingpb.WriteLogEntriesRequest) error {
		if !r.PartialSuccess {
			t.Error("partial success not requested")
		}
		select {
		case bad <- r.Entries[0].InsertId:
			return partialError(map[int32]codes.Code{0: codes.InvalidArgument})
		default:
			return nil
		}
	})
	h.publish(messages(50)...)
	shutdown := h.run()
	waitFor(t, "acks", func() bool { return len(h.acked()) == 50 })
	if err := shutdown(); err != nil {
		t.Fatal(err)
	}
	if _, written := h.logging.entries[<-bad]; written || len(h.logging.entries) != 49 {
		t.Errorf("%d entries written, want all but the rejected one", len(h.logging.entries))
	}
	if n := h.pipeline.Stats.Rejected.Load(); n != 1 || h.logging.copies != 49 {
		t.Errorf("%d rejected, %d writes; want 1 and 49", n, h.logging.copies)
	}
}

// A shutdown in the middle of a run must lose nothing, and must ack all it wrote: a missing ack
// means a duplicate entry.
func TestPipelineShutdownMidRun(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	// Without the long delay, the open batch would be flushed by the timer and not by the shutdown.
	h := newHarness(t, func(c *Config) { c.BatchMaxDelay = time.Hour }, func(context.Context, *loggingpb.WriteLogEntriesRequest) error {
		<-release
		return nil
	})
	const total = 1000
	h.publish(messages(total)...)
	shutdown := h.run()
	// Enough for every writer to be busy, with more in the open batch.
	waitFor(t, "messages", func() bool { return h.pipeline.Stats.Outstanding.Load() > 250 })
	time.AfterFunc(500*time.Millisecond, func() { close(release) })
	if err := shutdown(); err != nil {
		t.Fatal(err)
	}
	if len(h.logging.entries) < 250 {
		t.Errorf("%d entries written, want all that were outstanding", len(h.logging.entries))
	}

	acked := h.acked()
	if len(acked) == total {
		t.Fatal("everything was done before the shutdown, so this tested nothing")
	}
	lost, unacked := 0, 0
	for id := range acked {
		if h.logging.entries[id] == nil {
			lost++
		}
	}
	for id := range h.logging.entries {
		if !acked[id] {
			unacked++
		}
	}
	if lost > 0 || unacked > 0 {
		t.Errorf("of %d acked, %d were not written; of %d written, %d were not acked",
			len(acked), lost, len(h.logging.entries), unacked)
	}
	if n := h.pipeline.Stats.Outstanding.Load(); n != 0 {
		t.Errorf("%d messages neither acked nor nacked", n)
	}
}

func TestPipelineShutdownWithHungAPI(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *Config) { c.ShutdownTimeout = 2 * time.Second },
		func(ctx context.Context, _ *loggingpb.WriteLogEntriesRequest) error {
			<-ctx.Done()
			return ctx.Err()
		})
	h.publish(messages(300)...)
	shutdown := h.run()
	waitFor(t, "messages", func() bool { return h.pipeline.Stats.Received.Load() == 300 })
	start := time.Now()
	if err := shutdown(); err != nil {
		t.Fatal(err) // ErrShutdownTimeout means that the hung writes were not abandoned and nacked
	}
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Errorf("shutdown took %v, limit is 2s", took)
	}
	if n := len(h.acked()); n != 0 {
		t.Errorf("%d messages acked, none were written", n)
	}
}

// While Cloud Logging is down, messages are in the middle of long retries. Neither a shutdown nor
// a failed subscription may wait for those.
func TestPipelineStopsDuringOutage(t *testing.T) {
	t.Parallel()
	for name, subscriptionFails := range map[string]bool{"signal": false, "subscription fails": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, nil, func(context.Context, *loggingpb.WriteLogEntriesRequest) error {
				return status.Error(codes.Unavailable, "down")
			})
			// The fake keeps open streams when a subscription is deleted. Reconnecting then fails.
			h.pubsub.SetStreamTimeout(300 * time.Millisecond)
			h.publish(messages(20)...)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- h.pipeline.Run(ctx) }()
			waitFor(t, "retries", func() bool { return h.pipeline.Stats.Retried.Load() >= 20 })

			if subscriptionFails {
				_, err := h.pubsub.GServer.DeleteSubscription(t.Context(), &pubsubpb.DeleteSubscriptionRequest{Subscription: testSubscription})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			select {
			case err := <-result:
				if (err != nil) != subscriptionFails {
					t.Errorf("Run returned %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still running after 5s")
			}
			if n := h.pipeline.Stats.Outstanding.Load(); n != 0 || len(h.acked()) != 0 {
				t.Errorf("%d messages without a result and %d acked, want all nacked", n, len(h.acked()))
			}
		})
	}
}

func TestPipelineLimitsOutstandingMessages(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *Config) { c.MaxOutstandingMessages = 20 },
		func(ctx context.Context, _ *loggingpb.WriteLogEntriesRequest) error {
			<-ctx.Done()
			return ctx.Err()
		})
	h.publish(messages(100)...)
	shutdown := h.run()
	waitFor(t, "messages", func() bool { return h.pipeline.Stats.Received.Load() >= 20 })
	time.Sleep(500 * time.Millisecond)
	if n := h.pipeline.Stats.Received.Load(); n != 20 {
		t.Errorf("%d messages received while the first 20 are waiting", n)
	}
	shutdown()
}

func TestPipelineReturnsSubscriptionErrors(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, nil)
	h.pubsub.GServer.DeleteSubscription(t.Context(), &pubsubpb.DeleteSubscriptionRequest{Subscription: testSubscription})
	if err := h.pipeline.Run(t.Context()); err == nil {
		t.Error("want an error for a subscription that does not exist")
	}
}
