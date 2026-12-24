package kimi

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestKimiTraceMetadataOnly(t *testing.T) {
	var b bytes.Buffer
	p := &Proxy{getenv: os.Getenv}
	frame := map[string]any{"type": "session", "text": "private"}
	t.Setenv("GIAN_KIMI_TRACE_FRAMES", "")
	p.traceWebFrame(&b, frame)
	t.Setenv("GIAN_KIMI_TRACE_FRAMES", "1")
	p.traceWebFrame(&b, frame)
	if b.String() != "[kimi-frame] {\"type\":\"session\"}\n" {
		t.Fatal(b.String())
	}
}

func TestKimiACPInputParity(t *testing.T) {
	if ManagedKimiVersion != "2.11.0" || !slices.Contains(SupportedKimiVersions, ManagedKimiVersion) || !slices.Contains(SupportedKimiVersions, "2.10.1") || !slices.Contains(SupportedKimiVersions, "2.10.2") {
		t.Fatal("missing compatibility baseline")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "x #.bin")
	if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := buildACPPromptBlocks([]proxysdk.InputItem{{Type: "localImage", Path: p, Mime: "text/plain", Name: "alias"}, {Type: "localFile", Path: p}})
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range got {
		if block["type"] != "resource_link" || !strings.HasSuffix(block["uri"].(string), "x%20%23.bin") {
			t.Fatal(block)
		}
	}
	if got[0]["name"] != "alias" {
		t.Fatal(got)
	}
	for _, item := range []proxysdk.InputItem{{Type: "text"}, {Type: "localFile", Path: "relative"}, {Type: "localImage", Path: dir}, {Type: "localFile", Path: p + ".missing"}} {
		if _, err := buildACPPromptBlocks([]proxysdk.InputItem{item}); err == nil {
			t.Fatal(item)
		}
	}
}
