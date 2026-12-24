// Command pack-ustar writes deterministic managed CLI archives for released Hosts.
package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"sort"
	"strings"
	"time"
)

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: pack-ustar ROOT FILES.json OUTPUT.tar.gz")
	}
	root, err := os.OpenRoot(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	defer root.Close()
	list, err := os.ReadFile(os.Args[2])
	if err != nil {
		log.Fatal(err)
	}
	var paths []string
	if err := json.Unmarshal(list, &paths); err != nil {
		log.Fatal(err)
	}
	out, err := os.OpenFile(os.Args[3], os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		log.Fatal(err)
	}
	if err := pack(out, root, paths); err != nil {
		out.Close()
		os.Remove(os.Args[3])
		log.Fatal(err)
	}
	if err := out.Close(); err != nil {
		log.Fatal(err)
	}
}

func pack(out io.Writer, root *os.Root, paths []string) error {
	sort.Strings(paths)
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	for i, path := range paths {
		if !fs.ValidPath(path) || strings.Contains(path, "\\") || (i > 0 && paths[i-1] == path) {
			return fmt.Errorf("invalid or duplicate runtime path %q", path)
		}
		if err := writeFile(tw, root, path); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func writeFile(tw *tar.Writer, root *os.Root, path string) error {
	// npm bin links must resolve inside the runtime and become regular files.
	f, err := root.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	mode := int64(0644)
	if info.Mode().Perm()&0111 != 0 {
		mode = 0755
	}
	// Explicit USTAR refuses names or sizes that would require PAX or GNU.
	if err := tw.WriteHeader(&tar.Header{
		Name: path, Typeflag: tar.TypeReg, Format: tar.FormatUSTAR,
		Mode: mode, Size: info.Size(), ModTime: time.Unix(946684800, 0),
	}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}
