package proxysdk

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"sync"
	"unicode/utf8"
)

// FrameReader reads NDJSON lines of arbitrary length up to maxBytes (default
// MaxNDJSONLineBytes), stripping an optional trailing CR and validating strict
// UTF-8. It uses bufio.Reader directly so lines larger than bufio.Scanner's
// default 64 KiB token buffer never fail prematurely.
type FrameReader struct {
	r               *bufio.Reader
	maxBytes        int
	recoverOversize bool
	discardTail     bool
}

// NewFrameReader creates a FrameReader with the specified max line length.
// If maxBytes <= 0, MaxNDJSONLineBytes (16 MiB) is used.
func NewFrameReader(r io.Reader, maxBytes int) *FrameReader {
	if maxBytes <= 0 {
		maxBytes = MaxNDJSONLineBytes
	}
	return &FrameReader{
		r:        bufio.NewReaderSize(r, 64*1024),
		maxBytes: maxBytes,
	}
}

// ReadLine reads the next NDJSON line without the trailing LF (or CRLF).
// Returns io.EOF when the stream ends with no remaining bytes.
// Framing violations are fatal by default. Live servers can opt into
// rejecting an oversized request without terminating unrelated sessions.
func (fr *FrameReader) ReadLine() (string, error) {
	// Report the overflow immediately, then skip the rest in bounded chunks
	// before parsing another request. Never interpret a suffix as a new RPC.
	for fr.discardTail {
		_, err := fr.r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		fr.discardTail = false
		if err != nil {
			return "", err
		}
	}
	var buf []byte
	for {
		frag, err := fr.r.ReadSlice('\n')
		if len(frag) > 0 {
			buf = append(buf, frag...)
		}
		if err == nil {
			line := buf[:len(buf)-1]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if len(line) > fr.maxBytes {
				return "", &WireRequestError{
					Code:    CodeParseError,
					Message: fmt.Sprintf("NDJSON line is %d bytes; maximum is %d.", len(line), fr.maxBytes),
					Fatal:   !fr.recoverOversize,
				}
			}
			if !utf8.Valid(line) {
				return "", &WireRequestError{
					Code:    CodeParseError,
					Message: "NDJSON line is not valid UTF-8.",
					Fatal:   true,
				}
			}
			return string(line), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			limit := fr.maxBytes
			if len(buf) > 0 && buf[len(buf)-1] == '\r' {
				limit = fr.maxBytes + 1
			}
			if len(buf) > limit {
				fr.discardTail = fr.recoverOversize
				return "", &WireRequestError{
					Code:    CodeParseError,
					Message: fmt.Sprintf("NDJSON line exceeds %d bytes before newline.", fr.maxBytes),
					Fatal:   !fr.recoverOversize,
				}
			}
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 {
				return "", io.EOF
			}
			line := buf
			if line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if len(line) > fr.maxBytes {
				return "", &WireRequestError{
					Code:    CodeParseError,
					Message: fmt.Sprintf("NDJSON line is %d bytes; maximum is %d.", len(line), fr.maxBytes),
					Fatal:   true,
				}
			}
			if !utf8.Valid(line) {
				return "", &WireRequestError{
					Code:    CodeParseError,
					Message: "NDJSON line is not valid UTF-8.",
					Fatal:   true,
				}
			}
			return string(line), nil
		}
		return "", err
	}
}

// MarshalCompactJSON encodes v as compact JSON without escaping HTML
// characters (<, >, &).
func MarshalCompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// MarshalJSJSON encodes v matching ECMAScript JSON.stringify byte-for-byte,
// preserving literal UTF-8 U+2028 (LINE SEPARATOR) and U+2029 (PARAGRAPH
// SEPARATOR) instead of Go's default \u2028/\u2029 escapes, and never
// HTML-escaping <, >, &. Used for cryptographic canonical payloads (HMAC
// host-binding proofs and quota identity digests).
func MarshalJSJSON(v any) ([]byte, error) {
	raw, err := MarshalCompactJSON(v)
	if err != nil {
		return nil, err
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	writeJSValue(&buf, generic)
	return buf.Bytes(), nil
}

func writeJSValue(buf *bytes.Buffer, v any) {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString(val.String())
	case float64:
		buf.WriteString(strconv.FormatFloat(val, 'f', -1, 64))
	case string:
		writeJSString(buf, val)
	case []any:
		buf.WriteByte('[')
		for i, elem := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSValue(buf, elem)
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSString(buf, k)
			buf.WriteByte(':')
			writeJSValue(buf, val[k])
		}
		buf.WriteByte('}')
	default:
		b, _ := MarshalCompactJSON(val)
		buf.Write(b)
	}
}

func writeJSString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				// Emit all other valid Unicode runes directly in UTF-8,
				// including U+2028, U+2029, <, >, and &, matching JS JSON.stringify.
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

// ErrFrameLimitExceeded indicates an outbound JSON-RPC frame exceeded maxBytes.
var ErrFrameLimitExceeded = errors.New("proxy output exceeds the negotiated frame limit")

// FrameWriter serializes and writes NDJSON frames to an io.Writer under a
// mutex so concurrent responses and notifications never interleave mid-line.
type FrameWriter struct {
	mu       sync.Mutex
	w        io.Writer
	maxBytes int
	toError  ErrorMapper
}

// NewFrameWriter creates a synchronized NDJSON writer.
func NewFrameWriter(w io.Writer, maxBytes int, mapper ErrorMapper) *FrameWriter {
	if maxBytes <= 0 {
		maxBytes = MaxNDJSONLineBytes
	}
	if mapper == nil {
		mapper = DefaultErrorMapper
	}
	return &FrameWriter{
		w:        w,
		maxBytes: maxBytes,
		toError:  mapper,
	}
}

// WriteValue marshals v to a single JSON line and writes it atomically.
func (fw *FrameWriter) WriteValue(v any) error {
	payload, err := MarshalCompactJSON(v)
	if err != nil {
		return err
	}
	lineLen := len(payload) + 1
	if fw.maxBytes > 0 && lineLen > fw.maxBytes {
		return fmt.Errorf("%w (%d > %d bytes)", ErrFrameLimitExceeded, lineLen, fw.maxBytes)
	}
	line := make([]byte, lineLen)
	copy(line, payload)
	line[len(payload)] = '\n'

	fw.mu.Lock()
	defer fw.mu.Unlock()
	_, err = fw.w.Write(line)
	return err
}

type jsonrpcSuccessEnvelope struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Result  any    `json:"result"`
}

type jsonrpcErrorEnvelope struct {
	JSONRPC string             `json:"jsonrpc"`
	ID      *string            `json:"id"`
	Error   JSONRPCErrorObject `json:"error"`
}

type jsonrpcNotificationEnvelope struct {
	Extensions map[string]any `json:"extensions,omitempty"`
	JSONRPC    string         `json:"jsonrpc"`
	Method     string         `json:"method"`
	Params     any            `json:"params"`
}

// WriteResult writes a JSON-RPC 2.0 success response. If the serialized result
// exceeds maxBytes, it fails closed by emitting a bounded RUNTIME_ERROR
// JSON-RPC error response for the same id so the Host never hangs waiting.
func (fw *FrameWriter) WriteResult(id string, result any) error {
	err := fw.WriteValue(jsonrpcSuccessEnvelope{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  result,
	})
	if errors.Is(err, ErrFrameLimitExceeded) {
		return fw.WriteError(&id, ErrRuntimeError("Proxy output exceeds the negotiated frame limit.", false))
	}
	return err
}

// WriteError writes a JSON-RPC 2.0 error response. Pass nil id when no valid
// request id could be recovered.
func (fw *FrameWriter) WriteError(id *string, err error) error {
	obj := fw.toError(err)
	werr := fw.WriteValue(jsonrpcErrorEnvelope{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error:   obj,
	})
	if errors.Is(werr, ErrFrameLimitExceeded) {
		// Fall back to a minimal bounded error frame so the request is always answered.
		return fw.WriteValue(jsonrpcErrorEnvelope{
			JSONRPC: JSONRPCVersion,
			ID:      id,
			Error:   ErrRuntimeError("Proxy error payload exceeded frame limit.", false).ToJSONRPC(),
		})
	}
	return werr
}

// WriteNotification writes a JSON-RPC 2.0 notification (no id field).
func (fw *FrameWriter) WriteNotification(method string, params any) error {
	var extensions map[string]any
	if method == NotifyUsageUpdated {
		extensions = usageExtensions(params)
	}
	return fw.WriteValue(jsonrpcNotificationEnvelope{
		Extensions: extensions,
		JSONRPC:    JSONRPCVersion,
		Method:     method,
		Params:     params,
	})
}
