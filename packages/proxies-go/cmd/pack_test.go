//go:build darwin || linux

package cmd_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCompiledPackUSTAR(t *testing.T) {
	dir := t.TempDir()
	for name, mode := range map[string]os.FileMode{"tool": 0700, "data": 0600} {
		check(t, os.WriteFile(filepath.Join(dir, name), []byte(name), mode))
	}
	list := filepath.Join(dir, "files.json")
	run := func(manifest, name string, success bool) []byte {
		t.Helper()
		check(t, os.WriteFile(list, []byte(manifest), 0600))
		path := filepath.Join(dir, name)
		out, err := command(t, dir, "pack-ustar", dir, list, path).CombinedOutput()
		if !success {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(out) == 0 {
				t.Fatalf("manifest %q: %v %s", manifest, err, out)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial output for %q: %v", manifest, err)
			}
			return nil
		}
		check(t, err)
		info, err := os.Stat(path)
		check(t, err)
		if info.Mode().Perm() != 0600 {
			t.Fatalf("archive mode: %v", info.Mode())
		}
		b, err := os.ReadFile(path)
		check(t, err)
		return b
	}
	a := run(`["tool","data"]`, "a.tar.gz", true)
	b := run(`["data","tool"]`, "b.tar.gz", true)
	if !bytes.Equal(a, b) {
		t.Fatal("archive bytes depend on manifest order")
	}
	gz, err := gzip.NewReader(bytes.NewReader(a))
	check(t, err)
	defer gz.Close()
	tr := tar.NewReader(gz)
	for _, want := range []struct {
		name string
		mode int64
	}{{"data", 0644}, {"tool", 0755}} {
		hdr, err := tr.Next()
		check(t, err)
		body, err := io.ReadAll(tr)
		check(t, err)
		if hdr.Format != tar.FormatUSTAR || hdr.Typeflag != tar.TypeReg || hdr.Name != want.name || hdr.Mode != want.mode || string(body) != want.name {
			t.Fatalf("unexpected entry: %+v %q", hdr, body)
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("expected archive end, got %v", err)
	}
	_, err = io.Copy(io.Discard, gz)
	check(t, err)
	for _, bad := range []string{"[", `["../tool"]`, `["data","data"]`, `["data","missing"]`, `["."]`} {
		run(bad, "invalid.tar.gz", false)
	}
}
