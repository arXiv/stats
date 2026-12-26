// Command fastly-log-ingest writes Fastly request logs from Pub/Sub to Cloud Logging.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	logging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/pubsub/v2"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/arXiv/stats/fastly-log-ingest/internal/ingest"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: cloudLoggingNames})))
	if err := run(); err != nil {
		slog.Error("Stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	config, err := ingest.LoadConfig(os.Getenv)
	if err != nil {
		return fmt.Errorf("bad configuration: %w", err)
	}
	slog.Info("Starting", "config", fmt.Sprintf("%+v", config))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Not ctx: the clients must keep working during shutdown.
	pubsubClient, err := pubsub.NewClient(context.Background(), config.ProjectID)
	if err != nil {
		return fmt.Errorf("creating the Pub/Sub client: %w", err)
	}
	defer pubsubClient.Close()

	loggingClient, err := newLoggingClient(context.Background())
	if err != nil {
		return fmt.Errorf("creating the Cloud Logging client: %w", err)
	}
	defer loggingClient.Close()

	return ingest.New(config, pubsubClient.Subscriber(config.SubscriptionID), loggingClient).Run(ctx)
}

func newLoggingClient(ctx context.Context) (*logging.Client, error) {
	var options []option.ClientOption
	// For load tests, like PUBSUB_EMULATOR_HOST, which the Pub/Sub client reads itself.
	if host := os.Getenv("LOGGING_EMULATOR_HOST"); host != "" {
		options = append(options, option.WithEndpoint(host), option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	}
	client, err := logging.NewClient(ctx, options...)
	if err != nil {
		return nil, err
	}
	// The pipeline has its own time limit and retries.
	client.CallOptions.WriteLogEntries = nil
	return client, nil
}

// cloudLoggingNames renames slog's keys to the ones Cloud Logging looks for in JSON output.
func cloudLoggingNames(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	switch a.Key {
	case slog.LevelKey:
		a.Key = "severity"
		if a.Value.Any() == slog.LevelWarn {
			a.Value = slog.StringValue("WARNING")
		}
	case slog.MessageKey:
		a.Key = "message"
	}
	return a
}
