package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/RichToyo/gian-proxies-go/internal/minimax"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func main() {
	if proxysdk.RunSelfTest(os.Args[1:], minimax.PluginID, minimax.PluginVersion, os.Stdout) {
		return
	}

	if proxysdk.IsRuntimeBootstrap(os.Getenv) {
		err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
			PluginID:      minimax.PluginID,
			PluginName:    minimax.PluginName,
			PluginVersion: minimax.PluginVersion,
			ProcessScope:  proxysdk.ProcessScopeSession,
			Discover: func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) {
				return minimax.Discover(ctx, os.Getenv)
			},
			Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
				return minimax.Probe(ctx, path, os.Getenv)
			},
			InstallPlan: minimax.PlanInstall,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[minimax-proxy:bootstrap] %s\n", proxysdk.RedactSensitiveText(err.Error()))
			os.Exit(1)
		}
		return
	}

	parsedArgs := proxysdk.ParseProxyArgs(os.Args[1:])
	binPath := minimax.ResolveBinary(parsedArgs, os.Getenv)
	if binPath == "" || !filepath.IsAbs(binPath) {
		fmt.Fprintln(os.Stderr, "--mcode-bin (or GIAN_RUNTIME_BIN / MCODE_BIN) must be an absolute managed binary path.")
		os.Exit(1)
	}

	exitCode := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		Tag:                   "minimax-proxy",
		InstallSignals:        true,
		RecoverOversizedLines: true,
		BarrierMethods: map[string]bool{
			proxysdk.MethodInitialize: true,
		},
		OvertakeMethods: map[string]bool{
			proxysdk.MethodInteractionRespond: true,
			proxysdk.MethodTurnInterrupt:      true,
			proxysdk.MethodTurnSteer:          true,
			proxysdk.MethodShutdown:           true,
		},
		LaneKey: proxysdk.ExtractSessionLaneKey,
		CreateHandler: func(emit proxysdk.NotificationSink, _ proxysdk.NotificationSink) (proxysdk.Handler, error) {
			return minimax.NewProxy(binPath, emit), nil
		},
	})
	os.Exit(exitCode)
}
