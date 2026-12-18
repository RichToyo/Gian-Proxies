package grok

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestGrokPromptAndSteerParity(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.JPEG"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	size := int64(7)
	file := proxysdk.InputItem{Type: "localFile", Path: "a #.txt", Mime: "text/plain", Size: &size}
	for _, steer := range []bool{false, true} {
		got, err := buildGrokPromptBlocks([]proxysdk.InputItem{{Type: "localImage", Path: "x.JPEG"}, {Type: "text", Text: "/plugins reload"}}, dir, steer)
		if err != nil || got[0]["mimeType"] != "image/jpeg" || got[0]["data"] != "eA==" {
			t.Fatal(got, err)
		}
		for _, item := range []proxysdk.InputItem{{Type: "text", Text: " /DELETE  id"}, {Type: "text", Text: "/plugins install a"}, {Type: "text", Text: "/mcp"}, {Type: "localImage", Path: "missing.png"}, {Type: "localImage", Path: "unknown.bin"}} {
			if _, err := buildGrokPromptBlocks([]proxysdk.InputItem{item}, dir, steer); err == nil {
				t.Fatal(item)
			}
		}
	}
	if _, err := buildGrokPromptBlocks([]proxysdk.InputItem{file}, dir, true); err == nil {
		t.Fatal("file accepted for steer")
	}
	got, err := buildGrokPromptBlocks([]proxysdk.InputItem{file}, dir, false)
	if err != nil || !strings.HasSuffix(got[0]["uri"].(string), "/a%20%23.txt") || got[0]["mimeType"] != file.Mime || got[0]["size"] != size {
		t.Fatal(got, err)
	}
}
