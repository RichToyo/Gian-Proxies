package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/RichToyo/gian-proxies-go/internal/kimi"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func main() {
	if proxysdk.RunSelfTest(os.Args[1:], kimi.PluginID, kimi.PluginVersion, os.Stdout) {
		return
	}

	kimi.ApplyAgentHome()

	if proxysdk.IsRuntimeBootstrap(os.Getenv) {
		pluginID := os.Getenv(proxysdk.PluginIDEnv)
		if pluginID == "" {
			pluginID = kimi.PluginID
		}
		err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
			PluginID:      pluginID,
			PluginName:    kimi.PluginName,
			PluginVersion: kimi.PluginVersion,
			ProcessScope:  proxysdk.ProcessScopeShared,
			Discover: func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) {
				return kimi.Discover(ctx, os.Getenv)
			},
			Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
				return kimi.Probe(ctx, path, os.Getenv)
			},
			InstallPlan: kimi.PlanInstall,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[kimi-proxy:bootstrap] %s\n", proxysdk.RedactSensitiveText(err.Error()))
			os.Exit(1)
		}
		return
	}

	parsedArgs := proxysdk.ParseProxyArgs(os.Args[1:])
	binPath := kimi.ResolveBinary(parsedArgs, os.Getenv)
	if binPath == "" || !filepath.IsAbs(binPath) {
		fmt.Fprintln(os.Stderr, "--kimi-bin (or GIAN_RUNTIME_BIN / KIMI_BIN) must be an absolute managed binary path.")
		os.Exit(1)
	}

	exitCode := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		RecoverOversizedLines: true,

		Tag:            "kimi-proxy",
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
			proxysdk.MethodShutdown:           true,
		},
		LaneKey: proxysdk.ExtractSessionLaneKey,
		CreateHandler: func(emit proxysdk.NotificationSink, _ proxysdk.NotificationSink) (proxysdk.Handler, error) {
			return kimi.NewProxy(kimi.ProxyOptions{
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
