package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestAgy16RelayAndWorkerQualification(t *testing.T) {
	for _, want := range []QualifiedBuild{
		{ArchiveVersion: "1.6.7", ACPVersion: "1.6.7", Platform: "darwin-arm64", SHA256: "dc6d00ab3927a299eb2acaab8495966a5546b2b03301f11f4ef174e44ce16aa5", QualifiedOn: "2027-01-01"},
		{ArchiveVersion: "1.6.6", ACPVersion: "1.6.6", Platform: "darwin-arm64", SHA256: "af5cb9c6a6a336a42dbaa3333a123dafc7f2bfc2403c030a88a95295007057fc", QualifiedOn: "2026-12-30"},
		{ArchiveVersion: "1.6.1", ACPVersion: "1.6.1", Platform: "darwin-arm64", SHA256: "dac8e7543ff4327494157505beac2f0ceb9f4f36c8a2040a7508da451c3c202f", QualifiedOn: "2026-12-22"},
		{ArchiveVersion: "1.6.4", ACPVersion: "1.6.4", Platform: "darwin-arm64", SHA256: "13582618a5470511c1fdecfb77f725757076785defb807e6803a06413e43f926", QualifiedOn: "2026-12-24"},
	} {
		if !DefaultIsolatedWorkerDigests[want.SHA256] || subscriptionOnlyDigests[want.SHA256] {
			t.Fatalf("agy %s is qualified for isolated workers, not subscription-only billing", want.ArchiveVersion)
		}
		if !slices.Contains(DefaultRelayQualifiedBuilds, want) {
			t.Fatalf("missing agy %s relay qualification", want.ArchiveVersion)
		}
	}
}

func TestQualifyRelayBuild_CapabilityAndSemverRelaxation(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	goodCaps := &ACPAgentCapabilities{
		LoadSession: true,
		MCPCapabilities: &struct {
			HTTP bool `json:"http"`
		}{HTTP: true},
	}

	makeInit := func(ver string, proto int, name string, caps *ACPAgentCapabilities) *ACPInitializeResponse {
		return &ACPInitializeResponse{
			ProtocolVersion: proto,
			AgentInfo: &ACPAgentInfo{
				Name:    name,
				Version: ver,
			},
			AgentCapabilities: caps,
		}
	}

	// 1. Newer agy builds (1.5.31, 1.6.0) with unknown SHA-256 MUST qualify via capability+SemVer.
	for _, ver := range []string{"1.5.20", "1.5.31", "1.6.0", "1.99.5"} {
		b, ok := QualifyRelayBuild(fakeBin, makeInit(ver, ACPProtocolVersion, CLIAgentName, goodCaps), nil, nil)
		if !ok || b == nil {
			t.Fatalf("expected agy %s to qualify via capability/semver, got ok=%v", ver, ok)
		}
		if b.ACPVersion != ver || len(b.SHA256) != 64 {
			t.Fatalf("unexpected qualified metadata for %s: %+v", ver, b)
		}
	}

	// 2. Versions below 1.5.20 (including < 1.5.9) and >= 2.0.0 MUST be rejected.
	for _, ver := range []string{"1.5.8", "1.5.9", "1.5.19", "1.5.20-rc.1", "2.0.0-alpha.1", "2.0.0", "3.1.0", "not-semver"} {
		if _, ok := QualifyRelayBuild(fakeBin, makeInit(ver, ACPProtocolVersion, CLIAgentName, goodCaps), nil, nil); ok {
			t.Fatalf("expected agy %q to be rejected by capability/semver qualification", ver)
		}
	}

	// 3. Missing ACP capabilities or wrong protocol version MUST be rejected.
	if _, ok := QualifyRelayBuild(fakeBin, makeInit("1.5.31", 2, CLIAgentName, goodCaps), nil, nil); ok {
		t.Fatal("expected wrong ACP protocolVersion to be rejected")
	}
	if _, ok := QualifyRelayBuild(fakeBin, makeInit("1.5.31", ACPProtocolVersion, CLIAgentName, nil), nil, nil); ok {
		t.Fatal("expected nil agentCapabilities to be rejected")
	}
	if _, ok := QualifyRelayBuild(fakeBin, makeInit("1.5.31", ACPProtocolVersion, CLIAgentName, &ACPAgentCapabilities{}), nil, nil); ok {
		t.Fatal("expected empty agentCapabilities to be rejected")
	}

	// 4. Strict SHA-256 mode (GIAN_AGY_STRICT_SHA256=1) MUST reject unknown hash even for 1.5.31.
	strictEnv := func(k string) string {
		if k == StrictSHA256Env {
			return "1"
		}
		return ""
	}
	if _, ok := QualifyRelayBuild(fakeBin, makeInit("1.5.31", ACPProtocolVersion, CLIAgentName, goodCaps), nil, strictEnv); ok {
		t.Fatal("expected GIAN_AGY_STRICT_SHA256=1 to reject unknown binary SHA-256")
	}
	if _, ok := QualifyRelayBuild(fakeBin, makeInit("1.5.31", ACPProtocolVersion, CLIAgentName, goodCaps), &QualificationConfig{StrictSHA256: true}, nil); ok {
		t.Fatal("expected QualificationConfig.StrictSHA256=true to reject unknown binary SHA-256")
	}

	// 5. Fast-path known SHA-256 MUST still pass even under strict mode.
	digest, err := BinarySHA256(fakeBin)
	if err != nil {
		t.Fatalf("BinarySHA256: %v", err)
	}
	pinnedCfg := &QualificationConfig{
		RelayBuilds: []QualifiedBuild{{
			ArchiveVersion: "1.5.31",
			ACPVersion:     "1.5.31",
			Platform:       currentPlatform(),
			SHA256:         digest,
		}},
		StrictSHA256: true,
	}
	if _, ok := QualifyRelayBuild(fakeBin, makeInit("1.5.31", ACPProtocolVersion, CLIAgentName, goodCaps), pinnedCfg, strictEnv); !ok {
		t.Fatal("expected pinned SHA-256 fast path to succeed under strict mode")
	}
}

func TestAntigravityProxy_AutoUpdatedAgy1531And160RelayAndStrictMode(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()

	// 1. Live proxy initialize + session.create with agy 1.5.31 and 1.6.0 (nil QualificationConfig = production default).
	for _, ver := range []string{"1.5.31", "1.6.0"} {
		t.Run("agy_"+ver+"_relays_mcp", func(t *testing.T) {
			mcpRecord := filepath.Join(t.TempDir(), "mcp.json")
			tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
				maxNative: 8,
				qual:      nil, // production default: no test digest injection
				extraEnv: map[string]string{
					"FAKE_AGY_ACP_VERSION": ver,
					"FAKE_AGY_RECORD_MCP":  mcpRecord,
				},
			})
			initRes := tc.call("1", proxysdk.MethodInitialize, map[string]any{
				"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
				"host":     map[string]any{"name": "gian-test", "version": "0.8.1"},
			})
			caps, _ := initRes["capabilities"].(map[string]any)
			if caps[proxysdk.CapIntegrationMCPStreamable] != float64(1) {
				t.Fatalf("agy %s MUST advertise integration.mcp.streamableHttp, got caps=%v", ver, caps)
			}
			gianURL, _ := gianToolServer(t, greetingBot, 0)
			tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "rel-" + ver,
				"workspace": map[string]any{"cwd": workspace},
				"config":    map[string]any{},
				"hostServices": []map[string]any{{
					"id": "gian", "protocol": "mcp",
					"transport": map[string]any{
						"type":    "streamable-http",
						"url":     gianURL,
						"headers": map[string]any{"Authorization": testValidMCPBearer},
					},
				}},
			})
			rawMCP, err := os.ReadFile(mcpRecord)
			if err != nil {
				t.Fatalf("read recorded mcpServers: %v", err)
			}
			if !strings.Contains(string(rawMCP), "--gian-mcp-stdio") || strings.Contains(string(rawMCP), "Authorization") {
				t.Fatalf("expected stdio relay without bearer leak for agy %s, got: %s", ver, string(rawMCP))
			}
			tc.call("3", proxysdk.MethodShutdown, map[string]any{})
			_ = tc.inW.Close()
			<-exitCh
		})
	}

	// 2. Strict mode env var rejects unpinned agy 1.5.31.
	t.Run("strict_mode_rejects_unpinned_1.5.31", func(t *testing.T) {
		tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
			maxNative: 8,
			qual:      nil,
			extraEnv: map[string]string{
				"FAKE_AGY_ACP_VERSION": "1.5.31",
				StrictSHA256Env:        "1",
			},
		})
		initRes := tc.call("1", proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.1"},
		})
		caps, _ := initRes["capabilities"].(map[string]any)
		if _, ok := caps[proxysdk.CapIntegrationMCPStreamable]; ok {
			t.Fatalf("strict mode MUST NOT advertise integration.mcp.streamableHttp for unpinned hash: %v", caps)
		}
		tc.call("2", proxysdk.MethodShutdown, map[string]any{})
		_ = tc.inW.Close()
		<-exitCh
	})

	// 3. Probe rejects agy < 1.5.9 (1.5.8).
	t.Run("probe_rejects_below_1.5.9", func(t *testing.T) {
		t.Setenv("FAKE_AGY_ACP_VERSION", "1.5.8")
		if _, err := Probe(context.Background(), fakeBin, os.Getenv); err == nil {
			t.Fatal("expected Probe to reject agy 1.5.8 (< 1.5.9)")
		}
	})
}
