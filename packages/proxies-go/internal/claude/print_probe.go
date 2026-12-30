package claude

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// Legacy opt-in only: print may incur inference charges. Never grant bypass
// permissions for discovery; isolate the probe from workspace tools and MCP.
func probePrintModel(ctx context.Context, bin string, env []string) string {
	dir, err := os.MkdirTemp("", "gian-claude-print-*")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, persistFlag := range []bool{true, false} {
		args := []string{"-p", "x", "--output-format", "stream-json", "--verbose", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--settings", `{"disableAllHooks":true}`, "--tools", ""}
		if persistFlag {
			args = append(args, "--no-session-persistence")
		}
		model, diagnostic := readPrintInit(ctx, proxysdk.ProcessSpec{Binary: bin, Args: args, Dir: dir, Env: env, Stdout: true, Stderr: true})
		if model != "" || ctx.Err() != nil || !strings.Contains(diagnostic, "--no-session-persistence") ||
			!(strings.Contains(diagnostic, "unknown option") || strings.Contains(diagnostic, "unknown argument") || strings.Contains(diagnostic, "not recognized")) {
			return model
		}
	}
	return ""
}

func readPrintInit(ctx context.Context, spec proxysdk.ProcessSpec) (string, string) {
	sp, err := proxysdk.StartProcess(spec)
	if err != nil {
		return "", ""
	}
	defer sp.Stdout.Close()
	defer sp.Stderr.Close()
	defer sp.Stop(500 * time.Millisecond)
	modelCh := make(chan string, 1)
	diagnosticCh := make(chan string, 1)
	go func() {
		buf, _ := io.ReadAll(io.LimitReader(sp.Stderr, 8192))
		diagnosticCh <- strings.ToLower(string(buf))
		_, _ = io.Copy(io.Discard, sp.Stderr)
	}()
	go func() {
		reader := proxysdk.NewFrameReader(sp.Stdout, 1024*1024)
		for {
			line, err := reader.ReadLine()
			if err != nil {
				modelCh <- ""
				return
			}
			var ev struct{ Type, Subtype, Model string }
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == "system" && ev.Subtype == "init" {
				modelCh <- strings.TrimSpace(ev.Model)
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
		return "", ""
	case model := <-modelCh:
		if model != "" {
			return model, ""
		}
	}
	select {
	case <-ctx.Done():
		return "", ""
	case diagnostic := <-diagnosticCh:
		return "", diagnostic
	}
}
