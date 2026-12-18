package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/zcode"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func idleTimeoutFromEnv() (time.Duration, bool) {
	raw := strings.TrimSpace(os.Getenv("GIAN_ZCODE_IDLE_TIMEOUT_MS"))
	if raw == "" {
		return zcode.DefaultIdleTimeout, false
	}
	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms < 0 {
		return zcode.DefaultIdleTimeout, false
	}
	if ms == 0 {
		return 0, true
	}
	return time.Duration(ms) * time.Millisecond, false
}

func main() {
	if proxysdk.RunSelfTest(os.Args[1:], zcode.PluginID, zcode.PluginVersion, os.Stdout) {
		return
	}

	if proxysdk.IsRuntimeBootstrap(os.Getenv) {
		pluginID := os.Getenv(proxysdk.PluginIDEnv)
		if pluginID == "" {
			pluginID = zcode.PluginID
		}
		err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
			PluginID:      pluginID,
			PluginName:    zcode.PluginName,
			PluginVersion: zcode.PluginVersion,
			ProcessScope:  proxysdk.ProcessScopeShared,
			Discover: func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) {
				return zcode.Discover(ctx, os.Getenv)
			},
			Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
				return zcode.Probe(ctx, path, os.Getenv)
			},
			InstallPlan: zcode.PlanInstall,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[zcode-proxy:bootstrap] %s\n", proxysdk.RedactSensitiveText(err.Error()))
			os.Exit(1)
		}
		return
	}

	runtimeBin := os.Getenv(proxysdk.RuntimeBinEnv)
	if runtimeBin == "" {
		fmt.Fprintln(os.Stderr, "[zcode-proxy] zcode-proxy requires GIAN_RUNTIME_BIN pointing at the managed ZCode CLI entry.")
		os.Exit(1)
	}
	if pid := os.Getenv(proxysdk.PluginIDEnv); pid != "" && pid != zcode.PluginID {
		fmt.Fprintf(os.Stderr, "[zcode-proxy] zcode-proxy expects plugin id %s, received %s.\n", zcode.PluginID, pid)
		os.Exit(1)
	}

	absBin, err := filepath.Abs(runtimeBin)
	if err == nil {
		if zcode.LocateBuiltinProviderConfig(absBin) == "" {
			cands := zcode.BuiltinProviderConfigCandidates(absBin)
			fmt.Fprintf(os.Stderr,
				"[zcode-proxy:runtime] builtin provider config not found (checked %s, %s); reinstall the complete certified ZCode CLI Runtime package.\n",
				cands[0], cands[1],
			)
		}
	}

	dataDir := os.Getenv(proxysdk.PluginDataDirEnv)
	catalogWorkspace := dataDir
	if catalogWorkspace == "" {
		catalogWorkspace = os.TempDir()
	}
	idleTimeout, disableIdle := idleTimeoutFromEnv()
	var interruptDeadline time.Duration
	if raw := strings.TrimSpace(os.Getenv("GIAN_ZCODE_INTERRUPT_DEADLINE_MS")); raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 {
			interruptDeadline = time.Duration(ms) * time.Millisecond
		}
	}

	exitCode := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		Tag:             "zcode-proxy",
		ErrorMapper:     zcode.ErrorMapper,
		InstallSignals:  true,
		BarrierMethods:  zcode.BarrierMethods,
		OvertakeMethods: zcode.OvertakeMethods,
		LaneKey:         zcode.LaneKey,
		CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
			svc := zcode.NewSharedService(zcode.SharedServiceOptions{
				RuntimeBin:         runtimeBin,
				DataDir:            dataDir,
				CatalogWorkspace:   catalogWorkspace,
				InteractionEnabled: os.Getenv("GIAN_ZCODE_DISABLE_INTERACTION") != "1",
				Env:                zcode.BuildAppServerEnvironment(os.Environ(), os.Getenv("HOME"), os.TempDir()),
				Getenv:             os.Getenv,
				IdleTimeout:        idleTimeout,
				DisableIdleParking: disableIdle,
				InterruptDeadline:  interruptDeadline,
				OnStderr: func(_ string, line string) {
					fmt.Fprintf(os.Stderr, "[zcode-proxy:app-server] %s\n", line)
				},
				OnDiagnostic: func(_ string, info map[string]any) {
					b, _ := json.Marshal(info)
					fmt.Fprintf(os.Stderr, "[zcode-proxy:inner] %s\n", string(b))
				},
				Emit: emitImmediate,
			})
			return svc, nil
		},
	})
	os.Exit(exitCode)
}
