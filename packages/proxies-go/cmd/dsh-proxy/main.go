package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/RichToyo/gian-proxies-go/internal/dsh"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func main() {
	if proxysdk.RunSelfTest(os.Args[1:], dsh.PluginID, dsh.PluginVersion, os.Stdout) {
		return
	}

	if proxysdk.IsRuntimeBootstrap(os.Getenv) {
		pluginID := os.Getenv(proxysdk.PluginIDEnv)
		if pluginID == "" {
			pluginID = dsh.PluginID
		}
		err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
			PluginID:      pluginID,
			PluginName:    dsh.PluginName,
			PluginVersion: dsh.PluginVersion,
			ProcessScope:  proxysdk.ProcessScopeShared,
			Discover: func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) {
				return dsh.Discover(ctx, os.Getenv)
			},
			Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
				return dsh.Probe(ctx, path, os.Getenv)
			},
			InstallPlan: dsh.PlanInstall,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[dsh-proxy:bootstrap] %s\n", proxysdk.RedactSensitiveText(err.Error()))
			os.Exit(1)
		}
		return
	}

	exePath, _ := os.Executable()
	var (
		bridge    dsh.BridgeTransport
		bridgeCli *dsh.BridgeClient
		launchErr error
	)
	launch, err := dsh.ParseLaunchArgs(os.Args[1:], os.Getenv, exePath)
	if err != nil {
		launchErr = err
	} else {
		if launch.ManagedProfile {
			profile, perr := dsh.EnsureGianProfile(os.Getenv, exePath)
			if perr != nil {
				launchErr = perr
			} else if len(profile.Actions) > 0 {
				fmt.Fprintf(os.Stderr, "[dsh-proxy] gian profile %s at %s\n", strings.Join(profile.Actions, ", "), profile.ProfileDir)
			}
		}
		if launchErr == nil {
			bridgeCli = dsh.NewBridgeClient(dsh.BridgeClientOptions{
				Command: launch.BridgeCommand,
				Args:    launch.Args,
				Env:     dsh.BridgeEnvironment(os.Getenv),
			})
			bridgeCli.StartAsync()
			bridge = bridgeCli
		}
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		if bridgeCli != nil {
			_ = bridgeCli.Stop()
		}
	}()

	exitCode := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		RecoverOversizedLines: true,

		Tag:              "dsh-proxy",
		ErrorMapper:      dsh.ErrorMapper,
		InstallSignals:   true,
		BarrierMethods:   dsh.BarrierMethods,
		PipelinedMethods: dsh.PipelinedMethods,
		OvertakeMethods:  dsh.OvertakeMethods,
		LaneKey:          dsh.LaneKey,
		CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
			return dsh.NewProxy(dsh.ProxyOptions{
				Bridge:         bridge,
				LaunchError:    launchErr,
				PluginVersion:  dsh.PluginVersion,
				HostBindingKey: os.Getenv(proxysdk.HostBindingKeyEnv),
				DSHHome:        dsh.DSHHome(os.Getenv),
				DataDir:        os.Getenv(proxysdk.PluginDataDirEnv),
				Getenv:         os.Getenv,
				Emit:           emitImmediate,
			})
		},
	})
	signal.Stop(sigCh)
	os.Exit(exitCode)
}
