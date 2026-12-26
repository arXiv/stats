package ingest

import (
	"os"
	"testing"
	"time"

	logging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestLiveDryRun checks converted entries against the real Cloud Logging API. Nothing is stored.
// It needs default credentials and runs only when LIVE_LOGGING_PROJECT names a project.
func TestLiveDryRun(t *testing.T) {
	project := os.Getenv("LIVE_LOGGING_PROJECT")
	if project == "" {
		t.Skip("LIVE_LOGGING_PROJECT is not set")
	}
	client, err := logging.NewClient(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	request := &loggingpb.WriteLogEntriesRequest{
		LogName: "projects/" + project + "/logs/fastly_log_ingest_dry_run", PartialSuccess: true, DryRun: true,
	}
	converter := Converter{ProjectID: project, MaxValueChars: 2048}
	for _, data := range convertible(t) {
		entry, err := converter.Convert(data)
		if err != nil {
			t.Fatal(err)
		}
		entry.Timestamp = timestamppb.Now()
		entry.InsertId = "10000000000000001" // the form of a Pub/Sub message ID
		request.Entries = append(request.Entries, entry)
	}
	if _, err := client.WriteLogEntries(t.Context(), request); err != nil {
		t.Errorf("%d good entries: %v", len(request.Entries), err)
	}

	request.Entries[3].Timestamp = timestamppb.New(time.Now().Add(72 * time.Hour))
	_, err = client.WriteLogEntries(t.Context(), request)
	t.Logf("one entry 3 days in the future: code %v, entry errors %v", status.Code(err), entryErrors(err))
}
