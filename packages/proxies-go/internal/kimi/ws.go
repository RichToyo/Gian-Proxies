package kimi

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	wsOpCont  = 0x0
	wsOpText  = 0x1
	wsOpBin   = 0x2
	wsOpClose = 0x8
	wsOpPing  = 0x9
	wsOpPong  = 0xa

	maxWSMessageBytes = 32 * 1024 * 1024
	wsWriteTimeout    = 10 * time.Second
	wsCloseTimeout    = 2 * time.Second
)

// wsClient is a minimal, zero-dependency RFC 6455 WebSocket client for loopback
// communication with `kimi web`'s `/api/v1/ws` endpoint.
type wsClient struct {
	conn         net.Conn
	br           *bufio.Reader
	writeMu      sync.Mutex
	closed       bool
	closeMu      sync.Mutex
	writeTimeout time.Duration
}

func dialWS(rawURL string, headers map[string]string, timeout time.Duration) (*wsClient, error) {
	return dialWSContext(context.Background(), rawURL, headers, timeout)
}

func dialWSContext(ctx context.Context, rawURL string, headers map[string]string, timeout time.Duration) (*wsClient, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" && u.Scheme != "http" {
		return nil, fmt.Errorf("unsupported WebSocket URL scheme %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var reqBuf strings.Builder
	reqBuf.WriteString("GET " + path + " HTTP/1.1\r\n")
	reqBuf.WriteString("Host: " + u.Host + "\r\n")
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	reqBuf.WriteString("Sec-WebSocket-Key: " + wsKey + "\r\n")
	for k, v := range headers {
		reqBuf.WriteString(k + ": " + v + "\r\n")
	}
	reqBuf.WriteString("\r\n")

	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write([]byte(reqBuf.String())); err != nil {
		_ = conn.Close()
		return nil, err
	}

	// ReadResponse does not enforce an HTTP header limit. Keep any bytes
	// read ahead from the first WebSocket frame when lifting the limit.
	handshake := &io.LimitedReader{R: conn, N: 1 << 20}
	br := bufio.NewReaderSize(handshake, 64*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("WebSocket upgrade refused (HTTP %d)", resp.StatusCode)
	}
	expectedAccept := computeWSAccept(wsKey)
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != expectedAccept {
		_ = conn.Close()
		return nil, errors.New("invalid Sec-WebSocket-Accept header")
	}
	handshake.N = math.MaxInt64
	_ = conn.SetDeadline(time.Time{})

	return &wsClient{conn: conn, br: br}, nil
}

func computeWSAccept(key string) string {
	const guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	h := sha1.Sum([]byte(key + guid))
	return base64.StdEncoding.EncodeToString(h[:])
}

func (c *wsClient) SendText(payload string) error {
	return c.writeFrame(wsOpText, []byte(payload))
}

func (c *wsClient) Close() error {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return nil
	}
	c.closed = true
	c.closeMu.Unlock()

	var body [2]byte
	binary.BigEndian.PutUint16(body[:], 1000)
	_ = c.writeFrameWithTimeout(wsOpClose, body[:], wsCloseTimeout)
	return c.conn.Close()
}

func (c *wsClient) writeFrame(opcode byte, payload []byte) error {
	timeout := c.writeTimeout
	if timeout <= 0 {
		timeout = wsWriteTimeout
	}
	return c.writeFrameWithTimeout(opcode, payload, timeout)
}

func (c *wsClient) writeFrameWithTimeout(opcode byte, payload []byte, timeout time.Duration) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if timeout > 0 {
		_ = c.conn.SetWriteDeadline(time.Now().Add(timeout))
		defer func() { _ = c.conn.SetWriteDeadline(time.Time{}) }()
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	n := len(payload)
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, 0x80|127)
		hdr = append(hdr, ext[:]...)
	}
	hdr = append(hdr, mask[:]...)

	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

func validWSCloseCode(code uint16) bool {
	if code < 1000 || code >= 5000 {
		return false
	}
	switch code {
	case 1004, 1005, 1006, 1015:
		return false
	}
	if code >= 1016 && code < 3000 {
		return false
	}
	return true
}

// ReadText reads the next complete text message, automatically replying to pings
// and enforcing RFC 6455 masking, control-frame, close-frame, and continuation rules.
func (c *wsClient) ReadText() (string, error) {
	var msgBuf []byte
	var assembling bool
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.br, h[:]); err != nil {
			return "", err
		}
		fin := (h[0] & 0x80) != 0
		rsv := h[0] & 0x70
		opcode := h[0] & 0x0f
		masked := (h[1] & 0x80) != 0
		length := uint64(h[1] & 0x7f)

		if rsv != 0 {
			return "", errors.New("WebSocket protocol error: non-zero RSV bits")
		}
		// RFC 6455 section 5.1: server-to-client frames MUST NOT be masked.
		if masked {
			return "", errors.New("WebSocket protocol error: server frame must not be masked")
		}
		isControl := opcode >= 0x08
		if isControl {
			if !fin {
				return "", errors.New("WebSocket protocol error: fragmented control frame")
			}
			if length > 125 {
				return "", errors.New("WebSocket protocol error: control frame exceeds 125 bytes")
			}
		}

		if length == 126 {
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return "", err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
			// RFC 6455 section 5.2: minimal length encoding required.
			if length < 126 {
				return "", errors.New("WebSocket protocol error: non-minimal 16-bit length encoding")
			}
		} else if length == 127 {
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return "", err
			}
			length = binary.BigEndian.Uint64(ext[:])
			if length&(1<<63) != 0 || length <= 0xffff {
				return "", errors.New("WebSocket protocol error: non-minimal or invalid 64-bit length encoding")
			}
		}
		if length > maxWSMessageBytes || uint64(len(msgBuf))+length > maxWSMessageBytes {
			return "", errors.New("WebSocket message exceeds maximum size")
		}
		payload := make([]byte, length)
		if length > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return "", err
			}
		}

		switch opcode {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, payload)
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			if len(payload) == 1 {
				return "", errors.New("WebSocket protocol error: invalid 1-byte close frame")
			}
			if len(payload) >= 2 {
				code := binary.BigEndian.Uint16(payload[:2])
				if !validWSCloseCode(code) {
					return "", fmt.Errorf("WebSocket protocol error: invalid close status code %d", code)
				}
				if len(payload) > 2 && !utf8.Valid(payload[2:]) {
					return "", errors.New("WebSocket protocol error: invalid UTF-8 in close reason")
				}
			}
			replyLen := len(payload)
			if replyLen > 2 {
				replyLen = 2
			}
			_ = c.writeFrameWithTimeout(wsOpClose, payload[:replyLen], wsCloseTimeout)
			return "", io.EOF
		case wsOpText:
			if assembling {
				return "", errors.New("WebSocket protocol error: unexpected data frame during continuation")
			}
			msgBuf = append(msgBuf[:0], payload...)
			if fin {
				if !utf8.Valid(msgBuf) {
					return "", errors.New("WebSocket protocol error: invalid UTF-8 in text frame")
				}
				return string(msgBuf), nil
			}
			assembling = true
		case wsOpCont:
			if !assembling {
				return "", errors.New("WebSocket protocol error: unexpected continuation frame")
			}
			msgBuf = append(msgBuf, payload...)
			if fin {
				assembling = false
				if !utf8.Valid(msgBuf) {
					return "", errors.New("WebSocket protocol error: invalid UTF-8 in text frame")
				}
				return string(msgBuf), nil
			}
		case wsOpBin:
			return "", errors.New("WebSocket protocol error: unsupported binary frame")
		default:
			return "", fmt.Errorf("WebSocket protocol error: unknown opcode 0x%x", opcode)
		}
	}
}
