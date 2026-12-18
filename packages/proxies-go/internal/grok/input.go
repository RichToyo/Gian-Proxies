package grok

import (
	"encoding/base64"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// Keep destructive session operations and out-of-band configuration out of
// both prompt and interject, matching the TS slash policy.
func blockedGrokCommand(text string) bool {
	fields := strings.Fields(strings.ToLower(text))
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "/fork", "/rewind", "/undo", "/plan", "/mcp", "/mcps", "/login", "/logout", "/feedback", "/share", "/relay", "/billing", "/cost", "/delete":
		return true
	case "/plugins":
		return len(fields) < 2 || (fields[1] != "list" && fields[1] != "reload")
	}
	return false
}

func buildGrokPromptBlocks(input []proxysdk.InputItem, cwd string, steer bool) ([]map[string]any, error) {
	invalid := func(message string) error {
		return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: message}
	}
	if len(input) == 0 {
		return nil, invalid("input must be a non-empty array.")
	}
	firstText := true
	blocks := make([]map[string]any, 0, len(input))
	for _, item := range input {
		switch item.Type {
		case "text":
			if strings.TrimSpace(item.Text) == "" {
				return nil, invalid("text input requires non-empty text.")
			}
			if firstText && blockedGrokCommand(item.Text) {
				return nil, proxysdk.ErrCapabilityNotSupported("This Grok slash command is not supported.")
			}
			firstText = false
			blocks = append(blocks, map[string]any{"type": "text", "text": item.Text})
		case "localFile", "localImage":
			path := strings.TrimSpace(item.Path)
			if path == "" {
				return nil, invalid(item.Type + " requires path.")
			}
			if !filepath.IsAbs(path) {
				path = filepath.Join(cwd, path)
			}
			path = filepath.Clean(path)
			mt := strings.TrimSpace(item.Mime)
			if item.Type == "localImage" {
				if !strings.HasPrefix(mt, "image/") {
					mt = map[string]string{".png": "image/png", ".gif": "image/gif", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp"}[strings.ToLower(filepath.Ext(path))]
				}
				if mt == "" {
					return nil, invalid("Cannot infer an image MIME type.")
				}
				data, err := readGrokImage(path)
				if err != nil {
					return nil, invalid("Could not read local image: " + err.Error())
				}
				blocks = append(blocks, map[string]any{"type": "image", "mimeType": mt, "data": base64.StdEncoding.EncodeToString(data)})
				continue
			}
			if steer {
				return nil, proxysdk.ErrCapabilityNotSupported("Steer accepts text and images only.")
			}
			name := strings.TrimSpace(item.Name)
			if name == "" {
				name = filepath.Base(path)
			}
			link := map[string]any{"type": "resource_link", "name": name, "uri": (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()}
			if mt != "" {
				link["mimeType"] = mt
			}
			if item.Size != nil && *item.Size >= 0 {
				link["size"] = *item.Size
			}
			blocks = append(blocks, link)
		default:
			return nil, invalid("Unsupported input type.")
		}
	}
	return blocks, nil
}

func readGrokImage(path string) ([]byte, error) {
	const limit = 20 * 1024 * 1024
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, os.ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(data) > limit {
		return nil, os.ErrInvalid
	}
	return data, err
}
