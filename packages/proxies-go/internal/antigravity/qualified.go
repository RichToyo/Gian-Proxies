package antigravity

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// StrictSHA256Env opts into hash-only relay qualification (disabling capability/SemVer fallback).
	StrictSHA256Env = "GIAN_AGY_STRICT_SHA256"
	// RelayMinVersion is the minimum agy ACP SemVer qualified for stdio MCP relay.
	RelayMinVersion = "1.5.20"
	// RelayMaxMajorExclusive caps capability-based qualification below major version 2.
	RelayMaxMajorExclusive = 2
)

// QualifiedBuild represents a SHA-256-pinned agy CLI build certified for
// scoped Gian stdio relay or subscription-only launch (matching qualified-agy.json).
type QualifiedBuild struct {
	ArchiveVersion string
	ACPVersion     string
	Platform       string
	SHA256         string
	QualifiedOn    string
}

const (
	Agy1527Digest = "55432efe2bd326182fcdba1d7492a31e2e5b10ce8282beee6e3951e25131ffd3"
	Agy1528Digest = "c3d7830aea80434d3be632b5a8a11e47bb3f765856c2aa010bc4f9f775eebac2"
	Agy1529Digest = "73515a20ad4c9902aabf1bb2198099eaf1d9b5d96b700c96d16dbc166a1093a4"
	Agy1530Digest = "7cd27f5a70f4ac8987f71f63bd46cea9be4eb02eb7782495dce665c7b37adc11"
	Agy1531Digest = "e130e3cffb6889ae5ecde7e156f88d1cad228d453c9ee1992970f64865998dd8"
	Agy1532Digest = "1eb7aa7b5e2129b4a4996fef0f45466c6e371a3745833c6e1a222c8116b4c2c5"
	Agy161Digest  = "dac8e7543ff4327494157505beac2f0ceb9f4f36c8a2040a7508da451c3c202f"
	Agy164Digest  = "13582618a5470511c1fdecfb77f725757076785defb807e6803a06413e43f926"
	Agy166Digest  = "af5cb9c6a6a336a42dbaa3333a123dafc7f2bfc2403c030a88a95295007057fc"
	Agy167Digest  = "dc6d00ab3927a299eb2acaab8495966a5546b2b03301f11f4ef174e44ce16aa5"
)

// DefaultRelayQualifiedBuilds extends qualified-agy.json with ACP-probed CLI binaries.
var DefaultRelayQualifiedBuilds = []QualifiedBuild{
	{ArchiveVersion: "1.5.20", ACPVersion: "1.5.21", Platform: "darwin-arm64", SHA256: "fcfb9a1f8858539d5614be91dd7466becaeeb7df48ef046c6bfa13594478c905", QualifiedOn: "2026-12-01"},
	{ArchiveVersion: "1.5.24", ACPVersion: "1.5.24", Platform: "darwin-arm64", SHA256: "2a55687111c4328a8bcc21357c89f830f4af594a7e69925024f2b0fe7538c0f9", QualifiedOn: "2026-12-06"},
	{ArchiveVersion: "1.5.27", ACPVersion: "1.5.27", Platform: "darwin-arm64", SHA256: Agy1527Digest, QualifiedOn: "2026-12-10"},
	{ArchiveVersion: "1.5.28", ACPVersion: "1.5.28", Platform: "darwin-arm64", SHA256: Agy1528Digest, QualifiedOn: "2026-12-11"},
	{ArchiveVersion: "1.5.29", ACPVersion: "1.5.29", Platform: "darwin-arm64", SHA256: Agy1529Digest, QualifiedOn: "2026-12-11"},
	{ArchiveVersion: "1.5.30", ACPVersion: "1.5.30", Platform: "darwin-arm64", SHA256: Agy1530Digest, QualifiedOn: "2026-12-13"},
	{ArchiveVersion: "1.5.31", ACPVersion: "1.5.31", Platform: "darwin-arm64", SHA256: Agy1531Digest, QualifiedOn: "2026-12-17"},
	{ArchiveVersion: "1.5.32", ACPVersion: "1.5.32", Platform: "darwin-arm64", SHA256: Agy1532Digest, QualifiedOn: "2026-12-17"},
	{ArchiveVersion: "1.6.1", ACPVersion: "1.6.1", Platform: "darwin-arm64", SHA256: Agy161Digest, QualifiedOn: "2026-12-22"},
	{ArchiveVersion: "1.6.4", ACPVersion: "1.6.4", Platform: "darwin-arm64", SHA256: Agy164Digest, QualifiedOn: "2026-12-24"},
	{ArchiveVersion: "1.6.6", ACPVersion: "1.6.6", Platform: "darwin-arm64", SHA256: Agy166Digest, QualifiedOn: "2026-12-30"},
	{ArchiveVersion: "1.6.7", ACPVersion: "1.6.7", Platform: "darwin-arm64", SHA256: Agy167Digest, QualifiedOn: "2027-01-01"},
}

// DefaultSubscriptionOnlyBuild is the baseline audited subscription-only build.
var DefaultSubscriptionOnlyBuild = QualifiedBuild{
	ArchiveVersion: "1.5.20",
	ACPVersion:     "1.5.21",
	Platform:       "darwin-arm64",
	SHA256:         "fcfb9a1f8858539d5614be91dd7466becaeeb7df48ef046c6bfa13594478c905",
}

// DefaultIsolatedWorkerDigests lists qualified agy builds supporting
// `--process-per-session` with isolated config/app-data dirs.
var DefaultIsolatedWorkerDigests = map[string]bool{
	Agy1527Digest: true,
	Agy1528Digest: true,
	Agy1529Digest: true,
	Agy1530Digest: true,
	Agy1531Digest: true,
	Agy1532Digest: true,
	Agy161Digest:  true,
	Agy164Digest:  true,
	Agy166Digest:  true,
	Agy167Digest:  true,
}

// Worker isolation does not prove subscription-only billing behavior.
var subscriptionOnlyDigests = map[string]bool{
	Agy1527Digest: true,
	Agy1528Digest: true,
	Agy1529Digest: true,
	Agy1530Digest: true,
	Agy1531Digest: true,
	Agy1532Digest: true,
}

// SubscriptionOnlyArgs are the exact launch args when GIAN_AGY_SUBSCRIPTION_ONLY=1.
var SubscriptionOnlyArgs = []string{
	"--settings",
	`{"useG1Credits":false,"allowNonWorkspaceAccess":false}`,
	"acp",
	"--disable-telemetry",
	"--include-default-customizations=false",
}

// SubscriptionOnlyForbiddenEnv lists alternate billing env vars rejected in
// subscription-only mode (matching a6d3a11:process-transport.ts:127-129).
var SubscriptionOnlyForbiddenEnv = []string{
	"AGY_ADC_AUTH",
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"GOOGLE_APPLICATION_CREDENTIALS",
	"GOOGLE_CLOUD_PROJECT",
	"GOOGLE_GENAI_USE_VERTEXAI",
}

// QualificationConfig allows tests to inject qualified build digests for fake
// test scripts while keeping production pinned strictly to Default* constants.
type QualificationConfig struct {
	RelayBuilds          []QualifiedBuild
	IsolatedDigests      map[string]bool
	SubscriptionDigests  map[string]bool
	AllowAnyPlatformTest bool
	StrictSHA256         bool
}

// BinarySHA256 computes the lowercase hex SHA-256 of an agy binary file.
func BinarySHA256(path string) (string, error) {
	if path == "" || !IsCLIBinary(path) {
		return "", os.ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func currentPlatform() string {
	return runtime.GOOS + "-" + runtime.GOARCH
}

// MatchQualifiedRelayBuild verifies that path's SHA-256 and reported acpVersion
// match an approved relay build entry.
func MatchQualifiedRelayBuild(path, acpVersion string, cfg *QualificationConfig) (*QualifiedBuild, bool) {
	builds := DefaultRelayQualifiedBuilds
	allowAny := false
	if cfg != nil {
		if cfg.RelayBuilds != nil {
			builds = cfg.RelayBuilds
		}
		allowAny = cfg.AllowAnyPlatformTest
	}
	if !allowAny && currentPlatform() != "darwin-arm64" {
		return nil, false
	}
	digest, err := BinarySHA256(path)
	if err != nil {
		return nil, false
	}
	for i := range builds {
		b := &builds[i]
		if b.ACPVersion == acpVersion && b.SHA256 == digest {
			if allowAny || b.Platform == currentPlatform() {
				return b, true
			}
		}
	}
	return nil, false
}

// IsRelayVersionInRange reports whether version is a strict SemVer in [1.5.20, 2.0.0).
func IsRelayVersionInRange(version string) bool {
	core, _, ok := parseSemverCore(version)
	if !ok {
		return false
	}
	if core[0] >= RelayMaxMajorExclusive {
		return false
	}
	return atLeastSemver(version, RelayMinVersion)
}

// HasExpectedRelayCapabilities verifies that an ACP initialize response came from
// the agy CLI speaking ACP v1 with expected session/MCP capabilities.
func HasExpectedRelayCapabilities(initResp *ACPInitializeResponse) bool {
	if initResp == nil || initResp.AgentInfo == nil || initResp.AgentCapabilities == nil {
		return false
	}
	if initResp.ProtocolVersion != ACPProtocolVersion {
		return false
	}
	if initResp.AgentInfo.Name != CLIAgentName {
		return false
	}
	ac := initResp.AgentCapabilities
	return ac.LoadSession || ac.MCPCapabilities != nil || ac.SessionCapabilities != nil
}

// QualifyRelayBuild qualifies an agy CLI binary for stdio MCP relay using:
//  1. Fast-path SHA-256 + ACPVersion match against known-good builds.
//  2. Capability + SemVer range qualification (>= 1.5.20 and < 2.0.0) so minor
//     agy auto-updates (1.5.31+, 1.6.x) keep MCP relay working, unless
//     GIAN_AGY_STRICT_SHA256=1, cfg.StrictSHA256, or an explicit cfg.RelayBuilds
//     allowlist (e.g. subscription-only mode) is configured.
func QualifyRelayBuild(path string, initResp *ACPInitializeResponse, cfg *QualificationConfig, getenv func(string) string) (*QualifiedBuild, bool) {
	if initResp == nil || initResp.AgentInfo == nil || initResp.AgentInfo.Name != CLIAgentName {
		return nil, false
	}
	if b, ok := MatchQualifiedRelayBuild(path, initResp.AgentInfo.Version, cfg); ok {
		return b, true
	}
	if getenv != nil && getenv(StrictSHA256Env) == "1" {
		return nil, false
	}
	if cfg != nil && (cfg.StrictSHA256 || cfg.RelayBuilds != nil) {
		return nil, false
	}
	if !IsCLIBinary(path) || !proxysdk.IsExecutableFile(path) {
		return nil, false
	}
	if !HasExpectedRelayCapabilities(initResp) {
		return nil, false
	}
	if !IsRelayVersionInRange(initResp.AgentInfo.Version) {
		return nil, false
	}
	digest, err := BinarySHA256(path)
	if err != nil {
		return nil, false
	}
	return &QualifiedBuild{
		ArchiveVersion: initResp.AgentInfo.Version,
		ACPVersion:     initResp.AgentInfo.Version,
		Platform:       currentPlatform(),
		SHA256:         digest,
	}, true
}

// IsIsolatedWorkerBinary reports whether path's SHA-256 is qualified for
// `--process-per-session` isolated worker launch.
func IsIsolatedWorkerBinary(path string, cfg *QualificationConfig) bool {
	digests := DefaultIsolatedWorkerDigests
	allowAny := false
	if cfg != nil {
		if cfg.IsolatedDigests != nil {
			digests = cfg.IsolatedDigests
		}
		allowAny = cfg.AllowAnyPlatformTest
	}
	if !allowAny && currentPlatform() != "darwin-arm64" {
		return false
	}
	digest, err := BinarySHA256(path)
	if err != nil {
		return false
	}
	return digests[digest]
}

// IsSubscriptionOnlyBinary reports whether path is qualified for subscription-only launch.
func IsSubscriptionOnlyBinary(path string, cfg *QualificationConfig) bool {
	allowAny := false
	if cfg != nil {
		allowAny = cfg.AllowAnyPlatformTest
	}
	if !allowAny && currentPlatform() != "darwin-arm64" {
		return false
	}
	digest, err := BinarySHA256(path)
	if err != nil {
		return false
	}
	if cfg != nil && cfg.SubscriptionDigests != nil {
		return cfg.SubscriptionDigests[digest]
	}
	return digest == DefaultSubscriptionOnlyBuild.SHA256 || subscriptionOnlyDigests[digest]
}
