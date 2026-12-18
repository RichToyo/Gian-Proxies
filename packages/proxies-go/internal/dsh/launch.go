package dsh

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// BridgeLaunch describes how to spawn the DSH Host child process.
type BridgeLaunch struct {
	BridgeCommand  string
	Args           []string
	ManagedProfile bool
}

// BridgeArgs computes the argument vector handed to the DSH host entry.
func BridgeArgs(argv []string, explicit string, managed bool, getenv func(string) string, proxyEntry string) ([]string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if configured := getenv("GIAN_DSH_HOST_ARGS"); configured != "" {
		trimmed := strings.TrimSpace(configured)
		if !strings.HasPrefix(trimmed, "[") {
			return nil, runtimeUnhealthyError("GIAN_DSH_HOST_ARGS must be a JSON array of strings.")
		}
		var rawElems []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &rawElems); err != nil || rawElems == nil {
			return nil, runtimeUnhealthyError("GIAN_DSH_HOST_ARGS must be a JSON array of strings.")
		}
		parsed := make([]string, 0, len(rawElems))
		for _, elem := range rawElems {
			et := strings.TrimSpace(string(elem))
			if !strings.HasPrefix(et, `"`) {
				return nil, runtimeUnhealthyError("GIAN_DSH_HOST_ARGS must be a JSON array of strings.")
			}
			var s string
			if err := json.Unmarshal(elem, &s); err != nil {
				return nil, runtimeUnhealthyError("GIAN_DSH_HOST_ARGS must be a JSON array of strings.")
			}
			parsed = append(parsed, s)
		}
		return parsed, nil
	}
	var extraArgs []string
	for _, arg := range argv {
		if !strings.HasPrefix(arg, "--") {
			extraArgs = append(extraArgs, arg)
		}
	}
	if explicit != "" {
		return extraArgs, nil
	}
	args := []string{"--profile", GianProfileName(getenv, proxyEntry)}
	if managed {
		args = append(args, "--patch", LaunchPatchPath(getenv, proxyEntry))
	}
	args = append(args, extraArgs...)
	return args, nil
}

// BridgeEnvironment builds the additional environment overrides applied to
// every DSH child process launched by this Proxy.
func BridgeEnvironment(getenv func(string) string) map[string]string {
	return map[string]string{
		"DSH_TELEMETRY_DISABLED": "1",
		"DSH_HOME":               DSHHome(getenv),
	}
}

// ResolveNodeLauncher wraps a JS entrypoint (`.js`/`.mjs`/`.cjs`) with the
// resolved Node binary and `--expose-internals` so Cordis does not attempt to
// dlopen its adhoc-signed addon under hardened macOS runtimes.
func ResolveNodeLauncher(bridgeCommand string, args []string, getenv func(string) string) (string, []string, error) {
	if !isJSScriptPath(bridgeCommand) {
		return bridgeCommand, args, nil
	}
	nodeBin, err := ResolveNodeBinary(getenv)
	if err != nil {
		return "", nil, err
	}
	outArgs := make([]string, 0, len(args)+2)
	outArgs = append(outArgs, "--expose-internals", bridgeCommand)
	outArgs = append(outArgs, args...)
	return nodeBin, outArgs, nil
}

// ParseLaunchArgs resolves the DSH bridge command, args, and whether this proxy
// owns profile management.
func ParseLaunchArgs(argv []string, getenv func(string) string, proxyEntry string) (BridgeLaunch, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var explicit string
	for _, arg := range argv {
		if strings.HasPrefix(arg, "--bridge=") {
			explicit = strings.TrimPrefix(arg, "--bridge=")
			break
		}
	}
	command := getenv("GIAN_DSH_HOST_ENTRY")
	if command == "" {
		command = explicit
	}
	if command == "" {
		command = getenv(proxysdk.RuntimeBinEnv)
	}
	if command == "" {
		command = getenv("DSH_HOST_ENTRY")
	}
	if command == "" {
		return BridgeLaunch{}, runtimeNotFoundError(
			"dsh-proxy requires GIAN_DSH_HOST_ENTRY, GIAN_RUNTIME_BIN, or --bridge=<path> pointing to the DSH host entry.",
		)
	}
	managedProfile := explicit == "" &&
		getenv("GIAN_DSH_HOST_ENTRY") == "" &&
		getenv("GIAN_DSH_HOST_ARGS") == ""

	rawArgs, err := BridgeArgs(argv, explicit, managedProfile, getenv, proxyEntry)
	if err != nil {
		return BridgeLaunch{}, err
	}
	cmd, finalArgs, err := ResolveNodeLauncher(command, rawArgs, getenv)
	if err != nil {
		return BridgeLaunch{}, err
	}
	return BridgeLaunch{
		BridgeCommand:  cmd,
		Args:           finalArgs,
		ManagedProfile: managedProfile,
	}, nil
}

// Scheduling lane sets matching packages/proxies/dsh-proxy/src/cli/lanes.ts.
var (
	OvertakeMethods = map[string]bool{
		proxysdk.MethodInteractionRespond: true,
		proxysdk.MethodTurnInterrupt:      true,
		proxysdk.MethodShutdown:           true,
	}
	BarrierMethods = map[string]bool{
		proxysdk.MethodInitialize: true,
	}
	PipelinedMethods = map[string]bool{
		proxysdk.MethodAccountQuotaRead:    true,
		proxysdk.MethodCatalogList:         true,
		proxysdk.MethodCatalogResolve:      true,
		proxysdk.MethodCustomizationList:   true,
		proxysdk.MethodCustomizationDetail: true,
		proxysdk.MethodRuntimeDiscover:     true,
		proxysdk.MethodRuntimeProbe:        true,
		proxysdk.MethodSessionNativeList:   true,
	}
)

// LaneKey maps a WireRequest to its per-session serialization lane.
func LaneKey(req proxysdk.WireRequest) string {
	var params map[string]any
	if err := json.Unmarshal(req.Params, &params); err != nil || params == nil {
		return ""
	}
	for _, key := range []string{"sessionId", "sourceSessionId", "parentSessionId", "sidechatId"} {
		if req.Method == proxysdk.MethodSessionFork && key == "sessionId" {
			continue
		}
		if (req.Method == proxysdk.MethodSidechatCreate || req.Method == proxysdk.MethodSidechatResume) && key == "sidechatId" {
			continue
		}
		if v, ok := params[key].(string); ok && v != "" {
			return v
		}
	}
	return ""
}
