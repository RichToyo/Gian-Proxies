package dsh

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func makeFakeNodeExecutable(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho v22.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func envFromMap(m map[string]string) func(string) string {
	return func(k string) string {
		return m[k]
	}
}

func TestStage2BDSHP11BundledAndUserManagerNodeResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX node resolution paths")
	}

	t.Run("GIAN_NODE_BIN_overrides_bundled_and_path", func(t *testing.T) {
		tmp := t.TempDir()
		explicit := makeFakeNodeExecutable(t, filepath.Join(tmp, "explicit", "node"))
		exePath := filepath.Join(tmp, "bundle", "dsh-proxy")
		makeFakeNodeExecutable(t, filepath.Join(tmp, "bundle", "runtime", "node"))
		pathDir := filepath.Join(tmp, "pathbin")
		makeFakeNodeExecutable(t, filepath.Join(pathDir, "node"))

		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			NodeBinEnv: explicit,
			"PATH":     pathDir,
			"HOME":     filepath.Join(tmp, "empty-home"),
		}), exePath, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != explicit {
			t.Fatalf("expected %s, got %s", explicit, got)
		}
	})

	t.Run("bundled_relative_to_executable_beats_PATH", func(t *testing.T) {
		tmp := t.TempDir()
		exePath := filepath.Join(tmp, "bundle", "dsh-proxy")
		bundled := makeFakeNodeExecutable(t, filepath.Join(tmp, "bundle", "runtime", "node"))
		pathDir := filepath.Join(tmp, "pathbin")
		makeFakeNodeExecutable(t, filepath.Join(pathDir, "node"))

		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": pathDir,
			"HOME": filepath.Join(tmp, "empty-home"),
		}), exePath, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != bundled {
			t.Fatalf("expected bundled %s, got %s", bundled, got)
		}
	})

	t.Run("bundled_relative_to_GIAN_DSH_BRIDGE_PACKAGE_DIR", func(t *testing.T) {
		tmp := t.TempDir()
		bridgeDir := filepath.Join(tmp, "pkg", "bridge")
		if err := os.MkdirAll(bridgeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		bundled := makeFakeNodeExecutable(t, filepath.Join(tmp, "pkg", "runtime", "node"))

		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"GIAN_DSH_BRIDGE_PACKAGE_DIR": bridgeDir,
			"PATH":                        "",
			"HOME":                        filepath.Join(tmp, "empty-home"),
		}), filepath.Join(tmp, "other", "dsh-proxy"), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != bundled {
			t.Fatalf("expected bundled %s, got %s", bundled, got)
		}
	})

	t.Run("PATH_used_when_no_bundled_runtime", func(t *testing.T) {
		tmp := t.TempDir()
		pathDir := filepath.Join(tmp, "pathbin")
		pathNode := makeFakeNodeExecutable(t, filepath.Join(pathDir, "node"))
		home := filepath.Join(tmp, "home")
		makeFakeNodeExecutable(t, filepath.Join(home, ".volta", "bin", "node"))

		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": pathDir,
			"HOME": home,
		}), filepath.Join(tmp, "bin", "dsh-proxy"), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != pathNode {
			t.Fatalf("expected PATH node %s, got %s", pathNode, got)
		}
	})

	t.Run("minimal_PATH_finds_volta", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		voltaNode := makeFakeNodeExecutable(t, filepath.Join(home, ".volta", "bin", "node"))

		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": "/usr/bin:/bin",
			"HOME": home,
		}), filepath.Join(tmp, "bin", "dsh-proxy"), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != voltaNode {
			t.Fatalf("expected volta node %s, got %s", voltaNode, got)
		}
	})

	t.Run("minimal_PATH_finds_newest_nvm_version_by_semver", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		makeFakeNodeExecutable(t, filepath.Join(home, ".nvm", "versions", "node", "v9.11.2", "bin", "node"))
		makeFakeNodeExecutable(t, filepath.Join(home, ".nvm", "versions", "node", "v20.11.0", "bin", "node"))
		newest := makeFakeNodeExecutable(t, filepath.Join(home, ".nvm", "versions", "node", "v22.14.0", "bin", "node"))

		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": "",
			"HOME": home,
		}), filepath.Join(tmp, "bin", "dsh-proxy"), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != newest {
			t.Fatalf("expected newest nvm node %s, got %s", newest, got)
		}
	})

	t.Run("minimal_PATH_finds_fnm", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		makeFakeNodeExecutable(t, filepath.Join(home, ".fnm", "node-versions", "v18.19.0", "installation", "bin", "node"))
		newest := makeFakeNodeExecutable(t, filepath.Join(home, ".fnm", "node-versions", "v22.2.0", "installation", "bin", "node"))

		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": "",
			"HOME": home,
		}), filepath.Join(tmp, "bin", "dsh-proxy"), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != newest {
			t.Fatalf("expected fnm node %s, got %s", newest, got)
		}
	})

	t.Run("minimal_PATH_finds_asdf_and_mise", func(t *testing.T) {
		tmp1 := t.TempDir()
		asdfNode := makeFakeNodeExecutable(t, filepath.Join(tmp1, ".asdf", "shims", "node"))
		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": "",
			"HOME": tmp1,
		}), filepath.Join(tmp1, "bin", "dsh-proxy"), nil)
		if err != nil || got != asdfNode {
			t.Fatalf("expected asdf node %s, got %q err=%v", asdfNode, got, err)
		}

		tmp2 := t.TempDir()
		miseNode := makeFakeNodeExecutable(t, filepath.Join(tmp2, ".local", "share", "mise", "shims", "node"))
		got, err = resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": "",
			"HOME": tmp2,
		}), filepath.Join(tmp2, "bin", "dsh-proxy"), nil)
		if err != nil || got != miseNode {
			t.Fatalf("expected mise node %s, got %q err=%v", miseNode, got, err)
		}
	})

	t.Run("system_fallback_and_not_found_error", func(t *testing.T) {
		tmp := t.TempDir()
		sysNode := makeFakeNodeExecutable(t, filepath.Join(tmp, "homebrew", "bin", "node"))
		got, err := resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": "",
			"HOME": filepath.Join(tmp, "empty-home"),
		}), filepath.Join(tmp, "bin", "dsh-proxy"), []string{sysNode})
		if err != nil || got != sysNode {
			t.Fatalf("expected system fallback %s, got %q err=%v", sysNode, got, err)
		}

		_, err = resolveNodeBinaryWithOptions(envFromMap(map[string]string{
			"PATH": "",
			"HOME": filepath.Join(tmp, "empty-home"),
		}), filepath.Join(tmp, "bin", "dsh-proxy"), nil)
		var domErr *proxysdk.DomainError
		if !errors.As(err, &domErr) || domErr.Code != proxysdk.DomainRuntimeUnavailable || domErr.Details["reason"] != ReasonRuntimeNotFound {
			t.Fatalf("expected RUNTIME_NOT_FOUND, got %#v", err)
		}
	})
}
