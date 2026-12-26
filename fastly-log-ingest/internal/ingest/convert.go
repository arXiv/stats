// Package ingest moves Fastly request log lines from a Pub/Sub subscription to Cloud Logging.
package ingest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"golang.org/x/text/encoding/unicode"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	logtypepb "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	timestampKey    = "timestamp"
	truncatedSuffix = "-TRUNCATED"
	exampleBytes    = 60 // how much of a bad message to show in a warning
)

// Converter turns the JSON log line Fastly sends into a log entry.
//
// The output matches the Python service this replaces (to_gcp_log_item in arxiv-base): saved
// queries, a log-based metric and the download counts depend on it. In particular every payload
// value is a string.
type Converter struct {
	ProjectID string
	// MaxValueChars is the longest payload value kept whole. Longer ones are cut.
	MaxValueChars int
}

// Convert returns an error for a message that can never become a log entry.
func (c Converter) Convert(data []byte) (*loggingpb.LogEntry, error) {
	// Protobuf rejects invalid UTF-8, so one bad value would fail its whole batch.
	if !utf8.Valid(data) {
		fixed, err := unicode.UTF8.NewDecoder().Bytes(data)
		if err != nil {
			return nil, fmt.Errorf("replacing invalid UTF-8: %w", err)
		}
		data = fixed
	}

	fields, err := parseObject(data)
	if err != nil {
		return nil, err
	}
	timestamp, err := parseTimestamp(fields[timestampKey])
	if err != nil {
		return nil, err
	}
	severity, err := severityOf(fields)
	if err != nil {
		return nil, err
	}

	payload := make(map[string]*structpb.Value, len(fields))
	for key, value := range fields {
		if key != timestampKey {
			payload[key] = structpb.NewStringValue(truncate(text(value), c.MaxValueChars))
		}
	}
	if len(payload) == 0 {
		return nil, errors.New("no fields other than timestamp")
	}

	node := "server_unknown"
	if server, ok := fields["fastly_server"]; ok {
		node = text(server)
	}
	return &loggingpb.LogEntry{
		Timestamp: timestamp,
		Severity:  severity,
		Resource: &monitoredres.MonitoredResource{
			Type:   "generic_node",
			Labels: map[string]string{"project_id": c.ProjectID, "namespace": "fastly", "node_id": node},
		},
		Payload: &loggingpb.LogEntry_JsonPayload{JsonPayload: &structpb.Struct{Fields: payload}},
	}, nil
}

func parseObject(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber() // keep the number text as sent
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil {
		return nil, fmt.Errorf("bad JSON: %w: example: %q", err, exampleNear(data, err))
	}
	if fields == nil {
		return nil, errors.New("bad JSON: null is not an object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("bad JSON: extra data after the object")
	}
	return fields, nil
}

// exampleNear returns the text around the bad character, or the end of a message that was cut off.
func exampleNear(data []byte, err error) []byte {
	end := len(data)
	if syntax := (*json.SyntaxError)(nil); errors.As(err, &syntax) {
		end = min(end, int(syntax.Offset)+exampleBytes/2)
	}
	return data[max(0, end-exampleBytes):end]
}

func parseTimestamp(value any) (*timestamppb.Timestamp, error) {
	s, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("timestamp is missing or not a string: %v", value)
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			return timestamppb.New(t), nil
		}
	}
	// No fallback to the current time: Cloud Logging only treats a redelivered message as a
	// duplicate when its timestamp is the same.
	return nil, fmt.Errorf("bad timestamp %q", s)
}

func severityOf(fields map[string]any) (logtypepb.LogSeverity, error) {
	value := fields["status"]
	if value == nil {
		return logtypepb.LogSeverity_ERROR, nil
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, fmt.Errorf("status is not a number: %v", value)
	}
	status, err := number.Float64()
	switch {
	case err != nil:
		return 0, fmt.Errorf("bad status: %w", err)
	case status == 0 || status >= 500:
		return logtypepb.LogSeverity_ERROR, nil
	case status >= 400:
		return logtypepb.LogSeverity_WARNING, nil
	default:
		return logtypepb.LogSeverity_INFO, nil
	}
}

// text formats a JSON value as the Python did. Numbers keep the text Fastly sent, so 0.120 stays
// "0.120" where the Python wrote "0.12".
func text(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		if v {
			return "True"
		}
		return "False"
	default: // a list or object, which Fastly does not send
		encoded, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(encoded)
	}
}

// truncate cuts a value longer than limit characters, never inside a multi-byte character. A cut
// value is limit-1 characters long, as in the Python.
func truncate(s string, limit int) string {
	if len(s) <= limit || utf8.RuneCountInString(s) <= limit {
		return s
	}
	keep := limit - len(truncatedSuffix) - 1
	for i := range s {
		if keep == 0 {
			return s[:i] + truncatedSuffix
		}
		keep--
	}
	return s
}

// isShield reports whether a Fastly shield node wrote the line. Each request that misses at the
// edge is logged again by the shield.
func isShield(entry *loggingpb.LogEntry) bool {
	return entry.GetJsonPayload().GetFields()["fastly_is_edge"].GetStringValue() == "False"
}

// sizeOf estimates the encoded size of an entry. It runs a little high, and is much cheaper than
// proto.Size.
func sizeOf(entry *loggingpb.LogEntry) int {
	const perEntry, perField = 200, 12
	size := perEntry
	for key, value := range entry.GetJsonPayload().GetFields() {
		size += perField + len(key) + len(value.GetStringValue())
	}
	return size
}
