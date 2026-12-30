package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/RichToyo/gian-proxies-go/internal/grok"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func main() {
	if proxysdk.RunSelfTest(os.Args[1:], grok.PluginID, grok.PluginVersion, os.Stdout) {
		return
	}

	if proxysdk.IsRuntimeBootstrap(os.Getenv) {
		pluginID := os.Getenv(proxysdk.PluginIDEnv)
		if pluginID == "" {
			pluginID = grok.PluginID
		}
		err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
			PluginID:      pluginID,
			PluginName:    grok.PluginName,
			PluginVersion: grok.PluginVersion,
			ProcessScope:  proxysdk.ProcessScopeSession,
			Discover: func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) {
				return grok.Discover(ctx, os.Getenv)
			},
			Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
				return grok.Probe(ctx, path, os.Getenv)
			},
			InstallPlan: grok.PlanInstall,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[grok-proxy:bootstrap] %s\n", proxysdk.RedactSensitiveText(err.Error()))
			os.Exit(1)
		}
		return
	}

	parsedArgs := proxysdk.ParseProxyArgs(os.Args[1:])
	binPath := grok.ResolveBinary(parsedArgs, os.Getenv)
	if binPath == "" || !filepath.IsAbs(binPath) {
		fmt.Fprintln(os.Stderr, "--grok-bin (or GIAN_RUNTIME_BIN / GROK_BIN) must be an absolute managed binary path.")
		os.Exit(1)
	}

	exitCode := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		Tag:                   "grok-proxy",
		InstallSignals:        true,
		RecoverOversizedLines: true,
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
			return grok.NewProxy(grok.ProxyOptions{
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
