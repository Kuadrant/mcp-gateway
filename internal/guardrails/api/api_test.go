package api

import (
	"strings"
	"testing"
)

func TestValidate_OpaqueURLDoesNotLeakCredentials(t *testing.T) {
	cfg := &Config{
		URL:   "https:user:secret@example.com",
		Model: "test-model",
	}

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected Validate to reject opaque URL")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("error message must not contain credentials, got: %s", err.Error())
	}
}
