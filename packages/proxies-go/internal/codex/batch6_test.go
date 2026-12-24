package codex

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestCodexNotificationTrace(t *testing.T) {
	var b bytes.Buffer
	p := &Proxy{getenv: os.Getenv}
	t.Setenv("GIAN_CODEX_DEBUG", "")
	p.traceNotification(&b, "hidden")
	t.Setenv("GIAN_CODEX_DEBUG", "1")
	p.traceNotification(&b, "turn/completed")
	if b.String() != "[codex-proxy:notif] turn/completed\n" {
		t.Fatal(b.String())
	}
}

func TestCodexInputParity(t *testing.T) {
	got, err := mapCodexInput([]proxysdk.InputItem{{Type: "localImage", Path: " a.png "}, {Type: "skill", Name: " test ", Path: " /p "}})
	if err != nil {
		t.Fatal(err)
	}
	resolveCodexImages(got, "/work")
	if got[0]["path"] != "/work/a.png" || got[1]["name"] != "test" || got[1]["path"] != "/p" {
		t.Fatal(got)
	}
	for _, item := range []proxysdk.InputItem{{Type: "text", Text: " "}, {Type: "skill", Name: "x"}, {Type: "localImage"}, {Type: "localFile", Path: "a"}} {
		if _, err := mapCodexInput([]proxysdk.InputItem{item}); err == nil {
			t.Fatal(item)
		}
	}
}

func TestCodexCLIBaselines(t *testing.T) {
	for _, msg := range []string{"unexpected argument '--listen'", "unsupported scheme stdio://"} {
		client := &AppServerClient{stderrLines: []string{msg}}
		if err := client.enrichError(errors.New("exit")); !strings.Contains(err.Error(), "0.100.0") {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(t.TempDir(), "codex")
	for _, v := range []string{"0.177.4", "0.178.0-alpha.5", "0.178.0", "0.179.0", "0.180.0"} {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\necho codex-cli "+v+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		out, err := Probe(context.Background(), bin, os.Getenv)
		if err != nil || out.Version != v {
			t.Fatalf("%s: %v %v", v, out, err)
		}
	}
}
