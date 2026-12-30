package main

import (
	"context"
	"fmt"
	"os"

	"github.com/RichToyo/gian-proxies-go/internal/pi"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func main() {
	args := os.Args[1:]
	if sdk.RunSelfTest(args, pi.PluginID, pi.PluginVersion, os.Stdout) {
		return
	}
	ctx := context.Background()
	if sdk.IsRuntimeBootstrap(os.Getenv) {
		if err := sdk.ServeRuntimeBootstrap(ctx, sdk.RuntimeBootstrapConfig{
			PluginID: pi.PluginID, PluginName: "Pi", PluginVersion: pi.PluginVersion, ProcessScope: sdk.ProcessScopeSession,
			Discover: pi.Discover, Probe: pi.Probe, InstallPlan: pi.InstallPlan,
		}); err != nil {
			fmt.Fprintln(os.Stderr, sdk.RedactSensitiveText(err.Error()))
			os.Exit(1)
		}
		return
	}
	rt, err := pi.ResolveBinary(ctx, sdk.ParseProxyArgs(args)["pi-bin"])
	if err != nil {
		fmt.Fprintln(os.Stderr, sdk.RedactSensitiveText(err.Error()))
		os.Exit(1)
	}
	// Session scope: serialize Host requests. Prompt completion and Pi events
	// never occupy this lane, so dialogs can be answered before prompt acceptance.
	os.Exit(sdk.RunServer(ctx, sdk.ServerOptions{
		Tag: "pi-proxy", InstallSignals: true, RecoverOversizedLines: true,
		CreateHandler: func(emit, _ sdk.NotificationSink) (sdk.Handler, error) { return pi.NewProxy(rt, emit), nil },
	}))
}
