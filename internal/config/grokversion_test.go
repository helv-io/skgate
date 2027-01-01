package config

import "testing"

func TestGrokClientVersionIsOptionalAndTrimmed(t *testing.T) {
	t.Setenv("GROK_CLIENT_VERSION", "")
	if c := Load(); c.GrokClientVersion != "" {
		t.Fatalf("default: %q", c.GrokClientVersion)
	}
	t.Setenv("GROK_CLIENT_VERSION", "  2.0.31 \n")
	if c := Load(); c.GrokClientVersion != "2.0.31" {
		t.Fatalf("set: %q", c.GrokClientVersion)
	}
}
