package ingest

import (
	"strings"
	"testing"
	"time"
)

func load(env map[string]string) (Config, error) {
	all := map[string]string{"PROJECT_ID": "p", "SUBSCRIPTION_ID": "s", "LOGGER_NAME": "l"}
	for key, value := range env {
		all[key] = value
	}
	return LoadConfig(func(name string) string { return all[name] })
}

func TestLoadConfig(t *testing.T) {
	config, err := load(map[string]string{"BATCH_MAX_DELAY": "250ms", "DROP_SHIELD": "true", "WRITERS": "3"})
	if err != nil {
		t.Fatal(err)
	}
	if config.BatchMaxDelay != 250*time.Millisecond || !config.DropShield || config.Writers != 3 {
		t.Errorf("settings not read: %+v", config)
	}
	if config, _ := load(nil); config.DropShield {
		t.Error("the shield filter must be off by default")
	}
}

func TestLoadConfigErrors(t *testing.T) {
	for name, value := range map[string]string{
		"PROJECT_ID":               "",
		"SUBSCRIPTION_ID":          "",
		"LOGGER_NAME":              "not a name",
		"WRITERS":                  "0",
		"BATCH_MAX_DELAY":          "8",
		"DROP_SHIELD":              "maybe",
		"MAX_VALUE_CHARS":          "5",
		"MAX_OUTSTANDING_MESSAGES": "10",
	} {
		if _, err := load(map[string]string{name: value}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%q: want an error that names it, got %v", name, value, err)
		}
	}
}
