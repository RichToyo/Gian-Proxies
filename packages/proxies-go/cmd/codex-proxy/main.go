package main

import (
	"context"
	"fmt"
	"os"

	"github.com/RichToyo/gian-proxies-go/internal/codex"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func main() {
	if proxysdk.RunSelfTest(os.Args[1:], codex.PluginID, codex.PluginVersion, os.Stdout) {
		return
	}

	codex.ApplyAgentHome()

	if proxysdk.IsRuntimeBootstrap(os.Getenv) {
		pluginID := os.Getenv(proxysdk.PluginIDEnv)
		if pluginID == "" {
			pluginID = codex.PluginID
		}
		err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
			PluginID:      pluginID,
			PluginName:    codex.PluginName,
			PluginVersion: codex.PluginVersion,
			ProcessScope:  proxysdk.ProcessScopeShared,
			Discover: func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) {
				return codex.Discover(ctx, os.Getenv)
			},
			Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
				return codex.Probe(ctx, path, os.Getenv)
			},
			InstallPlan: codex.PlanInstall,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[codex-proxy:bootstrap] %s\n", proxysdk.RedactSensitiveText(err.Error()))
			os.Exit(1)
		}
		return
	}

	parsedArgs := proxysdk.ParseProxyArgs(os.Args[1:])
	binPath := codex.ResolveCodexBinary(parsedArgs, os.Getenv)

	exitCode := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		RecoverOversizedLines: true,

		Tag:            "codex-proxy",
		InstallSignals: true,
		BarrierMethods: map[string]bool{
			proxysdk.MethodInitialize: true,
		},
		PipelinedMethods: map[string]bool{
			proxysdk.MethodCustomizationList:   true,
			proxysdk.MethodCustomizationDetail: true,
			proxysdk.MethodCatalogList:         true,
			proxysdk.MethodSessionNativeList:   true,
			proxysdk.MethodAccountQuotaRead:    true,
			proxysdk.MethodRuntimeDiscover:     true,
			proxysdk.MethodRuntimeProbe:        true,
		},
		OvertakeMethods: map[string]bool{
			proxysdk.MethodInteractionRespond: true,
			proxysdk.MethodTurnInterrupt:      true,
			proxysdk.MethodShutdown:           true,
		},
		LaneKey: proxysdk.ExtractSessionLaneKey,
		CreateHandler: func(emit proxysdk.NotificationSink, _ proxysdk.NotificationSink) (proxysdk.Handler, error) {
			return codex.NewProxy(codex.ProxyOptions{
				BinaryPath: binPath,
				DataDir:    os.Getenv(proxysdk.PluginDataDirEnv),
				Env:        os.Environ(),
				Getenv:     os.Getenv,
				Emit:       emit,
			})
		},
	})
	os.Exit(exitCode)
}
