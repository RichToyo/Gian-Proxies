package zcode

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// AttachmentMaxBytes is the hard 20 MiB per-attachment cap in ZCode v4.
	AttachmentMaxBytes = 20 * 1024 * 1024
	// AttachmentChunkMaxBytes is the upstream chunk bound (reference only).
	AttachmentChunkMaxBytes = 512 * 1024
)

// InnerAttachmentRef matches ZCode v4 sendText attachment refs.
type InnerAttachmentRef struct {
	Ref      string `json:"ref"`
	FileName string `json:"fileName"`
	Mime     string `json:"mime"`
	Bytes    int64  `json:"bytes"`
}

// ValidatedAttachment holds the normalized ref and coarse attachment kind.
type ValidatedAttachment struct {
	Ref  InnerAttachmentRef
	Kind string // "image" | "video" | "pdf" | "file"
}

var mimeByExtension = map[string]string{
	".md":   "text/markdown",
	".json": "application/json",
	".csv":  "text/csv",
	".txt":  "text/plain",
	".log":  "text/plain",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".svg":  "image/svg+xml",
	".mp4":  "video/mp4",
	".m4v":  "video/mp4",
	".mov":  "video/quicktime",
	".webm": "video/webm",
	".mkv":  "video/x-matroska",
	".avi":  "video/x-msvideo",
	".pdf":  "application/pdf",
}

// InferMimeForPath infers an attachment MIME type by file extension.
func InferMimeForPath(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if m, ok := mimeByExtension[ext]; ok {
		return m
	}
	return "application/octet-stream"
}

// IsImageMime reports whether mime begins with "image/".
func IsImageMime(mime string) bool {
	return strings.HasPrefix(mime, "image/")
}

// ValidateLocalAttachment validates an outer localImage/localFile item and
// constructs the local zero-copy InnerAttachmentRef for v4 sendText.
func ValidateLocalAttachment(itemType, rawPath, name, explicitMime string, explicitSize *int64) (ValidatedAttachment, error) {
	if rawPath == "" {
		return ValidatedAttachment{}, &ServiceError{
			DomainCode: "INVALID_PARAMS",
			Message:    fmt.Sprintf("%s.path must be a non-empty string.", itemType),
		}
	}
	if strings.ContainsRune(rawPath, 0) {
		return ValidatedAttachment{}, &ServiceError{
			DomainCode: "INVALID_PARAMS",
			Message:    fmt.Sprintf("%s.path must be a direct absolute path.", itemType),
		}
	}
	for _, seg := range strings.Split(rawPath, "/") {
		if seg == ".." {
			return ValidatedAttachment{}, &ServiceError{
				DomainCode: "INVALID_PARAMS",
				Message:    fmt.Sprintf("%s.path must be a direct absolute path.", itemType),
			}
		}
	}
	if !filepath.IsAbs(rawPath) {
		return ValidatedAttachment{}, &ServiceError{
			DomainCode: "INVALID_PARAMS",
			Message:    fmt.Sprintf("%s.path must be an absolute Host path.", itemType),
		}
	}
	info, err := os.Stat(rawPath)
	if err != nil {
		return ValidatedAttachment{}, &ServiceError{
			DomainCode: "INVALID_PARAMS",
			Message:    fmt.Sprintf("%s file is not readable on the Host: %s", itemType, rawPath),
		}
	}
	if !info.Mode().IsRegular() {
		return ValidatedAttachment{}, &ServiceError{
			DomainCode: "INVALID_PARAMS",
			Message:    fmt.Sprintf("%s path is not a regular file: %s", itemType, rawPath),
		}
	}
	if info.Size() > AttachmentMaxBytes {
		return ValidatedAttachment{}, &ServiceError{
			DomainCode: "INVALID_PARAMS",
			Message:    fmt.Sprintf("%s exceeds the 20MiB ZCode attachment limit (%d bytes).", itemType, info.Size()),
		}
	}

	mime := InferMimeForPath(rawPath)
	if explicitMime != "" && strings.Contains(explicitMime, "/") {
		mime = explicitMime
	}
	if itemType == "localImage" && !IsImageMime(mime) {
		return ValidatedAttachment{}, &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    fmt.Sprintf(`localImage requires an image/* MIME type; inferred "%s" for %s.`, mime, rawPath),
		}
	}

	kind := "file"
	switch {
	case IsImageMime(mime):
		kind = "image"
	case strings.HasPrefix(mime, "video/"):
		kind = "video"
	case mime == "application/pdf":
		kind = "pdf"
	}

	fileName := name
	if fileName == "" {
		fileName = filepath.Base(rawPath)
	}
	size := info.Size()
	if explicitSize != nil {
		size = *explicitSize
	}
	return ValidatedAttachment{
		Ref: InnerAttachmentRef{
			Ref:      rawPath,
			FileName: fileName,
			Mime:     mime,
			Bytes:    size,
		},
		Kind: kind,
	}, nil
}

// CommandIDFor computes a deterministic v4 commandId (`gian:<sha256[:32]>`).
func CommandIDFor(parts []any) string {
	raw, _ := proxysdk.MarshalCompactJSON(parts)
	sum := sha256.Sum256(raw)
	return "gian:" + hex.EncodeToString(sum[:])[:32]
}

// BuildManualSkillPrompt mirrors upstream ZCode CLI `/skill` canonical prompt.
func BuildManualSkillPrompt(skillName, task string) string {
	trimmed := strings.TrimSpace(task)
	taskBlock := "No additional user request was provided. Load the skill and respond according to its instructions."
	if trimmed != "" {
		taskBlock = "User request:\n" + trimmed
	}
	return strings.Join([]string{
		fmt.Sprintf("Use the skill named `%s` for this turn.", skillName),
		fmt.Sprintf("First call the `Skill` tool with name `%s` before doing the task.", skillName),
		"After the skill content is loaded, follow its instructions and continue.",
		"",
		taskBlock,
	}, "\n")
}
