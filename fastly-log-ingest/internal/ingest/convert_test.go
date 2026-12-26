package ingest

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/proto"
)

var testConverter = Converter{ProjectID: "test-project", MaxValueChars: 2048}

type fixture struct {
	Name string `json:"name"`
	Data []byte `json:"data_b64"`
}

type goldenEntry struct {
	Payload        map[string]string `json:"payload"`
	Severity       string            `json:"severity"`
	Timestamp      float64           `json:"timestamp"`
	ResourceType   string            `json:"resource_type"`
	ResourceLabels map[string]string `json:"resource_labels"`
}

func readLines[T any](t testing.TB, path string) []T {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var out []T
	scanner := bufio.NewScanner(file)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var line T
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		out = append(out, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func fixtures(t testing.TB) []fixture {
	return readLines[fixture](t, "../../testdata/fixtures.jsonl")
}

// convertible returns the fixtures that become log entries.
func convertible(t testing.TB) [][]byte {
	var out [][]byte
	for _, f := range fixtures(t) {
		if _, err := testConverter.Convert(f.Data); err == nil {
			out = append(out, f.Data)
		}
	}
	return out
}

func TestConvertMatchesPython(t *testing.T) {
	golden := map[string]*goldenEntry{}
	for _, line := range readLines[struct {
		Name  string       `json:"name"`
		Entry *goldenEntry `json:"entry"`
	}](t, "../../testdata/golden.jsonl") {
		golden[line.Name] = line.Entry
	}

	for _, f := range fixtures(t) {
		t.Run(f.Name, func(t *testing.T) {
			want, ok := golden[f.Name]
			if !ok {
				t.Fatal("not in golden.jsonl: rerun testdata/make_golden.py")
			}
			got, err := testConverter.Convert(f.Data)
			if want == nil {
				if err == nil {
					t.Fatalf("the Python skips this message, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			compare(t, got, want)
			if _, err := proto.Marshal(got); err != nil {
				t.Errorf("entry cannot be sent: %v", err)
			}
			if estimate, actual := sizeOf(got), proto.Size(got); estimate < actual {
				t.Errorf("sizeOf = %d, below the encoded size %d", estimate, actual)
			}
		})
	}
}

func compare(t *testing.T, got *loggingpb.LogEntry, want *goldenEntry) {
	t.Helper()
	if s := got.Severity.String(); s != want.Severity {
		t.Errorf("severity = %s, want %s", s, want.Severity)
	}
	if s := got.Timestamp.AsTime().Unix(); float64(s) != want.Timestamp {
		t.Errorf("timestamp = %d, want %v", s, want.Timestamp)
	}
	if got.Resource.Type != want.ResourceType {
		t.Errorf("resource type = %s, want %s", got.Resource.Type, want.ResourceType)
	}
	if len(got.Resource.Labels) != len(want.ResourceLabels) {
		t.Errorf("labels = %v, want %v", got.Resource.Labels, want.ResourceLabels)
	}
	for key, value := range want.ResourceLabels {
		if got.Resource.Labels[key] != value {
			t.Errorf("label %s = %q, want %q", key, got.Resource.Labels[key], value)
		}
	}
	fields := got.GetJsonPayload().GetFields()
	if len(fields) != len(want.Payload) {
		t.Errorf("%d payload fields, want %d", len(fields), len(want.Payload))
	}
	for key, value := range want.Payload {
		if s := fields[key].GetStringValue(); s != value && !(key == "ttfb" && sameNumber(s, value)) {
			t.Errorf("payload %s = %.100q (%d bytes), want %.100q (%d bytes)", key, s, len(s), value, len(value))
		}
	}
}

// sameNumber allows the one accepted difference from the Python: "0.120" for "0.12".
func sameNumber(a, b string) bool {
	x, errX := strconv.ParseFloat(a, 64)
	y, errY := strconv.ParseFloat(b, 64)
	return errX == nil && errY == nil && math.Abs(x-y) < 1e-9
}

func TestConvertKeepsNumberText(t *testing.T) {
	entry, err := testConverter.Convert([]byte(`{"timestamp":"2026-01-02T03:04:05Z","ttfb":0.120}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := entry.GetJsonPayload().Fields["ttfb"].GetStringValue(); got != "0.120" {
		t.Errorf("ttfb = %q, want the text as sent", got)
	}
}

func TestConvertErrorShowsTheBadText(t *testing.T) {
	for name, data := range map[string]string{
		"middle":  `{"a": 1, "b": BROKEN, "c": "` + strings.Repeat("x", 500) + `"}`,
		"cut off": `{"a": "` + strings.Repeat("x", 500) + `BROKEN`,
	} {
		_, err := testConverter.Convert([]byte(data))
		if err == nil || !strings.Contains(err.Error(), "BROKEN") || len(err.Error()) > 200 {
			t.Errorf("%s: error should show a short example with the bad text, got: %v", name, err)
		}
	}
}

func BenchmarkConvert(b *testing.B) {
	data := fixtures(b)[0].Data
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := testConverter.Convert(data); err != nil {
			b.Fatal(err)
		}
	}
}
