package main

import (
	"context"
	"fmt"
	"os"

	"github.com/RichToyo/gian-proxies-go/internal/claude"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func main() {
	if proxysdk.RunSelfTest(os.Args[1:], claude.PluginID, claude.PluginVersion, os.Stdout) {
		return
	}

	if proxysdk.IsRuntimeBootstrap(os.Getenv) {
		pluginID := os.Getenv(proxysdk.PluginIDEnv)
		if pluginID == "" {
			pluginID = claude.PluginID
		}
		err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
			PluginID:      pluginID,
			PluginName:    claude.PluginName,
			PluginVersion: claude.PluginVersion,
			ProcessScope:  proxysdk.ProcessScopeSession,
			Discover: func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) {
				return claude.Discover(ctx, os.Getenv)
			},
			Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
				return claude.Probe(ctx, path, os.Getenv)
			},
			InstallPlan: claude.PlanInstall,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[cc-proxy:bootstrap] %s\n", proxysdk.RedactSensitiveText(err.Error()))
			os.Exit(1)
		}
		return
	}

	parsedArgs := proxysdk.ParseProxyArgs(os.Args[1:])
	binPath := claude.ResolveBinary(parsedArgs, os.Getenv)

	exitCode := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		RecoverOversizedLines: true,

		Tag:            "cc-proxy",
		InstallSignals: true,
		BarrierMethods: map[string]bool{
			proxysdk.MethodInitialize: true,
		},
		PipelinedMethods: map[string]bool{
			proxysdk.MethodCustomizationList:   true,
			proxysdk.MethodCustomizationDetail: true,
			proxysdk.MethodAccountQuotaRead:    true,
			proxysdk.MethodRuntimeDiscover:     true,
			proxysdk.MethodRuntimeProbe:        true,
		},
		OvertakeMethods: map[string]bool{
			proxysdk.MethodInteractionRespond: true,
			proxysdk.MethodTurnInterrupt:      true,
			proxysdk.MethodTurnSteer:          true,
			proxysdk.MethodShutdown:           true,
		},
		LaneKey: proxysdk.ExtractSessionLaneKey,
		CreateHandler: func(emit proxysdk.NotificationSink, _ proxysdk.NotificationSink) (proxysdk.Handler, error) {
			return claude.NewProxy(claude.ProxyOptions{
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
