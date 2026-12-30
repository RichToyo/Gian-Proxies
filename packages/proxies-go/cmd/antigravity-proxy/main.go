package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/RichToyo/gian-proxies-go/internal/antigravity"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func buildProxyQualification(getenv func(string) string) *antigravity.QualificationConfig {
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv("GIAN_AGY_SUBSCRIPTION_ONLY") == "1" {
		// Isolated 1.5.27+ relays were not qualified with the separate
		// subscription-only launch mode; restrict relay builds to the
		// audited subscription-only build (matching TS spawn.ts).
		return &antigravity.QualificationConfig{
			RelayBuilds:  []antigravity.QualifiedBuild{antigravity.DefaultSubscriptionOnlyBuild},
			StrictSHA256: true,
		}
	}
	if getenv(antigravity.StrictSHA256Env) == "1" {
		return &antigravity.QualificationConfig{
			StrictSHA256: true,
		}
	}
	return nil
}

func runAuthenticate(binPath string) error {
	client := antigravity.NewACPClient(antigravity.ACPClientOptions{BinaryPath: binPath})
	defer func() { _ = client.Stop() }()
	if _, err := client.EnsureStarted(context.Background()); err != nil {
		return err
	}
	if _, err := client.Call(context.Background(), "authenticate", map[string]any{"methodId": "oauth-personal"}, 0); err != nil {
		return err
	}
	out, _ := json.Marshal(map[string]any{"ok": true, "authentication": "oauth-personal"})
	_, _ = os.Stdout.Write(append(out, '\n'))
	return nil
}

func main() {
	parsedArgs := proxysdk.ParseProxyArgs(os.Args[1:])

	if parsedArgs["gian-mcp-stdio"] == "true" {
		if err := antigravity.RunStdioHelper(); err != nil {
			os.Exit(1)
		}
		return
	}

	if proxysdk.RunSelfTest(os.Args[1:], antigravity.PluginID, antigravity.PluginVersion, os.Stdout) {
		return
	}

	if proxysdk.IsRuntimeBootstrap(os.Getenv) {
		if parsedArgs["authenticate"] == "true" {
			fmt.Fprintln(os.Stderr, "Authentication is not a bootstrap operation.")
			os.Exit(1)
		}
		err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
			PluginID:      antigravity.PluginID,
			PluginName:    antigravity.PluginName,
			PluginVersion: antigravity.PluginVersion,
			ProcessScope:  proxysdk.ProcessScopeShared,
			Discover: func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) {
				return antigravity.Discover(ctx, os.Getenv)
			},
			Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
				return antigravity.Probe(ctx, path, os.Getenv)
			},
			InstallPlan: antigravity.PlanInstall,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "Antigravity Proxy bootstrap failed.")
			os.Exit(1)
		}
		return
	}

	binPath := antigravity.ResolveBinary(parsedArgs, os.Getenv)
	if binPath == "" || !filepath.IsAbs(binPath) {
		fmt.Fprintln(os.Stderr, "An absolute Antigravity runtime path is required.")
		os.Exit(1)
	}

	if parsedArgs["authenticate"] == "true" {
		if err := runAuthenticate(binPath); err != nil {
			fmt.Fprintln(os.Stderr, "Antigravity authentication failed.")
			os.Exit(1)
		}
		return
	}

	dataDir := os.Getenv(proxysdk.PluginDataDirEnv)
	if antigravity.IsCLIBinary(binPath) && dataDir != "" && filepath.IsAbs(dataDir) {
		agyCWD := filepath.Join(dataDir, "agy-cwd")
		if err := os.MkdirAll(agyCWD, 0o700); err == nil {
			_ = os.Chdir(agyCWD)
		}
	}

	exitCode := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		RecoverOversizedLines: true,

		Tag:            "antigravity-proxy",
		InstallSignals: true,
		BarrierMethods: map[string]bool{
			proxysdk.MethodInitialize: true,
		},
		PipelinedMethods: map[string]bool{
			proxysdk.MethodRuntimeDiscover:    true,
			proxysdk.MethodRuntimeProbe:       true,
			proxysdk.MethodRuntimeInstallPlan: true,
		},
		OvertakeMethods: map[string]bool{
			proxysdk.MethodInteractionRespond: true,
			proxysdk.MethodTurnInterrupt:      true,
			proxysdk.MethodShutdown:           true,
		},
		LaneKey: func(req proxysdk.WireRequest) string {
			if req.Method == proxysdk.MethodAccountQuotaRead {
				return "__quota__"
			}
			if key := proxysdk.ExtractSessionLaneKey(req); key != "" {
				return key
			}
			if req.Method == proxysdk.MethodCatalogList || req.Method == proxysdk.MethodCatalogResolve {
				return "__catalog__"
			}
			return ""
		},
		CreateHandler: func(emit proxysdk.NotificationSink, _ proxysdk.NotificationSink) (proxysdk.Handler, error) {
			return antigravity.NewProxy(antigravity.ProxyOptions{
				BinaryPath:    binPath,
				DataDir:       dataDir,
				Qualification: buildProxyQualification(os.Getenv),
				Env:           os.Environ(),
				Getenv:        os.Getenv,
				Emit:          emit,
			})
		},
	})
	os.Exit(exitCode)
}
