package proxysdk

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"unicode"
)

const RedactedPlaceholder = "[REDACTED]"

var sensitiveKeySegments = map[string]struct{}{
	"resumeref":     {},
	"resume_ref":    {},
	"resume_ref_id": {},
	"resumerefid":   {},
	"password":      {},
	"passwd":        {},
	"secret":        {},
	"token":         {},
	"authorization": {},
	"credential":    {},
	"api_key":       {},
	"apikey":        {},
}

var (
	camelToSnake1   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	camelToSnake2   = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
	bearerTokenRe   = regexp.MustCompile(`\b(?:Bearer|bearer|Basic|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	shellBearerRe   = regexp.MustCompile(`\b(?:Bearer|bearer|Basic|basic)\s+[^\s"'` + "`" + `;|&]+`)
	inlineSecretRe  = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|auth[_-]?token|secret|password|passwd|token)=[A-Za-z0-9._~+/=-]{8,}`)
	resumeQueryRe   = regexp.MustCompile(`(?i)([?&](?:resumeRef|resume_ref)=)[^&#\s]+`)
	resumeKeyRe     = regexp.MustCompile(`(?i)(["']?(?:resumeRefId|resume_ref_id|resumeRef|resume_ref)["']?)\s*:\s*`)
	credArgFlagRe   = regexp.MustCompile(`(?i)^--?([\w-]*)?(?:token|api[_-]?key|secret|password|passwd|auth|authorization|header|cookie|bearer|credential|key)[\w-]*(?:=(.*))?$`)
	credArgNextFlag = regexp.MustCompile(`^--?[A-Za-z0-9]`)
	credArgPairRe   = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.-]*)=(.*)$`)
	urlTokenRe      = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>)\]}]+`)
	stableIDRe      = regexp.MustCompile(`^ci1_[a-f0-9]{32}$`)
	openAIKeyRe     = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`)
	jwtTokenRe      = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)
	authorWordRe    = regexp.MustCompile(`(?i)author(?:ed|s)?(?:[^a-z]|$)`)
	credWordRe      = regexp.MustCompile(`(?i)token|api[_-]?key|secret|password|passwd|auth|header|cookie|bearer|credential`)
	credFlagPairRe  = regexp.MustCompile(`(?i)(\\[nrt]|^|[^\w.:/-])(--?[\w.:/-]*?(?:token|api[_-]?key|secret|password|passwd|auth|authorization|header|cookie|bearer|credential)[\w.:/-]*?)=((?:[^\s"'` + "`" + `;|&\\]|\\+[^nrt\\\s"'])+)`)
	credFlagSpaceRe = regexp.MustCompile(`(?i)(\\[nrt]|^|[^\w.:/-])(--?[\w.:/-]*?(?:token|api[_-]?key|secret|password|passwd|auth|authorization|header|cookie|bearer|credential)[\w.:/-]*?)\s+((?:"[^"]*")|(?:'[^']*')|(?:(?:[^\s"'` + "`" + `;|&\\]|\\+[^nrt\\\s"'])+))`)
	headerArgRe     = regexp.MustCompile(`(?i)(-H\s*\\*["'])([\w-]+)(\s*:\s*)([^"'\\\r\n]+)`)
	namedValueRe    = regexp.MustCompile(`(\\[nrt]|^|[^\w.-])([A-Za-z_][\w.-]*)(\\*["']?\s*:\s*\\*["']?)([^\s"'\\,;{}\[\]()<>|&]{8,})`)
	knownKeyRe      = regexp.MustCompile(`(\\[nrt]|\b)(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9-]{10,}|AIza[0-9A-Za-z_-]{20,}|AKIA[0-9A-Z]{16})\b`)
	shellEnvAssign  = regexp.MustCompile(`(\\[nrt]|^|[;\s|&"'(])([A-Za-z_][A-Za-z0-9_.-]*)(=)(?:"[^"]*"|'[^']*'|(?:[^\s"'` + "`" + `;|&\\]|\\+[^nrt\\\s"'])+)`)
)

func normalizeSensitiveKey(key string) string {
	s := camelToSnake1.ReplaceAllString(key, "${1}_${2}")
	s = camelToSnake2.ReplaceAllString(s, "${1}_${2}")
	s = strings.ReplaceAll(s, "-", "_")
	return strings.ToLower(s)
}

// IsSensitiveKey reports whether key names a credential or resumeRef secret.
func IsSensitiveKey(key string) bool {
	norm := normalizeSensitiveKey(key)
	singular := strings.TrimSuffix(norm, "s")
	if _, ok := sensitiveKeySegments[singular]; ok {
		return true
	}
	for _, seg := range strings.Split(norm, "_") {
		if _, ok := sensitiveKeySegments[seg]; ok {
			return true
		}
	}
	return strings.HasSuffix(norm, "_api_key") || strings.HasSuffix(norm, "_apikey")
}

// RedactSensitiveValue recursively redacts sensitive keys and strings.
func RedactSensitiveValue(v any) any {
	return redactValue(v, RedactSensitiveText)
}

func redactValue(v any, redactString func(string) string) any {
	switch val := v.(type) {
	case string:
		return redactString(val)
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = redactValue(elem, redactString)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			if IsSensitiveKey(k) {
				out[k] = RedactedPlaceholder
			} else {
				out[k] = redactValue(elem, redactString)
			}
		}
		return out
	default:
		return v
	}
}

func matchingBrace(text string, openIdx int) int {
	depth := 0
	inString := false
	var quote byte
	escape := false
	for i := openIdx; i < len(text); i++ {
		ch := text[i]
		if inString {
			if escape {
				escape = false
				continue
			}
			if ch == '\\' {
				escape = true
				continue
			}
			if ch == quote {
				inString = false
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inString = true
			quote = ch
			continue
		}
		if ch == '{' {
			depth++
		} else if ch == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func redactResumeRefValues(text string) string {
	var out strings.Builder
	lastIndex := 0
	for lastIndex < len(text) {
		loc := resumeKeyRe.FindStringIndex(text[lastIndex:])
		if loc == nil {
			break
		}
		valueStart := lastIndex + loc[1]
		out.WriteString(text[lastIndex:valueStart])
		if valueStart >= len(text) {
			out.WriteString(RedactedPlaceholder)
			lastIndex = len(text)
			break
		}
		opener := text[valueStart]
		switch opener {
		case '{':
			end := matchingBrace(text, valueStart)
			out.WriteString(`{"id":"` + RedactedPlaceholder + `"}`)
			if end == -1 {
				lastIndex = len(text)
			} else {
				lastIndex = end + 1
			}
		case '"', '\'':
			closer := -1
			escape := false
			for i := valueStart + 1; i < len(text); i++ {
				if escape {
					escape = false
					continue
				}
				if text[i] == '\\' {
					escape = true
					continue
				}
				if text[i] == opener {
					closer = i
					break
				}
			}
			out.WriteByte(opener)
			out.WriteString(RedactedPlaceholder)
			out.WriteByte(opener)
			if closer == -1 {
				lastIndex = len(text)
			} else {
				lastIndex = closer + 1
			}
		default:
			end := valueStart
			for end < len(text) && !strings.ContainsRune(" \t\r\n,}]", rune(text[end])) {
				end++
			}
			out.WriteString(RedactedPlaceholder)
			lastIndex = end
		}
	}
	out.WriteString(text[lastIndex:])
	return out.String()
}

// RedactSensitiveText redacts JSON sensitive keys, resumeRef fragments,
// Bearer/Basic tokens, inline secret key=value pairs, API keys, and JWTs.
func RedactSensitiveText(input string) string {
	trimmed := strings.TrimSpace(input)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var parsed any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			redacted := RedactSensitiveValue(parsed)
			if encoded, err := MarshalCompactJSON(redacted); err == nil {
				return string(encoded)
			}
		}
	}
	return redactPlainText(input)
}

func hasBearerOrBasic(s string) bool {
	return strings.Contains(s, "Bearer") || strings.Contains(s, "bearer") ||
		strings.Contains(s, "Basic") || strings.Contains(s, "basic")
}

func hasKnownKeyPrefix(s string) bool {
	return strings.Contains(s, "sk-") || strings.Contains(s, "gh") ||
		strings.Contains(s, "xox") || strings.Contains(s, "AIza") || strings.Contains(s, "AKIA")
}

func redactPlainText(input string) string {
	s := input
	if strings.Contains(s, ":") {
		s = redactResumeRefValues(s)
	}
	if strings.Contains(s, "=") {
		s = resumeQueryRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
	}
	if hasBearerOrBasic(s) {
		s = bearerTokenRe.ReplaceAllString(s, "Bearer "+RedactedPlaceholder)
	}
	if strings.Contains(s, "=") {
		s = inlineSecretRe.ReplaceAllString(s, "${1}="+RedactedPlaceholder)
	}
	if strings.Contains(s, "sk-") {
		s = openAIKeyRe.ReplaceAllString(s, RedactedPlaceholder)
	}
	if strings.Contains(s, "eyJ") {
		s = jwtTokenRe.ReplaceAllString(s, RedactedPlaceholder)
	}
	return s
}

// RedactCustomizationTarget strips query strings, fragments, and userinfo
// from URLs while keeping scheme, host, and path recognizable.
func RedactCustomizationTarget(input string) string {
	return urlTokenRe.ReplaceAllStringFunc(input, func(tok string) string {
		if idx := strings.IndexAny(tok, "?#"); idx >= 0 {
			tok = tok[:idx]
		}
		parsed, err := url.Parse(tok)
		if err != nil {
			if idx := strings.Index(tok, "://"); idx >= 0 {
				rest := tok[idx+3:]
				if at := strings.IndexByte(rest, '@'); at >= 0 {
					return tok[:idx+3] + RedactedPlaceholder + "@" + rest[at+1:]
				}
			}
			return tok
		}
		if parsed.User != nil {
			return fmt.Sprintf("%s://%s@%s%s", parsed.Scheme, RedactedPlaceholder, parsed.Host, parsed.Path)
		}
		return tok
	})
}

// RedactCustomizationText applies target URL stripping and secret redaction.
func RedactCustomizationText(input string) string {
	return RedactSensitiveText(RedactCustomizationTarget(input))
}

func namesCredential(flag string) bool {
	return credWordRe.MatchString(authorWordRe.ReplaceAllString(flag, ""))
}

// RedactShellCommandText redacts credential flags, sensitive env assignments,
// and Bearer/Basic tokens inside a shell command string (matching redact.ts).
func RedactShellCommandText(command string) string {
	return RedactCustomizationText(redactShellSecrets(command))
}

func redactShellSecrets(command string) string {
	s := command
	if strings.Contains(s, ":") && (strings.Contains(s, "-H") || strings.Contains(s, "-h")) {
		s = headerArgRe.ReplaceAllStringFunc(s, func(match string) string {
			parts := headerArgRe.FindStringSubmatch(match)
			if !namesCredential(parts[2]) {
				return match
			}
			return parts[1] + parts[2] + parts[3] + RedactedPlaceholder
		})
	}
	if strings.Contains(s, "=") {
		if strings.Contains(s, "-") {
			s = credFlagPairRe.ReplaceAllStringFunc(s, func(match string) string {
				parts := credFlagPairRe.FindStringSubmatch(match)
				if len(parts) < 4 || !namesCredential(parts[2]) {
					return match
				}
				return parts[1] + parts[2] + "=" + RedactedPlaceholder
			})
		}
		s = shellEnvAssign.ReplaceAllStringFunc(s, func(match string) string {
			parts := shellEnvAssign.FindStringSubmatch(match)
			if len(parts) < 4 || !IsSensitiveKey(parts[2]) {
				return match
			}
			return parts[1] + parts[2] + parts[3] + RedactedPlaceholder
		})
	}
	if strings.Contains(s, "-") {
		s = credFlagSpaceRe.ReplaceAllStringFunc(s, func(match string) string {
			parts := credFlagSpaceRe.FindStringSubmatch(match)
			if len(parts) < 4 || parts[3] == "=" || parts[3] == ":=" || !namesCredential(parts[2]) {
				return match
			}
			flag, val := parts[1]+parts[2], parts[3]
			if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
				if len(val) == 2 {
					return match
				}
				q := string(val[0])
				return flag + " " + q + RedactedPlaceholder + q
			}
			if strings.HasPrefix(val, "-") {
				return match
			}
			return flag + " " + RedactedPlaceholder
		})
	}
	if hasBearerOrBasic(s) {
		s = shellBearerRe.ReplaceAllString(s, "Bearer "+RedactedPlaceholder)
	}
	return s
}

// RedactToolText is RedactShellCommandText for a command awaiting an answer and
// for what a tool was given or gave back: a URL keeps its query, because it is
// part of the command, and JSON is read, so that a "\n" inside it does not hide
// the start of a name. Text without a secret comes back as it was.
func RedactToolText(text string) string {
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		var parsed any
		if json.Unmarshal([]byte(t), &parsed) == nil {
			safe := redactValue(parsed, RedactToolText)
			if reflect.DeepEqual(parsed, safe) {
				return text
			}
			if encoded, err := MarshalCompactJSON(safe); err == nil {
				return string(encoded)
			}
		}
	}
	s := redactShellSecrets(text)
	if strings.Contains(s, "://") {
		s = urlTokenRe.ReplaceAllStringFunc(s, redactURLSecrets)
	}
	if strings.Contains(s, ":") {
		s = namedValueRe.ReplaceAllStringFunc(s, func(match string) string {
			parts := namedValueRe.FindStringSubmatch(match)
			if !IsSensitiveKey(parts[2]) || !looksSecret(parts[4]) {
				return match
			}
			return parts[1] + parts[2] + parts[3] + RedactedPlaceholder
		})
	}
	if hasKnownKeyPrefix(s) {
		s = knownKeyRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
	}
	return redactPlainText(s)
}

// looksSecret keeps "password: string" and "token: required" readable.
func looksSecret(value string) bool {
	return strings.ContainsAny(value, "0123456789") && strings.ContainsFunc(value, unicode.IsLetter)
}

// redactURLSecrets blacks out the user and the credentials in a URL's query and keeps the rest.
func redactURLSecrets(target string) string {
	scheme, rest, _ := strings.Cut(target, "://")
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	if at := strings.LastIndexByte(rest[:end], '@'); at >= 0 {
		rest = RedactedPlaceholder + rest[at:]
	}
	path, query, found := strings.Cut(rest, "?")
	if !found {
		return scheme + "://" + rest
	}
	params := strings.Split(query, "&")
	for i, param := range params {
		name, value, ok := strings.Cut(param, "=")
		lower := strings.ToLower(name)
		if ok && value != "" && (IsSensitiveKey(name) || lower == "key" || lower == "sig" || strings.HasSuffix(lower, "signature")) {
			params[i] = name + "=" + RedactedPlaceholder
		}
	}
	return scheme + "://" + path + "?" + strings.Join(params, "&")
}

// RedactCredentialArgs redacts credential-bearing CLI argument values
// (--token x, --api-key=y, SECRET=z) while keeping flag names visible.
func RedactCredentialArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if m := credArgFlagRe.FindStringSubmatchIndex(arg); m != nil {
			if m[4] >= 0 {
				if eq := strings.IndexByte(arg, '='); eq >= 0 {
					out = append(out, arg[:eq]+"="+RedactedPlaceholder)
					continue
				}
			}
			out = append(out, arg)
			if i+1 < len(args) && !credArgNextFlag.MatchString(args[i+1]) {
				out = append(out, RedactedPlaceholder)
				i++
			}
			continue
		}
		if pm := credArgPairRe.FindStringSubmatch(arg); pm != nil && IsSensitiveKey(pm[1]) {
			out = append(out, pm[1]+"="+RedactedPlaceholder)
			continue
		}
		out = append(out, arg)
	}
	return out
}

// RedactToolValue recursively redacts tool data without imposing a preview limit.
func RedactToolValue(v any) any {
	return redactValue(v, RedactToolText)
}

// ToolPreview keeps structured values for the Host and redacts before clipping
// so a cut through a credential cannot defeat redaction.
func ToolPreview(raw json.RawMessage) any {
	var value any
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value == nil {
		return nil
	}
	safe := RedactToolValue(value)
	const limit = 32 << 10
	encoded, err := MarshalCompactJSON(safe)
	if err != nil {
		return nil
	}
	if len(encoded) <= limit {
		return safe
	}
	preview, ok := safe.(string)
	if !ok {
		preview = string(encoded)
	}
	return map[string]any{"truncated": true, "preview": TruncateUTF8Bytes(preview, limit)}
}

// BoundJSONField enforces a UTF-8 JSON byte limit on activity details,
// returning {"truncated":true} when the serialized JSON exceeds maxBytes.
func BoundJSONField(v any, maxBytes int) any {
	if v == nil || maxBytes <= 0 {
		return v
	}
	raw, err := MarshalCompactJSON(v)
	if err == nil && len(raw) <= maxBytes {
		return v
	}
	return map[string]any{"truncated": true}
}

// BoundPresentationData enforces maxBytes on activity presentation.data while
// preserving required discriminator fields for canonical presentation types.
func BoundPresentationData(presType string, data any, maxBytes int) any {
	if data == nil || maxBytes <= 0 {
		return data
	}
	raw, err := MarshalCompactJSON(data)
	if err == nil && len(raw) <= maxBytes {
		return data
	}
	m, ok := data.(map[string]any)
	if !ok {
		return map[string]any{"truncated": true}
	}
	out := map[string]any{"truncated": true}
	copyStr := func(k string, fallback string) {
		if s, ok := m[k].(string); ok && s != "" {
			if len(s) > 4096 {
				s = TruncateUTF8Bytes(s, 4096)
			}
			out[k] = s
			return
		}
		if fallback != "" {
			out[k] = fallback
		}
	}
	switch presType {
	case "tool":
		copyStr("name", "tool")
	case "command":
		copyStr("command", "command")
	case "search":
		copyStr("query", "search")
	case "file":
		copyStr("path", ".")
		copyStr("operation", "read")
	case "agent":
		copyStr("agentId", "agent")
		copyStr("state", "running")
	case "notice":
		copyStr("message", "notice")
	}
	return out
}

// StableCustomizationID computes the canonical gian.proxy/2.3 stable item ID:
// "ci1_" + sha256(join([provider, kind, scopeKey, canonicalSourceLocator, nativeIdentity], "\x00")).hex()[:32].
func StableCustomizationID(provider, kind, scopeKey, canonicalSourceLocator, nativeIdentity string) string {
	payload := strings.Join([]string{
		provider,
		kind,
		scopeKey,
		canonicalSourceLocator,
		nativeIdentity,
	}, "\x00")
	sum := sha256.Sum256([]byte(payload))
	return "ci1_" + hex.EncodeToString(sum[:])[:32]
}

// IsCustomizationStableID validates a ci1_<32-hex> customization identifier.
func IsCustomizationStableID(id string) bool {
	return stableIDRe.MatchString(id)
}

// NewUUID generates a random RFC 4122 v4 UUID string without external deps.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
