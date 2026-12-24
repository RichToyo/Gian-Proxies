package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"strings"
	"testing"
)

func TestPackStrictUstar(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir("bin", 0700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("bin/tool", []byte("cli"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("metadata", []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	var a, b bytes.Buffer
	if err := pack(&a, root, []string{"metadata", "bin/tool"}); err != nil {
		t.Fatal(err)
	}
	if err := pack(&b, root, []string{"bin/tool", "metadata"}); err != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatalf("non-deterministic output: %v", err)
	}
	gz, err := gzip.NewReader(&a)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for _, want := range []struct {
		path, data string
		mode       int64
	}{{"bin/tool", "cli", 0755}, {"metadata", "data", 0644}} {
		h, err := tr.Next()
		if err != nil || h.Name != want.path || h.Mode != want.mode || h.Format != tar.FormatUSTAR ||
			h.Typeflag != tar.TypeReg || len(h.PAXRecords) != 0 || h.ModTime.Nanosecond() != 0 {
			t.Fatalf("unexpected header: %+v, %v", h, err)
		}
		if data, err := io.ReadAll(tr); err != nil || string(data) != want.data {
			t.Fatalf("unexpected content: %q, %v", data, err)
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("expected end of archive, got %v", err)
	}
	long := strings.Repeat("a", 101)
	if err := root.WriteFile(long, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, paths := range [][]string{{long}, {"../outside"}, {"metadata", "metadata"}, {"bin"}} {
		if err := pack(io.Discard, root, paths); err == nil {
			t.Fatalf("accepted invalid file list: %v", paths)
		}
	}
}
