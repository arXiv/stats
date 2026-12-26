// Command loadtest measures how fast fastly-log-ingest runs, using fake Pub/Sub and Cloud Logging
// servers. Run it with loadtest.sh, which limits the service to the CPU of the target VM.
//
// The fake subscription never runs dry, like the real one when it has a backlog.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	fixtures  = flag.String("fixtures", "testdata/fixtures.jsonl", "messages to send, over and over")
	addr      = flag.String("addr", "127.0.0.1:18085", "address to listen on")
	warmup    = flag.Duration("warmup", 5*time.Second, "time to run before measuring")
	duration  = flag.Duration("duration", 20*time.Second, "time to measure")
	latency   = flag.Duration("latency", 100*time.Millisecond, "time that each write call takes")
	published = timestamppb.Now()
)

type subscriber struct {
	pubsubpb.UnimplementedSubscriberServer
	data            [][]byte
	sent, acked     atomic.Int64
	nacked, extends atomic.Int64
}

func (s *subscriber) StreamingPull(stream pubsubpb.Subscriber_StreamingPullServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	go func() {
		for { // keep-alives; acks come in as Acknowledge calls
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	}()
	for stream.Context().Err() == nil {
		// Like the real server, stop at the client's limit on outstanding messages.
		if s.sent.Load()-s.acked.Load()-s.nacked.Load() >= first.MaxOutstandingMessages {
			time.Sleep(time.Millisecond)
			continue
		}
		messages := make([]*pubsubpb.ReceivedMessage, 500)
		for i := range messages {
			id := fmt.Sprint(10_000_000_000_000_000 + s.sent.Add(1))
			messages[i] = &pubsubpb.ReceivedMessage{AckId: ackIDPrefix + id, Message: &pubsubpb.PubsubMessage{
				Data: s.data[int(s.sent.Load())%len(s.data)], MessageId: id, PublishTime: published,
			}}
		}
		if err := stream.Send(&pubsubpb.StreamingPullResponse{ReceivedMessages: messages}); err != nil {
			return err
		}
	}
	return nil
}

// Real ack IDs are about 180 bytes long.
const ackIDPrefix = "projects/test/subscriptions/s/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789:"

func (s *subscriber) Acknowledge(_ context.Context, r *pubsubpb.AcknowledgeRequest) (*emptypb.Empty, error) {
	s.acked.Add(int64(len(r.AckIds)))
	return &emptypb.Empty{}, nil
}

func (s *subscriber) ModifyAckDeadline(_ context.Context, r *pubsubpb.ModifyAckDeadlineRequest) (*emptypb.Empty, error) {
	if r.AckDeadlineSeconds == 0 {
		s.nacked.Add(int64(len(r.AckIds)))
	} else {
		s.extends.Add(int64(len(r.AckIds)))
	}
	return &emptypb.Empty{}, nil
}

type logs struct {
	loggingpb.UnimplementedLoggingServiceV2Server
	calls, entries, bytes atomic.Int64
}

func (l *logs) WriteLogEntries(_ context.Context, r *loggingpb.WriteLogEntriesRequest) (*loggingpb.WriteLogEntriesResponse, error) {
	time.Sleep(*latency)
	l.calls.Add(1)
	l.entries.Add(int64(len(r.Entries)))
	l.bytes.Add(int64(proto.Size(r)))
	return &loggingpb.WriteLogEntriesResponse{}, nil
}

func readFixtures(path string) ([][]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var out [][]byte
	decoder := json.NewDecoder(bufio.NewReader(file))
	for {
		var line struct {
			Name string `json:"name"`
			Data []byte `json:"data_b64"`
		}
		if err := decoder.Decode(&line); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		if strings.HasPrefix(line.Name, "captured_") && len(line.Data) < 1000 { // typical messages only
			out = append(out, line.Data)
		}
	}
}

func main() {
	flag.Parse()
	data, err := readFixtures(*fixtures)
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	pubsub, logging := &subscriber{data: data}, &logs{}
	server := grpc.NewServer(grpc.MaxRecvMsgSize(10_000_000)) // the limit of the real API
	pubsubpb.RegisterSubscriberServer(server, pubsub)
	loggingpb.RegisterLoggingServiceV2Server(server, logging)
	go server.Serve(listener)

	for logging.entries.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(*warmup)
	acked, entries, calls, bytes := pubsub.acked.Load(), logging.entries.Load(), logging.calls.Load(), logging.bytes.Load()
	start := time.Now()
	time.Sleep(*duration)
	seconds := time.Since(start).Seconds()
	acked, entries = pubsub.acked.Load()-acked, logging.entries.Load()-entries
	calls, bytes = logging.calls.Load()-calls, logging.bytes.Load()-bytes
	fmt.Printf("%.0f acked/sec, %.0f written/sec, %d entries and %d bytes per call, %d nacked, %d lease extensions\n",
		float64(acked)/seconds, float64(entries)/seconds, entries/max(calls, 1), bytes/max(calls, 1),
		pubsub.nacked.Load(), pubsub.extends.Load())

	// loadtest.sh now stops the service, then this program.
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, syscall.SIGTERM)
	<-stopped
	fmt.Printf("after shutdown: %d entries written and not acked, which would be duplicates\n",
		logging.entries.Load()-pubsub.acked.Load())
}
