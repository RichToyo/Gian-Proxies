package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestProjectCatalog_RevisionIgnoresCurrentValue(t *testing.T) {
	rawOpts, err := json.Marshal([]map[string]any{
		{"value": "gemini-3-pro-low", "name": "Gemini 3 Pro (Low)"},
		{"value": "gemini-3-pro-high", "name": "Gemini 3 Pro (High)"},
	})
	if err != nil {
		t.Fatalf("marshal options: %v", err)
	}
	nativeA := []ACPConfigOption{{
		ID:           "model",
		Name:         "Model",
		Category:     "model",
		Type:         "select",
		CurrentValue: "gemini-3-pro-low",
		Options:      rawOpts,
	}}
	nativeB := []ACPConfigOption{{
		ID:           "model",
		Name:         "Model",
		Category:     "model",
		Type:         "select",
		CurrentValue: "gemini-3-pro-high",
		Options:      rawOpts,
	}}
	revA := ProjectCatalog(nativeA, nil, true, true, false).CatalogRevision
	revB := ProjectCatalog(nativeB, nil, true, true, false).CatalogRevision
	if revA != revB {
		t.Fatalf("CatalogRevision changed when only CurrentValue differed: %q vs %q", revA, revB)
	}

	rawOptsChanged, _ := json.Marshal([]map[string]any{
		{"value": "gemini-3-pro-low", "name": "Gemini 3 Pro (Low)"},
	})
	nativeC := []ACPConfigOption{{
		ID:           "model",
		Name:         "Model",
		Category:     "model",
		Type:         "select",
		CurrentValue: "gemini-3-pro-low",
		Options:      rawOptsChanged,
	}}
	revC := ProjectCatalog(nativeC, nil, true, true, false).CatalogRevision
	if revA == revC {
		t.Fatalf("CatalogRevision did not change when structural Options changed: %q", revA)
	}
}

func TestHandleCatalogResolve_RefreshesNilColdCatalog(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	var cleanEnv []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "GEMINI_HOME=") || strings.HasPrefix(kv, "GEMINI_CLI_HOME=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cleanEnv = append(cleanEnv, "HOME="+synthHome)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    dataDir,
		OSUserHome: synthHome,
		Env:        cleanEnv,
		Getenv: func(k string) string {
			if k == "HOME" {
				return synthHome
			}
			return os.Getenv(k)
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	ctx := context.Background()
	if _, err := p.handle(ctx, proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	createRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-nil-cold",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{},
	})
	createRes, err := p.handle(ctx, proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: createRaw})
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	streamID := createRes.(proxysdk.SessionResult).Session.StreamID

	// Read the cold catalog revision (incorporating any liveMode discovered during session.create),
	// then force coldCatalog/warmCatalog to nil so handleCatalogResolve must refresh via getColdNativeOptions,
	// and replace sess.nativeOptions with distinct options so only the refreshed coldRev matches.
	coldRes, err := p.handle(ctx, proxysdk.WireRequest{
		Method: proxysdk.MethodCatalogList,
		Params: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("catalog.list: %v", err)
	}
	coldRev := coldRes.(proxysdk.CatalogResult).CatalogRevision

	p.mu.Lock()
	p.coldCatalog = nil
	p.warmCatalog = nil
	p.sessions["s-nil-cold"].nativeOptions = []ACPConfigOption{{
		ID: "model", Name: "Model", Category: "model", Type: "select",
		Options: json.RawMessage(`[{"value":"live-only-model","name":"Live Only"}]`),
	}}
	p.mu.Unlock()

	resolveRaw, _ := json.Marshal(map[string]any{
		"sessionId":       "s-nil-cold",
		"streamId":        streamID,
		"catalogRevision": coldRev,
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{},
	})
	if _, err := p.handle(ctx, proxysdk.WireRequest{Method: proxysdk.MethodCatalogResolve, Params: resolveRaw}); err != nil {
		t.Fatalf("catalog.resolve with coldRev after nil coldCatalog failed: %v", err)
	}
	p.mu.Lock()
	refreshed := p.coldCatalog != nil
	p.mu.Unlock()
	if !refreshed {
		t.Fatal("expected handleCatalogResolve to repopulate nil p.coldCatalog")
	}
}
