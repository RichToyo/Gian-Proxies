package kimi

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAssertSupportedVersion_SemverRange(t *testing.T) {
	accepted := []string{
		"2.7.1",
		"2.7.2",
		"2.8.1",
		"2.9.1",
		"2.10.0",
		"2.10.1",
		"2.11.0",
		"2.11.1",
		"2.12.0",
		"2.15.3",
		"2.99.99",
	}
	for _, ver := range accepted {
		if err := AssertSupportedVersion(ver); err != nil {
			t.Fatalf("expected Kimi version %q to be supported, got error: %v", ver, err)
		}
	}

	rejected := []string{
		"",
		"invalid",
		"1.9.9",
		"2.6.9",
		"2.7.0",
		"2.7.1-rc.1",
		"3.0.0-alpha.1",
		"3.0.0",
		"3.1.0",
	}
	for _, ver := range rejected {
		if err := AssertSupportedVersion(ver); err == nil {
			t.Fatalf("expected Kimi version %q to be rejected", ver)
		}
	}
}

func TestProbe_AcceptsNewerMinor2xAndRejectsOutOfRange(t *testing.T) {
	writeFakeKimi := func(t *testing.T, ver string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "kimi")
		script := "#!/bin/sh\necho \"kimi-code " + ver + "\"\n"
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake kimi: %v", err)
		}
		return p
	}

	for _, ver := range []string{"2.10.1", "2.11.0", "2.11.1", "2.12.0"} {
		res, err := Probe(context.Background(), writeFakeKimi(t, ver), os.Getenv)
		if err != nil {
			t.Fatalf("expected Probe to accept kimi %s, got: %v", ver, err)
		}
		if res.Version != ver {
			t.Fatalf("expected version %q, got %q", ver, res.Version)
		}
	}

	for _, ver := range []string{"2.7.0", "3.0.0"} {
		if _, err := Probe(context.Background(), writeFakeKimi(t, ver), os.Getenv); err == nil {
			t.Fatalf("expected Probe to reject kimi %s", ver)
		}
	}
}
