package proxysdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

// ParseProxyArgs parses --key value and bare --flag arguments, ignoring
// positional arguments, matching @gian/proxy-kit parseProxyArgs.
func ParseProxyArgs(argv []string) map[string]string {
	out := make(map[string]string)
	for i := 0; i < len(argv); i++ {
		cur := argv[i]
		if !strings.HasPrefix(cur, "--") {
			continue
		}
		key := strings.TrimPrefix(cur, "--")
		if eq := strings.IndexByte(key, '='); eq >= 0 {
			out[key[:eq]] = key[eq+1:]
			continue
		}
		if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") {
			out[key] = argv[i+1]
			i++
			continue
		}
		out[key] = "true"
	}
	return out
}

// RunSelfTest answers --self-test with the Manifest v4 identity NDJSON line.
// Returns true if --self-test was present and handled.
func RunSelfTest(argv []string, pluginID, pluginVersion string, out io.Writer) bool {
	if !slices.Contains(argv, "--self-test") {
		return false
	}
	if out == nil {
		out = os.Stdout
	}
	payload, _ := MarshalCompactJSON(struct {
		SchemaVersion int    `json:"schemaVersion"`
		ID            string `json:"id"`
		PluginVersion string `json:"pluginVersion"`
		OK            bool   `json:"ok"`
	}{
		SchemaVersion: 4,
		ID:            pluginID,
		PluginVersion: pluginVersion,
		OK:            true,
	})
	_, _ = out.Write(append(payload, '\n'))
	return true
}

// IsRuntimeBootstrap reports whether GIAN_RUNTIME_BOOTSTRAP=1 is active.
func IsRuntimeBootstrap(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	return getenv(RuntimeBootstrapEnv) == RuntimeBootstrapValue
}

// RuntimeBootstrapConfig configures the 2.2-only runtime bootstrap server.
type RuntimeBootstrapConfig struct {
	PluginID      string
	PluginName    string
	PluginVersion string
	ProcessScope  string
	Discover      func(ctx context.Context) (RuntimeDiscoverResult, error)
	Probe         func(ctx context.Context, path string) (RuntimeProbeResult, error)
	InstallPlan   func(ctx context.Context, params RuntimeInstallPlanParams) (RuntimeInstallPlanResult, error)
	Input         io.Reader
	Output        io.Writer
}

// ServeRuntimeBootstrap runs the minimal gian.proxy/2.2 bootstrap stdio loop
// without starting any vendor CLI runtime or session store.
func ServeRuntimeBootstrap(ctx context.Context, cfg RuntimeBootstrapConfig) error {
	in := cfg.Input
	if in == nil {
		in = os.Stdin
	}
	out := cfg.Output
	if out == nil {
		out = os.Stdout
	}
	reader := NewFrameReader(in, MaxNDJSONLineBytes)
	writer := NewFrameWriter(out, MaxNDJSONLineBytes, func(err error) JSONRPCErrorObject {
		var wireErr *WireRequestError
		if errors.As(err, &wireErr) {
			return JSONRPCErrorObject{Code: wireErr.Code, Message: RedactSensitiveText(wireErr.Message)}
		}
		var bErr *BoundedCommandError
		if errors.As(err, &bErr) {
			msg := bErr.Message
			if trimmed := strings.TrimSpace(bErr.Stderr); trimmed != "" {
				if len(trimmed) > 2048 {
					trimmed = TruncateUTF8Bytes(trimmed, 2048)
				}
				msg = msg + ": " + trimmed
			}
			return JSONRPCErrorObject{Code: CodeInternalError, Message: RedactSensitiveText(msg)}
		}
		return JSONRPCErrorObject{Code: CodeInternalError, Message: RedactSensitiveText(err.Error())}
	})

	initialized := false
	for {
		line, err := reader.ReadLine()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			_ = writer.WriteError(nil, err)
			return err
		}
		if strings.TrimSpace(line) == "" {
			continue
		}

		req, parseErr := ParseWireRequest(line)
		if parseErr != nil {
			id := RecoverRequestID(line)
			_ = writer.WriteError(id, parseErr)
			continue
		}

		switch req.Method {
		case MethodInitialize:
			var params InitializeParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				_ = writer.WriteError(&req.ID, &WireRequestError{Code: CodeInvalidParams, Message: "Invalid initialize params."})
				continue
			}
			if !slices.Contains(params.Protocol.Versions, ProtocolV22) {
				_ = writer.WriteError(&req.ID, &WireRequestError{Code: CodeInvalidParams, Message: "Runtime bootstrap requires gian.proxy/2.2."})
				continue
			}
			initialized = true
			caps := map[string]int{
				CapRuntimeDiscover: 1,
				CapRuntimeProbe:    1,
			}
			if cfg.InstallPlan != nil {
				caps[CapRuntimeInstallPlan] = 1
			}
			_ = writer.WriteResult(req.ID, InitializeResult{
				Protocol: ProtocolNegotiated{Name: ProtocolName, Version: ProtocolV22},
				Plugin: PluginIdentity{
					ID:      cfg.PluginID,
					Name:    cfg.PluginName,
					Version: cfg.PluginVersion,
				},
				Process:      ProcessDescriptor{Scope: cfg.ProcessScope},
				Capabilities: caps,
			})

		default:
			if !initialized {
				_ = writer.WriteError(&req.ID, &WireRequestError{Code: CodeInvalidRequest, Message: "initialize must be first."})
				continue
			}
			switch req.Method {
			case MethodCatalogList:
				_ = writer.WriteResult(req.ID, CatalogResult{
					CatalogRevision: "runtime-bootstrap",
					Input:           []InputDescriptor{{Type: "text"}},
					ConfigOptions:   []ConfigOption{},
					SpecialCatalogs: &SpecialCatalogs{},
					SlashCommands:   []SlashCommand{},
				})
			case MethodRuntimeDiscover:
				res, err := cfg.Discover(ctx)
				if err != nil {
					_ = writer.WriteError(&req.ID, err)
				} else {
					_ = writer.WriteResult(req.ID, res)
				}
			case MethodRuntimeProbe:
				var params RuntimeProbeParams
				if err := json.Unmarshal(req.Params, &params); err != nil || params.Path == "" {
					_ = writer.WriteError(&req.ID, &WireRequestError{Code: CodeInvalidParams, Message: "Invalid runtime.probe params."})
					continue
				}
				res, err := cfg.Probe(ctx, params.Path)
				if err != nil {
					_ = writer.WriteError(&req.ID, err)
				} else {
					_ = writer.WriteResult(req.ID, res)
				}
			case MethodRuntimeInstallPlan:
				if cfg.InstallPlan == nil {
					_ = writer.WriteError(&req.ID, &WireRequestError{Code: CodeMethodNotFound, Message: "runtime.install.plan is not available during Runtime bootstrap."})
					continue
				}
				var params RuntimeInstallPlanParams
				if err := json.Unmarshal(req.Params, &params); err != nil {
					_ = writer.WriteError(&req.ID, &WireRequestError{Code: CodeInvalidParams, Message: "Invalid Runtime installation plan request."})
					continue
				}
				res, err := cfg.InstallPlan(ctx, params)
				if err != nil {
					_ = writer.WriteError(&req.ID, err)
				} else {
					_ = writer.WriteResult(req.ID, res)
				}
			case MethodShutdown:
				_ = writer.WriteResult(req.ID, OKResult{OK: true})
				return nil
			default:
				_ = writer.WriteError(&req.ID, &WireRequestError{
					Code:    CodeMethodNotFound,
					Message: fmt.Sprintf("%s is not available during Runtime bootstrap.", req.Method),
				})
			}
		}
	}
}

// RuntimeInstallRecipe defines a closed content-addressed runtime install recipe.
type RuntimeInstallRecipe struct {
	RuntimeID         string
	Kind              string // "managed" | "external-app"
	Format            string // "raw" | "tar.gz"
	EntryRelativePath string
	LegacyDirectories func(version string) []string
}

var (
	installComponentRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	installDigestRe    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	validPlatforms     = map[string]bool{
		"darwin-arm64": true,
		"darwin-x64":   true,
		"linux-arm64":  true,
		"linux-x64":    true,
		"win32-x64":    true,
	}
)

// PlanRuntimeInstall validates params against recipe and produces the canonical
// content-addressed RuntimeInstallPlanResult.
func PlanRuntimeInstall(recipe RuntimeInstallRecipe, params RuntimeInstallPlanParams) (RuntimeInstallPlanResult, error) {
	if params.InstallerVersion != 1 ||
		!installComponentRe.MatchString(params.RuntimeID) ||
		!installComponentRe.MatchString(params.Version) ||
		!installDigestRe.MatchString(params.ArtifactSHA256) ||
		!validPlatforms[params.Platform] {
		return RuntimeInstallPlanResult{}, &WireRequestError{
			Code:    CodeInvalidParams,
			Message: "Invalid Runtime installation plan request.",
		}
	}
	if params.RuntimeID != recipe.RuntimeID || params.Distribution.Kind != recipe.Kind {
		return RuntimeInstallPlanResult{}, fmt.Errorf("Runtime installation recipe does not match the certified distribution.")
	}
	if params.Distribution.Kind == "external-app" {
		if params.Distribution.EntryPath == "" || !strings.HasPrefix(params.Distribution.EntryPath, "/") {
			return RuntimeInstallPlanResult{}, &WireRequestError{Code: CodeInvalidParams, Message: "Invalid external-app entryPath."}
		}
		return RuntimeInstallPlanResult{
			InstallerVersion: 1,
			RuntimeID:        params.RuntimeID,
			Version:          params.Version,
			ArtifactSHA256:   params.ArtifactSHA256,
			Operation: RuntimeInstallOperation{
				Kind:      "external-app",
				EntryPath: params.Distribution.EntryPath,
			},
		}, nil
	}
	if params.Distribution.Format != recipe.Format || params.Distribution.EntryRelativePath != recipe.EntryRelativePath {
		return RuntimeInstallPlanResult{}, fmt.Errorf("Runtime artifact layout is not supported by this Proxy version.")
	}
	candidates := []string{}
	if recipe.LegacyDirectories != nil {
		if dirs := recipe.LegacyDirectories(params.Version); len(dirs) > 0 {
			candidates = append(candidates, dirs...)
		}
	}
	return RuntimeInstallPlanResult{
		InstallerVersion: 1,
		RuntimeID:        params.RuntimeID,
		Version:          params.Version,
		ArtifactSHA256:   params.ArtifactSHA256,
		Operation: RuntimeInstallOperation{
			Kind:              "managed",
			Directory:         fmt.Sprintf("%s/%s/%s", params.RuntimeID, params.Version, params.ArtifactSHA256),
			Candidates:        candidates,
			Format:            params.Distribution.Format,
			EntryRelativePath: params.Distribution.EntryRelativePath,
		},
	}, nil
}
