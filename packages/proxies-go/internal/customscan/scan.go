package customscan

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	DefaultTimeout        = 15 * time.Second
	DefaultMaxScanEntries = 500
	MaxConfigFileBytes    = 16 * 1024 * 1024
	MaxDetailTextBytes    = proxysdk.MaxCustomizationDetailBytes
)

// Limits bounds disk scanning time and directory traversal size.
type Limits struct {
	MaxScanEntries int
	Timeout        time.Duration
}

// DefaultLimits returns canonical customization scanning bounds.
func DefaultLimits() Limits {
	return Limits{
		MaxScanEntries: DefaultMaxScanEntries,
		Timeout:        DefaultTimeout,
	}
}

// FileState describes the result of a symlink-refusing bounded file read.
type FileState string

const (
	FileOK         FileState = "ok"
	FileMissing    FileState = "missing"
	FileUnreadable FileState = "unreadable"
	FileOversized  FileState = "oversized"
)

var errSymlinkRefused = errors.New("symlink refused")

func splitAbsoluteRoot(path string) (startRoot string, segments []string, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs[len(vol):], string(filepath.Separator))
	startRoot = vol + string(filepath.Separator)

	if runtime.GOOS == "darwin" {
		parts := strings.SplitN(rest, string(filepath.Separator), 2)
		if len(parts) > 0 && (parts[0] == "var" || parts[0] == "tmp" || parts[0] == "etc") {
			if target, lerr := os.Readlink("/" + parts[0]); lerr == nil && target == "private/"+parts[0] {
				startRoot = "/private/" + parts[0]
				if len(parts) == 2 {
					rest = parts[1]
				} else {
					rest = ""
				}
			}
		}
	}
	if rest == "" {
		return startRoot, nil, nil
	}
	rawParts := strings.Split(rest, string(filepath.Separator))
	for _, seg := range rawParts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", nil, errSymlinkRefused
		}
		segments = append(segments, seg)
	}
	return startRoot, segments, nil
}

func openNoFollowChildRoot(parent *os.Root, seg string) (*os.Root, error) {
	linfo, err := parent.Lstat(seg)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return nil, errSymlinkRefused
	}
	df, err := parent.OpenFile(seg, openNoFollowDirFlags, 0)
	if err != nil {
		return nil, err
	}
	dinfo, statErr := df.Stat()
	_ = df.Close()
	if statErr != nil || !dinfo.IsDir() || !os.SameFile(linfo, dinfo) {
		return nil, errSymlinkRefused
	}
	child, err := parent.OpenRoot(seg)
	if err != nil {
		return nil, err
	}
	cinfo, cErr := child.Stat(".")
	if cErr != nil || !os.SameFile(dinfo, cinfo) {
		_ = child.Close()
		return nil, errSymlinkRefused
	}
	return child, nil
}

func openNoFollowSegments(base *os.Root, segments []string, wantDir bool) (*os.File, error) {
	if len(segments) == 0 {
		if wantDir {
			return base.OpenFile(".", openNoFollowDirFlags, 0)
		}
		return nil, os.ErrInvalid
	}
	cur := base
	closeCur := false
	defer func() {
		if closeCur && cur != nil {
			_ = cur.Close()
		}
	}()

	for i := 0; i < len(segments)-1; i++ {
		next, err := openNoFollowChildRoot(cur, segments[i])
		if err != nil {
			return nil, err
		}
		if closeCur {
			_ = cur.Close()
		}
		cur = next
		closeCur = true
	}

	last := segments[len(segments)-1]
	linfo, err := cur.Lstat(last)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, errSymlinkRefused
	}
	flags := openNoFollowFlags
	if wantDir {
		if !linfo.IsDir() {
			return nil, errSymlinkRefused
		}
		flags = openNoFollowDirFlags
	} else if !linfo.Mode().IsRegular() {
		return nil, errSymlinkRefused
	}
	f, err := cur.OpenFile(last, flags, 0)
	if err != nil {
		return nil, err
	}
	finfo, statErr := f.Stat()
	if statErr != nil || !os.SameFile(linfo, finfo) {
		_ = f.Close()
		return nil, errSymlinkRefused
	}
	return f, nil
}

func openNoFollowRootDir(dir string) (*os.Root, error) {
	startRoot, segments, err := splitAbsoluteRoot(dir)
	if err != nil {
		return nil, err
	}
	cur, err := os.OpenRoot(startRoot)
	if err != nil {
		return nil, err
	}
	for _, seg := range segments {
		next, err := openNoFollowChildRoot(cur, seg)
		_ = cur.Close()
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

// openNoFollowAbsolute opens an absolute or relative path component-by-component
// with O_NOFOLLOW + Lstat + SameFile verification so neither relative nor
// absolute ancestor or leaf symlinks can ever be followed.
func openNoFollowAbsolute(path string) (*os.File, error) {
	startRoot, segments, err := splitAbsoluteRoot(path)
	if err != nil {
		return nil, err
	}
	if len(segments) == 0 {
		return nil, os.ErrInvalid
	}
	root, err := os.OpenRoot(startRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openNoFollowSegments(root, segments, false)
}

// OpenNoFollowInRoot opens relPath confined strictly inside rootDir using
// component-wise O_NOFOLLOW traversal, rejecting root, ancestor, and leaf symlinks.
func OpenNoFollowInRoot(rootDir, relPath string) (*os.File, error) {
	if filepath.IsAbs(relPath) {
		return nil, errSymlinkRefused
	}
	root, err := openNoFollowRootDir(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	cleaned := filepath.Clean(relPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return nil, errSymlinkRefused
	}
	rawParts := strings.Split(cleaned, string(filepath.Separator))
	var segments []string
	for _, seg := range rawParts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return nil, errSymlinkRefused
		}
		segments = append(segments, seg)
	}
	if len(segments) == 0 {
		return nil, os.ErrInvalid
	}
	return openNoFollowSegments(root, segments, false)
}

func classifyOpenError(err error) FileState {
	if err == nil {
		return FileOK
	}
	if errors.Is(err, errSymlinkRefused) || os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
		return FileMissing
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "escapes from parent") || strings.Contains(msg, "too many levels of symbolic links") || strings.Contains(msg, "not a directory") {
		return FileMissing
	}
	return FileUnreadable
}

// ReadBoundedNoSymlink reads a regular non-symlink file up to maxBytes using a
// confined no-follow open (rejecting ancestor and leaf symlinks) and a bounded
// read directly on the open file descriptor.
func ReadBoundedNoSymlink(path string, maxBytes int64) ([]byte, FileState) {
	if maxBytes <= 0 {
		maxBytes = MaxConfigFileBytes
	}
	f, err := openNoFollowAbsolute(path)
	if err != nil {
		return nil, classifyOpenError(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, FileUnreadable
	}
	if !info.Mode().IsRegular() {
		return nil, FileMissing
	}
	if info.Size() > maxBytes {
		return nil, FileOversized
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, FileUnreadable
	}
	if int64(len(data)) > maxBytes {
		return nil, FileOversized
	}
	return data, FileOK
}

// ReadHeadNoSymlink reads up to capBytes of a regular non-symlink file using a
// confined no-follow open and reports whether additional bytes exist beyond capBytes.
func ReadHeadNoSymlink(path string, capBytes int) (string, bool, bool) {
	if capBytes <= 0 {
		capBytes = MaxDetailTextBytes
	}
	f, err := openNoFollowAbsolute(path)
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false, false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(capBytes)+1))
	if err != nil {
		return "", false, false
	}
	truncated := len(data) > capBytes
	text := string(data)
	if truncated {
		text = proxysdk.TruncateUTF8Bytes(text, capBytes)
	}
	return text, truncated, true
}

// OpenReadable returns true if path can be opened as a regular non-symlink file.
func OpenReadable(path string) bool {
	f, err := openNoFollowAbsolute(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.Mode().IsRegular()
}

// WalkDirectories walks root iteratively using component-wise O_NOFOLLOW root
// descriptors (refusing root, ancestor, subdirectory, and leaf symlinks with
// zero TOCTOU) and incremental ReadDir batching honoring maxEntries.
func WalkDirectories(
	ctx context.Context,
	root string,
	maxEntries int,
	skipEntry func(name string) bool,
	visit func(fullPath string, info os.FileInfo) error,
) (bool, error) {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxScanEntries
	}
	rootFS, err := openNoFollowRootDir(root)
	if err != nil {
		return false, nil
	}

	type walkItem struct {
		relDir  string
		dirRoot *os.Root
	}
	queue := []walkItem{{relDir: ".", dirRoot: rootFS}}
	defer func() {
		for _, item := range queue {
			_ = item.dirRoot.Close()
		}
	}()

	scanned := 0
	capped := false

	for len(queue) > 0 {
		if ctx != nil && ctx.Err() != nil {
			return true, ctx.Err()
		}
		cur := queue[0]
		queue = queue[1:]

		dirFile, err := cur.dirRoot.OpenFile(".", openNoFollowDirFlags, 0)
		if err != nil {
			_ = cur.dirRoot.Close()
			continue
		}
		for {
			if ctx != nil && ctx.Err() != nil {
				_ = dirFile.Close()
				_ = cur.dirRoot.Close()
				return true, ctx.Err()
			}
			remaining := maxEntries - scanned
			if remaining <= 0 {
				peek, perr := dirFile.ReadDir(1)
				for _, entry := range peek {
					if skipEntry != nil && skipEntry(entry.Name()) {
						continue
					}
					capped = true
					break
				}
				if capped || errors.Is(perr, io.EOF) || len(peek) == 0 {
					break
				}
				continue
			}
			batch := remaining
			if batch > 64 {
				batch = 64
			}
			entries, rerr := dirFile.ReadDir(batch)
			for _, entry := range entries {
				name := entry.Name()
				if skipEntry != nil && skipEntry(name) {
					continue
				}
				if scanned >= maxEntries {
					capped = true
					break
				}
				scanned++
				if entry.Type()&os.ModeSymlink != 0 {
					continue
				}
				info, lerr := cur.dirRoot.Lstat(name)
				if lerr != nil || info.Mode()&os.ModeSymlink != 0 {
					continue
				}
				relChild := name
				if cur.relDir != "." {
					relChild = filepath.Join(cur.relDir, name)
				}
				full := filepath.Join(root, relChild)
				if visit != nil {
					if verr := visit(full, info); verr != nil {
						_ = dirFile.Close()
						_ = cur.dirRoot.Close()
						return capped, verr
					}
				}
				if info.IsDir() {
					if childRoot, cerr := openNoFollowChildRoot(cur.dirRoot, name); cerr == nil {
						queue = append(queue, walkItem{relDir: relChild, dirRoot: childRoot})
					}
				}
			}
			if capped || errors.Is(rerr, io.EOF) || len(entries) == 0 {
				break
			}
			if rerr != nil {
				break
			}
		}
		_ = dirFile.Close()
		_ = cur.dirRoot.Close()
	}
	return capped, nil
}

var (
	frontmatterRe       = regexp.MustCompile(`(?s)^---\r?\n(.*?)\r?\n---`)
	credFlagValRe       = regexp.MustCompile(`(?i)(--?(?:api[-_]?key|token|secret|password|passwd|auth|bearer|authorization|credential)(?:=|\s+))([^\s"']+|"[^"]*"|'[^']*')`)
	headerAuthRe        = regexp.MustCompile(`(?i)((?:-H|--header)\s+["']?Authorization:\s*)([^"'\r\n]+)(["']?)`)
	envSecretAssignRe   = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|AUTH)[A-Z0-9_]*)=([^\s"']+|"[^"]*"|'[^']*')`)
	tomlStringArrayItem = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"|'([^']*)'`)
)

// ParseSkillFrontmatter extracts flat `name:` and `description:` fields from
// YAML frontmatter.
func ParseSkillFrontmatter(content string) (name, description string) {
	m := frontmatterRe.FindStringSubmatch(content)
	if len(m) < 2 {
		return "", ""
	}
	for _, line := range strings.Split(m[1], "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if rest, ok := strings.CutPrefix(trimmed, "name:"); ok {
			name = stripQuotes(strings.TrimSpace(rest))
		} else if rest, ok := strings.CutPrefix(trimmed, "description:"); ok {
			description = stripQuotes(strings.TrimSpace(rest))
		}
	}
	return name, description
}

// ParseRulePaths extracts `paths:` entries from YAML frontmatter.
func ParseRulePaths(content string) []string {
	m := frontmatterRe.FindStringSubmatch(content)
	if len(m) < 2 {
		return nil
	}
	for _, line := range strings.Split(m[1], "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		rest, ok := strings.CutPrefix(trimmed, "paths:")
		if !ok {
			continue
		}
		body := strings.TrimSpace(rest)
		if body == "" {
			continue
		}
		var parts []string
		if strings.HasPrefix(body, "[") && strings.HasSuffix(body, "]") {
			parts = strings.Split(body[1:len(body)-1], ",")
		} else {
			parts = []string{body}
		}
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			clean := stripQuotes(strings.TrimSpace(p))
			if clean != "" {
				out = append(out, clean)
			}
		}
		return out
	}
	return nil
}

// FallbackDescription returns the first non-empty, non-heading line of a
// markdown body after stripping frontmatter.
func FallbackDescription(content string) string {
	body := content
	if loc := frontmatterRe.FindStringIndex(content); loc != nil {
		body = strings.TrimLeft(content[loc[1]:], " \t\r\n")
	}
	for _, raw := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		return trimmed
	}
	return ""
}

func stripQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

// RedactShellCommandText redacts credentials, inline env secrets, auth headers,
// and sensitive URL parts from hook command strings.
func RedactShellCommandText(cmd string) string {
	s := proxysdk.RedactCustomizationTarget(cmd)
	s = headerAuthRe.ReplaceAllString(s, "${1}"+proxysdk.RedactedPlaceholder+"${3}")
	s = credFlagValRe.ReplaceAllString(s, "${1}"+proxysdk.RedactedPlaceholder)
	s = envSecretAssignRe.ReplaceAllString(s, "${1}="+proxysdk.RedactedPlaceholder)
	s = proxysdk.RedactSensitiveText(s)
	return s
}

// TruncateUTF8 truncates s so its UTF-8 byte length does not exceed maxBytes,
// never splitting a multi-byte rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.ValidString(s[:end]) {
		end--
	}
	return s[:end]
}

// CapItems truncates items at proxysdk.MaxCustomizationItems (500).
func CapItems(items []proxysdk.CustomizationItem) ([]proxysdk.CustomizationItem, bool) {
	if len(items) <= proxysdk.MaxCustomizationItems {
		if items == nil {
			return []proxysdk.CustomizationItem{}, false
		}
		return items, false
	}
	return items[:proxysdk.MaxCustomizationItems], true
}

// SortItems orders items deterministically by scope level, name, and stable ID.
func SortItems(items []proxysdk.CustomizationItem) {
	sort.Slice(items, func(i, j int) bool {
		ki := items[i].Scope.Level + "\x00" + items[i].Name + "\x00" + items[i].ID
		kj := items[j].Scope.Level + "\x00" + items[j].Name + "\x00" + items[j].ID
		return ki < kj
	})
}

// AddDiagnostic appends diag to dst while respecting MaxCustomizationDiagnostics.
func AddDiagnostic(dst *[]proxysdk.CustomizationDiagnostic, diag proxysdk.CustomizationDiagnostic) {
	if len(*dst) >= proxysdk.MaxCustomizationDiagnostics {
		return
	}
	*dst = append(*dst, diag)
}

// UnavailableDetail constructs a canonical unavailable customization.detail response.
func UnavailableDetail(kind, id, code, message string) proxysdk.CustomizationDetailResult {
	return proxysdk.CustomizationDetailResult{
		Kind:       kind,
		ID:         id,
		Status:     "unavailable",
		ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Text:       "",
		Truncated:  false,
		Diagnostics: []proxysdk.CustomizationDiagnostic{{
			Code:    code,
			Message: message,
		}},
	}
}

// UnsupportedList constructs a canonical unsupported customization.list response.
func UnsupportedList(kind, status, message string) proxysdk.CustomizationListResult {
	return proxysdk.CustomizationListResult{
		Kind:         kind,
		Status:       status,
		Completeness: "none",
		ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		Items:        []proxysdk.CustomizationItem{},
		Truncated:    false,
		Diagnostics: []proxysdk.CustomizationDiagnostic{{
			Code:    "SOURCE_NOT_ENUMERABLE",
			Message: message,
		}},
	}
}

// TOMLHookEntry models a parsed `[[hooks]]` table entry from Kimi config.toml.
type TOMLHookEntry struct {
	Event   string
	Matcher string
	Command string
	Timeout *int
}

// TOMLCustomizationResult holds the documented subset extracted from Kimi config.toml.
type TOMLCustomizationResult struct {
	ExtraSkillDirs []string
	Hooks          []TOMLHookEntry
	Malformed      bool
}

// ParseKimiConfigTOML extracts top-level `extra_skill_dirs` and `[[hooks]]`
// tables from Kimi's config.toml without pulling in an external TOML parser.
func ParseKimiConfigTOML(content string) TOMLCustomizationResult {
	var res TOMLCustomizationResult
	lines := strings.Split(content, "\n")

	var inHook bool
	var curHook TOMLHookEntry
	flushHook := func() {
		if !inHook {
			return
		}
		if curHook.Event != "" && curHook.Command != "" {
			res.Hooks = append(res.Hooks, curHook)
		} else {
			res.Malformed = true
		}
		curHook = TOMLHookEntry{}
		inHook = false
	}

	inOtherTable := false
	collectingSkillDirs := false
	var skillDirBuf strings.Builder

	for _, rawLine := range lines {
		line := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(rawLine, "\r")))
		if line == "" {
			continue
		}
		if collectingSkillDirs {
			skillDirBuf.WriteString(" ")
			skillDirBuf.WriteString(line)
			if strings.Contains(line, "]") {
				collectingSkillDirs = false
				extractTOMLStrings(skillDirBuf.String(), &res.ExtraSkillDirs)
				skillDirBuf.Reset()
			}
			continue
		}
		if line == "[[hooks]]" {
			flushHook()
			inHook = true
			inOtherTable = false
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flushHook()
			inOtherTable = true
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)

		if !inHook && !inOtherTable && key == "extra_skill_dirs" {
			if strings.HasPrefix(val, "[") {
				if strings.Contains(val, "]") {
					extractTOMLStrings(val, &res.ExtraSkillDirs)
				} else {
					collectingSkillDirs = true
					skillDirBuf.WriteString(val)
				}
			} else {
				res.Malformed = true
			}
			continue
		}
		if inHook {
			switch key {
			case "event":
				curHook.Event = parseTOMLString(val)
			case "matcher":
				curHook.Matcher = parseTOMLString(val)
			case "command":
				curHook.Command = parseTOMLString(val)
			case "timeout":
				if n, err := strconv.Atoi(val); err == nil && n > 0 {
					curHook.Timeout = &n
				} else {
					res.Malformed = true
				}
			}
		}
	}
	if collectingSkillDirs {
		res.Malformed = true
	}
	flushHook()
	return res
}

func stripTOMLComment(line string) string {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inDouble {
			escaped = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
		} else if ch == '\'' && !inDouble {
			inSingle = !inSingle
		} else if ch == '#' && !inDouble && !inSingle {
			return line[:i]
		}
	}
	return line
}

func parseTOMLString(val string) string {
	val = strings.TrimSpace(val)
	if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
		return val[1 : len(val)-1]
	}
	if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
		u, err := strconv.Unquote(val)
		if err == nil {
			return u
		}
		return val[1 : len(val)-1]
	}
	return ""
}

func extractTOMLStrings(arr string, dst *[]string) {
	matches := tomlStringArrayItem.FindAllStringSubmatch(arr, -1)
	for _, m := range matches {
		if m[1] != "" {
			if u, err := strconv.Unquote(`"` + m[1] + `"`); err == nil {
				*dst = append(*dst, u)
			} else {
				*dst = append(*dst, m[1])
			}
		} else if m[2] != "" {
			*dst = append(*dst, m[2])
		}
	}
}
