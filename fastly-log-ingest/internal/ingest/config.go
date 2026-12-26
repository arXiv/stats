package ingest

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// Config holds the settings, read from the environment variables named in LoadConfig.
type Config struct {
	ProjectID      string
	SubscriptionID string
	LogID          string

	// A batch is written when it reaches any one of these.
	BatchMaxEntries int
	BatchMaxBytes   int
	BatchMaxDelay   time.Duration

	Writers         int           // batches written at the same time
	WriteTimeout    time.Duration // limit on one write call
	WriteRetryLimit time.Duration // how long to retry a batch before giving it back to Pub/Sub

	// Limits on messages received and not yet acked. These bound the memory used.
	MaxOutstandingMessages int
	MaxOutstandingBytes    int

	MaxValueChars   int
	DropShield      bool
	ShutdownTimeout time.Duration
	ReportPeriod    time.Duration
}

// A log name that Cloud Logging rejects would make it reject every entry.
var validLogID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,511}$`)

// LoadConfig reads the settings with getenv, usually os.Getenv.
//
// The project, subscription and log have no defaults, so that a copy started by hand cannot take
// messages from the production subscription by accident.
func LoadConfig(getenv func(string) string) (Config, error) {
	env := envReader{getenv: getenv}
	config := Config{
		ProjectID:              env.required("PROJECT_ID"),
		SubscriptionID:         env.required("SUBSCRIPTION_ID"),
		LogID:                  env.required("LOGGER_NAME"),
		BatchMaxEntries:        env.integer("BATCH_MAX_ENTRIES", 1000),
		BatchMaxBytes:          env.integer("BATCH_MAX_BYTES", 5_000_000),
		BatchMaxDelay:          env.duration("BATCH_MAX_DELAY", time.Second),
		Writers:                env.integer("WRITERS", 8),
		WriteTimeout:           env.duration("WRITE_TIMEOUT", 30*time.Second),
		WriteRetryLimit:        env.duration("WRITE_RETRY_LIMIT", 10*time.Minute),
		MaxOutstandingMessages: env.integer("MAX_OUTSTANDING_MESSAGES", 20_000),
		MaxOutstandingBytes:    env.integer("MAX_OUTSTANDING_BYTES", 64_000_000),
		MaxValueChars:          env.integer("MAX_VALUE_CHARS", 2048),
		DropShield:             env.boolean("DROP_SHIELD", false),
		ShutdownTimeout:        env.duration("SHUTDOWN_TIMEOUT", 8*time.Second),
		ReportPeriod:           env.duration("REPORT_PERIOD", time.Minute),
	}
	if config.LogID != "" && !validLogID.MatchString(config.LogID) {
		env.fail("LOGGER_NAME", "%q is not a valid log name", config.LogID)
	}
	if config.MaxValueChars <= len(truncatedSuffix) {
		env.fail("MAX_VALUE_CHARS", "must be more than %d", len(truncatedSuffix))
	}
	if config.MaxOutstandingMessages < config.BatchMaxEntries {
		env.fail("MAX_OUTSTANDING_MESSAGES", "must be at least BATCH_MAX_ENTRIES, or no batch can fill up")
	}
	return config, errors.Join(env.errs...)
}

type envReader struct {
	getenv func(string) string
	errs   []error
}

func (e *envReader) fail(name, format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf("%s: %s", name, fmt.Sprintf(format, args...)))
}

func (e *envReader) required(name string) string {
	value := e.getenv(name)
	if value == "" {
		e.fail(name, "must be set")
	}
	return value
}

func (e *envReader) integer(name string, fallback int) int {
	return parse(e, name, fallback, strconv.Atoi, func(n int) bool { return n > 0 })
}

func (e *envReader) duration(name string, fallback time.Duration) time.Duration {
	return parse(e, name, fallback, time.ParseDuration, func(d time.Duration) bool { return d > 0 })
}

func (e *envReader) boolean(name string, fallback bool) bool {
	return parse(e, name, fallback, strconv.ParseBool, func(bool) bool { return true })
}

func parse[T any](e *envReader, name string, fallback T, parser func(string) (T, error), valid func(T) bool) T {
	value := e.getenv(name)
	if value == "" {
		return fallback
	}
	parsed, err := parser(value)
	if err != nil {
		e.fail(name, "%v", err)
	} else if !valid(parsed) {
		e.fail(name, "must be more than zero, not %s", value)
	}
	return parsed
}
