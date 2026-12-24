package kimi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestHelperProcess emulates the real `kimi` CLI across all 3 modes:
//   - `kimi --version` -> `kimi 2.10.1`
//   - `kimi web --json ...` -> loopback HTTP REST + real RFC 6455 WebSocket `/api/v1/ws`
//   - `kimi acp` -> ACP v1 stdio JSON-RPC server with `/mcp`, permissions, and `session/cancel`
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_KIMI") != "1" {
		return
	}
	defer os.Exit(0)

	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	var cliArgs []string
	if sep >= 0 {
		cliArgs = os.Args[sep+1:]
	}
	if len(cliArgs) == 0 {
		os.Exit(2)
	}

	if cliArgs[0] == "--version" {
		if pidFile := os.Getenv("FAKE_KIMI_SLOW_VERSION_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
			time.Sleep(10 * time.Second)
		}
		fmt.Println("kimi 2.10.1")
		return
	}
	if cliArgs[0] == "acp" {
		runFakeKimiACP()
		return
	}
	if cliArgs[0] == "web" {
		runFakeKimiWeb()
		return
	}
	os.Exit(2)
}

func runFakeKimiWeb() {
	const token = "fake-kimi-token-123"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(3)
	}
	defer ln.Close()

	var (
		mu             sync.Mutex
		wsConns        []net.Conn
		sessions       = make(map[string]map[string]any)
		lastPromptByS  = make(map[string]string)
		turnSeqByS     = make(map[string]int)
		pendingTurnByS = make(map[string]map[string]any)
		sessSeq        int
		shutdown       = make(chan struct{})
	)

	sendWSFrame := func(c net.Conn, payload string) {
		data := []byte(payload)
		var hdr []byte
		hdr = append(hdr, 0x81) // FIN + text
		if len(data) < 126 {
			hdr = append(hdr, byte(len(data)))
		} else {
			hdr = append(hdr, 126, byte(len(data)>>8), byte(len(data)))
		}
		_, _ = c.Write(append(hdr, data...))
	}

	broadcast := func(v any) {
		b, _ := json.Marshal(v)
		mu.Lock()
		conns := append([]net.Conn(nil), wsConns...)
		mu.Unlock()
		for _, c := range conns {
			sendWSFrame(c, string(b))
		}
	}

	writeEnv := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok", "data": data})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeEnv(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/v1/shutdown", func(w http.ResponseWriter, r *http.Request) {
		writeEnv(w, map[string]any{"ok": true})
		select {
		case <-shutdown:
		default:
			close(shutdown)
		}
	})
	mux.HandleFunc("/api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		writeEnv(w, map[string]any{
			"items": []map[string]any{
				{
					"model":           "kimi-k2-thinking",
					"display_name":    "Kimi K2 Thinking",
					"provider":        "managed:kimi-code",
					"capabilities":    []string{"thinking"},
					"support_efforts": []string{"low", "medium", "high"},
					"default_effort":  "medium",
				},
			},
		})
	})
	mux.HandleFunc("/api/v1/config", func(w http.ResponseWriter, r *http.Request) {
		writeEnv(w, map[string]any{
			"default_model": "kimi-k2-thinking",
			"models": map[string]any{
				"kimi-k2-thinking": map[string]any{"provider": "managed:kimi-code"},
			},
		})
	})
	mux.HandleFunc("/api/v1/auth", func(w http.ResponseWriter, r *http.Request) {
		writeEnv(w, map[string]any{
			"managed_provider": map[string]any{"name": "managed:kimi-code", "status": "authenticated"},
		})
	})
	mux.HandleFunc("/api/v1/oauth/userinfo", func(w http.ResponseWriter, r *http.Request) {
		writeEnv(w, map[string]any{
			"kind":     "ok",
			"userInfo": map[string]any{"userId": "kimi-user-42"},
		})
	})
	mux.HandleFunc("/api/v1/oauth/usage", func(w http.ResponseWriter, r *http.Request) {
		writeEnv(w, map[string]any{
			"kind": "ok",
			"quota": map[string]any{
				"usages": map[string]any{
					"limit5h": map[string]any{"usedRatio": 0.25, "resetAt": "2027-01-01T05:00:00Z"},
					"limit7d": map[string]any{"usedRatio": 0.5, "resetAt": "2027-01-07T00:00:00Z"},
				},
				"extraUsage": map[string]any{"currency": "CNY", "balanceCents": 1234},
			},
		})
	})

	mux.HandleFunc("/api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sessSeq++
			id := fmt.Sprintf("ks-%d", sessSeq)
			sessions[id] = map[string]any{"id": id, "cwd": body["cwd"], "activity": "idle", "title": "New Kimi"}
			s := sessions[id]
			mu.Unlock()
			writeEnv(w, s)
			return
		}
		mu.Lock()
		items := make([]map[string]any, 0, len(sessions))
		for _, s := range sessions {
			items = append(items, s)
		}
		mu.Unlock()
		writeEnv(w, map[string]any{"items": items, "has_more": false})
	})

	mux.HandleFunc("/api/v1/sessions/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/sessions/")
		switch {
		case strings.HasSuffix(rest, ":fork"):
			mu.Lock()
			sessSeq++
			id := fmt.Sprintf("ks-fork-%d", sessSeq)
			sessions[id] = map[string]any{"id": id, "cwd": "/tmp", "activity": "idle"}
			s := sessions[id]
			mu.Unlock()
			writeEnv(w, s)

		case strings.HasSuffix(rest, ":delete"):
			id := strings.TrimSuffix(rest, ":delete")
			mu.Lock()
			delete(sessions, id)
			mu.Unlock()
			writeEnv(w, map[string]any{"deleted": true})

		case strings.HasSuffix(rest, "/profile"):
			writeEnv(w, map[string]any{"ok": true})

		case strings.HasSuffix(rest, "/agents/main/turns"):
			// Multi-page ordinal history (>100 turns across 2 pages) to verify P1-5 pagination.
			const totalTurns = 105
			pageSize := 200
			if ps := r.URL.Query().Get("page_size"); ps != "" {
				var parsed int
				if _, err := fmt.Sscanf(ps, "%d", &parsed); err == nil && parsed > 0 {
					pageSize = parsed
				}
			}
			// Cap fake server page size at 60 to force multi-page has_more pagination!
			if pageSize > 60 {
				pageSize = 60
			}
			beforeOrd := totalTurns
			if bo := r.URL.Query().Get("before_ordinal"); bo != "" {
				var parsed int
				if _, err := fmt.Sscanf(bo, "%d", &parsed); err == nil {
					beforeOrd = parsed
				}
			}
			startOrd := beforeOrd - pageSize
			hasMore := true
			if startOrd <= 0 {
				startOrd = 0
				hasMore = false
			}
			turns := make([]map[string]any, 0, beforeOrd-startOrd)
			for ord := startOrd; ord < beforeOrd; ord++ {
				pid := fmt.Sprintf("p-hist-%d", ord)
				turns = append(turns, map[string]any{
					"turn_id":     fmt.Sprintf("nt-hist-%d", ord),
					"ordinal":     ord,
					"turn_number": ord + 1,
					"status":      "ended",
					"outcome":     "completed",
					"prompt_id":   pid,
					"created_at":  "2026-12-13T00:00:00Z",
					"items": []map[string]any{
						{"item_id": fmt.Sprintf("u-%d", ord), "type": "user_message", "placement": "opener", "prompt_ids": []string{pid}, "text": fmt.Sprintf("history prompt %d", ord)},
						{"item_id": fmt.Sprintf("r-%d", ord), "type": "reasoning", "status": "ended", "text": "thought"},
						{"item_id": fmt.Sprintf("a-%d", ord), "type": "assistant_message", "status": "ended", "text": fmt.Sprintf("history reply %d", ord)},
					},
				})
			}
			writeEnv(w, map[string]any{"turns": turns, "has_more": hasMore})

		case strings.HasSuffix(rest, "/prompts"):
			sid := strings.TrimSuffix(rest, "/prompts")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			pid, _ := body["prompt_id"].(string)
			content, _ := body["content"].([]any)
			promptText := ""
			if len(content) > 0 {
				if first, ok := content[0].(map[string]any); ok {
					promptText, _ = first["text"].(string)
				}
			}
			mu.Lock()
			turnSeqByS[sid]++
			tnum := turnSeqByS[sid]
			ntid := fmt.Sprintf("nt-%s-%d", sid, tnum)
			lastPromptByS[sid] = pid
			mu.Unlock()
			nowTS := time.Now().UTC().Format(time.RFC3339Nano)

			if strings.Contains(promptText, "missing-prompt-id") {
				writeEnv(w, map[string]any{"status": "running"})
				return
			}
			if strings.Contains(promptText, "mismatch-prompt-id") {
				writeEnv(w, map[string]any{"prompt_id": "wrong-prompt-id", "status": "running"})
				return
			}

			// Test pre-admission WS buffering: emit opener + delta BEFORE responding to HTTP /prompts!
			if strings.Contains(promptText, "pre-admit-race") {
				broadcast(map[string]any{
					"type": "turn.started", "session_id": sid, "agent_id": "main",
					"event_created_at": nowTS,
					"turn":             map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "running"},
				})
				broadcast(map[string]any{
					"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid,
					"event_created_at": nowTS,
					"item":             map[string]any{"item_id": "u-pre", "type": "user_message", "placement": "opener", "prompt_ids": []string{pid}, "text": promptText},
				})
				broadcast(map[string]any{
					"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid,
					"event_created_at": nowTS,
					"item":             map[string]any{"item_id": "m-pre", "type": "assistant_message", "status": "running", "text": "early "},
				})
				time.Sleep(25 * time.Millisecond)
				writeEnv(w, map[string]any{"prompt_id": pid, "status": "running"})
				go func() {
					time.Sleep(15 * time.Millisecond)
					broadcast(map[string]any{
						"type": "item.delta", "session_id": sid, "agent_id": "main", "turn_id": ntid,
						"item_id": "m-pre", "field": "text", "delta": "bird", "event_created_at": nowTS,
					})
					broadcast(map[string]any{
						"type": "item.ended", "session_id": sid, "agent_id": "main", "turn_id": ntid,
						"event_created_at": nowTS,
						"item":             map[string]any{"item_id": "m-pre", "type": "assistant_message", "status": "ended", "text": "early bird"},
					})
					broadcast(map[string]any{
						"type": "turn.ended", "session_id": sid, "agent_id": "main",
						"event_created_at": nowTS,
						"turn":             map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "ended", "outcome": "completed"},
					})
				}()
				return
			}

			writeEnv(w, map[string]any{"prompt_id": pid, "status": "running"})

			go func() {
				time.Sleep(15 * time.Millisecond)
				// Also emit a foreign client's turn to prove prompt-ownership isolation!
				broadcast(map[string]any{
					"type": "turn.started", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
					"turn": map[string]any{"turn_id": "foreign-turn", "turn_number": 999, "status": "running"},
				})
				broadcast(map[string]any{
					"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": "foreign-turn", "event_created_at": nowTS,
					"item": map[string]any{"item_id": "fu-1", "type": "user_message", "placement": "opener", "prompt_ids": []string{"other-client-prompt"}, "text": "foreign"},
				})
				broadcast(map[string]any{
					"type": "turn.ended", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
					"turn": map[string]any{"turn_id": "foreign-turn", "turn_number": 999, "status": "ended", "outcome": "completed"},
				})

				if strings.Contains(promptText, "disconnect-resync") {
					broadcast(map[string]any{
						"type": "turn.started", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
						"turn": map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "running"},
					})
					broadcast(map[string]any{
						"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
						"item": map[string]any{"item_id": "u-dr", "type": "user_message", "placement": "opener", "prompt_ids": []string{pid}, "text": promptText},
					})
					broadcast(map[string]any{
						"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
						"item": map[string]any{"item_id": "m-dr", "type": "assistant_message", "status": "running", "text": "part1-"},
					})
					// Prepare snapshot for when proxy reconnects & resubscribes!
					mu.Lock()
					pendingTurnByS[sid] = map[string]any{
						"turn_id": ntid, "turn_number": tnum, "status": "ended", "outcome": "completed",
						"items": []map[string]any{
							{"item_id": "u-dr", "type": "user_message", "placement": "opener", "prompt_ids": []string{pid}, "text": promptText},
							{"item_id": "m-dr", "type": "assistant_message", "status": "ended", "text": "part1-part2"},
						},
					}
					conns := append([]net.Conn(nil), wsConns...)
					wsConns = nil
					mu.Unlock()
					time.Sleep(15 * time.Millisecond)
					for _, c := range conns {
						_ = c.Close()
					}
					return
				}

				if strings.Contains(promptText, "fail-mid-turn") {
					broadcast(map[string]any{
						"type": "turn.started", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
						"turn": map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "running"},
					})
					broadcast(map[string]any{
						"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
						"item": map[string]any{"item_id": "u-f", "type": "user_message", "placement": "opener", "prompt_ids": []string{pid}, "text": promptText},
					})
					broadcast(map[string]any{
						"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
						"item": map[string]any{"item_id": "m-fail", "type": "assistant_message", "status": "running", "text": "partial text"},
					})
					broadcast(map[string]any{
						"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
						"item": map[string]any{"item_id": "tool-fail", "type": "tool_call", "name": "Shell", "status": "running"},
					})
					time.Sleep(15 * time.Millisecond)
					broadcast(map[string]any{
						"type": "turn.ended", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
						"turn": map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "ended", "outcome": "failed", "end_reason": "error", "error": map[string]any{"message": "boom"}},
					})
					return
				}
				if strings.Contains(promptText, "need-approval") {
					broadcast(map[string]any{
						"type": "turn.started", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
						"turn": map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "running"},
					})
					broadcast(map[string]any{
						"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
						"item": map[string]any{"item_id": "u-app", "type": "user_message", "placement": "opener", "prompt_ids": []string{pid}, "text": promptText},
					})
					broadcast(map[string]any{
						"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
						"item": map[string]any{"item_id": "tc-app-1", "type": "tool_call", "name": "Shell", "status": "running", "interaction_id": "int-web-1"},
					})
					broadcast(map[string]any{
						"type": "interaction", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
						"interaction_id": "int-web-1", "tool_call_id": "tc-app-1", "kind": "approval", "status": "pending", "title": "Run tool",
					})
					return
				}

				broadcast(map[string]any{
					"type": "turn.started", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
					"turn": map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "running"},
				})
				broadcast(map[string]any{
					"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
					"item": map[string]any{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []string{pid}, "text": promptText},
				})
				broadcast(map[string]any{
					"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
					"item": map[string]any{"item_id": "th-1", "type": "reasoning", "status": "running", "text": "analyzing"},
				})
				broadcast(map[string]any{
					"type": "item.ended", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
					"item": map[string]any{"item_id": "th-1", "type": "reasoning", "status": "ended", "text": "analyzing"},
				})
				broadcast(map[string]any{
					"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
					"item": map[string]any{"item_id": "m-1", "type": "assistant_message", "status": "running", "text": "Hello "},
				})
				broadcast(map[string]any{
					"type": "item.delta", "session_id": sid, "agent_id": "main", "turn_id": ntid,
					"item_id": "m-1", "field": "text", "delta": "from native kimi web!", "event_created_at": nowTS,
				})
				broadcast(map[string]any{
					"type": "item.ended", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
					"item": map[string]any{"item_id": "m-1", "type": "assistant_message", "status": "ended", "text": "Hello from native kimi web!"},
				})
				broadcast(map[string]any{"type": "context", "session_id": sid, "agent_id": "main", "used": 200, "window": 128000})
				broadcast(map[string]any{
					"type": "turn.ended", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
					"turn": map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "ended", "outcome": "completed"},
				})
			}()

		case strings.Contains(rest, "/interactions/"):
			sid := strings.Split(rest, "/interactions/")[0]
			mu.Lock()
			tnum := turnSeqByS[sid]
			ntid := fmt.Sprintf("nt-%s-%d", sid, tnum)
			mu.Unlock()
			nowTS := time.Now().UTC().Format(time.RFC3339Nano)
			writeEnv(w, map[string]any{"ok": true})
			go func() {
				time.Sleep(15 * time.Millisecond)
				broadcast(map[string]any{
					"type": "item.started", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
					"item": map[string]any{"item_id": "m-app", "type": "assistant_message", "status": "running", "text": "approved ok"},
				})
				broadcast(map[string]any{
					"type": "item.ended", "session_id": sid, "agent_id": "main", "turn_id": ntid, "event_created_at": nowTS,
					"item": map[string]any{"item_id": "m-app", "type": "assistant_message", "status": "ended", "text": "approved ok"},
				})
				broadcast(map[string]any{
					"type": "turn.ended", "session_id": sid, "agent_id": "main", "event_created_at": nowTS,
					"turn": map[string]any{"turn_id": ntid, "turn_number": tnum, "status": "ended", "outcome": "completed"},
				})
			}()

		case strings.HasSuffix(rest, ":abort"):
			writeEnv(w, map[string]any{"aborted": true})

		default:
			mu.Lock()
			s := sessions[rest]
			mu.Unlock()
			if s == nil {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 40401, "msg": "not found", "data": nil})
				return
			}
			writeEnv(w, s)
		}
	})

	mux.HandleFunc("/api/v1/ws", func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-WebSocket-Key")
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		accept := computeWSAccept(key)
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()

		mu.Lock()
		wsConns = append(wsConns, conn)
		mu.Unlock()

		// Read client masked frames and answer subscribe ACKs.
		go func() {
			defer conn.Close()
			for {
				var h [2]byte
				if _, err := io.ReadFull(rw, h[:]); err != nil {
					return
				}
				op := h[0] & 0x0f
				masked := (h[1] & 0x80) != 0
				n := uint64(h[1] & 0x7f)
				if n == 126 {
					var ext [2]byte
					_, _ = io.ReadFull(rw, ext[:])
					n = uint64(binary.BigEndian.Uint16(ext[:]))
				}
				var mask [4]byte
				if masked {
					_, _ = io.ReadFull(rw, mask[:])
				}
				payload := make([]byte, n)
				if n > 0 {
					_, _ = io.ReadFull(rw, payload)
				}
				if masked {
					for i := range payload {
						payload[i] ^= mask[i%4]
					}
				}
				if op == wsOpClose {
					return
				}
				if op == wsOpText {
					var msg map[string]any
					if json.Unmarshal(payload, &msg) == nil && msg["type"] == "subscribe" {
						ack, _ := json.Marshal(map[string]any{"type": "response", "request_id": msg["request_id"], "code": 0})
						sendWSFrame(conn, string(ack))
						sid, _ := msg["session_id"].(string)
						mu.Lock()
						snapTurn := pendingTurnByS[sid]
						delete(pendingTurnByS, sid)
						mu.Unlock()
						if snapTurn != nil {
							snapMsg, _ := json.Marshal(map[string]any{
								"type":             "turns",
								"session_id":       sid,
								"agent_id":         "main",
								"event_created_at": time.Now().UTC().Format(time.RFC3339Nano),
								"turns":            []any{snapTurn},
							})
							sendWSFrame(conn, string(snapMsg))
						}
					}
				}
			}
		}()
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()

	origin := "http://" + ln.Addr().String()
	ready, _ := json.Marshal(map[string]any{"origin": origin, "token": token})
	fmt.Println(string(ready))

	<-shutdown
	_ = srv.Close()
}

func runFakeKimiACP() {
	var writeMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var (
		mu             sync.Mutex
		nextSessSeq    int
		mcpNames       = make(map[string][]string)
		closedSessions = make(map[string]bool)
		cancelChans    = make(map[string]chan struct{})
	)
	if pidLog := os.Getenv("FAKE_KIMI_ACP_PID_LOG"); pidLog != "" {
		if f, err := os.OpenFile(pidLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
		}
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		var parsedID any
		if len(msg.ID) > 0 {
			_ = json.Unmarshal(msg.ID, &parsedID)
		}
		if logPath := os.Getenv("FAKE_KIMI_ACP_RPC_LOG"); logPath != "" && msg.Method != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = fmt.Fprintf(f, "%d:%s\n", os.Getpid(), msg.Method)
				_ = f.Close()
			}
		}

		switch msg.Method {
		case "initialize":
			omitCap := os.Getenv("FAKE_KIMI_ACP_OMIT_CAP")
			mcpCaps := map[string]any{"http": true}
			sessCaps := map[string]any{
				"resume": map[string]any{},
				"close":  map[string]any{},
			}
			switch omitCap {
			case "http":
				mcpCaps["http"] = false
			case "resume":
				delete(sessCaps, "resume")
			case "resume_false":
				sessCaps["resume"] = false
			case "close":
				delete(sessCaps, "close")
			case "close_false":
				sessCaps["close"] = false
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0", "id": parsedID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "kimi-acp", "version": "2.10.1"},
					"agentCapabilities": map[string]any{
						"mcpCapabilities":     mcpCaps,
						"sessionCapabilities": sessCaps,
					},
				},
			})
		case "session/new", "session/resume":
			var sid string
			if msg.Method == "session/resume" {
				if reqSID, ok := msg.Params["sessionId"].(string); ok && reqSID != "" {
					sid = reqSID
				}
			} else if dupID := os.Getenv("FAKE_KIMI_ACP_DUP_NEW_ID"); dupID != "" {
				sid = dupID
			}
			if sid == "" {
				mu.Lock()
				nextSessSeq++
				sid = fmt.Sprintf("kimi-acp-%d", nextSessSeq)
				mu.Unlock()
			}
			var names []string
			if rawSrvs, ok := msg.Params["mcpServers"].([]any); ok {
				for _, rs := range rawSrvs {
					if m, ok := rs.(map[string]any); ok {
						if n, ok := m["name"].(string); ok {
							names = append(names, n)
						}
					}
				}
			}
			mu.Lock()
			mcpNames[sid] = names
			delete(closedSessions, sid)
			mu.Unlock()
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"sessionId": sid}})
		case "session/prompt":
			sid, _ := msg.Params["sessionId"].(string)
			mu.Lock()
			isClosed := closedSessions[sid]
			mu.Unlock()
			if isClosed {
				writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "error": map[string]any{"code": -32001, "message": "session is closed: " + sid}})
				continue
			}
			prompt, _ := msg.Params["prompt"].([]any)
			text := ""
			if len(prompt) > 0 {
				if first, ok := prompt[0].(map[string]any); ok {
					text, _ = first["text"].(string)
				}
			}
			if text == "/mcp" {
				mu.Lock()
				names := mcpNames[sid]
				mu.Unlock()
				var lines []string
				for _, n := range names {
					lines = append(lines, fmt.Sprintf("- %s (http): connected, 3 tools", n))
				}
				writeJSON(map[string]any{
					"jsonrpc": "2.0", "method": "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": strings.Join(lines, "\n")},
						},
					},
				})
				writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"stopReason": "end_turn"}})
				continue
			}
			if text == "crash-after-reply" {
				writeJSON(map[string]any{
					"jsonrpc": "2.0", "method": "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "before exit"},
						},
					},
				})
				writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"stopReason": "end_turn"}})
				go func() {
					time.Sleep(25 * time.Millisecond)
					os.Exit(1)
				}()
				continue
			}
			if text == "wait-cancel" {
				ch := make(chan struct{})
				mu.Lock()
				cancelChans[sid] = ch
				mu.Unlock()
				go func(id any, sid string, ch chan struct{}) {
					select {
					case <-ch:
						writeJSON(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "cancelled"}})
					case <-time.After(5 * time.Second):
						writeJSON(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
					}
				}(parsedID, sid, ch)
				continue
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{
					"sessionId": sid,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "ACP reply: " + text},
					},
				},
			})
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"stopReason": "end_turn"}})

		case "session/cancel":
			// Strictly notification: NO reply written! Releases waiting prompt.
			sid, _ := msg.Params["sessionId"].(string)
			mu.Lock()
			if ch := cancelChans[sid]; ch != nil {
				close(ch)
				delete(cancelChans, sid)
			}
			mu.Unlock()

		case "session/close":
			sid, _ := msg.Params["sessionId"].(string)
			delayMS, _ := strconv.Atoi(os.Getenv("FAKE_KIMI_ACP_CLOSE_DELAY_MS"))
			failClose := os.Getenv("FAKE_KIMI_ACP_CLOSE_FAIL") == "1"
			finishClose := func(id any, sessionID string) {
				if delayMS > 0 {
					time.Sleep(time.Duration(delayMS) * time.Millisecond)
				}
				if failClose {
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32000, "message": "close failed"}})
					return
				}
				mu.Lock()
				closedSessions[sessionID] = true
				mu.Unlock()
				writeJSON(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"ok": true}})
			}
			if delayMS > 0 {
				go finishClose(parsedID, sid)
			} else {
				finishClose(parsedID, sid)
			}

		case "session/delete", "session/set_config_option", "session/set_mode":
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"ok": true}})
		}
	}
}

func dumpKimiSchemaRecord(kind string, payload any) {
	p := os.Getenv("GIAN_SCHEMA_DUMP_FILE")
	if p == "" {
		return
	}
	line, err := proxysdk.MarshalCompactJSON(map[string]any{"proxy": "kimi", "kind": kind, "payload": payload})
	if err != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}

func makeFakeKimiWrapper(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "kimi")
	script := fmt.Sprintf("#!/bin/sh\nGO_WANT_FAKE_KIMI=1 exec %q -test.run=^TestHelperProcess$ -- \"$@\"\n", exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

func dispatchKimi(t *testing.T, p *Proxy, method string, params any, ext any) (any, error) {
	t.Helper()
	raw, _ := proxysdk.MarshalCompactJSON(params)
	if params == nil {
		raw = json.RawMessage(`{}`)
	}
	var rawExt json.RawMessage
	if ext != nil {
		rawExt, _ = proxysdk.MarshalCompactJSON(ext)
	}
	var res any
	var err error
	_ = p.Dispatch(context.Background(), proxysdk.WireRequest{
		ID: proxysdk.NewUUID(), Method: method, Params: raw, Extensions: rawExt,
	}, func(r any, e error) {
		res = r
		err = e
	})
	return res, err
}

func TestKimiProxyDualLaneEndToEnd(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	tmpHome := t.TempDir()
	kimiHome := filepath.Join(tmpHome, ".kimi-code")
	wsDir := filepath.Join(tmpHome, "ws")
	_ = os.MkdirAll(filepath.Join(kimiHome, "skills", "lint"), 0o700)
	_ = os.MkdirAll(wsDir, 0o700)
	_ = os.WriteFile(filepath.Join(kimiHome, "skills", "lint", "SKILL.md"), []byte("---\nname: lint\ndescription: Run linter\n---\nBody"), 0o600)
	_ = os.WriteFile(filepath.Join(kimiHome, "mcp.json"), []byte(`{"mcpServers":{"gh":{"type":"http","url":"https://tok@api.example.com/mcp?secret=1"}}}`), 0o600)
	_ = os.WriteFile(filepath.Join(kimiHome, "config.toml"), []byte("[[hooks]]\nevent = \"PreToolUse\"\nmatcher = \"Bash\"\ncommand = \"TOKEN=abc12345678 echo hi\"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("Workspace rule"), 0o600)

	envMap := map[string]string{
		"HOME":             tmpHome,
		"GIAN_AGENT_HOME":  kimiHome,
		"KIMI_CODE_HOME":   kimiHome,
		"GIAN_RUNTIME_BIN": fakeBin,
	}
	getenv := func(k string) string {
		if v, ok := envMap[k]; ok {
			return v
		}
		return os.Getenv(k)
	}

	type notif struct {
		method string
		params any
	}
	var (
		nMu    sync.Mutex
		notifs []notif
		nCh    = make(chan notif, 256)
	)

	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    t.TempDir(),
		Env:        append(os.Environ(), "HOME="+tmpHome, "KIMI_CODE_HOME="+kimiHome),
		Getenv:     getenv,
		Emit: func(method string, params any) {
			dumpKimiSchemaRecord("notification", map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			ev := notif{method: method, params: params}
			nMu.Lock()
			notifs = append(notifs, ev)
			nMu.Unlock()
			select {
			case nCh <- ev:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	waitFor := func(want string) notif {
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-nCh:
				if ev.method == want {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", want)
			}
		}
	}

	// 1. Initialize 2.3
	initAny, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "test-host", "version": "1.0.0"},
	}, nil)
	if err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	initRes := initAny.(proxysdk.InitializeResult)
	if initRes.Plugin.ID != PluginID || initRes.Plugin.Version != PluginVersion || initRes.Process.Scope != proxysdk.ProcessScopeShared {
		t.Fatalf("unexpected initRes: %+v", initRes)
	}

	// 2. Catalog list & resolve
	catAny, err := dispatchKimi(t, p, proxysdk.MethodCatalogList, nil, nil)
	if err != nil {
		t.Fatalf("catalog.list failed: %v", err)
	}
	cat := catAny.(proxysdk.CatalogResult)
	if cat.SpecialCatalogs.Model != "model" || cat.SpecialCatalogs.Thinking != "thinking" || cat.SpecialCatalogs.ApprovalMode != "approval_mode" {
		t.Fatalf("unexpected catalog: %+v", cat)
	}

	// 3. Translation isolation check via Host config["gian.translation"]
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-config-true",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{"gian.translation": true},
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFIG_VALUE_INVALID") {
		t.Fatalf("expected config gian.translation=true to fail closed with CONFIG_VALUE_INVALID, got: %v", err)
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "tr-1",
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"nativeSession": map[string]any{"id": "old"},
		"config":        map[string]any{"gian.translation": true},
	}, nil); err == nil {
		t.Fatalf("expected translation session with nativeSession to be rejected")
	}

	// 4. Web lane session.create + streaming turn + idempotency/CONFLICT
	sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "w1",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("web session.create failed: %v", err)
	}
	sess := sessAny.(proxysdk.SessionResult).Session

	turnReq := map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t1",
		"input":  []map[string]any{{"type": "text", "text": "hello"}},
		"config": map[string]any{"model": "kimi-k2-thinking", "thinking": "medium", "approval_mode": "manual"},
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, turnReq, nil); err != nil {
		t.Fatalf("turn.start failed: %v", err)
	}
	waitFor(proxysdk.NotifyTurnCompleted)

	// Idempotent retry of completed turn.start succeeds without re-running; different input -> CONFLICT
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, turnReq, nil); err != nil {
		t.Fatalf("idempotent turn.start retry failed: %v", err)
	}
	turnReqConflict := map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t1",
		"input":  []map[string]any{{"type": "text", "text": "different"}},
		"config": map[string]any{"model": "kimi-k2-thinking"},
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, turnReqConflict, nil); err == nil {
		t.Fatalf("expected CONFLICT on reused turnId with different input")
	}

	// 5. Failure-after-delta: open content + running activity MUST close BEFORE turn.failed!
	nMu.Lock()
	startIdx := len(notifs)
	nMu.Unlock()
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-fail",
		"input":  []map[string]any{{"type": "text", "text": "fail-mid-turn"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start fail-mid-turn failed: %v", err)
	}
	waitFor(proxysdk.NotifyTurnFailed)

	nMu.Lock()
	slice := append([]notif(nil), notifs[startIdx:]...)
	nMu.Unlock()
	contentCompletedIdx, activityClosedIdx, turnFailedIdx := -1, -1, -1
	for i, ev := range slice {
		switch ev.method {
		case proxysdk.NotifyContentCompleted:
			contentCompletedIdx = i
		case proxysdk.NotifyActivityUpdated:
			if tp, ok := ev.params.(proxysdk.TurnNotificationParams); ok {
				if ad, ok := tp.Data.(proxysdk.ActivityUpdatedData); ok && ad.Status == "failed" {
					activityClosedIdx = i
				}
			}
		case proxysdk.NotifyTurnFailed:
			turnFailedIdx = i
		}
	}
	if contentCompletedIdx < 0 || activityClosedIdx < 0 || turnFailedIdx < 0 ||
		!(contentCompletedIdx < turnFailedIdx && activityClosedIdx < turnFailedIdx) {
		t.Fatalf("conformance violation: open content (%d) and activity (%d) must close before turn.failed (%d)",
			contentCompletedIdx, activityClosedIdx, turnFailedIdx)
	}

	// 6. Web lane approval roundtrip
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-app",
		"input":  []map[string]any{{"type": "text", "text": "need-approval"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start need-approval failed: %v", err)
	}
	intEv := waitFor(proxysdk.NotifyInteractionRequested)
	intID := intEv.params.(proxysdk.TurnNotificationParams).Data.(proxysdk.InteractionRequestedData).InteractionID
	if _, err := dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-app",
		"responseId": "kr-1", "interactionId": intID, "actionId": "approved", "values": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("interaction.respond failed: %v", err)
	}
	waitFor(proxysdk.NotifyTurnCompleted)

	// 6b. P1-4 / P1-B: Missing prompt_id rejection, mismatched prompt_id rejection, pre-admission WS buffering + disconnect/reconnect resync!
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-missing-pid",
		"input":  []map[string]any{{"type": "text", "text": "missing-prompt-id"}},
		"config": map[string]any{},
	}, nil); err == nil || !strings.Contains(err.Error(), "prompt_id") {
		t.Fatalf("P1-B violation: expected missing prompt_id error, got: %v", err)
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-mismatch",
		"input":  []map[string]any{{"type": "text", "text": "mismatch-prompt-id"}},
		"config": map[string]any{},
	}, nil); err == nil || !strings.Contains(err.Error(), "mismatched prompt_id") {
		t.Fatalf("expected mismatched prompt_id error, got: %v", err)
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-preadmit",
		"input":  []map[string]any{{"type": "text", "text": "pre-admit-race"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start pre-admit-race failed: %v", err)
	}
	waitFor(proxysdk.NotifyTurnCompleted)

	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-resync",
		"input":  []map[string]any{{"type": "text", "text": "disconnect-resync"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start disconnect-resync failed: %v", err)
	}
	waitFor(proxysdk.NotifyTurnCompleted)

	// 7. Replay (>100 turns across multi-page ordinal pagination), fork (+ unknown anchor error + CONFLICT), sidechat
	replayAny, err := dispatchKimi(t, p, proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "cursor": nil, "limit": 1000,
	}, nil)
	if err != nil {
		t.Fatalf("session.replay failed: %v", err)
	}
	dumpKimiSchemaRecord("replay", replayAny)
	repEvents := replayAny.(proxysdk.SessionReplayResult).Events
	turnStartedCount := 0
	for _, ev := range repEvents {
		if ev.Method == proxysdk.NotifyTurnStarted {
			turnStartedCount++
		}
		rawD, _ := proxysdk.MarshalCompactJSON(ev.Data)
		var dm map[string]any
		_ = json.Unmarshal(rawD, &dm)
		if ev.Method == proxysdk.NotifyTurnCompleted && dm["stopReason"] != "completed" {
			t.Fatalf("replay stopReason must be completed, got: %s", string(rawD))
		}
		if ev.Method == proxysdk.NotifyContentCompleted && dm["kind"] == "reasoning" {
			if _, hasFmt := dm["format"]; hasFmt {
				t.Fatalf("replay reasoning must omit format: %s", string(rawD))
			}
		}
	}
	if turnStartedCount != 105 {
		t.Fatalf("P1-5 violation: expected all 105 paginated turns, got %d", turnStartedCount)
	}
	// Unknown fork anchor MUST fail with FORK_BOUNDARY_UNAVAILABLE (never default to turn_index=1)!
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": sess.ID, "sourceStreamId": sess.StreamID,
		"sessionId": "w-fork-unknown", "anchor": map[string]any{"type": "turn", "turnId": "t-bad", "sourceTurnId": "does-not-exist"},
	}, nil); err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") {
		t.Fatalf("expected FORK_BOUNDARY_UNAVAILABLE for unknown anchor, got: %v", err)
	}
	forkReq := map[string]any{
		"sourceSessionId": sess.ID, "sourceStreamId": sess.StreamID,
		"sessionId": "w-fork", "anchor": map[string]any{"type": "head"},
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, forkReq, nil); err != nil {
		t.Fatalf("session.fork failed: %v", err)
	}
	// Idempotent fork retry
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, forkReq, nil); err != nil {
		t.Fatalf("idempotent fork retry failed: %v", err)
	}
	// Conflicting fork target reuse
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": sess.ID, "sourceStreamId": sess.StreamID,
		"sessionId": "w-fork", "anchor": map[string]any{"type": "turn", "turnId": "t1", "sourceTurnId": "other"},
	}, nil); err == nil {
		t.Fatalf("expected CONFLICT when reusing fork sessionId with different anchor")
	}

	// Sidechat lifecycle
	scAny, err := dispatchKimi(t, p, proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": sess.ID, "parentStreamId": sess.StreamID, "sidechatId": "sc-1",
	}, nil)
	if err != nil {
		t.Fatalf("sidechat.create failed: %v", err)
	}
	sc := scAny.(proxysdk.SidechatResult).Sidechat
	if _, err := dispatchKimi(t, p, proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": sc.ID, "streamId": sc.StreamID, "resumeRef": sc.ResumeRef,
	}, nil); err != nil {
		t.Fatalf("sidechat.close failed: %v", err)
	}

	// 8. ACP MCP lane: session.create with hostServices -> `/mcp` verified -> idempotency + CONFLICT (P1-D) -> prompt -> cancel notification without reply
	acpCreateReq := map[string]any{
		"sessionId": "acp-1",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     "http://127.0.0.1:8888/mcp",
				"headers": map[string]string{"Authorization": "Bearer secret"},
			},
		}},
	}
	acpSessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, acpCreateReq, nil)
	if err != nil {
		t.Fatalf("ACP lane session.create failed: %v", err)
	}
	acpSess := acpSessAny.(proxysdk.SessionResult).Session
	// P1-D: Identical ACP create retry MUST return the exact same streamId (not a new stream).
	acpSessRetryAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, acpCreateReq, nil)
	if err != nil {
		t.Fatalf("P1-D: identical ACP session.create retry failed: %v", err)
	}
	acpSessRetry := acpSessRetryAny.(proxysdk.SessionResult).Session
	if acpSessRetry.StreamID != acpSess.StreamID {
		t.Fatalf("P1-D violation: identical ACP retry created different streamId %q vs %q", acpSessRetry.StreamID, acpSess.StreamID)
	}
	// P1-D: Changed MCP URL with same sessionId MUST return CONFLICT.
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "acp-1",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     "http://127.0.0.1:9999/mcp",
				"headers": map[string]string{"Authorization": "Bearer secret"},
			},
		}},
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("P1-D violation: expected CONFLICT for changed MCP URL on ACP session.create, got: %v", err)
	}
	if acpSess.AvailableActions["session.fork"].Enabled {
		t.Fatalf("expected session.fork disabled on ACP lane")
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": acpSess.ID, "streamId": acpSess.StreamID, "turnId": "acp-t1",
		"input":  []map[string]any{{"type": "text", "text": "hello acp"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("ACP lane turn.start failed: %v", err)
	}
	waitFor(proxysdk.NotifyTurnCompleted)

	// ACP cancel notification (no reply to session/cancel) releases prompt
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": acpSess.ID, "streamId": acpSess.StreamID, "turnId": "acp-t2",
		"input":  []map[string]any{{"type": "text", "text": "wait-cancel"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("ACP lane wait-cancel start failed: %v", err)
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": acpSess.ID, "streamId": acpSess.StreamID, "turnId": "acp-t2",
	}, nil); err != nil {
		t.Fatalf("ACP lane turn.interrupt failed: %v", err)
	}
	tcEv := waitFor(proxysdk.NotifyTurnCompleted)
	if tcEv.params.(proxysdk.TurnNotificationParams).Data.(proxysdk.TurnCompletedData).StopReason != "interrupted" {
		t.Fatalf("expected stopReason=interrupted after ACP session/cancel notification, got: %+v", tcEv.params)
	}

	// Fork refused on ACP lane
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": acpSess.ID, "sourceStreamId": acpSess.StreamID,
		"sessionId": "acp-fork", "anchor": map[string]any{"type": "head"},
	}, nil); err == nil {
		t.Fatalf("expected fork to be refused on ACP lane")
	}

	// 9. Customization 4 kinds + Quota + Probe + InstallPlan + SelfTest
	for _, kind := range []string{"skill", "mcp", "hook", "rule"} {
		listAny, err := dispatchKimi(t, p, proxysdk.MethodCustomizationList, map[string]any{"kind": kind, "cwd": wsDir}, nil)
		if err != nil {
			t.Fatalf("customization.list %s failed: %v", kind, err)
		}
		lr := listAny.(proxysdk.CustomizationListResult)
		if lr.Status != "ok" || len(lr.Items) == 0 {
			t.Fatalf("expected items for %s, got %+v", kind, lr)
		}
		if kind == "hook" && strings.Contains(lr.Items[0].Hook.Handler.TargetSummary, "abc12345678") {
			t.Fatalf("hook secret leaked")
		}
	}

	qAny, err := dispatchKimi(t, p, proxysdk.MethodAccountQuotaRead, map[string]any{
		"model": nil, "provider": nil, "identityNonce": strings.Repeat("cd", 32),
	}, nil)
	if err != nil {
		t.Fatalf("account.quota.read failed: %v", err)
	}
	qr := qAny.(proxysdk.QuotaReadResult)
	if qr.Status != "ready" || len(qr.Windows) != 2 || len(qr.Balances) != 1 || qr.Balances[0].Total != "12.34" {
		t.Fatalf("unexpected quota result: %+v", qr)
	}

	probeRes, err := Probe(context.Background(), fakeBin, getenv)
	if err != nil || probeRes.Version != "2.10.1" {
		t.Fatalf("unexpected probe: %v %+v", err, probeRes)
	}
	var selfBuf bytes.Buffer
	if !proxysdk.RunSelfTest([]string{"--self-test"}, PluginID, PluginVersion, &selfBuf) ||
		!strings.Contains(selfBuf.String(), `"schemaVersion":4`) {
		t.Fatalf("self-test failed: %s", selfBuf.String())
	}

	// Verify P0-1, P1-1, P1-3 invariants across all recorded notifications & managed install plan.
	planRes, err := PlanInstall(context.Background(), proxysdk.RuntimeInstallPlanParams{
		InstallerVersion: 1,
		RuntimeID:        "kimi",
		Version:          "2.10.1",
		ArtifactSHA256:   strings.Repeat("0", 64),
		Platform:         "darwin-arm64",
		Distribution:     proxysdk.RuntimeDistribution{Kind: "managed", Format: "tar.gz", EntryRelativePath: "kimi"},
	})
	if err != nil {
		t.Fatalf("PlanInstall: %v", err)
	}
	dumpKimiSchemaRecord("install_plan", planRes)
	planJSON, _ := proxysdk.MarshalCompactJSON(planRes)
	if !strings.Contains(string(planJSON), `"candidates":[]`) {
		t.Fatalf("P1-1 violation: expected candidates:[] in kimi install plan, got: %s", string(planJSON))
	}

	nMu.Lock()
	allNotifs := append([]notif(nil), notifs...)
	nMu.Unlock()
	for _, ev := range allNotifs {
		rawEv, _ := json.Marshal(ev.params)
		var m map[string]any
		_ = json.Unmarshal(rawEv, &m)
		data, _ := m["data"].(map[string]any)
		switch ev.method {
		case proxysdk.NotifyTurnCompleted:
			if sr, _ := data["stopReason"].(string); sr == "end_turn" {
				t.Fatalf("P0-1 violation: invalid stopReason end_turn emitted: %s", string(rawEv))
			}
		case proxysdk.NotifyInteractionResolved:
			if out, _ := data["outcome"].(string); out == "responded" || out == "rejected" {
				t.Fatalf("P1-3 violation: invalid outcome %q emitted: %s", out, string(rawEv))
			}
		case proxysdk.NotifyContentDelta, proxysdk.NotifyContentCompleted:
			if k, _ := data["kind"].(string); k != "text" {
				if _, hasFmt := data["format"]; hasFmt {
					t.Fatalf("P1-3 violation: reasoning emitted format: %s", string(rawEv))
				}
			}
		}
	}
}

func TestKimiCustomizationHashParityAndDuplicateHooks(t *testing.T) {
	home := t.TempDir()
	kimiHome := filepath.Join(home, ".kimi-code")
	ws := t.TempDir()
	subDir := filepath.Join(ws, "packages", "sub")
	_ = os.MkdirAll(kimiHome, 0o700)
	_ = os.MkdirAll(subDir, 0o700)
	_ = os.MkdirAll(filepath.Join(ws, ".kimi-code"), 0o700)

	nestedAgents := filepath.Join(subDir, "AGENTS.md")
	_ = os.WriteFile(nestedAgents, []byte("nested instructions\n"), 0o600)
	// Duplicate identical hooks in config.toml MUST produce distinct occurrence-disambiguated stable IDs!
	hookTOML := "[[hooks]]\nevent = \"PreToolUse\"\nmatcher = \"Bash\"\ncommand = \"echo hi\"\n\n[[hooks]]\nevent = \"PreToolUse\"\nmatcher = \"Bash\"\ncommand = \"echo hi\"\n"
	cfgPath := filepath.Join(kimiHome, "config.toml")
	_ = os.WriteFile(cfgPath, []byte(hookTOML), 0o600)

	getenv := func(k string) string {
		switch k {
		case "HOME":
			return home
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		default:
			return os.Getenv(k)
		}
	}
	scanner := NewCustomizationScanner(getenv, customscan.DefaultLimits())

	// Nested AGENTS.md parity check against TS stableCustomizationId inputs:
	// scopeKey = "directory:<relDir>", canonicalSourceLocator = resolve(path), nativeIdentity = "kimi.agents"
	rules := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "rule", CWD: ws})
	realWS, _ := filepath.EvalSymlinks(ws)
	expectedNestedPath := filepath.Join(realWS, "packages", "sub", "AGENTS.md")
	expectedNestedID := proxysdk.StableCustomizationID("kimi", "rule", "directory:"+filepath.Join("packages", "sub"), expectedNestedPath, "kimi.agents")
	foundNested := false
	for _, it := range rules.Items {
		if it.Origin.Path == expectedNestedPath {
			foundNested = true
			if it.ID != expectedNestedID {
				t.Fatalf("P2-1 hash drift on nested AGENTS.md: got %s, want %s", it.ID, expectedNestedID)
			}
		}
	}
	if !foundNested {
		t.Fatalf("expected nested AGENTS.md rule item in %+v", rules.Items)
	}

	// Duplicate hooks MUST NOT collide and must match TS occurrence ordinal (`""` then `"\x00#1"`).
	hooks := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "hook", CWD: ws})
	if len(hooks.Items) != 2 {
		t.Fatalf("expected 2 hook items, got %d", len(hooks.Items))
	}
	if hooks.Items[0].ID == hooks.Items[1].ID {
		t.Fatalf("P2-1 duplicate hook ID collision: %s", hooks.Items[0].ID)
	}
	wantHook0 := proxysdk.StableCustomizationID("kimi", "hook", "user", cfgPath, "PreToolUse\x00Bash\x00echo hi")
	wantHook1 := proxysdk.StableCustomizationID("kimi", "hook", "user", cfgPath, "PreToolUse\x00Bash\x00echo hi\x00#1")
	gotIDs := map[string]bool{hooks.Items[0].ID: true, hooks.Items[1].ID: true}
	if !gotIDs[wantHook0] || !gotIDs[wantHook1] {
		t.Fatalf("P2-1 hook ID mismatch: got %v, want %s and %s", gotIDs, wantHook0, wantHook1)
	}
}

func TestKimiWebSocketFramingStrictnessAndWriteDeadline(t *testing.T) {
	// 1. Masked server frame MUST be rejected (RFC 6455 section 5.1).
	c1, s1 := net.Pipe()
	go func() {
		_, _ = s1.Write([]byte{0x81, 0x82, 0x01, 0x02, 0x03, 0x04, 'h' ^ 0x01, 'i' ^ 0x02})
		_ = s1.Close()
	}()
	wc1 := &wsClient{conn: c1, br: bufio.NewReader(c1)}
	if _, err := wc1.ReadText(); err == nil || !strings.Contains(err.Error(), "must not be masked") {
		t.Fatalf("expected masked server frame rejection, got: %v", err)
	}
	_ = c1.Close()

	// 2. Unexpected continuation frame MUST be rejected.
	c2, s2 := net.Pipe()
	go func() {
		_, _ = s2.Write([]byte{0x80, 0x02, 'o', 'k'})
		_ = s2.Close()
	}()
	wc2 := &wsClient{conn: c2, br: bufio.NewReader(c2)}
	if _, err := wc2.ReadText(); err == nil || !strings.Contains(err.Error(), "unexpected continuation") {
		t.Fatalf("expected unexpected continuation rejection, got: %v", err)
	}
	_ = c2.Close()

	// 3. Invalid 1-byte close frame MUST be rejected.
	c3, s3 := net.Pipe()
	go func() {
		_, _ = s3.Write([]byte{0x88, 0x01, 0x03})
		_ = s3.Close()
	}()
	wc3 := &wsClient{conn: c3, br: bufio.NewReader(c3)}
	if _, err := wc3.ReadText(); err == nil || !strings.Contains(err.Error(), "1-byte close") {
		t.Fatalf("expected 1-byte close rejection, got: %v", err)
	}
	_ = c3.Close()

	// 4. Write deadline bounds SendText on non-reading peer.
	c4, s4 := net.Pipe()
	defer s4.Close()
	defer c4.Close()
	wc4 := &wsClient{conn: c4, br: bufio.NewReader(c4), writeTimeout: 80 * time.Millisecond}
	start := time.Now()
	if err := wc4.SendText("blocked"); err == nil {
		t.Fatalf("expected write timeout on non-reading peer")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("write deadline did not bound SendText")
	}

	// 5. P2-B: Invalid UTF-8 text frame (0x81 0x01 0xff) MUST be rejected.
	c5, s5 := net.Pipe()
	go func() {
		_, _ = s5.Write([]byte{0x81, 0x01, 0xff})
		_ = s5.Close()
	}()
	wc5 := &wsClient{conn: c5, br: bufio.NewReader(c5)}
	if _, err := wc5.ReadText(); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("P2-B violation: expected invalid UTF-8 text frame rejection, got: %v", err)
	}
	_ = c5.Close()

	// 6. P2-B: Non-minimal 16-bit length encoding (0x81 0x7e 0x00 0x01 'A') MUST be rejected.
	c6, s6 := net.Pipe()
	go func() {
		_, _ = s6.Write([]byte{0x81, 0x7e, 0x00, 0x01, 0x41})
		_ = s6.Close()
	}()
	wc6 := &wsClient{conn: c6, br: bufio.NewReader(c6)}
	if _, err := wc6.ReadText(); err == nil || !strings.Contains(err.Error(), "non-minimal") {
		t.Fatalf("P2-B violation: expected non-minimal 16-bit length rejection, got: %v", err)
	}
	_ = c6.Close()

	// 7. P2-B: Non-minimal 64-bit length encoding MUST be rejected.
	c7, s7 := net.Pipe()
	go func() {
		_, _ = s7.Write([]byte{0x81, 0x7f, 0, 0, 0, 0, 0, 0, 0, 1, 0x41})
		_ = s7.Close()
	}()
	wc7 := &wsClient{conn: c7, br: bufio.NewReader(c7)}
	if _, err := wc7.ReadText(); err == nil || !strings.Contains(err.Error(), "non-minimal") {
		t.Fatalf("P2-B violation: expected non-minimal 64-bit length rejection, got: %v", err)
	}
	_ = c7.Close()

	// 8. P2-B: Invalid UTF-8 close reason MUST be rejected.
	c8, s8 := net.Pipe()
	go func() {
		_, _ = s8.Write([]byte{0x88, 0x03, 0x03, 0xe8, 0xff})
		_ = s8.Close()
	}()
	wc8 := &wsClient{conn: c8, br: bufio.NewReader(c8)}
	if _, err := wc8.ReadText(); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("P2-B violation: expected invalid UTF-8 close reason rejection, got: %v", err)
	}
	_ = c8.Close()
}

// TestKimiRound2ForeignInteractionAndEndedSettlement verifies P0-A (foreign tool
// approval ignored, owned pending->ended settles cleanly without duplicating
// interaction.requested) and P2-A (native context_tokens/max_context_tokens).
func TestKimiRound2ForeignInteractionAndEndedSettlement(t *testing.T) {
	type rec struct {
		method string
		params any
	}
	var mu sync.Mutex
	var events []rec
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			mu.Lock()
			events = append(events, rec{method: method, params: params})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer p.Close()

	turn := &kimiActiveTurn{
		turnID:              "t-1",
		promptID:            "p-own",
		admitted:            true,
		boundNativeTurn:     "nt-1",
		ownedNativeTurns:    map[string]bool{"nt-1": true},
		runningNativeTurns:  map[string]bool{"nt-1": true},
		steerTurns:          map[string]string{},
		bufferedTurns:       map[string][]map[string]any{},
		excludedTurns:       map[string]bool{},
		ownedTools:          map[string]bool{},
		ownedInteractions:   map[string]bool{},
		contentOpen:         map[string]string{},
		contentText:         map[string]string{},
		contentDone:         map[string]bool{},
		contentDeltaEmitted: map[string]bool{},
		rejectedContent:     map[string]bool{},
		nativeItemType:      map[string]string{},
		wireByNativeInt:     map[string]string{},
		toolItems:           map[string]map[string]any{},
		activityOpen:        map[string]string{},
		interactions:        map[string]*kimiPendingInteraction{},
	}
	sess := &kimiSession{
		id:              "s-1",
		nativeSessionID: "ns-1",
		streamID:        "stream-1",
		state:           "running",
		activeTurn:      turn,
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byNative[sess.nativeSessionID] = sess
	p.mu.Unlock()

	// 1. Foreign tool approval pending then ended: MUST emit 0 interaction.requested and keep state "running".
	p.onWebFrame(map[string]any{
		"type": "interaction", "session_id": "ns-1", "agent_id": "main",
		"interaction_id": "int-foreign", "tool_call_id": "tc-foreign",
		"kind": "approval", "status": "pending", "title": "Foreign",
	})
	p.onWebFrame(map[string]any{
		"type": "interaction", "session_id": "ns-1", "agent_id": "main",
		"interaction_id": "int-foreign", "tool_call_id": "tc-foreign",
		"kind": "approval", "status": "ended",
	})

	mu.Lock()
	for _, ev := range events {
		if ev.method == proxysdk.NotifyInteractionRequested || ev.method == proxysdk.NotifyInteractionResolved {
			t.Fatalf("P0-A violation: foreign interaction emitted %s: %+v", ev.method, ev.params)
		}
	}
	mu.Unlock()
	p.mu.Lock()
	if sess.state != "running" {
		t.Fatalf("P0-A violation: foreign interaction left session in state %q", sess.state)
	}
	p.mu.Unlock()

	// 2. Owned tool_call + pending -> ended: MUST emit exactly 1 interaction.requested,
	// 1 interaction.resolved(outcome=cancelled), and return state to "running".
	p.onWebFrame(map[string]any{
		"type": "item.started", "session_id": "ns-1", "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "tc-own", "type": "tool_call", "name": "Bash", "status": "running"},
	})
	p.onWebFrame(map[string]any{
		"type": "interaction", "session_id": "ns-1", "agent_id": "main",
		"interaction_id": "int-own", "tool_call_id": "tc-own",
		"kind": "approval", "status": "pending", "title": "Run Bash",
	})
	p.mu.Lock()
	if sess.state != "waiting_interaction" {
		t.Fatalf("expected waiting_interaction after owned pending approval, got %q", sess.state)
	}
	p.mu.Unlock()

	p.onWebFrame(map[string]any{
		"type": "interaction", "session_id": "ns-1", "agent_id": "main",
		"interaction_id": "int-own", "tool_call_id": "tc-own",
		"kind": "approval", "status": "ended",
	})
	p.mu.Lock()
	if sess.state != "running" {
		t.Fatalf("P0-A violation: ended interaction left session in state %q instead of running", sess.state)
	}
	p.mu.Unlock()

	reqCount, resCount := 0, 0
	var resolvedOutcome string
	mu.Lock()
	for _, ev := range events {
		if ev.method == proxysdk.NotifyInteractionRequested {
			reqCount++
		}
		if ev.method == proxysdk.NotifyInteractionResolved {
			resCount++
			if tp, ok := ev.params.(proxysdk.TurnNotificationParams); ok {
				if rd, ok := tp.Data.(proxysdk.InteractionResolvedData); ok {
					resolvedOutcome = rd.Outcome
				}
			}
		}
	}
	mu.Unlock()
	if reqCount != 1 || resCount != 1 || resolvedOutcome != "cancelled" {
		t.Fatalf("P0-A violation: reqCount=%d resCount=%d outcome=%q", reqCount, resCount, resolvedOutcome)
	}

	// 3. P2-A: Native context_tokens / max_context_tokens MUST emit usage.updated.
	p.onWebFrame(map[string]any{
		"type": "context", "session_id": "ns-1", "agent_id": "main",
		"context_tokens": float64(4096), "max_context_tokens": float64(128000),
	})
	foundUsage := false
	mu.Lock()
	for _, ev := range events {
		if ev.method == proxysdk.NotifyUsageUpdated {
			if tp, ok := ev.params.(proxysdk.TurnNotificationParams); ok {
				if ud, ok := tp.Data.(proxysdk.UsageUpdatedData); ok && ud.Context != nil &&
					ud.Context.Used == 4096 && ud.Context.Window != nil && *ud.Context.Window == 128000 {
					foundUsage = true
				}
			}
		}
	}
	mu.Unlock()
	if !foundUsage {
		t.Fatalf("P2-A violation: expected usage.updated with context_tokens=4096, max_context_tokens=128000")
	}
	for _, id := range []string{"foreign", "nt-1", "nt-1"} {
		p.onWebFrame(map[string]any{
			"type": "context", "session_id": "ns-1", "agent_id": "main", "turn_id": id, "message_id": "msg",
			"token_usage": map[string]any{"input_other": 2, "input_cache_read": 10, "input_cache_creation": 3, "output": 4},
		})
	}
	mu.Lock()
	defer mu.Unlock()
	count := 0
	for _, ev := range events {
		if ev.method != proxysdk.NotifyUsageUpdated {
			continue
		}
		u := ev.params.(proxysdk.TurnNotificationParams).Data.(proxysdk.UsageUpdatedData)
		if c := u.Conversation; c != nil {
			count++
			if *c.TotalTokens != 19 || *c.CachedInputTokens != 10 || *c.CacheWriteTokens != 3 {
				t.Fatal(c)
			}
		}
	}
	if count != 1 {
		t.Fatalf("got %d consumption events", count)
	}
}

// TestKimiRound2SnapshotSteerAndResyncFailClosed verifies P1-A:
// 1. Snapshot with ended opener + running steer MUST NOT emit turn.completed before steer's deltas.
// 2. Empty snapshot during resync MUST fail closed with turn.failed.
// 3. turns.failed frame MUST fail closed with turn.failed.
func TestKimiRound2SnapshotSteerAndResyncFailClosed(t *testing.T) {
	newTestProxy := func() (*Proxy, *[]string, *sync.Mutex) {
		var mu sync.Mutex
		var methods []string
		p, err := NewProxy(ProxyOptions{
			DataDir: t.TempDir(),
			Emit: func(method string, _ any) {
				mu.Lock()
				methods = append(methods, method)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		t.Cleanup(func() { p.Close() })
		return p, &methods, &mu
	}
	attachActive := func(p *Proxy, resyncing bool) (*kimiSession, *kimiActiveTurn) {
		turn := &kimiActiveTurn{
			turnID:             "t-1",
			promptID:           "p-open",
			admitted:           true,
			resyncing:          resyncing,
			ownedNativeTurns:   map[string]bool{},
			runningNativeTurns: map[string]bool{},
			steerTurns:         map[string]string{"p-steer": ""},
			bufferedTurns:      map[string][]map[string]any{},
			excludedTurns:      map[string]bool{},
			ownedTools:         map[string]bool{},
			ownedInteractions:  map[string]bool{},
			contentOpen:        map[string]string{},
			contentText:        map[string]string{},
			contentDone:        map[string]bool{},
			toolItems:          map[string]map[string]any{},
			activityOpen:       map[string]string{},
			interactions:       map[string]*kimiPendingInteraction{},
		}
		s := &kimiSession{id: "s-1", nativeSessionID: "ns-1", streamID: "stream-1", state: "running", activeTurn: turn}
		p.mu.Lock()
		p.sessions[s.id] = s
		p.byNative[s.nativeSessionID] = s
		p.mu.Unlock()
		return s, turn
	}

	// Subtest 1: Ended opener + running steer in same snapshot.
	p1, methods1, mu1 := newTestProxy()
	s1, _ := attachActive(p1, true)
	p1.onWebFrame(map[string]any{
		"type": "turns", "session_id": "ns-1", "agent_id": "main",
		"turns": []any{
			map[string]any{
				"turn_id": "nt-open", "turn_number": float64(1), "status": "ended", "outcome": "completed",
				"items": []any{
					map[string]any{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []any{"p-open"}},
					map[string]any{"item_id": "a-1", "type": "assistant_message", "status": "ended", "text": "opener"},
				},
			},
			map[string]any{
				"turn_id": "nt-steer", "turn_number": float64(2), "status": "running",
				"items": []any{
					map[string]any{"item_id": "u-2", "type": "user_message", "placement": "opener", "prompt_ids": []any{"p-steer"}},
					map[string]any{"item_id": "a-2", "type": "assistant_message", "status": "running", "text": "steer "},
				},
			},
		},
	})
	mu1.Lock()
	for _, m := range *methods1 {
		if m == proxysdk.NotifyTurnCompleted || m == proxysdk.NotifyTurnFailed {
			t.Fatalf("P1-A violation: settled prematurely while steer continuation is still running: %v", *methods1)
		}
	}
	mu1.Unlock()

	// Now deliver steer delta and steer turn.ended; content.delta MUST precede turn.completed!
	p1.onWebFrame(map[string]any{
		"type": "item.delta", "session_id": "ns-1", "agent_id": "main", "turn_id": "nt-steer",
		"item_id": "a-2", "field": "text", "delta": "tail",
	})
	p1.onWebFrame(map[string]any{
		"type": "item.ended", "session_id": "ns-1", "agent_id": "main", "turn_id": "nt-steer",
		"item": map[string]any{"item_id": "a-2", "type": "assistant_message", "status": "ended", "text": "steer tail"},
	})
	p1.onWebFrame(map[string]any{
		"type": "turn.ended", "session_id": "ns-1", "agent_id": "main", "turn_id": "nt-steer",
		"turn": map[string]any{"turn_id": "nt-steer", "turn_number": float64(2), "status": "ended", "outcome": "completed"},
	})
	mu1.Lock()
	lastDelta, firstCompleted := -1, -1
	for i, m := range *methods1 {
		if m == proxysdk.NotifyContentDelta {
			lastDelta = i
		}
		if m == proxysdk.NotifyTurnCompleted && firstCompleted == -1 {
			firstCompleted = i
		}
	}
	mu1.Unlock()
	if lastDelta == -1 || firstCompleted == -1 || lastDelta > firstCompleted {
		t.Fatalf("P1-A violation: expected content.delta before turn.completed, methods=%v", *methods1)
	}
	p1.mu.Lock()
	if s1.activeTurn != nil {
		t.Fatalf("expected activeTurn cleared after steer completed")
	}
	p1.mu.Unlock()

	// Subtest 2: Empty snapshot during resync fails closed.
	p2, methods2, mu2 := newTestProxy()
	s2, _ := attachActive(p2, true)
	p2.onWebFrame(map[string]any{"type": "turns", "session_id": "ns-1", "agent_id": "main", "turns": []any{}})
	mu2.Lock()
	if !slices.Contains(*methods2, proxysdk.NotifyTurnFailed) {
		t.Fatalf("P1-A violation: empty resync snapshot did not emit turn.failed: %v", *methods2)
	}
	mu2.Unlock()
	p2.mu.Lock()
	if s2.activeTurn != nil {
		t.Fatalf("P1-A violation: empty resync snapshot left activeTurn pending")
	}
	p2.mu.Unlock()

	// Subtest 3: turns.failed fails closed.
	p3, methods3, mu3 := newTestProxy()
	s3, _ := attachActive(p3, true)
	p3.onWebFrame(map[string]any{"type": "turns.failed", "session_id": "ns-1", "agent_id": "main", "error": "backend lost"})
	mu3.Lock()
	if !slices.Contains(*methods3, proxysdk.NotifyTurnFailed) {
		t.Fatalf("P1-A violation: turns.failed did not emit turn.failed: %v", *methods3)
	}
	mu3.Unlock()
	p3.mu.Lock()
	if s3.activeTurn != nil {
		t.Fatalf("P1-A violation: turns.failed left activeTurn pending")
	}
	p3.mu.Unlock()
}

// TestKimiRound2ForkRejectsRunningBoundary verifies P1-E:
// A running native history turn MUST fail with FORK_BOUNDARY_UNAVAILABLE and NEVER POST :fork.
func TestKimiRound2ForkRejectsRunningBoundary(t *testing.T) {
	forkPostCount := 0
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/agents/main/turns"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "message": "",
				"data": map[string]any{
					"has_more": false,
					"turns": []map[string]any{
						{
							"turn_id": "nt-running", "ordinal": 0, "turn_number": 7,
							"status": "running", "prompt_id": "p-running-7",
							"items": []map[string]any{
								{"item_id": "u-7", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-running-7"}, "text": "still running"},
							},
						},
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, ":fork"):
			mu.Lock()
			forkPostCount++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad-fork"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), Emit: func(string, any) {}})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer p.Close()
	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	p.web.mu.Lock()
	p.web.endpoint = &WebEndpoint{BaseURL: srv.URL, Token: "tok"}
	p.web.ws = &wsClient{}
	p.web.mu.Unlock()
	defer func() {
		p.web.mu.Lock()
		p.web.ws = nil
		p.web.mu.Unlock()
	}()

	sess := &kimiSession{id: "s-run", nativeSessionID: "ns-run", streamID: "stream-run", cwd: t.TempDir(), state: "idle"}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byNative[sess.nativeSessionID] = sess
	p.mu.Unlock()

	_, err = dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
		"sessionId": "s-fork-running",
		"anchor":    map[string]any{"type": "turn", "turnId": "t-7", "sourceTurnId": "p-running-7"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") {
		t.Fatalf("P1-E violation: expected FORK_BOUNDARY_UNAVAILABLE for running turn, got: %v", err)
	}
	mu.Lock()
	if forkPostCount != 0 {
		t.Fatalf("P1-E violation: native :fork POST was issued %d times for a running turn", forkPostCount)
	}
	mu.Unlock()
}

// TestKimiRound2ACPConcurrentInterruptVsCompletion verifies P1-C under -race:
// racing InterruptTurn concurrently with session/prompt completion MUST have zero data races.
func TestKimiRound2ACPConcurrentInterruptVsCompletion(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	dataDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)

	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	var mu sync.Mutex
	completed := make(chan string, 16)
	p, err := NewProxy(ProxyOptions{
		DataDir:    dataDir,
		BinaryPath: fakeBin,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyTurnCompleted || method == proxysdk.NotifyTurnFailed {
				mu.Lock()
				select {
				case completed <- method:
				default:
				}
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer p.Close()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	acpSessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "acp-race",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("ACP session.create: %v", err)
	}
	acpSess := acpSessAny.(proxysdk.SessionResult).Session

	for i := 0; i < 6; i++ {
		tid := fmt.Sprintf("race-t-%d", i)
		if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": acpSess.ID, "streamId": acpSess.StreamID, "turnId": tid,
			"input":  []map[string]any{{"type": "text", "text": "hello acp"}},
			"config": map[string]any{},
		}, nil); err != nil {
			t.Fatalf("turn.start %d: %v", i, err)
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = dispatchKimi(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
				"sessionId": acpSess.ID, "streamId": acpSess.StreamID, "turnId": tid,
			}, nil)
		}()
		select {
		case <-completed:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for ACP turn %d terminal event", i)
		}
		wg.Wait()
	}
}

func setupKimiStubProxy(t *testing.T, srv *httptest.Server, emit func(string, any)) (*Proxy, *kimiSession) {
	t.Helper()
	p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), Emit: emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	t.Cleanup(func() {
		p.web.mu.Lock()
		p.web.ws = nil
		p.web.mu.Unlock()
		_ = p.Close()
	})
	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	p.web.mu.Lock()
	p.web.endpoint = &WebEndpoint{BaseURL: srv.URL, Token: "tok"}
	p.web.ws = &wsClient{}
	p.web.mu.Unlock()
	sess := &kimiSession{
		id:              "s-r3",
		nativeSessionID: "ns-r3",
		streamID:        "stream-r3",
		cwd:             t.TempDir(),
		state:           "idle",
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byNative[sess.nativeSessionID] = sess
	p.mu.Unlock()
	return p, sess
}

func newStubActiveTurn(turnID, promptID string) *kimiActiveTurn {
	return &kimiActiveTurn{
		turnID:              turnID,
		promptID:            promptID,
		startedEmitted:      true,
		admitted:            true,
		boundNativeTurn:     "nt-1",
		ownedNativeTurns:    map[string]bool{"nt-1": true},
		runningNativeTurns:  map[string]bool{"nt-1": true},
		steerTurns:          map[string]string{},
		bufferedTurns:       map[string][]map[string]any{},
		excludedTurns:       map[string]bool{},
		ownedTools:          map[string]bool{},
		ownedInteractions:   map[string]bool{},
		contentOpen:         map[string]string{},
		contentText:         map[string]string{},
		contentDone:         map[string]bool{},
		contentDeltaEmitted: map[string]bool{},
		rejectedContent:     map[string]bool{},
		nativeItemType:      map[string]string{},
		wireByNativeInt:     map[string]string{},
		toolItems:           map[string]map[string]any{},
		activityOpen:        map[string]string{},
		interactions:        map[string]*kimiPendingInteraction{},
	}
}

// TestKimiRound3SteerVsFinishRace reproduces P1-1 under -race:
// concurrent handleTurnSteer and finishWebTurn MUST NOT race on turn.finished.
func TestKimiRound3SteerVsFinishRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/prompts:steer") {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"steered": true}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"status": "queued"}})
	}))
	defer srv.Close()

	p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
	for i := 0; i < 30; i++ {
		tid := fmt.Sprintf("t-steer-race-%d", i)
		turn := newStubActiveTurn(tid, fmt.Sprintf("p-%d", i))
		p.mu.Lock()
		sess.activeTurn = turn
		sess.state = "running"
		p.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = dispatchKimi(t, p, proxysdk.MethodTurnSteer, map[string]any{
				"sessionId": sess.id, "streamId": sess.streamID, "turnId": tid,
				"input": []map[string]any{{"type": "text", "text": "steer me"}},
			}, nil)
		}()
		go func() {
			defer wg.Done()
			p.finishWebTurn(sess, turn, "completed", nil)
		}()
		wg.Wait()
	}
}

// TestKimiRound3InteractionEndedWhileRespondingExactOnce reproduces P1-2:
// native interaction.ended arriving while interaction.respond HTTP POST is in flight
// MUST emit at most ONE interaction.resolved event (submitted on POST success, cancelled on POST failure).
func TestKimiRound3InteractionEndedWhileRespondingExactOnce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		postCode    int
		wantOutcome string
	}{
		{name: "post_succeeds", postCode: 0, wantOutcome: "submitted"},
		{name: "post_fails", postCode: 40404, wantOutcome: "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			postEntered := make(chan struct{})
			releasePost := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/interactions/") {
					close(postEntered)
					<-releasePost
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": tc.postCode, "message": "test", "data": map[string]any{},
					})
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
			}))
			defer srv.Close()

			var mu sync.Mutex
			var resolved []proxysdk.InteractionResolvedData
			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				if method == proxysdk.NotifyInteractionResolved {
					if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
						if rd, ok := tp.Data.(proxysdk.InteractionResolvedData); ok {
							mu.Lock()
							resolved = append(resolved, rd)
							mu.Unlock()
						}
					}
				}
			})

			turn := newStubActiveTurn("t-int", "p-int")
			turn.ownedTools["tc-1"] = true
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			// Request owned approval interaction.
			p.onWebFrame(map[string]any{
				"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
				"interaction_id": "int-1", "tool_call_id": "tc-1", "kind": "approval", "status": "pending",
			})

			// Start interaction.respond in background so HTTP POST is in flight.
			done := make(chan error, 1)
			go func() {
				_, err := dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-int",
					"responseId": "resp-1", "interactionId": encodeDisjointWireID("kimi-int", "int-1"), "actionId": "approved", "values": map[string]any{},
				}, nil)
				done <- err
			}()

			<-postEntered
			// Deliver native interaction.ended while HTTP POST is in flight!
			p.onWebFrame(map[string]any{
				"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
				"interaction_id": "int-1", "tool_call_id": "tc-1", "kind": "approval", "status": "ended",
			})
			close(releasePost)
			<-done

			mu.Lock()
			got := append([]proxysdk.InteractionResolvedData(nil), resolved...)
			mu.Unlock()
			if len(got) != 1 || got[0].Outcome != tc.wantOutcome {
				t.Fatalf("P1-2 violation (%s): expected exactly 1 interaction.resolved with outcome=%q, got %+v", tc.name, tc.wantOutcome, got)
			}
			p.mu.Lock()
			st := sess.state
			p.mu.Unlock()
			if st != "running" {
				t.Fatalf("expected session state running after settlement, got %q", st)
			}
		})
	}
}

// TestKimiRound3SameTurnSteerSnapshotAndFailedSteerRollback reproduces P1-3:
// (a) Ended snapshot containing a steer inside the base native turn settles cleanly.
// (b) Native turn completion during a failed steer HTTP POST settles after rollback.
func TestKimiRound3SameTurnSteerSnapshotAndFailedSteerRollback(t *testing.T) {
	t.Run("same_native_turn_steer_snapshot", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		defer srv.Close()
		var mu sync.Mutex
		var completed int
		p, sess := setupKimiStubProxy(t, srv, func(method string, _ any) {
			if method == proxysdk.NotifyTurnCompleted {
				mu.Lock()
				completed++
				mu.Unlock()
			}
		})
		turn := newStubActiveTurn("t-snap-steer", "p-open")
		turn.steerTurns["p-steer-inline"] = ""
		turn.resyncing = true
		p.mu.Lock()
		sess.activeTurn = turn
		sess.state = "running"
		p.mu.Unlock()

		// Ended snapshot with BOTH opener and steer inside the SAME base native turn!
		p.onWebFrame(map[string]any{
			"type": "turns", "session_id": sess.nativeSessionID, "agent_id": "main",
			"turns": []any{
				map[string]any{
					"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed",
					"items": []any{
						map[string]any{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []any{"p-open"}},
						map[string]any{"item_id": "u-2", "type": "user_message", "placement": "steer", "prompt_ids": []any{"p-steer-inline"}},
						map[string]any{"item_id": "a-1", "type": "assistant_message", "status": "ended", "text": "done"},
					},
				},
			},
		})
		mu.Lock()
		c := completed
		mu.Unlock()
		p.mu.Lock()
		active := sess.activeTurn
		st := sess.state
		p.mu.Unlock()
		if c != 1 || active != nil || st != "idle" {
			t.Fatalf("P1-3(a) violation: completed=%d activeTurn=%v state=%q", c, active, st)
		}
	})

	t.Run("native_end_during_failed_steer_rollback", func(t *testing.T) {
		steerInFlight := make(chan struct{})
		releaseSteer := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/prompts:steer") {
				close(steerInFlight)
				<-releaseSteer
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 40901, "message": "turn already ended", "data": map[string]any{}})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"status": "queued"}})
		}))
		defer srv.Close()

		var mu sync.Mutex
		var completed int
		p, sess := setupKimiStubProxy(t, srv, func(method string, _ any) {
			if method == proxysdk.NotifyTurnCompleted {
				mu.Lock()
				completed++
				mu.Unlock()
			}
		})
		turn := newStubActiveTurn("t-steer-fail", "p-open")
		p.mu.Lock()
		sess.activeTurn = turn
		sess.state = "running"
		p.mu.Unlock()

		steerErrCh := make(chan error, 1)
		go func() {
			_, err := dispatchKimi(t, p, proxysdk.MethodTurnSteer, map[string]any{
				"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-steer-fail",
				"input": []map[string]any{{"type": "text", "text": "late steer"}},
			}, nil)
			steerErrCh <- err
		}()

		<-steerInFlight
		// Native turn ends while prompts:steer is in flight.
		p.onWebFrame(map[string]any{
			"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
			"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
		})
		close(releaseSteer)
		if err := <-steerErrCh; err == nil {
			t.Fatal("expected steer error")
		}

		mu.Lock()
		c := completed
		mu.Unlock()
		p.mu.Lock()
		active := sess.activeTurn
		st := sess.state
		p.mu.Unlock()
		if c != 1 || active != nil || st != "idle" {
			t.Fatalf("P1-3(b) violation: completed=%d activeTurn=%v state=%q", c, active, st)
		}
	})
}

// TestKimiRound3RuntimeDownDuringAdmission reproduces P1-4:
// onWebDown arriving while REST /prompts admission is in flight MUST NOT emit
// turn.failed before turn.started and MUST reject admission (never returning accepted).
func TestKimiRound3RuntimeDownDuringAdmission(t *testing.T) {
	var proxyRef *Proxy
	var mu sync.Mutex
	var methods []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		pid, _ := body["prompt_id"].(string)
		// Simulate child process exiting during REST admission!
		proxyRef.onWebDown()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "message": "", "data": map[string]any{"prompt_id": pid, "status": "running"},
		})
	}))
	defer srv.Close()

	p, sess := setupKimiStubProxy(t, srv, func(method string, _ any) {
		mu.Lock()
		methods = append(methods, method)
		mu.Unlock()
	})
	proxyRef = p

	_, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-down-admit",
		"input":  []map[string]any{{"type": "text", "text": "hello"}},
		"config": map[string]any{},
	}, nil)
	if err == nil {
		t.Fatalf("P1-4 violation: expected turn.start admission error when runtime went down, got nil")
	}
	mu.Lock()
	gotMethods := append([]string(nil), methods...)
	mu.Unlock()
	if len(gotMethods) != 0 {
		t.Fatalf("P1-4 violation: expected zero turn notifications on aborted pre-admission, got: %v", gotMethods)
	}
	p.mu.Lock()
	if sess.activeTurn != nil || sess.state != "idle" {
		t.Fatalf("P1-4 violation: expected clean idle session, activeTurn=%v state=%q", sess.activeTurn, sess.state)
	}
	p.mu.Unlock()
}

// TestKimiRound3PreAdmitBufferOverflowFailClosed reproduces P1-5:
// >4096 pre-admission WS frames followed by terminal turn.ended MUST fail closed
// with turn.failed (never silently dropping the terminal frame and hanging forever).
func TestKimiRound3PreAdmitBufferOverflowFailClosed(t *testing.T) {
	var proxyRef *Proxy
	var sessRef *kimiSession
	var mu sync.Mutex
	var methods []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		pid, _ := body["prompt_id"].(string)
		// Flood opener + 4096 pre-admission deltas + terminal turn.ended BEFORE REST reply!
		proxyRef.onWebFrame(map[string]any{
			"type": "item.started", "session_id": sessRef.nativeSessionID, "agent_id": "main", "turn_id": "nt-ovf",
			"item": map[string]any{"item_id": "u-ovf", "type": "user_message", "placement": "opener", "prompt_ids": []any{pid}},
		})
		for i := 0; i < 4096; i++ {
			proxyRef.onWebFrame(map[string]any{
				"type": "item.delta", "session_id": sessRef.nativeSessionID, "agent_id": "main", "turn_id": "nt-ovf",
				"item_id": "a-ovf", "field": "text", "delta": "x",
			})
		}
		proxyRef.onWebFrame(map[string]any{
			"type": "turn.ended", "session_id": sessRef.nativeSessionID, "agent_id": "main", "turn_id": "nt-ovf",
			"turn": map[string]any{"turn_id": "nt-ovf", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "message": "", "data": map[string]any{"prompt_id": pid, "status": "running"},
		})
	}))
	defer srv.Close()

	p, sess := setupKimiStubProxy(t, srv, func(method string, _ any) {
		mu.Lock()
		methods = append(methods, method)
		mu.Unlock()
	})
	proxyRef = p
	sessRef = sess

	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-ovf",
		"input":  []map[string]any{{"type": "text", "text": "overflow"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}
	mu.Lock()
	gotMethods := append([]string(nil), methods...)
	mu.Unlock()
	startIdx := slices.Index(gotMethods, proxysdk.NotifyTurnStarted)
	failIdx := slices.Index(gotMethods, proxysdk.NotifyTurnFailed)
	if startIdx < 0 || failIdx < 0 || failIdx < startIdx {
		t.Fatalf("P1-5 violation: expected turn.started followed by fail-closed turn.failed, got: %v", gotMethods)
	}
	p.mu.Lock()
	if sess.activeTurn != nil || sess.state != "idle" {
		t.Fatalf("P1-5 violation: session stuck after preAdmitBuf overflow: activeTurn=%v state=%q", sess.activeTurn, sess.state)
	}
	p.mu.Unlock()
}

// TestKimiRound3ForkBoundaryNegativeIndexAndSystemOnlyTurn reproduces P1-6:
// 1. Negative base or continuation turn_number MUST fail with FORK_BOUNDARY_UNAVAILABLE (0 :fork POSTs).
// 2. An unrelated system-only turn after boundary 7 MUST NOT advance the fork index to 9 (must POST turn_index=7).
func TestKimiRound3ForkBoundaryNegativeIndexAndSystemOnlyTurn(t *testing.T) {
	t.Run("negative_base_index_rejected", func(t *testing.T) {
		forkPosts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "message": "",
					"data": map[string]any{
						"has_more": false,
						"turns": []map[string]any{{
							"turn_id": "nt-neg", "ordinal": 0, "turn_number": -1, "started_at": "2026-12-13T00:00:00Z",
							"status": "ended", "outcome": "completed", "prompt_id": "p-neg",
							"items": []map[string]any{
								{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-neg"}},
							},
						}},
					},
				})
				return
			}
			forkPosts++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad"}})
		}))
		defer srv.Close()
		p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
		_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
			"sessionId": "s-fork-neg",
			"anchor":    map[string]any{"type": "turn", "turnId": "t-neg", "sourceTurnId": "p-neg"},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
			t.Fatalf("P1-6 violation: expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts for turn_number=-1, got err=%v posts=%d", err, forkPosts)
		}
	})

	t.Run("negative_continuation_index_rejected", func(t *testing.T) {
		forkPosts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "message": "",
					"data": map[string]any{
						"has_more": false,
						"turns": []map[string]any{
							{
								"turn_id": "nt-base", "ordinal": 0, "turn_number": 5, "started_at": "2026-12-13T00:00:00Z",
								"status": "ended", "outcome": "completed", "prompt_id": "p-5",
								"items": []map[string]any{
									{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-5"}},
									{"item_id": "tc-1", "type": "tool_call", "name": "Task", "task_id": "bg-task-1", "status": "ended"},
								},
							},
							{
								"turn_id": "nt-cont", "ordinal": 1, "turn_number": -2, "started_at": "2026-12-13T00:00:01Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "n-1", "type": "notification", "task_id": "bg-task-1", "source": map[string]any{"kind": "background_task", "id": "bg-task-1"}},
								},
							},
						},
					},
				})
				return
			}
			forkPosts++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad"}})
		}))
		defer srv.Close()
		p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
		_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
			"sessionId": "s-fork-neg-cont",
			"anchor":    map[string]any{"type": "turn", "turnId": "t-5", "sourceTurnId": "p-5"},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
			t.Fatalf("P1-6 violation: expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts for continuation turn_number=-2, got err=%v posts=%d", err, forkPosts)
		}
	})

	t.Run("system_only_turn_does_not_advance_boundary", func(t *testing.T) {
		var postedIndex float64 = -999
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/agents/main/turns"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "message": "",
					"data": map[string]any{
						"has_more": false,
						"turns": []map[string]any{
							{
								"turn_id": "nt-7", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
								"status": "ended", "outcome": "completed", "prompt_id": "p-7",
								"items": []map[string]any{
									{"item_id": "u-7", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-7"}},
									{"item_id": "a-7", "type": "assistant_message", "status": "ended", "text": "reply 7"},
								},
							},
							{
								"turn_id": "nt-sys-9", "kind": "system", "ordinal": 1, "turn_number": 9, "started_at": "2026-12-13T00:00:01Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "sys-9", "type": "system", "kind": "compaction", "summary": "compacted"},
								},
							},
						},
					},
				})
			case strings.HasSuffix(r.URL.Path, ":fork"):
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if idx, ok := body["turn_index"].(float64); ok {
					postedIndex = idx
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-fork-7", "cwd": "/tmp"}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
			}
		}))
		defer srv.Close()

		p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
		cConn, sConn := net.Pipe()
		t.Cleanup(func() {
			_ = cConn.Close()
			_ = sConn.Close()
		})
		p.web.mu.Lock()
		p.web.ws = &wsClient{conn: cConn, br: bufio.NewReader(cConn), writeTimeout: 2 * time.Second}
		p.web.mu.Unlock()
		go func() {
			buf := make([]byte, 4096)
			for {
				if _, err := sConn.Read(buf); err != nil {
					return
				}
				p.web.mu.Lock()
				for id, ch := range p.web.subWait {
					delete(p.web.subWait, id)
					ch <- 0
				}
				p.web.mu.Unlock()
			}
		}()

		if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
			"sessionId": "s-fork-7",
			"anchor":    map[string]any{"type": "turn", "turnId": "t-7", "sourceTurnId": "p-7"},
		}, nil); err != nil {
			t.Fatalf("fork at boundary 7 failed: %v", err)
		}
		if postedIndex != 7 {
			t.Fatalf("P1-6 violation: expected fork turn_index=7 (not advanced by system-only turn 9), got %v", postedIndex)
		}
	})
}

// TestKimiRound4DeferredTurnEndWhileApprovalPOSTInFlight reproduces P1-2:
// Native interaction.ended + tool completion + turn.ended arriving while interaction.respond
// HTTP POST is in flight MUST defer turn settlement until HTTP returns, emitting strictly ONE
// interaction.resolved (submitted on 200 OK, cancelled on HTTP failure) BEFORE turn.completed.
func TestKimiRound4DeferredTurnEndWhileApprovalPOSTInFlight(t *testing.T) {
	for _, tc := range []struct {
		name        string
		postCode    int
		wantOutcome string
		wantAction  string
	}{
		{name: "post_succeeds", postCode: 0, wantOutcome: "submitted", wantAction: "approved"},
		{name: "post_fails", postCode: 40404, wantOutcome: "cancelled", wantAction: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			postEntered := make(chan struct{})
			releasePost := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/interactions/") {
					close(postEntered)
					<-releasePost
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": tc.postCode, "message": "test", "data": map[string]any{},
					})
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
			}))
			defer srv.Close()

			type evRec struct {
				method  string
				outcome string
				action  string
			}
			var mu sync.Mutex
			var events []evRec
			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				rec := evRec{method: method}
				if method == proxysdk.NotifyInteractionResolved {
					if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
						if rd, ok := tp.Data.(proxysdk.InteractionResolvedData); ok {
							rec.outcome = rd.Outcome
							rec.action = rd.ActionID
						}
					}
				}
				mu.Lock()
				events = append(events, rec)
				mu.Unlock()
			})

			turn := newStubActiveTurn("t-p12", "p-p12")
			turn.ownedTools["tc-p12"] = true
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			// 1. Request owned approval interaction.
			p.onWebFrame(map[string]any{
				"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
				"interaction_id": "int-p12", "tool_call_id": "tc-p12", "kind": "approval", "status": "pending",
			})

			// 2. Start interaction.respond HTTP POST in background.
			respErrCh := make(chan error, 1)
			go func() {
				_, err := dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-p12",
					"responseId": "resp-p12", "interactionId": encodeDisjointWireID("kimi-int", "int-p12"), "actionId": "approved", "values": map[string]any{},
				}, nil)
				respErrCh <- err
			}()

			<-postEntered

			// 3. Deliver native interaction.ended + tool completion + turn.ended BEFORE HTTP returns!
			p.onWebFrame(map[string]any{
				"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
				"interaction_id": "int-p12", "tool_call_id": "tc-p12", "kind": "approval", "status": "ended",
			})
			p.onWebFrame(map[string]any{
				"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
				"item": map[string]any{"item_id": "tc-p12", "type": "tool_call", "name": "Shell", "status": "ended", "outcome": "completed"},
			})
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
				"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
			})

			// While HTTP POST is still in flight, NEITHER interaction.resolved NOR turn.completed may have fired!
			mu.Lock()
			for _, ev := range events {
				if ev.method == proxysdk.NotifyInteractionResolved || ev.method == proxysdk.NotifyTurnCompleted {
					t.Fatalf("P1-2 violation (%s): emitted %s while approval HTTP POST was still in flight: %+v", tc.name, ev.method, events)
				}
			}
			mu.Unlock()

			// 4. Release HTTP response and wait for interaction.respond to finish.
			close(releasePost)
			respErr := <-respErrCh
			if tc.postCode == 0 && respErr != nil {
				t.Fatalf("expected interaction.respond success, got: %v", respErr)
			}
			if tc.postCode != 0 && respErr == nil {
				t.Fatalf("expected interaction.respond error on code=%d", tc.postCode)
			}

			mu.Lock()
			got := append([]evRec(nil), events...)
			mu.Unlock()

			resolvedIdx, completedIdx, resolvedCount, completedCount := -1, -1, 0, 0
			var gotRes evRec
			for i, ev := range got {
				if ev.method == proxysdk.NotifyInteractionResolved {
					resolvedCount++
					resolvedIdx = i
					gotRes = ev
				}
				if ev.method == proxysdk.NotifyTurnCompleted {
					completedCount++
					completedIdx = i
				}
			}
			if resolvedCount != 1 || gotRes.outcome != tc.wantOutcome || gotRes.action != tc.wantAction {
				t.Fatalf("P1-2 violation (%s): expected 1 interaction.resolved(%s,%s), got count=%d ev=%+v all=%+v",
					tc.name, tc.wantOutcome, tc.wantAction, resolvedCount, gotRes, got)
			}
			if completedCount != 1 || resolvedIdx > completedIdx {
				t.Fatalf("P1-2 violation (%s): expected 1 turn.completed AFTER interaction.resolved, resolvedIdx=%d completedIdx=%d count=%d",
					tc.name, resolvedIdx, completedIdx, completedCount)
			}
			p.mu.Lock()
			if sess.activeTurn != nil || sess.state != "idle" {
				t.Fatalf("P1-2 violation (%s): expected idle settled session, activeTurn=%v state=%q", tc.name, sess.activeTurn, sess.state)
			}
			p.mu.Unlock()
		})
	}
}

// TestKimiRound4SteerBusinessFailuresDoNotStrandTurn reproduces P1-3:
// Both `/prompts` returning HTTP 200 `{status:"failed"}` and `/prompts:steer` returning
// HTTP 200 `{steered:false}` MUST fail cleanly, withdraw the steer ID, abort orphaned queued
// prompts, and allow native turn completion to settle the session to idle.
func TestKimiRound4SteerBusinessFailuresDoNotStrandTurn(t *testing.T) {
	for _, tc := range []struct {
		name           string
		promptStatus   string
		steered        bool
		expectAbortHit bool
	}{
		{name: "prompts_status_failed", promptStatus: "failed", steered: true, expectAbortHit: false},
		{name: "steer_returns_false", promptStatus: "queued", steered: false, expectAbortHit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			abortCalls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/prompts"):
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"status": tc.promptStatus}})
				case strings.HasSuffix(r.URL.Path, "/prompts:steer"):
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"steered": tc.steered}})
				case strings.HasSuffix(r.URL.Path, ":abort"):
					mu.Lock()
					abortCalls++
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"aborted": true}})
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
				}
			}))
			defer srv.Close()

			var evMu sync.Mutex
			completed := 0
			p, sess := setupKimiStubProxy(t, srv, func(method string, _ any) {
				if method == proxysdk.NotifyTurnCompleted {
					evMu.Lock()
					completed++
					evMu.Unlock()
				}
			})

			turn := newStubActiveTurn("t-steer-biz", "p-biz")
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			if _, err := dispatchKimi(t, p, proxysdk.MethodTurnSteer, map[string]any{
				"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-steer-biz",
				"input": []map[string]any{{"type": "text", "text": "steer payload"}},
			}, nil); err == nil {
				t.Fatalf("P1-3 violation (%s): expected error on business-level steer failure, got nil", tc.name)
			}

			p.mu.Lock()
			stranded := len(turn.steerTurns)
			p.mu.Unlock()
			if stranded != 0 {
				t.Fatalf("P1-3 violation (%s): expected 0 stranded steer IDs, got %d", tc.name, stranded)
			}
			mu.Lock()
			aborts := abortCalls
			mu.Unlock()
			if tc.expectAbortHit && aborts == 0 {
				t.Fatalf("P1-3 violation (%s): expected best-effort :abort for orphaned queued prompt", tc.name)
			}

			// Native turn completes -> session MUST settle cleanly to idle!
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
				"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
			})
			evMu.Lock()
			c := completed
			evMu.Unlock()
			p.mu.Lock()
			active := sess.activeTurn
			st := sess.state
			p.mu.Unlock()
			if c != 1 || active != nil || st != "idle" {
				t.Fatalf("P1-3 violation (%s): turn stranded after steer failure: completed=%d activeTurn=%v state=%q", tc.name, c, active, st)
			}
		})
	}
}

// TestKimiRound4ForkHistoryOwnershipMatchesTS reproduces P1-4:
// Duplicate task ownership, multiple opener prompt IDs, and conflicting top-level vs opener
// prompt_id MUST all reject the fork with FORK_BOUNDARY_UNAVAILABLE and 0 native :fork POSTs.
func TestKimiRound4ForkHistoryOwnershipMatchesTS(t *testing.T) {
	cases := []struct {
		name         string
		sourceTurnID string
		turns        []map[string]any
	}{
		{
			name:         "duplicate_task_ownership",
			sourceTurnID: "p-1",
			turns: []map[string]any{
				{
					"turn_id": "nt-1", "ordinal": 0, "turn_number": 1, "started_at": "2026-12-13T00:00:00Z", "status": "ended", "outcome": "completed",
					"items": []map[string]any{
						{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-1"}},
						{"item_id": "tc-1", "type": "tool_call", "name": "Task", "task_id": "dup-task", "status": "ended"},
					},
				},
				{
					"turn_id": "nt-2", "ordinal": 1, "turn_number": 2, "started_at": "2026-12-13T00:00:01Z", "status": "ended", "outcome": "completed",
					"items": []map[string]any{
						{"item_id": "u-2", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-2"}},
						{"item_id": "tc-2", "type": "tool_call", "name": "Task", "task_id": "dup-task", "status": "ended"},
					},
				},
			},
		},
		{
			name:         "multiple_opener_prompt_ids",
			sourceTurnID: "p-1",
			turns: []map[string]any{
				{
					"turn_id": "nt-multi", "ordinal": 0, "turn_number": 1, "started_at": "2026-12-13T00:00:00Z", "status": "ended", "outcome": "completed",
					"items": []map[string]any{
						{"item_id": "u-m", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-1", "p-2"}},
					},
				},
			},
		},
		{
			name:         "conflicting_top_level_vs_opener_prompt_id",
			sourceTurnID: "p-target",
			turns: []map[string]any{
				{
					"turn_id": "nt-conflict", "ordinal": 0, "turn_number": 3, "started_at": "2026-12-13T00:00:00Z", "status": "ended", "outcome": "completed",
					"prompt_id": "p-target",
					"items": []map[string]any{
						{"item_id": "u-c", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-other"}},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forkPosts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "message": "",
						"data": map[string]any{"has_more": false, "turns": tc.turns},
					})
					return
				}
				forkPosts++
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad"}})
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
			_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
				"sessionId": "s-fork-" + tc.name,
				"anchor":    map[string]any{"type": "turn", "turnId": "t-1", "sourceTurnId": tc.sourceTurnID},
			}, nil)
			if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
				t.Fatalf("P1-4 violation (%s): expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts, got err=%v posts=%d", tc.name, err, forkPosts)
			}
		})
	}
}

// TestKimiRound5ACPGenerationExitBlocksUnattachedPrompt reproduces P0-1:
// After the Kimi ACP runtime exits, submitting a new turn on the stale attachment MUST fail
// closed with SESSION_STALE and MUST NOT spawn PID 2 to execute unattached session/prompt;
// a fresh verified attach (initialize -> session/resume -> /mcp) restores operation.
func TestKimiRound5ACPGenerationExitBlocksUnattachedPrompt(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)
	rpcLog := filepath.Join(t.TempDir(), "kimi-acp-rpc.log")

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome, "FAKE_KIMI_ACP_RPC_LOG="+rpcLog)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		case "FAKE_KIMI_ACP_RPC_LOG":
			return rpcLog
		default:
			return os.Getenv(k)
		}
	}

	staleCh := make(chan struct{}, 8)
	doneCh := make(chan struct{}, 8)
	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}
			if method == proxysdk.NotifySessionUpdated {
				raw, _ := json.Marshal(params)
				if strings.Contains(string(raw), `"state":"stale"`) {
					select {
					case staleCh <- struct{}{}:
					default:
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	hostServices := []map[string]any{{
		"id": "gian", "protocol": "mcp",
		"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
	}}
	sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "acp-p0-1",
		"workspace":    map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":       map[string]any{},
		"hostServices": hostServices,
	}, nil)
	if err != nil {
		t.Fatalf("ACP session.create: %v", err)
	}
	sess1 := sessAny.(proxysdk.SessionResult).Session

	// Turn 1 completes, then child exits unexpectedly.
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess1.ID, "streamId": sess1.StreamID, "turnId": "t-1",
		"input":  []map[string]any{{"type": "text", "text": "crash-after-reply"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start t-1: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-1 turn.completed")
	}
	select {
	case <-staleCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stale notification after ACP exit")
	}

	beforeLog, _ := os.ReadFile(rpcLog)
	beforeLines := strings.Count(string(beforeLog), "\n")

	// P0-1 assertion: next turn on stale attachment MUST fail with SESSION_STALE
	// and MUST NOT spawn a new child or send initialize/session/prompt!
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess1.ID, "streamId": sess1.StreamID, "turnId": "t-2-stale",
		"input":  []map[string]any{{"type": "text", "text": "must be rejected"}},
		"config": map[string]any{},
	}, nil); err == nil || !strings.Contains(err.Error(), "SESSION_STALE") {
		t.Fatalf("P0-1 violation: expected SESSION_STALE after ACP exit, got: %v", err)
	}
	afterLog, _ := os.ReadFile(rpcLog)
	if strings.Count(string(afterLog), "\n") != beforeLines {
		t.Fatalf("P0-1 violation: stale turn.start spawned/sent RPCs!\nbefore:\n%s\nafter:\n%s", string(beforeLog), string(afterLog))
	}

	// Fresh verified reattach via nativeSession runs initialize -> session/resume -> /mcp and succeeds!
	sess2Any, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "acp-p0-1-fresh",
		"nativeSession": map[string]any{"id": sess1.NativeSession.ID, "history": "none"},
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
		"hostServices":  hostServices,
	}, nil)
	if err != nil {
		t.Fatalf("fresh verified ACP reattach failed: %v", err)
	}
	sess2 := sess2Any.(proxysdk.SessionResult).Session
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess2.ID, "streamId": sess2.StreamID, "turnId": "t-3-ok",
		"input":  []map[string]any{{"type": "text", "text": "hello after reattach"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start on fresh verified attach failed: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-3-ok turn.completed")
	}
	finalLog, _ := os.ReadFile(rpcLog)
	if !strings.Contains(string(finalLog), ":session/resume") {
		t.Fatalf("expected fresh attach to execute session/resume + /mcp, log:\n%s", string(finalLog))
	}
}

// TestKimiRound5InteractionNotificationOrderingNeverInverts reproduces P1-2:
// Injecting native turn.ended immediately upon interaction.resolved (before running is emitted)
// MUST NEVER produce `resolved -> turn.completed -> idle -> running` on either success or failure paths.
func TestKimiRound5InteractionNotificationOrderingNeverInverts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		postCode int
	}{
		{name: "post_succeeds", postCode: 0},
		{name: "post_fails", postCode: 40404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			postEntered := make(chan struct{})
			releasePost := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/interactions/") {
					close(postEntered)
					<-releasePost
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"code": tc.postCode, "message": "test", "data": map[string]any{}})
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
			}))
			defer srv.Close()

			var proxyRef *Proxy
			var sessRef *kimiSession
			var mu sync.Mutex
			var seq []string
			injected := false

			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				label := method
				if method == proxysdk.NotifySessionUpdated {
					if sp, ok := params.(proxysdk.SessionNotificationParams); ok {
						if sd, ok := sp.Data.(proxysdk.SessionUpdatedData); ok {
							label = method + ":" + sd.State
						}
					}
				}
				mu.Lock()
				seq = append(seq, label)
				shouldInject := method == proxysdk.NotifyInteractionResolved && !injected
				if shouldInject {
					injected = true
				}
				mu.Unlock()
				if shouldInject {
					// Synchronously inject native turn.ended RIGHT between interaction.resolved and session.updated:running!
					proxyRef.onWebFrame(map[string]any{
						"type": "turn.ended", "session_id": sessRef.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
						"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
					})
				}
			})
			proxyRef = p
			sessRef = sess

			turn := newStubActiveTurn("t-ord", "p-ord")
			turn.ownedTools["tc-ord"] = true
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			p.onWebFrame(map[string]any{
				"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
				"interaction_id": "int-ord", "tool_call_id": "tc-ord", "kind": "approval", "status": "pending",
			})

			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-ord",
					"responseId": "resp-ord", "interactionId": encodeDisjointWireID("kimi-int", "int-ord"), "actionId": "approved", "values": map[string]any{},
				}, nil)
			}()
			<-postEntered
			if tc.postCode != 0 {
				p.onWebFrame(map[string]any{
					"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
					"interaction_id": "int-ord", "tool_call_id": "tc-ord", "kind": "approval", "status": "ended",
				})
			}
			close(releasePost)
			<-done

			mu.Lock()
			got := append([]string(nil), seq...)
			mu.Unlock()

			resIdx := slices.Index(got, proxysdk.NotifyInteractionResolved)
			runIdx := slices.Index(got, proxysdk.NotifySessionUpdated+":running")
			compIdx := slices.Index(got, proxysdk.NotifyTurnCompleted)
			idleIdx := slices.Index(got, proxysdk.NotifySessionUpdated+":idle")
			if resIdx < 0 || runIdx < 0 || compIdx < 0 || idleIdx < 0 ||
				!(resIdx < runIdx && runIdx < compIdx && compIdx < idleIdx) {
				t.Fatalf("P1-2 violation (%s): inverted notification order: %v", tc.name, got)
			}
			if got[len(got)-1] != proxysdk.NotifySessionUpdated+":idle" {
				t.Fatalf("P1-2 violation (%s): last emitted state must be idle, got: %v", tc.name, got)
			}
		})
	}
}

// TestKimiRound5Steer40927IdempotentReplayProceedsToSteer reproduces P1-3:
// When `/prompts` returns native code 40927 (converted to DomainError by WebRuntime.Request),
// handleTurnSteer MUST treat 40927 as queued and proceed to `/prompts:steer`.
func TestKimiRound5Steer40927IdempotentReplayProceedsToSteer(t *testing.T) {
	var mu sync.Mutex
	steerCalled := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/prompts"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 40927, "message": "identical steer", "data": map[string]any{}})
		case strings.HasSuffix(r.URL.Path, "/prompts:steer"):
			mu.Lock()
			steerCalled++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"steered": true}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
	turn := newStubActiveTurn("t-40927", "p-40927")
	p.mu.Lock()
	sess.activeTurn = turn
	sess.state = "running"
	p.mu.Unlock()

	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-40927",
		"input": []map[string]any{{"type": "text", "text": "idempotent steer"}},
	}, nil); err != nil {
		t.Fatalf("P1-3 violation: 40927 steer replay should succeed via /prompts:steer, got: %v", err)
	}
	mu.Lock()
	calls := steerCalled
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("P1-3 violation: expected /prompts:steer called once after 40927, got %d", calls)
	}
}

// TestKimiRound5ForkOlderCachedAnchorUsesFullHistoryGrouper reproduces P1-4:
// When completedTurns caches old turn 7 and latest is 11, forking at p-7 MUST run full
// history grouping (selecting ended continuation 9, or failing closed if continuation 9 is running).
func TestKimiRound5ForkOlderCachedAnchorUsesFullHistoryGrouper(t *testing.T) {
	t.Run("ended_continuation_9", func(t *testing.T) {
		var postedIdx float64 = -1
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/agents/main/turns"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "message": "",
					"data": map[string]any{
						"has_more": false,
						"turns": []map[string]any{
							{
								"turn_id": "nt-7", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "u-7", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-7"}},
									{"item_id": "tc-7", "type": "tool_call", "name": "Task", "task_id": "bg-7", "status": "ended"},
								},
							},
							{
								"turn_id": "nt-9", "ordinal": 1, "turn_number": 9, "started_at": "2026-12-13T00:00:01Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "n-9", "type": "notification", "task_id": "bg-7", "source": map[string]any{"kind": "background_task", "id": "bg-7"}},
								},
							},
							{
								"turn_id": "nt-11", "ordinal": 2, "turn_number": 11, "started_at": "2026-12-13T00:00:02Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "u-11", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-11"}},
								},
							},
						},
					},
				})
			case strings.HasSuffix(r.URL.Path, ":fork"):
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				postedIdx, _ = body["turn_index"].(float64)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-fork-9", "cwd": "/tmp"}})
			}
		}))
		defer srv.Close()

		p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
		cConn, sConn := net.Pipe()
		t.Cleanup(func() { _ = cConn.Close(); _ = sConn.Close() })
		p.web.mu.Lock()
		p.web.ws = &wsClient{conn: cConn, br: bufio.NewReader(cConn), writeTimeout: 2 * time.Second}
		p.web.mu.Unlock()
		go func() {
			buf := make([]byte, 4096)
			for {
				if _, err := sConn.Read(buf); err != nil {
					return
				}
				p.web.mu.Lock()
				for id, ch := range p.web.subWait {
					delete(p.web.subWait, id)
					ch <- 0
				}
				p.web.mu.Unlock()
			}
		}()

		n7, n11 := int64(7), int64(11)
		p.mu.Lock()
		sess.completedTurns = []kimiCompletedTurn{
			{turnID: "t-7", promptID: "p-7", nativeTurnNo: &n7},
			{turnID: "t-11", promptID: "p-11", nativeTurnNo: &n11},
		}
		sess.lastCompleted = &sess.completedTurns[1]
		p.mu.Unlock()

		if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
			"sessionId": "s-fork-cont-9",
			"anchor":    map[string]any{"type": "turn", "turnId": "t-7", "sourceTurnId": "p-7"},
		}, nil); err != nil {
			t.Fatalf("fork at p-7 failed: %v", err)
		}
		if postedIdx != 9 {
			t.Fatalf("P1-4 violation: expected turn_index=9 from full history continuation, got %v", postedIdx)
		}
	})

	t.Run("running_continuation_9_rejected", func(t *testing.T) {
		forkPosts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "message": "",
					"data": map[string]any{
						"has_more": false,
						"turns": []map[string]any{
							{
								"turn_id": "nt-7", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "u-7", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-7"}},
									{"item_id": "tc-7", "type": "tool_call", "name": "Task", "task_id": "bg-7", "status": "ended"},
								},
							},
							{
								"turn_id": "nt-9", "ordinal": 1, "turn_number": 9, "started_at": "2026-12-13T00:00:01Z",
								"status": "running",
								"items": []map[string]any{
									{"item_id": "n-9", "type": "notification", "task_id": "bg-7", "source": map[string]any{"kind": "background_task", "id": "bg-7"}},
								},
							},
							{
								"turn_id": "nt-11", "ordinal": 2, "turn_number": 11, "started_at": "2026-12-13T00:00:02Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "u-11", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-11"}},
								},
							},
						},
					},
				})
				return
			}
			forkPosts++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad"}})
		}))
		defer srv.Close()

		p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
		n7, n11 := int64(7), int64(11)
		p.mu.Lock()
		sess.completedTurns = []kimiCompletedTurn{
			{turnID: "t-7", promptID: "p-7", nativeTurnNo: &n7},
			{turnID: "t-11", promptID: "p-11", nativeTurnNo: &n11},
		}
		sess.lastCompleted = &sess.completedTurns[1]
		p.mu.Unlock()

		_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
			"sessionId": "s-fork-run-9",
			"anchor":    map[string]any{"type": "turn", "turnId": "t-7", "sourceTurnId": "p-7"},
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
			t.Fatalf("P1-4 violation: expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts for running continuation 9, got err=%v posts=%d", err, forkPosts)
		}
	})
}

// TestKimiRound5ForkRejectsMissingStartedAtAndUnsafeJSInt reproduces P2-2:
// Turns missing `started_at` or carrying `turn_number = 9007199254740992` (2^53, not a JS safe
// integer) MUST fail closed with FORK_BOUNDARY_UNAVAILABLE and 0 native :fork POSTs.
func TestKimiRound5ForkRejectsMissingStartedAtAndUnsafeJSInt(t *testing.T) {
	cases := []struct {
		name  string
		turns []map[string]any
	}{
		{
			name: "missing_started_at",
			turns: []map[string]any{{
				"turn_id": "nt-no-ts", "ordinal": 0, "turn_number": 9, "status": "ended", "outcome": "completed",
				"items": []map[string]any{
					{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-1"}},
				},
			}},
		},
		{
			name: "unsafe_js_integer_2_pow_53",
			turns: []map[string]any{{
				"turn_id": "nt-unsafe", "ordinal": 0, "turn_number": int64(9007199254740992), "started_at": "2026-12-13T00:00:00Z",
				"status": "ended", "outcome": "completed",
				"items": []map[string]any{
					{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-1"}},
				},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forkPosts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "message": "",
						"data": map[string]any{"has_more": false, "turns": tc.turns},
					})
					return
				}
				forkPosts++
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad"}})
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
			_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
				"sessionId": "s-fork-p22-" + tc.name,
				"anchor":    map[string]any{"type": "turn", "turnId": "t-1", "sourceTurnId": "p-1"},
			}, nil)
			if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
				t.Fatalf("P2-2 violation (%s): expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts, got err=%v posts=%d", tc.name, err, forkPosts)
			}
		})
	}
}

// TestKimiRound6ACPExclusiveNativeOwnershipAndCallbackIsolation reproduces P0-1:
//  1. Two distinct host sessions (A and B) MUST NOT both attach to the same nativeSessionID
//     (both sequential and concurrent conflicting attaches fail closed with CONFLICT).
//  2. Output and permission callbacks are strictly bound to exact (client, clientGen, nativeID).
func TestKimiRound6ACPExclusiveNativeOwnershipAndCallbackIsolation(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	var mu sync.Mutex
	textBySess := map[string]string{}
	doneCh := make(chan string, 16)
	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyContentDelta {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if cd, ok := tp.Data.(proxysdk.ContentDeltaData); ok {
						mu.Lock()
						textBySess[tp.SessionID] += cd.Delta
						mu.Unlock()
					}
				}
			}
			if method == proxysdk.NotifyTurnCompleted {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					select {
					case doneCh <- tp.SessionID:
					default:
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	hostServices := []map[string]any{{
		"id": "gian", "protocol": "mcp",
		"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
	}}

	// 1. Attach session A to native "shared-native-1".
	sessAAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "host-A",
		"nativeSession": map[string]any{"id": "shared-native-1", "history": "none"},
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
		"hostServices":  hostServices,
	}, nil)
	if err != nil {
		t.Fatalf("attach host-A: %v", err)
	}
	sessA := sessAAny.(proxysdk.SessionResult).Session

	// 2. Conflicting attach of session B to SAME native "shared-native-1" MUST fail with CONFLICT!
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "host-B",
		"nativeSession": map[string]any{"id": "shared-native-1", "history": "none"},
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
		"hostServices":  hostServices,
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("P0-1 violation: expected CONFLICT attaching host-B to live native shared-native-1, got: %v", err)
	}

	// 3. Concurrent attach race of C1 and C2 to the same native "shared-native-race":
	//    strictly one MUST succeed and the other MUST fail with CONFLICT!
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, sid := range []string{"host-C1", "host-C2"} {
		wg.Add(1)
		go func(idx int, hostID string) {
			defer wg.Done()
			_, errs[idx] = dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId":     hostID,
				"nativeSession": map[string]any{"id": "shared-native-race", "history": "none"},
				"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
				"config":        map[string]any{},
				"hostServices":  hostServices,
			}, nil)
		}(i, sid)
	}
	wg.Wait()
	succeeded, conflicted := 0, 0
	for _, e := range errs {
		if e == nil {
			succeeded++
		} else if strings.Contains(e.Error(), "CONFLICT") {
			conflicted++
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("P0-1 violation: concurrent duplicate native attach must yield 1 success + 1 CONFLICT, got errs=%v", errs)
	}

	// 4. Session A MUST still route its own reply cleanly without misrouting!
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sessA.ID, "streamId": sessA.StreamID, "turnId": "t-A-1",
		"input":  []map[string]any{{"type": "text", "text": "output:A"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start A: %v", err)
	}
	select {
	case sid := <-doneCh:
		if sid != "host-A" {
			t.Fatalf("expected completion on host-A, got %q", sid)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for host-A completion")
	}
	mu.Lock()
	gotA := textBySess["host-A"]
	mu.Unlock()
	if !strings.Contains(gotA, "output:A") {
		t.Fatalf("P0-1 violation: host-A did not receive its reply, got %q", gotA)
	}
}

// TestKimiRound6ACPConcurrentColdStartCoalescesAndClosesZeroLeaks reproduces P1-1:
// Concurrent cold starts for two distinct sessions MUST coalesce onto a single ACP client
// subprocess, and Proxy.Close() MUST leave zero surviving ACP clients/processes.
func TestKimiRound6ACPConcurrentColdStartCoalescesAndClosesZeroLeaks(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)
	pidLog := filepath.Join(t.TempDir(), "kimi-acp-pids.log")

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome, "FAKE_KIMI_ACP_PID_LOG="+pidLog)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		case "FAKE_KIMI_ACP_PID_LOG":
			return pidLog
		default:
			return os.Getenv(k)
		}
	}

	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit:       func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	hostServices := []map[string]any{{
		"id": "gian", "protocol": "mcp",
		"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
	}}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, sid := range []string{"cold-1", "cold-2"} {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			_, errs[idx] = dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId":    id,
				"workspace":    map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
				"config":       map[string]any{},
				"hostServices": hostServices,
			}, nil)
		}(i, sid)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent cold start %d failed: %v", i, e)
		}
	}

	rawPIDs, err := os.ReadFile(pidLog)
	if err != nil {
		t.Fatalf("read pidLog: %v", err)
	}
	var pids []string
	for _, line := range strings.Split(strings.TrimSpace(string(rawPIDs)), "\n") {
		if line != "" {
			pids = append(pids, line)
		}
	}
	if len(pids) != 1 {
		t.Fatalf("P1-1 violation: expected exactly 1 coalesced ACP subprocess, got %d PIDs: %v", len(pids), pids)
	}

	p.acp.mu.Lock()
	trackedCount := len(p.acp.clients)
	p.acp.mu.Unlock()
	if trackedCount != 1 {
		t.Fatalf("P1-1 violation: expected 1 tracked ACP client, got %d", trackedCount)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Proxy.Close: %v", err)
	}
	p.acp.mu.Lock()
	remainingClients := len(p.acp.clients)
	activeCli := p.acp.client
	p.acp.mu.Unlock()
	if remainingClients != 0 || activeCli != nil {
		t.Fatalf("P1-1 violation: leaked ACP client after Close(): clients=%d client=%v", remainingClients, activeCli)
	}
}

// TestKimiRound6ACPExitDuringTurnStartedNeverEmitsRunningAfterStale reproduces P1-2:
// Child exit occurring during TurnStarted publication MUST NOT emit `session.updated(running)`
// AFTER `session.updated(stale)` / `turn.failed` (final state MUST be `stale`).
func TestKimiRound6ACPExitDuringTurnStartedNeverEmitsRunningAfterStale(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	var proxyRef *Proxy
	var mu sync.Mutex
	var seq []string
	triggered := false

	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			label := method
			if method == proxysdk.NotifySessionUpdated {
				if sp, ok := params.(proxysdk.SessionNotificationParams); ok {
					if sd, ok := sp.Data.(proxysdk.SessionUpdatedData); ok {
						label = method + ":" + sd.State
					}
				}
			}
			mu.Lock()
			seq = append(seq, label)
			shouldTrigger := method == proxysdk.NotifyTurnStarted && !triggered
			if shouldTrigger {
				triggered = true
			}
			mu.Unlock()
			if shouldTrigger {
				// Trigger runtime retirement DURING TurnStarted publication!
				proxyRef.acp.mu.Lock()
				owner := proxyRef.acp.client
				proxyRef.acp.mu.Unlock()
				if owner != nil {
					proxyRef.acp.onRuntimeStopped(owner, fmt.Errorf("simulated exit during TurnStarted"), "")
					_ = owner.Stop()
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	proxyRef = p
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "acp-p12",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("ACP session.create: %v", err)
	}
	sess := sessAny.(proxysdk.SessionResult).Session

	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-exit-start",
		"input":  []map[string]any{{"type": "text", "text": "wait-cancel"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), seq...)
	mu.Unlock()

	startIdx := slices.Index(got, proxysdk.NotifyTurnStarted)
	failIdx := slices.Index(got, proxysdk.NotifyTurnFailed)
	staleIdx := slices.Index(got, proxysdk.NotifySessionUpdated+":stale")
	if startIdx < 0 || failIdx < 0 || staleIdx < 0 || !(startIdx < failIdx && failIdx < staleIdx) {
		t.Fatalf("P1-2 violation: expected turn.started -> turn.failed -> session.updated:stale, got: %v", got)
	}
	if got[len(got)-1] != proxysdk.NotifySessionUpdated+":stale" {
		t.Fatalf("P1-2 violation: final emitted notification MUST be session.updated:stale, got: %v", got)
	}
	for i := staleIdx + 1; i < len(got); i++ {
		if got[i] == proxysdk.NotifySessionUpdated+":running" {
			t.Fatalf("P1-2 violation: late session.updated:running emitted after stale: %v", got)
		}
	}
}

// TestKimiRound6InvalidSteerContinuationPoisonsCachedForkBoundary reproduces P1-3:
// An ended opener with valid turn_number=7 followed by an ended steer continuation with an
// invalid turn_number (-1 or 2^53) MUST poison/clear the cached fork boundary rather than
// retaining 7, causing subsequent fork to fall through to history verification and fail closed.
func TestKimiRound6InvalidSteerContinuationPoisonsCachedForkBoundary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		badTurnNum any
	}{
		{name: "negative_index", badTurnNum: float64(-1)},
		{name: "unsafe_js_int_2_pow_53", badTurnNum: float64(9007199254740992)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forkPosts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "message": "",
						"data": map[string]any{
							"has_more": false,
							"turns": []map[string]any{
								{
									"turn_id": "nt-open", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-open"}},
										{"item_id": "tc-1", "type": "tool_call", "name": "Task", "task_id": "bg-1", "status": "ended"},
									},
								},
								{
									"turn_id": "nt-steer", "ordinal": 1, "turn_number": tc.badTurnNum, "started_at": "2026-12-13T00:00:01Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "n-1", "type": "notification", "task_id": "bg-1", "source": map[string]any{"kind": "background_task", "id": "bg-1"}},
									},
								},
							},
						},
					})
					return
				}
				forkPosts++
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad"}})
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
			turn := newStubActiveTurn("t-p13", "p-open")
			turn.boundNativeTurn = "nt-open"
			turn.ownedNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.runningNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.steerTurns = map[string]string{"p-steer": "nt-steer"}
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			// 1. Ended opener carries valid turn_number=7.
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-open",
				"turn": map[string]any{"turn_id": "nt-open", "turn_number": float64(7), "status": "ended", "outcome": "completed"},
			})
			// 2. Ended steer continuation carries INVALID turn_number (-1 or 2^53).
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-steer",
				"turn": map[string]any{"turn_id": "nt-steer", "turn_number": tc.badTurnNum, "status": "ended", "outcome": "completed"},
			})

			p.mu.Lock()
			last := sess.lastCompleted
			p.mu.Unlock()
			if last == nil {
				t.Fatalf("expected turn to complete")
			}
			if last.nativeTurnNo != nil {
				t.Fatalf("P1-3 violation (%s): cached nativeTurnNo survived invalid continuation (%v): got %d", tc.name, tc.badTurnNum, *last.nativeTurnNo)
			}

			// 3. Subsequent fork at p-open MUST NOT use cached 7 and MUST fail closed with 0 :fork POSTs!
			_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
				"sessionId": "s-fork-p13-" + tc.name,
				"anchor":    map[string]any{"type": "turn", "turnId": "t-p13", "sourceTurnId": "p-open"},
			}, nil)
			if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
				t.Fatalf("P1-3 violation (%s): expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts, got err=%v posts=%d", tc.name, err, forkPosts)
			}
		})
	}
}

// TestR7_DuplicateNativeIDDoesNotCloseIncumbent reproduces Round 7 P1-1:
// When Host A owns native session "probe" and Host B's fresh session/new receives
// the occupied ID "probe", Host B MUST fail with CONFLICT WITHOUT sending session/close
// against "probe", and Host A's subsequent turn MUST succeed.
func TestR7_DuplicateNativeIDDoesNotCloseIncumbent(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)
	rpcLog := filepath.Join(t.TempDir(), "r7-p11-rpc.log")

	env := append(os.Environ(),
		"HOME="+homeDir,
		"KIMI_CODE_HOME="+kimiHome,
		"FAKE_KIMI_ACP_DUP_NEW_ID=probe",
		"FAKE_KIMI_ACP_RPC_LOG="+rpcLog,
	)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	var mu sync.Mutex
	textBySess := map[string]string{}
	doneCh := make(chan string, 8)
	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyContentDelta {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if cd, ok := tp.Data.(proxysdk.ContentDeltaData); ok {
						mu.Lock()
						textBySess[tp.SessionID] += cd.Delta
						mu.Unlock()
					}
				}
			}
			if method == proxysdk.NotifyTurnCompleted {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					select {
					case doneCh <- tp.SessionID:
					default:
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	hostServices := []map[string]any{{
		"id": "gian", "protocol": "mcp",
		"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
	}}

	// 1. Host A resumes native ID "probe".
	sessAAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "r7-host-A",
		"nativeSession": map[string]any{"id": "probe", "history": "none"},
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
		"hostServices":  hostServices,
	}, nil)
	if err != nil {
		t.Fatalf("attach host A to probe: %v", err)
	}
	sessA := sessAAny.(proxysdk.SessionResult).Session

	// 2. Host B calls session/new and fake ACP returns occupied ID "probe" -> MUST get CONFLICT.
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "r7-host-B",
		"workspace":    map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":       map[string]any{},
		"hostServices": hostServices,
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("R7 P1-1 violation: expected CONFLICT on duplicate session/new ID, got: %v", err)
	}

	// 3. ZERO session/close RPCs may have been sent against incumbent "probe".
	rawLog, _ := os.ReadFile(rpcLog)
	if strings.Contains(string(rawLog), ":session/close") {
		t.Fatalf("R7 P1-1 violation: destructive session/close sent against incumbent native ID!\nlog:\n%s", string(rawLog))
	}

	// 4. Host A's subsequent turn MUST succeed with full reply.
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sessA.ID, "streamId": sessA.StreamID, "turnId": "t-r7-a1",
		"input":  []map[string]any{{"type": "text", "text": "incumbent still alive"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("R7 P1-1 violation: incumbent turn.start failed: %v", err)
	}
	select {
	case sid := <-doneCh:
		if sid != "r7-host-A" {
			t.Fatalf("expected completion on r7-host-A, got %q", sid)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for incumbent turn completion")
	}
	mu.Lock()
	gotText := textBySess["r7-host-A"]
	mu.Unlock()
	if !strings.Contains(gotText, "incumbent still alive") {
		t.Fatalf("R7 P1-1 violation: incumbent reply missing, got %q", gotText)
	}
}

// TestR7_CloseReservationFencesConcurrentReattachAndDirtyClose reproduces Round 7 P1-2:
//  1. While native session/close is in flight (delayed 180ms), concurrent resume of the
//     same native ID MUST be rejected with CONFLICT; after close settles cleanly, reattach succeeds.
//  2. If native session/close fails on a live runtime, CloseSession returns an error and
//     subsequent reattach of that dirty native ID fails closed with CONFLICT.
func TestR7_CloseReservationFencesConcurrentReattachAndDirtyClose(t *testing.T) {
	t.Run("delayed_close_ack_fences_concurrent_resume", func(t *testing.T) {
		fakeBin := makeFakeKimiWrapper(t)
		wsDir := t.TempDir()
		homeDir := t.TempDir()
		kimiHome := filepath.Join(homeDir, ".kimi-code")
		_ = os.MkdirAll(kimiHome, 0o700)

		env := append(os.Environ(),
			"HOME="+homeDir,
			"KIMI_CODE_HOME="+kimiHome,
			"FAKE_KIMI_ACP_CLOSE_DELAY_MS=180",
		)
		getenv := func(k string) string {
			switch k {
			case "HOME":
				return homeDir
			case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
				return kimiHome
			case "KIMI_CODE_BIN":
				return fakeBin
			default:
				return os.Getenv(k)
			}
		}

		doneCh := make(chan string, 8)
		p, err := NewProxy(ProxyOptions{
			DataDir:    t.TempDir(),
			BinaryPath: fakeBin,
			Env:        env,
			Getenv:     getenv,
			Emit: func(method string, params any) {
				if method == proxysdk.NotifyTurnCompleted {
					if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
						select {
						case doneCh <- tp.SessionID:
						default:
						}
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatalf("initialize: %v", err)
		}

		hostServices := []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
		}}

		sessAAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     "r7-close-A",
			"nativeSession": map[string]any{"id": "close-fence-1", "history": "none"},
			"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
			"config":        map[string]any{},
			"hostServices":  hostServices,
		}, nil)
		if err != nil {
			t.Fatalf("attach A: %v", err)
		}
		sessA := sessAAny.(proxysdk.SessionResult).Session

		closeDone := make(chan error, 1)
		go func() {
			_, cerr := dispatchKimi(t, p, proxysdk.MethodSessionClose, map[string]any{
				"sessionId": sessA.ID,
				"streamId":  sessA.StreamID,
			}, nil)
			closeDone <- cerr
		}()

		// 30ms into the 180ms close ack delay, B attempts to resume the same native ID -> MUST CONFLICT.
		time.Sleep(30 * time.Millisecond)
		if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     "r7-close-B-early",
			"nativeSession": map[string]any{"id": "close-fence-1", "history": "none"},
			"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
			"config":        map[string]any{},
			"hostServices":  hostServices,
		}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
			t.Fatalf("R7 P1-2 violation: expected CONFLICT while native close is in flight, got: %v", err)
		}

		if cerr := <-closeDone; cerr != nil {
			t.Fatalf("A close failed: %v", cerr)
		}

		// After A's close settles cleanly, B can resume and run a turn successfully.
		sessBAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     "r7-close-B-after",
			"nativeSession": map[string]any{"id": "close-fence-1", "history": "none"},
			"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
			"config":        map[string]any{},
			"hostServices":  hostServices,
		}, nil)
		if err != nil {
			t.Fatalf("reattach after clean close failed: %v", err)
		}
		sessB := sessBAny.(proxysdk.SessionResult).Session
		if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sessB.ID, "streamId": sessB.StreamID, "turnId": "t-after-close",
			"input":  []map[string]any{{"type": "text", "text": "after clean close"}},
			"config": map[string]any{},
		}, nil); err != nil {
			t.Fatalf("turn after clean close failed: %v", err)
		}
		select {
		case sid := <-doneCh:
			if sid != sessB.ID {
				t.Fatalf("expected completion for %s, got %s", sessB.ID, sid)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn after clean close")
		}
	})

	t.Run("failed_close_marks_native_id_dirty", func(t *testing.T) {
		fakeBin := makeFakeKimiWrapper(t)
		wsDir := t.TempDir()
		homeDir := t.TempDir()
		kimiHome := filepath.Join(homeDir, ".kimi-code")
		_ = os.MkdirAll(kimiHome, 0o700)

		env := append(os.Environ(),
			"HOME="+homeDir,
			"KIMI_CODE_HOME="+kimiHome,
			"FAKE_KIMI_ACP_CLOSE_FAIL=1",
		)
		getenv := func(k string) string {
			switch k {
			case "HOME":
				return homeDir
			case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
				return kimiHome
			case "KIMI_CODE_BIN":
				return fakeBin
			default:
				return os.Getenv(k)
			}
		}

		p, err := NewProxy(ProxyOptions{
			DataDir:    t.TempDir(),
			BinaryPath: fakeBin,
			Env:        env,
			Getenv:     getenv,
			Emit:       func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatalf("initialize: %v", err)
		}

		hostServices := []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
		}}

		sessAAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     "r7-dirty-A",
			"nativeSession": map[string]any{"id": "close-dirty-1", "history": "none"},
			"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
			"config":        map[string]any{},
			"hostServices":  hostServices,
		}, nil)
		if err != nil {
			t.Fatalf("attach dirty-A: %v", err)
		}
		sessA := sessAAny.(proxysdk.SessionResult).Session

		if _, err := dispatchKimi(t, p, proxysdk.MethodSessionClose, map[string]any{
			"sessionId": sessA.ID,
			"streamId":  sessA.StreamID,
		}, nil); err == nil || !strings.Contains(err.Error(), "close failed") {
			t.Fatalf("R7 P1-2 violation: expected RPC error when native session/close fails, got: %v", err)
		}

		if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     "r7-dirty-B",
			"nativeSession": map[string]any{"id": "close-dirty-1", "history": "none"},
			"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
			"config":        map[string]any{},
			"hostServices":  hostServices,
		}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
			t.Fatalf("R7 P1-2 violation: expected CONFLICT reusing dirty native ID after failed close, got: %v", err)
		}
	})
}

// TestR7_EarlyPermissionDuringTurnStartedPreservesWaitingInteraction reproduces Round 7 P1-3:
// When a permission callback arrives DURING TurnStarted publication, notifications MUST be
// emitted strictly as `turn.started -> interaction.requested -> session.updated:waiting_interaction`
// with NO trailing `session.updated:running`, and Describe() MUST match `waiting_interaction`.
func TestR7_EarlyPermissionDuringTurnStartedPreservesWaitingInteraction(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	var proxyRef *Proxy
	var mu sync.Mutex
	var seq []string
	var gotIntID string
	triggered := false
	permReplyCh := make(chan acp.PermissionResponse, 1)

	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			label := method
			if method == proxysdk.NotifySessionUpdated {
				if sp, ok := params.(proxysdk.SessionNotificationParams); ok {
					if sd, ok := sp.Data.(proxysdk.SessionUpdatedData); ok {
						label = method + ":" + sd.State
					}
				}
			}
			if method == proxysdk.NotifyInteractionRequested {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if idata, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
						mu.Lock()
						gotIntID = idata.InteractionID
						mu.Unlock()
					}
				}
			}
			mu.Lock()
			seq = append(seq, label)
			shouldInject := method == proxysdk.NotifyTurnStarted && !triggered
			if shouldInject {
				triggered = true
			}
			mu.Unlock()
			if shouldInject {
				proxyRef.acp.mu.Lock()
				owner := proxyRef.acp.client
				s := proxyRef.acp.sessions["acp-r7-p13"]
				var nativeID string
				if s != nil {
					nativeID = s.nativeSessionID
				}
				proxyRef.acp.mu.Unlock()
				if owner != nil && nativeID != "" {
					go func() {
						resp := proxyRef.acp.onPermissionRequest(owner, acp.PermissionRequest{
							SessionID: nativeID,
							ToolCall:  map[string]any{"toolCallId": "tc-early", "title": "Run shell"},
							Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
						})
						permReplyCh <- resp
					}()
					// Deterministically wait until onPermissionRequest has queued the deferred perm
					// while TurnStarted is still in flight.
					deadline := time.Now().Add(2 * time.Second)
					for time.Now().Before(deadline) {
						proxyRef.acp.mu.Lock()
						ready := s != nil && s.turn != nil && len(s.turn.deferredPerms) == 1
						proxyRef.acp.mu.Unlock()
						if ready {
							break
						}
						time.Sleep(2 * time.Millisecond)
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	proxyRef = p
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "acp-r7-p13",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("ACP session.create: %v", err)
	}
	sess := sessAny.(proxysdk.SessionResult).Session

	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-early-perm",
		"input":  []map[string]any{{"type": "text", "text": "wait-cancel"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), seq...)
	intID := gotIntID
	mu.Unlock()

	startIdx := slices.Index(got, proxysdk.NotifyTurnStarted)
	reqIdx := slices.Index(got, proxysdk.NotifyInteractionRequested)
	waitIdx := slices.Index(got, proxysdk.NotifySessionUpdated+":waiting_interaction")
	if startIdx < 0 || reqIdx < 0 || waitIdx < 0 || !(startIdx < reqIdx && reqIdx < waitIdx) {
		t.Fatalf("R7 P1-3 violation: expected turn.started -> interaction.requested -> session.updated:waiting_interaction, got: %v", got)
	}
	if got[len(got)-1] != proxysdk.NotifySessionUpdated+":waiting_interaction" {
		t.Fatalf("R7 P1-3 violation: final emitted state must be waiting_interaction, got: %v", got)
	}
	for i := waitIdx + 1; i < len(got); i++ {
		if got[i] == proxysdk.NotifySessionUpdated+":running" {
			t.Fatalf("R7 P1-3 violation: late session.updated:running overwrote waiting_interaction: %v", got)
		}
	}

	descAny, err := dispatchKimi(t, p, proxysdk.MethodSessionGet, map[string]any{
		"sessionId": sess.ID,
	}, nil)
	if err != nil {
		t.Fatalf("session.get: %v", err)
	}
	desc := descAny.(proxysdk.SessionResult).Session
	if desc.State != "waiting_interaction" {
		t.Fatalf("R7 P1-3 violation: Describe() state=%q, want waiting_interaction", desc.State)
	}

	// Cleanly resolve the interaction and cancel the waiting prompt.
	if _, err := dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-early-perm",
		"responseId": "resp-early", "interactionId": intID, "actionId": "allow", "values": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("interaction.respond: %v", err)
	}
	select {
	case resp := <-permReplyCh:
		if resp.Outcome["outcome"] != "selected" {
			t.Fatalf("expected selected permission outcome, got %+v", resp.Outcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for permission reply")
	}
	_, _ = dispatchKimi(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-early-perm",
	}, nil)
}

// TestR7_PoisonedForkBoundaryNeverFallsBackToOpener reproduces Round 7 P1-4:
// When a turn had opener turn_number=7 and a steer continuation with invalid/missing
// turn_number (-1, 9007199254740992, or omitted), falling through to history MUST NOT
// treat opener and steer as separate groups and downgrade to opener 7; it MUST reject
// with FORK_BOUNDARY_UNAVAILABLE (0 :fork POSTs) unless history proves the complete turn
// including its steer continuation.
func TestR7_PoisonedForkBoundaryNeverFallsBackToOpener(t *testing.T) {
	badCases := []struct {
		name         string
		liveSteerNum any
		histSteer    map[string]any // nil means steer turn is omitted from history
	}{
		{
			name:         "negative_steer_separate_group_in_history",
			liveSteerNum: float64(-1),
			histSteer: map[string]any{
				"turn_id": "nt-steer", "ordinal": 1, "turn_number": -1, "started_at": "2026-12-13T00:00:01Z",
				"status": "ended", "outcome": "completed",
				"items": []map[string]any{
					{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
				},
			},
		},
		{
			name:         "unsafe_2_pow_53_steer_separate_group_in_history",
			liveSteerNum: float64(9007199254740992),
			histSteer: map[string]any{
				"turn_id": "nt-steer", "ordinal": 1, "turn_number": int64(9007199254740992), "started_at": "2026-12-13T00:00:01Z",
				"status": "ended", "outcome": "completed",
				"items": []map[string]any{
					{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
				},
			},
		},
		{
			name:         "missing_turn_number_steer_separate_group_in_history",
			liveSteerNum: nil,
			histSteer: map[string]any{
				"turn_id": "nt-steer", "ordinal": 1, "started_at": "2026-12-13T00:00:01Z",
				"status": "ended", "outcome": "completed",
				"items": []map[string]any{
					{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
				},
			},
		},
		{
			name:         "missing_steer_omitted_from_history",
			liveSteerNum: nil,
			histSteer:    nil,
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			forkPosts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
					turns := []map[string]any{{
						"turn_id": "nt-open", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
						"status": "ended", "outcome": "completed",
						"items": []map[string]any{
							{"item_id": "u-open", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-open"}},
						},
					}}
					if tc.histSteer != nil {
						turns = append(turns, tc.histSteer)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "message": "",
						"data": map[string]any{"has_more": false, "turns": turns},
					})
					return
				}
				forkPosts++
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad"}})
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
			turn := newStubActiveTurn("t-r7-p14", "p-open")
			turn.boundNativeTurn = "nt-open"
			turn.ownedNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.runningNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.steerTurns = map[string]string{"p-steer": "nt-steer"}
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-open",
				"turn": map[string]any{"turn_id": "nt-open", "turn_number": float64(7), "status": "ended", "outcome": "completed"},
			})
			steerTurnObj := map[string]any{"turn_id": "nt-steer", "status": "ended", "outcome": "completed"}
			if tc.liveSteerNum != nil {
				steerTurnObj["turn_number"] = tc.liveSteerNum
			}
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-steer",
				"turn": steerTurnObj,
			})

			p.mu.Lock()
			last := sess.lastCompleted
			p.mu.Unlock()
			if last == nil || !last.boundaryPoisoned {
				t.Fatalf("R7 P1-4 setup (%s): expected completed turn with boundaryPoisoned=true, got %+v", tc.name, last)
			}

			_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
				"sessionId": "s-fork-r7-p14-" + tc.name,
				"anchor":    map[string]any{"type": "turn", "turnId": "t-r7-p14", "sourceTurnId": "p-open"},
			}, nil)
			if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
				t.Fatalf("R7 P1-4 violation (%s): expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts (never downgrade to 7), got err=%v posts=%d",
					tc.name, err, forkPosts)
			}
		})
	}

	// Positive control: when history proves BOTH opener (7) and steer continuation (8) ended validly,
	// fork succeeds at index 8 (still never downgrading to opener 7).
	t.Run("history_proves_complete_steered_turn_selects_8", func(t *testing.T) {
		var postedIdx float64 = -1
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/agents/main/turns"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "message": "",
					"data": map[string]any{
						"has_more": false,
						"turns": []map[string]any{
							{
								"turn_id": "nt-open", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "u-open", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-open"}},
								},
							},
							{
								"turn_id": "nt-steer", "ordinal": 1, "turn_number": 8, "started_at": "2026-12-13T00:00:01Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
								},
							},
						},
					},
				})
			case strings.HasSuffix(r.URL.Path, ":fork"):
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				postedIdx, _ = body["turn_index"].(float64)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-fork-8", "cwd": "/tmp"}})
			}
		}))
		defer srv.Close()

		p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
		cConn, sConn := net.Pipe()
		t.Cleanup(func() { _ = cConn.Close(); _ = sConn.Close() })
		p.web.mu.Lock()
		p.web.ws = &wsClient{conn: cConn, br: bufio.NewReader(cConn), writeTimeout: 2 * time.Second}
		p.web.mu.Unlock()
		go func() {
			buf := make([]byte, 4096)
			for {
				if _, err := sConn.Read(buf); err != nil {
					return
				}
				p.web.mu.Lock()
				for id, ch := range p.web.subWait {
					delete(p.web.subWait, id)
					ch <- 0
				}
				p.web.mu.Unlock()
			}
		}()

		turn := newStubActiveTurn("t-r7-p14-ok", "p-open")
		turn.boundNativeTurn = "nt-open"
		turn.ownedNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
		turn.runningNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
		turn.steerTurns = map[string]string{"p-steer": "nt-steer"}
		p.mu.Lock()
		sess.activeTurn = turn
		sess.state = "running"
		p.mu.Unlock()

		p.onWebFrame(map[string]any{
			"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-open",
			"turn": map[string]any{"turn_id": "nt-open", "turn_number": float64(7), "status": "ended", "outcome": "completed"},
		})
		p.onWebFrame(map[string]any{
			"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-steer",
			"turn": map[string]any{"turn_id": "nt-steer", "status": "ended", "outcome": "completed"},
		})

		if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
			"sessionId": "s-fork-r7-p14-ok",
			"anchor":    map[string]any{"type": "turn", "turnId": "t-r7-p14-ok", "sourceTurnId": "p-open"},
		}, nil); err != nil {
			t.Fatalf("expected fork to succeed when history proves complete turn: %v", err)
		}
		if postedIdx != 8 {
			t.Fatalf("expected turn_index=8 from proven steer continuation, got %v", postedIdx)
		}
	})
}

// TestR7_VersionProbeSubprocessReapedOnProxyClose reproduces Round 7 P2-1:
// When a slow `kimi --version` probe is in flight during ACP cold start, Proxy.Close()
// MUST cancel, kill, and reap the version-probe subprocess BEFORE returning.
func TestR7_VersionProbeSubprocessReapedOnProxyClose(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)
	pidFile := filepath.Join(t.TempDir(), "slow-version-probe.pid")

	env := append(os.Environ(),
		"HOME="+homeDir,
		"KIMI_CODE_HOME="+kimiHome,
		"FAKE_KIMI_SLOW_VERSION_PID_FILE="+pidFile,
	)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit:       func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	createDone := make(chan error, 1)
	go func() {
		_, cerr := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r7-p21-slow-ver",
			"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
			"config":    map[string]any{},
			"hostServices": []map[string]any{{
				"id": "gian", "protocol": "mcp",
				"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
			}},
		}, nil)
		createDone <- cerr
	}()

	// Wait for the slow `kimi --version` subprocess to record its PID.
	var probePID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if parsed, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && parsed > 0 {
				probePID = parsed
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if probePID <= 0 {
		_ = p.Close()
		t.Fatal("timed out waiting for slow kimi --version probe PID")
	}

	// Confirm the probe process is alive before Close().
	if err := syscall.Kill(probePID, 0); err != nil {
		_ = p.Close()
		t.Fatalf("expected version probe PID %d to be alive before Close(), got: %v", probePID, err)
	}

	closeStart := time.Now()
	if err := p.Close(); err != nil {
		t.Fatalf("Proxy.Close: %v", err)
	}
	closeElapsed := time.Since(closeStart)

	// Immediately after Close() returns, probe PID MUST already be dead and reaped!
	if err := syscall.Kill(probePID, 0); err == nil {
		t.Fatalf("R7 P2-1 violation: version probe PID %d survived Proxy.Close()!", probePID)
	}
	if closeElapsed > 3*time.Second {
		t.Fatalf("R7 P2-1 violation: Proxy.Close() blocked too long (%v) waiting on slow version probe", closeElapsed)
	}
	select {
	case cerr := <-createDone:
		if cerr == nil {
			t.Fatal("expected session.create to fail when cancelled by Proxy.Close()")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cancelled session.create goroutine to return")
	}
}

// TestR8_DeferredPermissionCancelledOrRuntimeDeath reproduces Round 8 R8-P1-1:
//  1. A deferred permission arriving during TurnStarted that is cancelled by turn.interrupt
//     or runtime death BEFORE publication MUST NOT emit stale interaction.requested or
//     session.updated:waiting_interaction.
//  2. Any published interaction still open on interrupt or runtime death MUST emit
//     interaction.resolved strictly ONCE and strictly BEFORE terminal turn.completed/turn.failed.
func TestR8_DeferredPermissionCancelledOrRuntimeDeath(t *testing.T) {
	modes := []string{
		"deferred_cancelled_by_interrupt",
		"deferred_aborted_by_runtime_death",
		"published_cancelled_by_interrupt",
		"published_aborted_by_runtime_death",
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			fakeBin := makeFakeKimiWrapper(t)
			wsDir := t.TempDir()
			homeDir := t.TempDir()
			kimiHome := filepath.Join(homeDir, ".kimi-code")
			_ = os.MkdirAll(kimiHome, 0o700)

			env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome)
			getenv := func(k string) string {
				switch k {
				case "HOME":
					return homeDir
				case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
					return kimiHome
				case "KIMI_CODE_BIN":
					return fakeBin
				default:
					return os.Getenv(k)
				}
			}

			type recEv struct {
				method string
				state  string
				intID  string
			}
			var proxyRef *Proxy
			var mu sync.Mutex
			var events []recEv
			triggered := false
			permDone := make(chan acp.PermissionResponse, 1)
			termDone := make(chan struct{}, 2)

			p, err := NewProxy(ProxyOptions{
				DataDir:    t.TempDir(),
				BinaryPath: fakeBin,
				Env:        env,
				Getenv:     getenv,
				Emit: func(method string, params any) {
					ev := recEv{method: method}
					if method == proxysdk.NotifySessionUpdated {
						if sp, ok := params.(proxysdk.SessionNotificationParams); ok {
							if sd, ok := sp.Data.(proxysdk.SessionUpdatedData); ok {
								ev.state = sd.State
							}
						}
					}
					if method == proxysdk.NotifyInteractionRequested {
						if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
							if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
								ev.intID = id.InteractionID
							}
						}
					}
					if method == proxysdk.NotifyInteractionResolved {
						if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
							if id, ok := tp.Data.(proxysdk.InteractionResolvedData); ok {
								ev.intID = id.InteractionID
							}
						}
					}
					mu.Lock()
					events = append(events, ev)
					doStartHook := method == proxysdk.NotifyTurnStarted && !triggered
					if doStartHook {
						triggered = true
					}
					mu.Unlock()

					if method == proxysdk.NotifyTurnCompleted || method == proxysdk.NotifyTurnFailed {
						select {
						case termDone <- struct{}{}:
						default:
						}
					}

					if doStartHook && (mode == "deferred_cancelled_by_interrupt" || mode == "deferred_aborted_by_runtime_death") {
						proxyRef.acp.mu.Lock()
						owner := proxyRef.acp.client
						s := proxyRef.acp.sessions["acp-r8-p11"]
						nativeID := ""
						streamID := ""
						if s != nil {
							nativeID = s.nativeSessionID
							streamID = s.streamID
						}
						proxyRef.acp.mu.Unlock()
						go func() {
							permDone <- proxyRef.acp.onPermissionRequest(owner, acp.PermissionRequest{
								SessionID: nativeID,
								ToolCall:  map[string]any{"toolCallId": "tc-def", "title": "Run shell"},
								Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
							})
						}()
						deadline := time.Now().Add(2 * time.Second)
						for time.Now().Before(deadline) {
							proxyRef.acp.mu.Lock()
							ready := s != nil && s.turn != nil && len(s.turn.deferredPerms) == 1
							proxyRef.acp.mu.Unlock()
							if ready {
								break
							}
							time.Sleep(2 * time.Millisecond)
						}
						if mode == "deferred_cancelled_by_interrupt" {
							_, _ = dispatchKimi(t, proxyRef, proxysdk.MethodTurnInterrupt, map[string]any{
								"sessionId": "acp-r8-p11", "streamId": streamID, "turnId": "t-r8-p11",
							}, nil)
						} else {
							proxyRef.acp.onRuntimeStopped(owner, fmt.Errorf("simulated runtime death"), "")
							_ = owner.Stop()
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			proxyRef = p
			defer func() { _ = p.Close() }()

			if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
				"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
				"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
			}, nil); err != nil {
				t.Fatalf("initialize: %v", err)
			}

			sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "acp-r8-p11",
				"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
				"config":    map[string]any{},
				"hostServices": []map[string]any{{
					"id": "gian", "protocol": "mcp",
					"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
				}},
			}, nil)
			if err != nil {
				t.Fatalf("session.create: %v", err)
			}
			sess := sessAny.(proxysdk.SessionResult).Session

			if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
				"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r8-p11",
				"input":  []map[string]any{{"type": "text", "text": "wait-cancel"}},
				"config": map[string]any{},
			}, nil); err != nil {
				t.Fatalf("turn.start: %v", err)
			}

			if mode == "published_cancelled_by_interrupt" || mode == "published_aborted_by_runtime_death" {
				p.acp.mu.Lock()
				owner := p.acp.client
				s := p.acp.sessions[sess.ID]
				nativeID := s.nativeSessionID
				p.acp.mu.Unlock()
				go func() {
					permDone <- p.acp.onPermissionRequest(owner, acp.PermissionRequest{
						SessionID: nativeID,
						ToolCall:  map[string]any{"toolCallId": "tc-pub", "title": "Run shell"},
						Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
					})
				}()
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					mu.Lock()
					seenReq := false
					for _, ev := range events {
						if ev.method == proxysdk.NotifyInteractionRequested {
							seenReq = true
						}
					}
					mu.Unlock()
					if seenReq {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				if mode == "published_cancelled_by_interrupt" {
					if _, err := dispatchKimi(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
						"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r8-p11",
					}, nil); err != nil {
						t.Fatalf("turn.interrupt: %v", err)
					}
				} else {
					p.acp.onRuntimeStopped(owner, fmt.Errorf("simulated runtime death"), "")
					_ = owner.Stop()
				}
			}

			select {
			case <-termDone:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for terminal turn notification (%s)", mode)
			}
			select {
			case resp := <-permDone:
				if resp.Outcome["outcome"] != "cancelled" {
					t.Fatalf("expected cancelled permission outcome (%s), got %+v", mode, resp.Outcome)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for permission callback to unblock (%s)", mode)
			}

			mu.Lock()
			got := append([]recEv(nil), events...)
			mu.Unlock()

			// Verify protocol invariants:
			//  - Deferred-before-publish modes emit ZERO interaction.requested & ZERO waiting_interaction.
			//  - Every interaction.requested is paired with EXACTLY ONE interaction.resolved strictly BEFORE terminal turn event.
			openInts := map[string]int{}
			reqCount, resCount, termIdx := 0, 0, -1
			for i, ev := range got {
				switch ev.method {
				case proxysdk.NotifyInteractionRequested:
					reqCount++
					openInts[ev.intID]++
					if mode == "deferred_cancelled_by_interrupt" || mode == "deferred_aborted_by_runtime_death" {
						t.Fatalf("R8-P1-1 violation (%s): cancelled/dead deferred perm emitted interaction.requested: %+v", mode, got)
					}
				case proxysdk.NotifyInteractionResolved:
					resCount++
					if openInts[ev.intID] != 1 {
						t.Fatalf("R8-P1-1 violation (%s): interaction.resolved without open request or duplicated: %+v", mode, got)
					}
					openInts[ev.intID] = 0
					if termIdx >= 0 {
						t.Fatalf("R8-P1-1 violation (%s): interaction.resolved arrived AFTER terminal turn event: %+v", mode, got)
					}
				case proxysdk.NotifySessionUpdated:
					if ev.state == "waiting_interaction" && (mode == "deferred_cancelled_by_interrupt" || mode == "deferred_aborted_by_runtime_death") {
						t.Fatalf("R8-P1-1 violation (%s): cancelled/dead deferred perm emitted waiting_interaction: %+v", mode, got)
					}
				case proxysdk.NotifyTurnCompleted, proxysdk.NotifyTurnFailed:
					if termIdx < 0 {
						termIdx = i
					}
					for id, open := range openInts {
						if open > 0 {
							t.Fatalf("R8-P1-1 violation (%s): turn terminated with open interaction %s: %+v", mode, id, got)
						}
					}
				}
			}
			if (mode == "published_cancelled_by_interrupt" || mode == "published_aborted_by_runtime_death") && (reqCount != 1 || resCount != 1) {
				t.Fatalf("R8-P1-1 violation (%s): expected 1 request + 1 resolve before termination, got req=%d res=%d events=%+v", mode, reqCount, resCount, got)
			}
		})
	}
}

// TestR8_MultipleEarlyPermissionsStayWaitingUntilAllResolved reproduces Round 8 R8-P1-2:
// With two simultaneous early permissions, answering the first MUST keep the session in
// waiting_interaction (no premature session.updated:running); answering the second MUST emit
// interaction.resolved + session.updated:running strictly BEFORE releasing the native callback.
func TestR8_MultipleEarlyPermissionsStayWaitingUntilAllResolved(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	var proxyRef *Proxy
	var mu sync.Mutex
	var timeline []string
	var reqIDs []string
	triggered := false
	perm1Ch := make(chan acp.PermissionResponse, 1)
	perm2Ch := make(chan acp.PermissionResponse, 1)

	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			label := method
			if method == proxysdk.NotifySessionUpdated {
				if sp, ok := params.(proxysdk.SessionNotificationParams); ok {
					if sd, ok := sp.Data.(proxysdk.SessionUpdatedData); ok {
						label = method + ":" + sd.State
					}
				}
			}
			if method == proxysdk.NotifyInteractionRequested {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
						label = method + ":" + id.InteractionID
						mu.Lock()
						reqIDs = append(reqIDs, id.InteractionID)
						mu.Unlock()
					}
				}
			}
			if method == proxysdk.NotifyInteractionResolved {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if id, ok := tp.Data.(proxysdk.InteractionResolvedData); ok {
						label = method + ":" + id.InteractionID
					}
				}
			}
			mu.Lock()
			timeline = append(timeline, label)
			doInject := method == proxysdk.NotifyTurnStarted && !triggered
			if doInject {
				triggered = true
			}
			mu.Unlock()
			if doInject {
				proxyRef.acp.mu.Lock()
				owner := proxyRef.acp.client
				s := proxyRef.acp.sessions["acp-r8-p12"]
				nativeID := s.nativeSessionID
				proxyRef.acp.mu.Unlock()
				for i, ch := range []chan acp.PermissionResponse{perm1Ch, perm2Ch} {
					idx := i + 1
					outCh := ch
					go func() {
						resp := proxyRef.acp.onPermissionRequest(owner, acp.PermissionRequest{
							SessionID: nativeID,
							ToolCall:  map[string]any{"toolCallId": fmt.Sprintf("tc-%d", idx), "title": fmt.Sprintf("Tool %d", idx)},
							Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
						})
						mu.Lock()
						timeline = append(timeline, fmt.Sprintf("native_released:%d", idx))
						mu.Unlock()
						outCh <- resp
					}()
				}
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					proxyRef.acp.mu.Lock()
					ready := s.turn != nil && len(s.turn.deferredPerms) == 2
					proxyRef.acp.mu.Unlock()
					if ready {
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	proxyRef = p
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "acp-r8-p12",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	sess := sessAny.(proxysdk.SessionResult).Session

	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r8-p12",
		"input":  []map[string]any{{"type": "text", "text": "wait-cancel"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	mu.Lock()
	ids := append([]string(nil), reqIDs...)
	mu.Unlock()
	if len(ids) != 2 {
		t.Fatalf("R8-P1-2 setup: expected 2 interaction.requested events, got %v", ids)
	}

	// Answer FIRST permission: session MUST remain waiting_interaction and MUST NOT emit running!
	if _, err := dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r8-p12",
		"responseId": "resp-1", "interactionId": ids[0], "actionId": "allow", "values": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("respond first perm: %v", err)
	}

	desc1Any, err := dispatchKimi(t, p, proxysdk.MethodSessionGet, map[string]any{"sessionId": sess.ID}, nil)
	if err != nil {
		t.Fatalf("session.get after first perm: %v", err)
	}
	if gotState := desc1Any.(proxysdk.SessionResult).Session.State; gotState != "waiting_interaction" {
		t.Fatalf("R8-P1-2 violation: state after answering 1 of 2 perms = %q, want waiting_interaction", gotState)
	}
	mu.Lock()
	for _, ev := range timeline {
		if ev == proxysdk.NotifySessionUpdated+":running" {
			t.Fatalf("R8-P1-2 violation: premature session.updated:running emitted while second perm still pending: %v", timeline)
		}
	}
	mu.Unlock()

	// Answer SECOND permission: MUST emit interaction.resolved + session.updated:running BEFORE releasing native callback!
	if _, err := dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r8-p12",
		"responseId": "resp-2", "interactionId": ids[1], "actionId": "allow", "values": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("respond second perm: %v", err)
	}

	<-perm1Ch
	<-perm2Ch

	mu.Lock()
	gotTimeline := append([]string(nil), timeline...)
	mu.Unlock()

	res2Idx := slices.Index(gotTimeline, proxysdk.NotifyInteractionResolved+":"+ids[1])
	runIdx := slices.Index(gotTimeline, proxysdk.NotifySessionUpdated+":running")
	if res2Idx < 0 || runIdx < 0 || !(res2Idx < runIdx) {
		t.Fatalf("R8-P1-2 violation: expected interaction.resolved(%s) before session.updated:running, got: %v", ids[1], gotTimeline)
	}
	// Verify native release of the second permission did not precede session.updated:running.
	rel2Idx := -1
	for i := runIdx + 1; i < len(gotTimeline); i++ {
		if strings.HasPrefix(gotTimeline[i], "native_released:") {
			rel2Idx = i
			break
		}
	}
	if rel2Idx < 0 {
		t.Fatalf("R8-P1-2 violation: native callback released BEFORE session.updated:running: %v", gotTimeline)
	}

	_, _ = dispatchKimi(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r8-p12",
	}, nil)
}

// TestR8_AmbiguousContinuationHistoryRejectsDuplicateAndRegressingIndices reproduces Round 8 R8-P1-3:
// When reconstructing a poisoned continuation boundary after opener 7, duplicate index 7 or
// regressing index 6 MUST be rejected with FORK_BOUNDARY_UNAVAILABLE (0 :fork POSTs), while a
// strictly increasing continuation index 9 succeeds with turn_index: 9.
func TestR8_AmbiguousContinuationHistoryRejectsDuplicateAndRegressingIndices(t *testing.T) {
	badCases := []struct {
		name     string
		steerIdx int
		reverse  bool
	}{
		{name: "duplicate_index_7_after_opener_7", steerIdx: 7},
		{name: "regressing_index_6_after_opener_7", steerIdx: 6},
		{name: "out_of_order_history_position", steerIdx: 9, reverse: true},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			forkPosts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
					tOpen := map[string]any{
						"turn_id": "nt-open", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
						"status": "ended", "outcome": "completed",
						"items": []map[string]any{
							{"item_id": "u-open", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-open"}},
						},
					}
					tSteer := map[string]any{
						"turn_id": "nt-steer", "ordinal": 1, "turn_number": tc.steerIdx, "started_at": "2026-12-13T00:00:01Z",
						"status": "ended", "outcome": "completed",
						"items": []map[string]any{
							{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
						},
					}
					turns := []map[string]any{tOpen, tSteer}
					if tc.reverse {
						tSteer["ordinal"] = 0
						tOpen["ordinal"] = 1
						turns = []map[string]any{tSteer, tOpen}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "message": "",
						"data": map[string]any{"has_more": false, "turns": turns},
					})
					return
				}
				forkPosts++
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-bad"}})
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
			turn := newStubActiveTurn("t-r8-p13", "p-open")
			turn.boundNativeTurn = "nt-open"
			turn.ownedNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.ownedTurnOrder = []string{"nt-open", "nt-steer"}
			turn.runningNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.steerTurns = map[string]string{"p-steer": "nt-steer"}
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-open",
				"turn": map[string]any{"turn_id": "nt-open", "turn_number": float64(7), "status": "ended", "outcome": "completed"},
			})
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-steer",
				"turn": map[string]any{"turn_id": "nt-steer", "turn_number": float64(-1), "status": "ended", "outcome": "completed"},
			})

			_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
				"sessionId": "s-fork-r8-p13-" + tc.name,
				"anchor":    map[string]any{"type": "turn", "turnId": "t-r8-p13", "sourceTurnId": "p-open"},
			}, nil)
			if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
				t.Fatalf("R8-P1-3 violation (%s): expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts, got err=%v posts=%d",
					tc.name, err, forkPosts)
			}
		})
	}

	t.Run("strictly_increasing_index_9_succeeds", func(t *testing.T) {
		var postedIdx float64 = -1
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/agents/main/turns"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "message": "",
					"data": map[string]any{
						"has_more": false,
						"turns": []map[string]any{
							{
								"turn_id": "nt-open", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "u-open", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-open"}},
								},
							},
							{
								"turn_id": "nt-steer", "ordinal": 1, "turn_number": 9, "started_at": "2026-12-13T00:00:01Z",
								"status": "ended", "outcome": "completed",
								"items": []map[string]any{
									{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
								},
							},
						},
					},
				})
			case strings.HasSuffix(r.URL.Path, ":fork"):
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				postedIdx, _ = body["turn_index"].(float64)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-fork-9", "cwd": "/tmp"}})
			}
		}))
		defer srv.Close()

		p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
		cConn, sConn := net.Pipe()
		t.Cleanup(func() { _ = cConn.Close(); _ = sConn.Close() })
		p.web.mu.Lock()
		p.web.ws = &wsClient{conn: cConn, br: bufio.NewReader(cConn), writeTimeout: 2 * time.Second}
		p.web.mu.Unlock()
		go func() {
			buf := make([]byte, 4096)
			for {
				if _, err := sConn.Read(buf); err != nil {
					return
				}
				p.web.mu.Lock()
				for id, ch := range p.web.subWait {
					delete(p.web.subWait, id)
					ch <- 0
				}
				p.web.mu.Unlock()
			}
		}()

		turn := newStubActiveTurn("t-r8-p13-ok", "p-open")
		turn.boundNativeTurn = "nt-open"
		turn.ownedNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
		turn.ownedTurnOrder = []string{"nt-open", "nt-steer"}
		turn.runningNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
		turn.steerTurns = map[string]string{"p-steer": "nt-steer"}
		p.mu.Lock()
		sess.activeTurn = turn
		sess.state = "running"
		p.mu.Unlock()

		p.onWebFrame(map[string]any{
			"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-open",
			"turn": map[string]any{"turn_id": "nt-open", "turn_number": float64(7), "status": "ended", "outcome": "completed"},
		})
		p.onWebFrame(map[string]any{
			"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-steer",
			"turn": map[string]any{"turn_id": "nt-steer", "turn_number": float64(-1), "status": "ended", "outcome": "completed"},
		})

		if _, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
			"sessionId": "s-fork-r8-p13-ok",
			"anchor":    map[string]any{"type": "turn", "turnId": "t-r8-p13-ok", "sourceTurnId": "p-open"},
		}, nil); err != nil {
			t.Fatalf("expected strictly increasing continuation index 9 to succeed: %v", err)
		}
		if postedIdx != 9 {
			t.Fatalf("expected turn_index=9, got %v", postedIdx)
		}
	})
}

// TestR8_CatalogAndTurnHostProtocolConformance reproduces Round 8 R8-P1-4:
// Negotiated gian.proxy/2.3 catalog.list and catalog.resolve MUST omit the legacy `role`
// field from every configOption while preserving specialCatalogs pointing to valid options.
func TestR8_CatalogAndTurnHostProtocolConformance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "message": "",
				"data": map[string]any{
					"items": []map[string]any{
						{
							"model":           "kimi-k2-thinking",
							"display_name":    "Kimi K2 Thinking",
							"capabilities":    []string{"thinking"},
							"support_efforts": []string{"low", "medium", "high"},
							"default_effort":  "medium",
						},
					},
				},
			})
		case "/api/v1/config":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "message": "",
				"data": map[string]any{"default_model": "kimi-k2-thinking"},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	p, _ := setupKimiStubProxy(t, srv, func(string, any) {})
	catAny, err := dispatchKimi(t, p, proxysdk.MethodCatalogList, map[string]any{}, nil)
	if err != nil {
		t.Fatalf("catalog.list: %v", err)
	}
	cat := catAny.(proxysdk.CatalogResult)
	if cat.SpecialCatalogs == nil || cat.SpecialCatalogs.Model != "model" || cat.SpecialCatalogs.Thinking != "thinking" || cat.SpecialCatalogs.ApprovalMode != "approval_mode" {
		t.Fatalf("R8-P1-4 violation: invalid specialCatalogs: %+v", cat.SpecialCatalogs)
	}
	raw, _ := json.Marshal(cat)
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal catalog JSON: %v", err)
	}
	opts, _ := decoded["configOptions"].([]any)
	if len(opts) < 3 {
		t.Fatalf("expected >=3 configOptions, got %d", len(opts))
	}
	byID := map[string]map[string]any{}
	for _, ro := range opts {
		om := ro.(map[string]any)
		if _, hasRole := om["role"]; hasRole {
			t.Fatalf("R8-P1-4 violation: Kimi configOption %q emitted forbidden legacy role field: %v", om["id"], om)
		}
		byID[om["id"].(string)] = om
	}
	for slot, optID := range map[string]string{
		"model":        cat.SpecialCatalogs.Model,
		"thinking":     cat.SpecialCatalogs.Thinking,
		"approvalMode": cat.SpecialCatalogs.ApprovalMode,
	} {
		om, ok := byID[optID]
		if !ok || om["control"] != "select" {
			t.Fatalf("R8-P1-4 violation: specialCatalogs.%s=%q does not reference a select option", slot, optID)
		}
	}
}

// TestR9_SimultaneousPermissionsStrictlyMonotonicWireSequence reproduces Round 9 R9-P1-1:
// Repeated simultaneous two-permission runs MUST emit strictly monotonic raw NDJSON wire
// sequence numbers (1, 2, 3, ..., N) with zero inversions or gaps across all iterations.
func TestR9_SimultaneousPermissionsStrictlyMonotonicWireSequence(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	type wireLine struct {
		method   string
		streamID string
		seq      int
		intID    string
	}
	var mu sync.Mutex
	linesByStream := map[string][]wireLine{}
	reqCh := make(chan string, 64)
	termCh := make(chan struct{}, 32)

	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			var envl struct {
				Method string `json:"method"`
				Params struct {
					StreamID string `json:"streamId"`
					Sequence int    `json:"sequence"`
					Data     struct {
						InteractionID string `json:"interactionId"`
					} `json:"data"`
				} `json:"params"`
			}
			_ = json.Unmarshal(raw, &envl)
			if envl.Params.StreamID != "" {
				mu.Lock()
				linesByStream[envl.Params.StreamID] = append(linesByStream[envl.Params.StreamID], wireLine{
					method:   envl.Method,
					streamID: envl.Params.StreamID,
					seq:      envl.Params.Sequence,
					intID:    envl.Params.Data.InteractionID,
				})
				mu.Unlock()
			}
			if method == proxysdk.NotifyInteractionRequested && envl.Params.Data.InteractionID != "" {
				reqCh <- envl.Params.Data.InteractionID
			}
			if method == proxysdk.NotifyTurnCompleted || method == proxysdk.NotifyTurnFailed {
				termCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "acp-r9-p11",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	sess := sessAny.(proxysdk.SessionResult).Session

	p.acp.mu.Lock()
	owner := p.acp.client
	nativeID := p.acp.sessions[sess.ID].nativeSessionID
	p.acp.mu.Unlock()

	const iterations = 12
	for iter := 0; iter < iterations; iter++ {
		turnID := fmt.Sprintf("t-r9-seq-%d", iter)
		if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": turnID,
			"input":  []map[string]any{{"type": "text", "text": "wait-cancel"}},
			"config": map[string]any{},
		}, nil); err != nil {
			t.Fatalf("iter %d turn.start: %v", iter, err)
		}

		// Fire two simultaneous permission callbacks concurrently after StartTurn returns.
		startGate := make(chan struct{})
		var permWG sync.WaitGroup
		for j := 0; j < 2; j++ {
			idx := j
			permWG.Add(1)
			go func() {
				defer permWG.Done()
				<-startGate
				_ = p.acp.onPermissionRequest(owner, acp.PermissionRequest{
					SessionID: nativeID,
					ToolCall:  map[string]any{"toolCallId": fmt.Sprintf("tc-%d-%d", iter, idx), "title": fmt.Sprintf("Tool %d", idx)},
					Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
				})
			}()
		}
		close(startGate)

		var gotIDs []string
		for len(gotIDs) < 2 {
			select {
			case id := <-reqCh:
				gotIDs = append(gotIDs, id)
			case <-time.After(3 * time.Second):
				t.Fatalf("iter %d timed out waiting for 2 permission requests, got %v", iter, gotIDs)
			}
		}

		// Answer both concurrently, then interrupt cleanly.
		var respWG sync.WaitGroup
		for j, id := range gotIDs {
			respWG.Add(1)
			go func(idx int, intID string) {
				defer respWG.Done()
				_, _ = dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": turnID,
					"responseId": fmt.Sprintf("resp-%d-%d", iter, idx), "interactionId": intID,
					"actionId": "allow", "values": map[string]any{},
				}, nil)
			}(j, id)
		}
		respWG.Wait()
		permWG.Wait()

		if _, err := dispatchKimi(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": turnID,
		}, nil); err != nil {
			t.Fatalf("iter %d turn.interrupt: %v", iter, err)
		}
		select {
		case <-termCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d timed out waiting for terminal event", iter)
		}
	}

	mu.Lock()
	gotLines := append([]wireLine(nil), linesByStream[sess.StreamID]...)
	mu.Unlock()
	if len(gotLines) < iterations*4 {
		t.Fatalf("expected many notifications across %d iterations, got %d", iterations, len(gotLines))
	}
	for i, wl := range gotLines {
		wantSeq := i + 1
		if wl.seq != wantSeq {
			t.Fatalf("R9-P1-1 violation: raw NDJSON wire sequence out of order at index %d: got seq=%d (%s), want seq=%d; full=%+v",
				i, wl.seq, wl.method, wantSeq, gotLines)
		}
	}
}

// TestR9_LiveForkFastPathRejectsDuplicateAndRegressingContinuations reproduces Round 9 R9-P1-2:
// Direct live snapshots containing individually valid but non-increasing turn numbers:
//   - Opener 7, steer 7 -> FORK_BOUNDARY_UNAVAILABLE (0 fork POSTs)
//   - Opener 7, steer 6 -> FORK_BOUNDARY_UNAVAILABLE (0 fork POSTs)
//   - Opener 7, steer 9 -> valid turn_index: 9
func TestR9_LiveForkFastPathRejectsDuplicateAndRegressingContinuations(t *testing.T) {
	cases := []struct {
		name     string
		steerIdx int
		wantOK   bool
		wantIdx  float64
	}{
		{name: "opener_7_steer_7_rejected", steerIdx: 7, wantOK: false},
		{name: "opener_7_steer_6_rejected", steerIdx: 6, wantOK: false},
		{name: "opener_7_steer_9_succeeds", steerIdx: 9, wantOK: true, wantIdx: 9},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forkPosts := 0
			var postedIdx float64 = -1
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/agents/main/turns"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "message": "",
						"data": map[string]any{
							"has_more": false,
							"turns": []map[string]any{
								{
									"turn_id": "nt-open", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "u-open", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-open"}},
									},
								},
								{
									"turn_id": "nt-steer", "ordinal": 1, "turn_number": tc.steerIdx, "started_at": "2026-12-13T00:00:01Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
									},
								},
							},
						},
					})
				case strings.HasSuffix(r.URL.Path, ":fork"):
					forkPosts++
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					postedIdx, _ = body["turn_index"].(float64)
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-fork-r9", "cwd": "/tmp"}})
				}
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
			if tc.wantOK {
				cConn, sConn := net.Pipe()
				t.Cleanup(func() { _ = cConn.Close(); _ = sConn.Close() })
				p.web.mu.Lock()
				p.web.ws = &wsClient{conn: cConn, br: bufio.NewReader(cConn), writeTimeout: 2 * time.Second}
				p.web.mu.Unlock()
				go func() {
					buf := make([]byte, 4096)
					for {
						if _, err := sConn.Read(buf); err != nil {
							return
						}
						p.web.mu.Lock()
						for id, ch := range p.web.subWait {
							delete(p.web.subWait, id)
							ch <- 0
						}
						p.web.mu.Unlock()
					}
				}()
			}

			turn := newStubActiveTurn("t-r9-p12", "p-open")
			turn.boundNativeTurn = ""
			turn.ownedNativeTurns = make(map[string]bool)
			turn.runningNativeTurns = make(map[string]bool)
			turn.steerTurns["p-steer"] = ""
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			// Deliver direct live snapshot with opener 7 + steer (7, 6, or 9).
			p.onWebFrame(map[string]any{
				"type": "turns", "session_id": sess.nativeSessionID, "agent_id": "main",
				"turns": []any{
					map[string]any{
						"turn_id": "nt-open", "turn_number": float64(7), "status": "ended", "outcome": "completed",
						"items": []any{
							map[string]any{"item_id": "u-open", "type": "user_message", "placement": "opener", "prompt_ids": []any{"p-open"}},
						},
					},
					map[string]any{
						"turn_id": "nt-steer", "turn_number": float64(tc.steerIdx), "status": "ended", "outcome": "completed",
						"items": []any{
							map[string]any{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []any{"p-steer"}},
						},
					},
				},
			})

			p.mu.Lock()
			last := sess.lastCompleted
			p.mu.Unlock()
			if last == nil {
				t.Fatalf("expected turn to complete (%s)", tc.name)
			}
			if !tc.wantOK && !last.boundaryPoisoned {
				t.Fatalf("R9-P1-2 violation (%s): live non-increasing continuation MUST poison cache, got %+v", tc.name, last)
			}

			_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
				"sessionId": "s-fork-r9-p12-" + tc.name,
				"anchor":    map[string]any{"type": "turn", "turnId": "t-r9-p12", "sourceTurnId": "p-open"},
			}, nil)
			if tc.wantOK {
				if err != nil || forkPosts != 1 || postedIdx != tc.wantIdx {
					t.Fatalf("R9-P1-2 violation (%s): expected valid fork turn_index=%v, got err=%v posts=%d idx=%v",
						tc.name, tc.wantIdx, err, forkPosts, postedIdx)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
					t.Fatalf("R9-P1-2 violation (%s): expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts, got err=%v posts=%d",
						tc.name, err, forkPosts)
				}
			}
		})
	}
}

// TestR9_MixedBackgroundAndSteerContinuationsValidatedTogether reproduces Round 9 R9-P1-3:
// Merged history validation across opener + owned background continuation + steer continuation:
//   - Opener 7, owned background 9, steer 9  -> FORK_BOUNDARY_UNAVAILABLE (0 fork POSTs)
//   - Opener 7, owned background 9, steer 8  -> FORK_BOUNDARY_UNAVAILABLE (0 fork POSTs)
//   - Opener 7, owned background 9, steer 11 -> valid POST turn_index: 11
func TestR9_MixedBackgroundAndSteerContinuationsValidatedTogether(t *testing.T) {
	cases := []struct {
		name     string
		steerIdx int
		wantOK   bool
		wantIdx  float64
	}{
		{name: "opener_7_bg_9_steer_9_rejected", steerIdx: 9, wantOK: false},
		{name: "opener_7_bg_9_steer_8_rejected", steerIdx: 8, wantOK: false},
		{name: "opener_7_bg_9_steer_11_succeeds", steerIdx: 11, wantOK: true, wantIdx: 11},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forkPosts := 0
			var postedIdx float64 = -1
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/agents/main/turns"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "message": "",
						"data": map[string]any{
							"has_more": false,
							"turns": []map[string]any{
								{
									"turn_id": "nt-open", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "u-open", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-open"}},
										{"item_id": "tc-1", "type": "tool_call", "name": "Task", "task_id": "bg-1", "status": "ended"},
									},
								},
								{
									"turn_id": "nt-bg", "ordinal": 1, "turn_number": 9, "started_at": "2026-12-13T00:00:01Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "n-1", "type": "notification", "task_id": "bg-1", "source": map[string]any{"kind": "background_task", "id": "bg-1"}},
									},
								},
								{
									"turn_id": "nt-steer", "ordinal": 2, "turn_number": tc.steerIdx, "started_at": "2026-12-13T00:00:02Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
									},
								},
							},
						},
					})
				case strings.HasSuffix(r.URL.Path, ":fork"):
					forkPosts++
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					postedIdx, _ = body["turn_index"].(float64)
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-fork-r9-mix", "cwd": "/tmp"}})
				}
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
			if tc.wantOK {
				cConn, sConn := net.Pipe()
				t.Cleanup(func() { _ = cConn.Close(); _ = sConn.Close() })
				p.web.mu.Lock()
				p.web.ws = &wsClient{conn: cConn, br: bufio.NewReader(cConn), writeTimeout: 2 * time.Second}
				p.web.mu.Unlock()
				go func() {
					buf := make([]byte, 4096)
					for {
						if _, err := sConn.Read(buf); err != nil {
							return
						}
						p.web.mu.Lock()
						for id, ch := range p.web.subWait {
							delete(p.web.subWait, id)
							ch <- 0
						}
						p.web.mu.Unlock()
					}
				}()
			}

			// Simulate live turn that observed opener 7 + steer (9, 8, or 11), while full
			// history ALSO includes owned background continuation 9 between opener and steer.
			turn := newStubActiveTurn("t-r9-p13", "p-open")
			turn.boundNativeTurn = "nt-open"
			turn.ownedNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.ownedTurnOrder = []string{"nt-open", "nt-steer"}
			turn.runningNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.steerTurns = map[string]string{"p-steer": "nt-steer"}
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-open",
				"turn": map[string]any{"turn_id": "nt-open", "turn_number": float64(7), "status": "ended", "outcome": "completed"},
			})
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-steer",
				"turn": map[string]any{"turn_id": "nt-steer", "turn_number": float64(tc.steerIdx), "status": "ended", "outcome": "completed"},
			})

			_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
				"sessionId": "s-fork-r9-p13-" + tc.name,
				"anchor":    map[string]any{"type": "turn", "turnId": "t-r9-p13", "sourceTurnId": "p-open"},
			}, nil)
			if tc.wantOK {
				if err != nil || forkPosts != 1 || postedIdx != tc.wantIdx {
					t.Fatalf("R9-P1-3 violation (%s): expected valid fork turn_index=%v, got err=%v posts=%d idx=%v",
						tc.name, tc.wantIdx, err, forkPosts, postedIdx)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
					t.Fatalf("R9-P1-3 violation (%s): expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts, got err=%v posts=%d",
						tc.name, err, forkPosts)
				}
			}
		})
	}
}

// TestR10_InterruptDuringACPRequestPublishNeverPrecedesRequest reproduces Round 10 P1-1 on Kimi ACP:
// A concurrent turn.interrupt while InteractionRequested is in flight MUST NEVER emit
// interaction.resolved before interaction.requested.
func TestR10_InterruptDuringACPRequestPublishNeverPrecedesRequest(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	reqEntered := make(chan struct{})
	releaseReq := make(chan struct{})
	termCh := make(chan struct{}, 2)
	type evRec struct {
		method string
		seq    int
	}
	var mu sync.Mutex
	var events []evRec
	pausedOnce := false

	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			var envl struct {
				Params struct {
					Sequence int `json:"sequence"`
				} `json:"params"`
			}
			_ = json.Unmarshal(raw, &envl)
			shouldPause := false
			if method == proxysdk.NotifyInteractionRequested {
				mu.Lock()
				if !pausedOnce {
					pausedOnce = true
					shouldPause = true
				}
				mu.Unlock()
			}
			if shouldPause {
				close(reqEntered)
				<-releaseReq
			}
			mu.Lock()
			events = append(events, evRec{method: method, seq: envl.Params.Sequence})
			mu.Unlock()
			if method == proxysdk.NotifyTurnCompleted || method == proxysdk.NotifyTurnFailed {
				select {
				case termCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "acp-r10-p11",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	sess := sessAny.(proxysdk.SessionResult).Session

	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r10-p11",
		"input":  []map[string]any{{"type": "text", "text": "wait-cancel"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	p.acp.mu.Lock()
	owner := p.acp.client
	sObj := p.acp.sessions[sess.ID]
	nativeID := sObj.nativeSessionID
	p.acp.mu.Unlock()

	permDone := make(chan struct{})
	go func() {
		defer close(permDone)
		_ = p.acp.onPermissionRequest(owner, acp.PermissionRequest{
			SessionID: nativeID,
			ToolCall:  map[string]any{"toolCallId": "tc-1", "title": "Run shell"},
			Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
		})
	}()
	<-reqEntered

	intDone := make(chan struct{})
	go func() {
		defer close(intDone)
		_, _ = dispatchKimi(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r10-p11",
		}, nil)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.acp.mu.Lock()
		cancelled := sObj.turn != nil && sObj.turn.cancelled
		p.acp.mu.Unlock()
		if cancelled {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(releaseReq)
	<-permDone
	<-intDone
	select {
	case <-termCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for terminal event")
	}

	mu.Lock()
	got := append([]evRec(nil), events...)
	mu.Unlock()
	reqIdx, resIdx, compIdx := -1, -1, -1
	for i, ev := range got {
		if ev.seq != i+1 {
			t.Fatalf("P1-1 violation: non-monotonic seq at %d: got %d want %d; events=%+v", i, ev.seq, i+1, got)
		}
		if ev.method == proxysdk.NotifyInteractionRequested {
			reqIdx = i
		}
		if ev.method == proxysdk.NotifyInteractionResolved {
			resIdx = i
		}
		if ev.method == proxysdk.NotifyTurnCompleted {
			compIdx = i
		}
	}
	if reqIdx < 0 || resIdx < 0 || compIdx < 0 || !(reqIdx < resIdx && resIdx < compIdx) {
		t.Fatalf("P1-1 violation: expected requested < resolved < completed, got req=%d res=%d comp=%d events=%+v",
			reqIdx, resIdx, compIdx, got)
	}
}

// TestR10_ForkExpandsSteerOwnedBackgroundContinuations reproduces Round 10 P1-3:
//   - Opener 7 -> steer 9 -> owned background 11 ended   -> POST turn_index: 11
//   - Opener 7 -> steer 9 -> owned background 11 running -> FORK_BOUNDARY_UNAVAILABLE (0 POSTs)
//   - Opener 7 -> steer 9 -> owned background 9 ended    -> FORK_BOUNDARY_UNAVAILABLE (0 POSTs)
func TestR10_ForkExpandsSteerOwnedBackgroundContinuations(t *testing.T) {
	cases := []struct {
		name     string
		bgStatus string
		bgIdx    int
		wantOK   bool
		wantIdx  float64
	}{
		{name: "opener_7_steer_9_bg_11_ended_posts_11", bgStatus: "ended", bgIdx: 11, wantOK: true, wantIdx: 11},
		{name: "opener_7_steer_9_bg_11_running_rejected", bgStatus: "running", bgIdx: 11, wantOK: false},
		{name: "opener_7_steer_9_bg_9_duplicate_rejected", bgStatus: "ended", bgIdx: 9, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forkPosts := 0
			var postedIdx float64 = -1
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/agents/main/turns"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0, "message": "",
						"data": map[string]any{
							"has_more": false,
							"turns": []map[string]any{
								{
									"turn_id": "nt-open", "ordinal": 0, "turn_number": 7, "started_at": "2026-12-13T00:00:00Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "u-open", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-open"}},
									},
								},
								{
									"turn_id": "nt-steer", "ordinal": 1, "turn_number": 9, "started_at": "2026-12-13T00:00:01Z",
									"status": "ended", "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "u-s", "type": "user_message", "placement": "opener", "prompt_ids": []string{"p-steer"}},
										{"item_id": "tc-s", "type": "tool_call", "name": "Task", "task_id": "bg-from-steer", "status": "ended"},
									},
								},
								{
									"turn_id": "nt-bg-11", "ordinal": 2, "turn_number": tc.bgIdx, "started_at": "2026-12-13T00:00:02Z",
									"status": tc.bgStatus, "outcome": "completed",
									"items": []map[string]any{
										{"item_id": "n-s", "type": "notification", "task_id": "bg-from-steer", "source": map[string]any{"kind": "background_task", "id": "bg-from-steer"}},
									},
								},
							},
						},
					})
				case strings.HasSuffix(r.URL.Path, ":fork"):
					forkPosts++
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					postedIdx, _ = body["turn_index"].(float64)
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"id": "ks-fork-r10", "cwd": "/tmp"}})
				}
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(string, any) {})
			if tc.wantOK {
				cConn, sConn := net.Pipe()
				t.Cleanup(func() { _ = cConn.Close(); _ = sConn.Close() })
				p.web.mu.Lock()
				p.web.ws = &wsClient{conn: cConn, br: bufio.NewReader(cConn), writeTimeout: 2 * time.Second}
				p.web.mu.Unlock()
				go func() {
					buf := make([]byte, 4096)
					for {
						if _, err := sConn.Read(buf); err != nil {
							return
						}
						p.web.mu.Lock()
						for id, ch := range p.web.subWait {
							delete(p.web.subWait, id)
							ch <- 0
						}
						p.web.mu.Unlock()
					}
				}()
			}

			turn := newStubActiveTurn("t-r10-p13", "p-open")
			turn.boundNativeTurn = "nt-open"
			turn.ownedNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.ownedTurnOrder = []string{"nt-open", "nt-steer"}
			turn.runningNativeTurns = map[string]bool{"nt-open": true, "nt-steer": true}
			turn.steerTurns = map[string]string{"p-steer": "nt-steer"}
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-open",
				"turn": map[string]any{"turn_id": "nt-open", "turn_number": float64(7), "status": "ended", "outcome": "completed"},
			})
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-steer",
				"turn": map[string]any{"turn_id": "nt-steer", "turn_number": float64(9), "status": "ended", "outcome": "completed"},
			})

			_, err := dispatchKimi(t, p, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": sess.id, "sourceStreamId": sess.streamID,
				"sessionId": "s-fork-r10-p13-" + tc.name,
				"anchor":    map[string]any{"type": "turn", "turnId": "t-r10-p13", "sourceTurnId": "p-open"},
			}, nil)
			if tc.wantOK {
				if err != nil || forkPosts != 1 || postedIdx != tc.wantIdx {
					t.Fatalf("P1-3 violation (%s): expected POST turn_index=%v, got err=%v posts=%d idx=%v",
						tc.name, tc.wantIdx, err, forkPosts, postedIdx)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "FORK_BOUNDARY_UNAVAILABLE") || forkPosts != 0 {
					t.Fatalf("P1-3 violation (%s): expected FORK_BOUNDARY_UNAVAILABLE and 0 forkPosts, got err=%v posts=%d",
						tc.name, err, forkPosts)
				}
			}
		})
	}
}

// TestR10_ACPCloseReleasesSequencerAndSinkBookkeeping reproduces Round 10 P2-1 & P1-4:
// After 15 ACP create/turn/close cycles with 0 attached sessions, orderedSink MUST retain
// zero leaked entries (nextSeq=0, pending=0, flushing=0, broken=0).
func TestR10_ACPCloseReleasesSequencerAndSinkBookkeeping(t *testing.T) {
	fakeBin := makeFakeKimiWrapper(t)
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	kimiHome := filepath.Join(homeDir, ".kimi-code")
	_ = os.MkdirAll(kimiHome, 0o700)

	env := append(os.Environ(), "HOME="+homeDir, "KIMI_CODE_HOME="+kimiHome)
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		case "KIMI_CODE_BIN":
			return fakeBin
		default:
			return os.Getenv(k)
		}
	}

	doneCh := make(chan struct{}, 32)
	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: fakeBin,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyTurnCompleted {
				doneCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	hostServices := []map[string]any{{
		"id": "gian", "protocol": "mcp",
		"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"},
	}}

	for i := 0; i < 15; i++ {
		sid := fmt.Sprintf("acp-leak-%d", i)
		sessAny, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": sid, "workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
			"config": map[string]any{}, "hostServices": hostServices,
		}, nil)
		if err != nil {
			t.Fatalf("cycle %d session.create: %v", i, err)
		}
		sess := sessAny.(proxysdk.SessionResult).Session

		if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": fmt.Sprintf("t-%d", i),
			"input": []map[string]any{{"type": "text", "text": "hello"}}, "config": map[string]any{},
		}, nil); err != nil {
			t.Fatalf("cycle %d turn.start: %v", i, err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("cycle %d timed out waiting for completion", i)
		}
		if _, err := dispatchKimi(t, p, proxysdk.MethodSessionClose, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID,
		}, nil); err != nil {
			t.Fatalf("cycle %d session.close: %v", i, err)
		}
	}

	p.orderedSink.mu.Lock()
	ns, pd, fl, br := len(p.orderedSink.nextSeq), len(p.orderedSink.pending), len(p.orderedSink.flushing), len(p.orderedSink.broken)
	p.orderedSink.mu.Unlock()
	if ns != 0 || pd != 0 || fl != 0 || br != 0 {
		t.Fatalf("P2-1 violation: leaked orderedSink bookkeeping after 15 ACP close cycles: nextSeq=%d pending=%d flushing=%d broken=%d", ns, pd, fl, br)
	}
}

// TestR10_OrderedSinkHardening verifies Round 10 P2-2 on Kimi's orderedStreamSink.
func TestR10_OrderedSinkHardening(t *testing.T) {
	t.Run("rejects_late_duplicate", func(t *testing.T) {
		var got []int
		sink := newOrderedStreamSink(func(_ string, params any) {
			got = append(got, params.(proxysdk.SessionNotificationParams).Sequence)
		})
		for _, sq := range []int{1, 2, 1, 2, 3} {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-dup", Sequence: sq})
		}
		if !slices.Equal(got, []int{1, 2, 3}) {
			t.Fatalf("P2-2 violation: expected [1 2 3], got %v", got)
		}
	})
	t.Run("bounds_missing_seq_gap", func(t *testing.T) {
		sink := newOrderedStreamSink(func(string, any) {})
		for sq := 2; sq <= 5001; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-gap", Sequence: sq})
		}
		sink.mu.Lock()
		pendLen := len(sink.pending["st-gap"])
		isBroken := sink.broken["st-gap"]
		sink.mu.Unlock()
		if !isBroken || pendLen != 0 {
			t.Fatalf("P2-2 violation: expected broken=true and pending=0 behind missing seq 1, got broken=%v pending=%d", isBroken, pendLen)
		}
	})
	t.Run("recovers_after_dest_panic", func(t *testing.T) {
		var gotPanic []int
		var gotHealthy []int
		panicked := false
		sink := newOrderedStreamSink(func(_ string, params any) {
			p := params.(proxysdk.SessionNotificationParams)
			if p.StreamID == "st-panic" {
				if p.Sequence == 1 && !panicked {
					panicked = true
					panic("simulated dest panic")
				}
				gotPanic = append(gotPanic, p.Sequence)
				return
			}
			gotHealthy = append(gotHealthy, p.Sequence)
		})
		func() {
			defer func() { _ = recover() }()
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-panic", Sequence: 1})
		}()
		for sq := 2; sq <= 1001; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-panic", Sequence: sq})
		}
		sink.mu.Lock()
		isBroken := sink.broken["st-panic"]
		isFlushing := sink.flushing["st-panic"]
		pendLen := len(sink.pending["st-panic"])
		delSeq := sink.deliveredSeq["st-panic"]
		sink.mu.Unlock()
		if !isBroken || isFlushing || pendLen != 0 || delSeq != 0 || len(gotPanic) != 0 {
			t.Fatalf("R12-P2-1 violation: Kimi panicked stream state invalid: broken=%v flushing=%v pending=%d delivered=%d gotPanic=%v",
				isBroken, isFlushing, pendLen, delSeq, gotPanic)
		}
		for sq := 1; sq <= 10; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-healthy", Sequence: sq})
		}
		if len(gotHealthy) != 10 || gotHealthy[0] != 1 || gotHealthy[9] != 10 {
			t.Fatalf("P2-2 violation: Kimi sibling stream wedged after panic: got=%v", gotHealthy)
		}
	})
}

// TestR11_P1_1_KimiWebOversizedDeltasSegmentWithoutGaps reproduces Round 11 P1-1:
// Delivering a single 16 MiB + 2 byte text payload via item.started, item.delta, or
// running snapshot hydration MUST segment below MaxNDJSONLineBytes with zero sequence
// gaps, AND orderedStreamSink MUST fail closed without advancing nextSeq if a single
// frame ever exceeds MaxNDJSONLineBytes.
func TestR11_P1_1_KimiWebOversizedDeltasSegmentWithoutGaps(t *testing.T) {
	bigPayload := strings.Repeat("k", 16*1024*1024+2)

	paths := []string{"item_started", "item_delta", "running_snapshot_hydration"}
	for _, pathName := range paths {
		t.Run(pathName, func(t *testing.T) {
			var mu sync.Mutex
			var seqs []int
			var maxFrame int
			var deltaTotal int
			var completedTotal int
			var completedIDs []string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":0,"message":"","data":{}}`))
			}))
			defer srv.Close()

			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
				if err != nil {
					return
				}
				mu.Lock()
				if len(raw) > maxFrame {
					maxFrame = len(raw)
				}
				switch tp := params.(type) {
				case proxysdk.TurnNotificationParams:
					seqs = append(seqs, tp.Sequence)
					switch method {
					case proxysdk.NotifyContentDelta:
						if cd, ok := tp.Data.(proxysdk.ContentDeltaData); ok {
							deltaTotal += len(cd.Delta)
						}
					case proxysdk.NotifyContentCompleted:
						if cc, ok := tp.Data.(proxysdk.ContentCompletedData); ok {
							completedTotal += len(cc.Content)
							completedIDs = append(completedIDs, cc.ContentID)
						}
					}
				case proxysdk.SessionNotificationParams:
					seqs = append(seqs, tp.Sequence)
				}
				mu.Unlock()
			})

			turn := newStubActiveTurn("t-r11-"+pathName, "p-r11-"+pathName)
			turn.boundNativeTurn = "nt-1"
			turn.ownedNativeTurns = map[string]bool{"nt-1": true}
			turn.ownedTurnOrder = []string{"nt-1"}
			turn.runningNativeTurns = map[string]bool{"nt-1": true}
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
			p.notifier.TurnStarted(scope)
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
				State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})

			switch pathName {
			case "item_started":
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "it-big", "type": "assistant_message", "text": bigPayload},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "it-big", "type": "assistant_message", "text": bigPayload},
				})
			case "item_delta":
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "it-big", "type": "assistant_message", "text": ""},
				})
				p.onWebFrame(map[string]any{
					"type": "item.delta", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item_id": "it-big", "field": "text", "delta": bigPayload,
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "it-big", "type": "assistant_message", "text": bigPayload},
				})
			case "running_snapshot_hydration":
				p.onWebFrame(map[string]any{
					"type": "turns", "session_id": sess.nativeSessionID, "agent_id": "main",
					"turns": []any{
						map[string]any{
							"turn_id": "nt-1", "turn_number": float64(1), "status": "running",
							"items": []any{
								map[string]any{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []any{turn.promptID}},
								map[string]any{"item_id": "it-big", "type": "assistant_message", "text": bigPayload},
							},
						},
					},
				})
			}

			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
				"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
			})

			mu.Lock()
			defer mu.Unlock()
			if maxFrame >= proxysdk.MaxNDJSONLineBytes {
				t.Fatalf("R11-P1-1 violation (%s): emitted frame %d >= MaxNDJSONLineBytes (%d)", pathName, maxFrame, proxysdk.MaxNDJSONLineBytes)
			}
			if deltaTotal != len(bigPayload) || completedTotal != len(bigPayload) {
				t.Fatalf("R11-P1-1 violation (%s): content mismatch delta=%d completed=%d want=%d", pathName, deltaTotal, completedTotal, len(bigPayload))
			}
			if len(completedIDs) < 2 {
				t.Fatalf("R11-P1-1 violation (%s): expected >=2 segmented content IDs, got %v", pathName, completedIDs)
			}
			for i, sq := range seqs {
				if sq != i+1 {
					t.Fatalf("R11-P1-1 violation (%s): sequence gap/inversion at %d: seqs=%v", pathName, i, seqs)
				}
			}
		})
	}

	t.Run("ordered_sink_fails_closed_on_oversized_frame", func(t *testing.T) {
		var got []int
		sink := newOrderedStreamSink(func(_ string, params any) {
			switch p := params.(type) {
			case proxysdk.SessionNotificationParams:
				got = append(got, p.Sequence)
			case proxysdk.TurnNotificationParams:
				got = append(got, p.Sequence)
			}
		})
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over", Sequence: 1})
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over", Sequence: 2})
		sink.Emit(proxysdk.NotifyContentDelta, proxysdk.TurnNotificationParams{
			StreamID: "st-over",
			Sequence: 3,
			Data:     proxysdk.ContentDeltaData{ContentID: "c-1", Kind: "text", Delta: bigPayload},
		})
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over", Sequence: 4})

		if !slices.Equal(got, []int{1, 2}) {
			t.Fatalf("R11-P1-1 violation: expected fail-closed [1 2] with no gap to 4, got %v", got)
		}
		sink.mu.Lock()
		isBroken := sink.broken["st-over"]
		nextSeq := sink.nextSeq["st-over"]
		sink.mu.Unlock()
		if !isBroken || nextSeq != 3 {
			t.Fatalf("R11-P1-1 violation: expected broken=true and nextSeq=3, got broken=%v nextSeq=%d", isBroken, nextSeq)
		}
	})
}

// TestR11_P1_3_ACPCallbackReleaseWaitsForInteractionResolvedDelivery reproduces Round 11 P1-3 on Kimi ACP:
// Blocking the sink destination on an in-flight content.delta while concurrently calling
// finishTurn MUST NOT release native permission reply channels until interaction.resolved
// has actually completed publication to the destination.
func TestR11_P1_3_ACPCallbackReleaseWaitsForInteractionResolvedDelivery(t *testing.T) {
	deltaEntered := make(chan struct{})
	releaseDelta := make(chan struct{})

	var mu sync.Mutex
	var delivered []string
	var resolvedDelivered bool

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyContentDelta {
				close(deltaEntered)
				<-releaseDelta
			}
			mu.Lock()
			delivered = append(delivered, method)
			if method == proxysdk.NotifyInteractionResolved {
				resolvedDelivered = true
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	replyCh := make(chan acp.PermissionResponse, 1)
	turn := &acpTurn{
		turnID:       "t-r11-p13",
		sourceTurnID: "t-r11-p13",
		contentOpen:  make(map[string]string),
		contentText:  make(map[string]string),
		activityOpen: make(map[string]string),
		perms: map[string]*acpPendingPerm{
			"perm-1": {interactionID: "perm-1", replyCh: replyCh, published: true},
		},
	}
	s := &acpSession{
		id:              "s-r11-p13",
		streamID:        "st-r11-p13",
		nativeSessionID: "nat-r11-p13",
		state:           "waiting_interaction",
		turn:            turn,
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.notifier.TurnStarted(scope)
	p.notifier.InteractionRequested(scope, proxysdk.InteractionRequestedData{
		InteractionID: "perm-1", Title: "Tool", Presentation: proxysdk.InteractionPresentation{Kind: "approval"},
		Inputs: []proxysdk.InteractionInput{}, Actions: []proxysdk.InteractionAction{{ID: "allow", Label: "Allow", Style: "primary"}},
	})

	deltaDone := make(chan struct{})
	go func() {
		defer close(deltaDone)
		p.notifier.ContentDelta(scope, proxysdk.ContentDeltaData{ContentID: "c-1", Kind: "text", Delta: "hello"})
	}()
	<-deltaEntered

	finDone := make(chan struct{})
	go func() {
		defer close(finDone)
		p.acp.finishTurn(s, turn, "completed", nil)
	}()

	// While destination is blocked on content.delta, replyCh MUST NOT receive yet!
	select {
	case resp := <-replyCh:
		t.Fatalf("R11-P1-3 violation: Kimi ACP released replyCh (%+v) before interaction.resolved reached destination", resp)
	case <-time.After(80 * time.Millisecond):
	}

	resolvedAtRelease := false
	releaseObserved := make(chan struct{})
	go func() {
		defer close(releaseObserved)
		<-replyCh
		mu.Lock()
		resolvedAtRelease = resolvedDelivered
		mu.Unlock()
	}()

	close(releaseDelta)
	select {
	case <-deltaDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for deltaDone")
	}
	select {
	case <-releaseObserved:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for replyCh release")
	}
	select {
	case <-finDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for finishTurn")
	}
	if !resolvedAtRelease {
		mu.Lock()
		d := append([]string(nil), delivered...)
		mu.Unlock()
		t.Fatalf("R11-P1-3 violation: replyCh was released before interaction.resolved was delivered; delivered=%v", d)
	}
}

// TestR11_P2_1_OrderedSinkReentrantDeleteNoDeadlock reproduces Round 11 P2-1 on Kimi:
// A destination callback synchronously calling Delete on its own flushing stream MUST NOT
// deadlock on sync.Cond.Wait and MUST leave zero leaked map entries once draining finishes.
func TestR11_P2_1_OrderedSinkReentrantDeleteNoDeadlock(t *testing.T) {
	var sink *orderedStreamSink
	var got []int
	sink = newOrderedStreamSink(func(_ string, params any) {
		sq := params.(proxysdk.SessionNotificationParams).Sequence
		got = append(got, sq)
		if sq == 1 {
			sink.Delete("st-reentrant")
		}
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-reentrant", Sequence: 1})
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("R11-P2-1 violation: reentrant orderedStreamSink.Delete deadlocked")
	}
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("R11-P2-1 violation: expected [1], got %v", got)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.nextSeq) != 0 || len(sink.deliveredSeq) != 0 || len(sink.maxAcceptedSeq) != 0 ||
		len(sink.pending) != 0 || len(sink.flushing) != 0 || len(sink.broken) != 0 || len(sink.deletePending) != 0 {
		t.Fatalf("R11-P2-1 violation: leaked sink maps after reentrant Delete: nextSeq=%d delivered=%d maxAcc=%d pending=%d flushing=%d broken=%d delPend=%d",
			len(sink.nextSeq), len(sink.deliveredSeq), len(sink.maxAcceptedSeq), len(sink.pending), len(sink.flushing), len(sink.broken), len(sink.deletePending))
	}
}

// TestR12_P1_1_OrderedSinkFrameLimitAndOversizedToolMetadata reproduces Round 12 P1-1 on Kimi:
//  1. Exact 16777216-byte wire line (including '\n') passes; 16777217-byte non-content frame fails closed.
//  2. Oversized 16 MiB+ tool name delivered via Web tool_call item is bounded cleanly with zero gaps.
func TestR12_P1_1_OrderedSinkFrameLimitAndOversizedToolMetadata(t *testing.T) {
	t.Run("exact_16777216_vs_16777217_newline_accounting", func(t *testing.T) {
		makeAct := func(streamID string, seq, titleLen int) proxysdk.TurnNotificationParams {
			return proxysdk.TurnNotificationParams{
				SessionID: "s-1", StreamID: streamID, TurnID: "t-1", SourceTurnID: "t-1",
				EventID: "e-1", Sequence: seq, EmittedAt: "2026-12-13T00:00:00Z",
				Data: proxysdk.ActivityUpdatedData{
					ActivityID: "a-1", Kind: "tool", Title: strings.Repeat("x", titleLen), Status: "running",
					Presentation: proxysdk.ActivityPresentation{Type: "tool", Data: map[string]any{}},
				},
			}
		}
		baseRaw, err := proxysdk.MarshalCompactJSON(struct {
			JSONRPC string `json:"jsonrpc"`
			Method  string `json:"method"`
			Params  any    `json:"params"`
		}{JSONRPC: proxysdk.JSONRPCVersion, Method: proxysdk.NotifyActivityUpdated, Params: makeAct("st-exact", 1, 0)})
		if err != nil {
			t.Fatalf("MarshalCompactJSON: %v", err)
		}
		exactTitleLen := proxysdk.MaxNDJSONLineBytes - 1 - len(baseRaw)

		var gotOK []int
		sinkOK := newOrderedStreamSink(func(_ string, params any) {
			gotOK = append(gotOK, params.(proxysdk.TurnNotificationParams).Sequence)
		})
		sinkOK.Emit(proxysdk.NotifyActivityUpdated, makeAct("st-exact", 1, exactTitleLen))
		sinkOK.Emit(proxysdk.NotifyActivityUpdated, makeAct("st-exact", 2, 1))
		if !slices.Equal(gotOK, []int{1, 2}) {
			t.Fatalf("R12-P1-1: Kimi exact 16777216-byte frame failed: got=%v", gotOK)
		}

		var gotOver []int
		sinkOver := newOrderedStreamSink(func(_ string, params any) {
			switch p := params.(type) {
			case proxysdk.TurnNotificationParams:
				gotOver = append(gotOver, p.Sequence)
			case proxysdk.SessionNotificationParams:
				gotOver = append(gotOver, p.Sequence)
			}
		})
		sinkOver.Emit(proxysdk.NotifyActivityUpdated, makeAct("st-over1", 1, exactTitleLen+1))
		sinkOver.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over1", Sequence: 2})
		if len(gotOver) != 0 {
			t.Fatalf("R12-P1-1 violation: Kimi 16777217-byte frame emitted or skipped to seq 2: got=%v", gotOver)
		}
		sinkOver.mu.Lock()
		broken := sinkOver.broken["st-over1"]
		nextSeq := sinkOver.nextSeq["st-over1"]
		sinkOver.mu.Unlock()
		if !broken || nextSeq != 1 {
			t.Fatalf("R12-P1-1 violation: expected broken=true nextSeq=1, got broken=%v nextSeq=%d", broken, nextSeq)
		}
	})

	t.Run("oversized_tool_name_bounded_without_seq_gap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"message":"","data":{}}`))
		}))
		defer srv.Close()

		var mu sync.Mutex
		var seqs []int
		var maxLine int
		var actCount int

		p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
			raw, _ := proxysdk.MarshalCompactJSON(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			mu.Lock()
			if len(raw)+1 > maxLine {
				maxLine = len(raw) + 1
			}
			switch tp := params.(type) {
			case proxysdk.TurnNotificationParams:
				seqs = append(seqs, tp.Sequence)
				if method == proxysdk.NotifyActivityUpdated {
					actCount++
				}
			case proxysdk.SessionNotificationParams:
				seqs = append(seqs, tp.Sequence)
			}
			mu.Unlock()
		})

		turn := newStubActiveTurn("t-big-tool", "p-big-tool")
		p.mu.Lock()
		sess.activeTurn = turn
		sess.state = "running"
		p.mu.Unlock()

		scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
		p.notifier.TurnStarted(scope)
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
			State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})

		hugeToolName := strings.Repeat("T", 16*1024*1024+100)
		p.onWebFrame(map[string]any{
			"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
			"item": map[string]any{"item_id": "tc-huge", "type": "tool_call", "name": hugeToolName, "status": "running"},
		})
		p.onWebFrame(map[string]any{
			"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
			"item": map[string]any{"item_id": "tc-huge", "type": "tool_call", "name": hugeToolName, "status": "ended", "outcome": "completed"},
		})
		p.onWebFrame(map[string]any{
			"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
			"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
		})

		mu.Lock()
		defer mu.Unlock()
		if actCount != 2 {
			t.Fatalf("R12-P1-1 violation: expected 2 activity.updated notifications, got %d", actCount)
		}
		if maxLine > proxysdk.MaxNDJSONLineBytes {
			t.Fatalf("R12-P1-1 violation: max wire line %d > %d", maxLine, proxysdk.MaxNDJSONLineBytes)
		}
		for i, sq := range seqs {
			if sq != i+1 {
				t.Fatalf("R12-P1-1 violation: sequence gap with oversized tool name: %v", seqs)
			}
		}
	})
}

// TestR12_P1_2_SegmentedContentIDsNeverCollideWithNativeItemIDs reproduces Round 12 P1-2:
// Streaming a large item named "reply" (generating segment 2) followed by a distinct native
// item named "reply:2" MUST produce strictly disjoint contentIds with zero post-completion deltas.
func TestR12_P1_2_SegmentedContentIDsNeverCollideWithNativeItemIDs(t *testing.T) {
	// Direct injectivity checks on tricky delimiter/suffix tuples.
	pairs := [][4]string{
		{"p1", "reply", "p1", "reply:2"},
		{"p1", "reply|2", "p1", "reply"},
		{"p1:reply", "2", "p1", "reply:2"},
		{"p1", "r:5:reply", "p1", "reply"},
	}
	for _, pr := range pairs {
		a := kimiWebSegmentCID(pr[0], pr[1], 1)
		b := kimiWebSegmentCID(pr[2], pr[3], 0)
		if a == b {
			t.Fatalf("R12-P1-2 violation: injective collision between (%s,%s,seg1)=%q and (%s,%s,seg0)=%q",
				pr[0], pr[1], a, pr[2], pr[3], b)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{}}`))
	}))
	defer srv.Close()

	var mu sync.Mutex
	completedSet := make(map[string]bool)
	var deltaAfterComplete string
	var seqs []int
	var completedBytes int

	p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
		mu.Lock()
		defer mu.Unlock()
		switch tp := params.(type) {
		case proxysdk.TurnNotificationParams:
			seqs = append(seqs, tp.Sequence)
			switch method {
			case proxysdk.NotifyContentDelta:
				if cd, ok := tp.Data.(proxysdk.ContentDeltaData); ok {
					if completedSet[cd.ContentID] {
						deltaAfterComplete = cd.ContentID
					}
				}
			case proxysdk.NotifyContentCompleted:
				if cc, ok := tp.Data.(proxysdk.ContentCompletedData); ok {
					completedSet[cc.ContentID] = true
					completedBytes += len(cc.Content)
				}
			}
		case proxysdk.SessionNotificationParams:
			seqs = append(seqs, tp.Sequence)
		}
	})

	turn := newStubActiveTurn("t-r12-p12", "p-r12-p12")
	p.mu.Lock()
	sess.activeTurn = turn
	sess.state = "running"
	p.mu.Unlock()

	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
	p.notifier.TurnStarted(scope)
	p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
		State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})

	bigReply := strings.Repeat("a", 16*1024*1024+2)
	secondText := "second-native-item-named-reply-colon-2"
	p.onWebFrame(map[string]any{
		"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": bigReply},
	})
	p.onWebFrame(map[string]any{
		"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": bigReply},
	})
	p.onWebFrame(map[string]any{
		"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "reply:2", "type": "assistant_message", "text": secondText},
	})
	p.onWebFrame(map[string]any{
		"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "reply:2", "type": "assistant_message", "text": secondText},
	})
	p.onWebFrame(map[string]any{
		"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
	})

	mu.Lock()
	defer mu.Unlock()
	if deltaAfterComplete != "" {
		t.Fatalf("R12-P1-2 violation: contentId %q received delta after content.completed (collision!)", deltaAfterComplete)
	}
	if len(completedSet) < 3 {
		t.Fatalf("R12-P1-2 violation: expected >=3 distinct contentIds (2 segments for reply + 1 for reply:2), got %d", len(completedSet))
	}
	if completedBytes != len(bigReply)+len(secondText) {
		t.Fatalf("R12-P1-2 violation: completed bytes mismatch: got=%d want=%d", completedBytes, len(bigReply)+len(secondText))
	}
	for i, sq := range seqs {
		if sq != i+1 {
			t.Fatalf("R12-P1-2 violation: non-monotonic seqs: %v", seqs)
		}
	}
}

// TestR12_P1_3_DivergentTerminalOrSnapshotContentFailsTurnClosed reproduces Round 12 P1-3:
// Streaming "earlier" followed by divergent item.ended ("corrected") or divergent running
// snapshot ("rewritten") MUST fail the turn closed with turn.failed rather than completing
// silently with stale text, while valid prefix extensions succeed.
func TestR12_P1_3_DivergentTerminalOrSnapshotContentFailsTurnClosed(t *testing.T) {
	cases := []struct {
		name     string
		trigger  func(p *Proxy, sess *kimiSession, promptID string)
		wantFail bool
		wantText string
	}{
		{
			name: "divergent_item_ended_fails_closed",
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "m-1", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "m-1", "type": "assistant_message", "text": "corrected"},
				})
				p.onWebFrame(map[string]any{
					"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
				})
			},
			wantFail: true,
		},
		{
			name: "divergent_running_snapshot_fails_closed",
			trigger: func(p *Proxy, sess *kimiSession, promptID string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "m-1", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "turns", "session_id": sess.nativeSessionID, "agent_id": "main",
					"turns": []any{
						map[string]any{
							"turn_id": "nt-1", "turn_number": float64(1), "status": "running",
							"items": []any{
								map[string]any{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []any{promptID}},
								map[string]any{"item_id": "m-1", "type": "assistant_message", "status": "running", "text": "rewritten"},
							},
						},
					},
				})
			},
			wantFail: true,
		},
		{
			name: "divergent_item_kind_fails_closed",
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "m-1", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "m-1", "type": "reasoning", "text": "earlier"},
				})
			},
			wantFail: true,
		},
		{
			name: "valid_prefix_extension_completes",
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "m-1", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "m-1", "type": "assistant_message", "text": "earlier and more"},
				})
				p.onWebFrame(map[string]any{
					"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"turn": map[string]any{"turn_id": "nt-1", "turn_number": float64(1), "status": "ended", "outcome": "completed"},
				})
			},
			wantFail: false,
			wantText: "earlier and more",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":0,"message":"","data":{}}`))
			}))
			defer srv.Close()

			var mu sync.Mutex
			var methods []string
			var seqs []int
			var completedText string

			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				mu.Lock()
				defer mu.Unlock()
				methods = append(methods, method)
				switch tp := params.(type) {
				case proxysdk.TurnNotificationParams:
					seqs = append(seqs, tp.Sequence)
					if method == proxysdk.NotifyContentCompleted {
						if cc, ok := tp.Data.(proxysdk.ContentCompletedData); ok {
							completedText += cc.Content
						}
					}
				case proxysdk.SessionNotificationParams:
					seqs = append(seqs, tp.Sequence)
				}
			})

			turn := newStubActiveTurn("t-r12-p13-"+tc.name, "p-r12-p13")
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
			p.notifier.TurnStarted(scope)
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
				State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})

			tc.trigger(p, sess, turn.promptID)

			mu.Lock()
			defer mu.Unlock()
			hasFailed := slices.Contains(methods, proxysdk.NotifyTurnFailed)
			hasCompleted := slices.Contains(methods, proxysdk.NotifyTurnCompleted)
			for i, sq := range seqs {
				if sq != i+1 {
					t.Fatalf("R12-P1-3 violation (%s): non-monotonic seqs: %v", tc.name, seqs)
				}
			}
			if tc.wantFail {
				if !hasFailed || hasCompleted {
					t.Fatalf("R12-P1-3 violation (%s): expected turn.failed and NO turn.completed, got methods=%v", tc.name, methods)
				}
			} else {
				if hasFailed || !hasCompleted || completedText != tc.wantText {
					t.Fatalf("R12-P1-3 violation (%s): expected turn.completed with %q, got methods=%v text=%q", tc.name, tc.wantText, methods, completedText)
				}
			}
		})
	}
}

// TestR12_P2_1_OrderedSinkPanicFailsClosedAndWakesWaitPublished reproduces Round 12 P2-1 on Kimi.
func TestR12_P2_1_OrderedSinkPanicFailsClosedAndWakesWaitPublished(t *testing.T) {
	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	var mu sync.Mutex
	var saw []int

	sink := newOrderedStreamSink(func(_ string, params any) {
		sq := params.(proxysdk.SessionNotificationParams).Sequence
		if sq == 1 {
			close(entered1)
			<-release1
			panic("simulated dest panic on seq 1")
		}
		mu.Lock()
		saw = append(saw, sq)
		mu.Unlock()
	})

	emit1Done := make(chan struct{})
	go func() {
		defer close(emit1Done)
		defer func() { _ = recover() }()
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-p21", Sequence: 1})
	}()
	<-entered1
	sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-p21", Sequence: 2})

	waitPubDone := make(chan struct{})
	go func() {
		defer close(waitPubDone)
		sink.WaitPublished("st-p21")
	}()
	waitDrainDone := make(chan struct{})
	go func() {
		defer close(waitDrainDone)
		sink.WaitDrained("st-p21")
	}()
	time.Sleep(25 * time.Millisecond)

	close(release1)
	<-emit1Done

	select {
	case <-waitPubDone:
	case <-time.After(2 * time.Second):
		t.Fatal("R12-P2-1 violation: Kimi WaitPublished stranded after recovered destination panic")
	}
	select {
	case <-waitDrainDone:
	case <-time.After(2 * time.Second):
		t.Fatal("R12-P2-1 violation: Kimi WaitDrained stranded after recovered destination panic")
	}

	sink.mu.Lock()
	delSeq := sink.deliveredSeq["st-p21"]
	broken := sink.broken["st-p21"]
	flushing := sink.flushing["st-p21"]
	pendLen := len(sink.pending["st-p21"])
	sink.mu.Unlock()
	mu.Lock()
	gotSaw := append([]int(nil), saw...)
	mu.Unlock()
	if delSeq != 0 || !broken || flushing || pendLen != 0 || len(gotSaw) != 0 {
		t.Fatalf("R12-P2-1 violation: Kimi expected deliveredSeq=0 broken=true flushing=false pending=0 saw=[], got del=%d broken=%v flushing=%v pending=%d saw=%v",
			delSeq, broken, flushing, pendLen, gotSaw)
	}
}

// TestR13_P1_1_AggregateTodoPlanU2028OverflowBounded reproduces Round 13 P1-1 on Kimi Web:
// A todo item with 512 steps each containing 5,461 copies of U+2028 (\u2028 = 6 JSON bytes)
// MUST be budgeted strictly below 16 MiB so the sink never breaks and turn.completed delivers cleanly.
func TestR13_P1_1_AggregateTodoPlanU2028OverflowBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
	}))
	defer srv.Close()

	var (
		mu           sync.Mutex
		methods      []string
		seqs         []int
		maxFrameSize int
	)
	p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
		raw, merr := proxysdk.MarshalCompactJSON(struct {
			JSONRPC string `json:"jsonrpc"`
			Method  string `json:"method"`
			Params  any    `json:"params"`
		}{JSONRPC: proxysdk.JSONRPCVersion, Method: method, Params: params})
		if merr != nil {
			t.Errorf("MarshalCompactJSON: %v", merr)
			return
		}
		mu.Lock()
		if len(raw)+1 > maxFrameSize {
			maxFrameSize = len(raw) + 1
		}
		methods = append(methods, method)
		switch tp := params.(type) {
		case proxysdk.TurnNotificationParams:
			seqs = append(seqs, tp.Sequence)
		case proxysdk.SessionNotificationParams:
			seqs = append(seqs, tp.Sequence)
		}
		mu.Unlock()
	})
	turn := newStubActiveTurn("t-r13-p11", "p-r13-p11")
	p.mu.Lock()
	sess.activeTurn = turn
	sess.state = "running"
	p.mu.Unlock()

	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
	p.notifier.TurnStarted(scope)
	p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
		State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})

	u2028Step := strings.Repeat("\u2028", 5461)
	items := make([]any, 512)
	for i := range items {
		items[i] = map[string]any{"title": u2028Step, "status": "in_progress"}
	}
	p.onWebFrame(map[string]any{
		"type": "todo", "session_id": sess.nativeSessionID, "agent_id": "main",
		"items": items,
	})
	p.onWebFrame(map[string]any{
		"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main",
		"turn_id": "nt-1", "turn": map[string]any{"turn_id": "nt-1", "status": "ended", "outcome": "completed"},
	})

	mu.Lock()
	defer mu.Unlock()
	if maxFrameSize > proxysdk.MaxNDJSONLineBytes {
		t.Fatalf("R13-P1-1 violation: Kimi Web frame exceeded 16 MiB (%d bytes)", maxFrameSize)
	}
	if !slices.Contains(methods, proxysdk.NotifyPlanUpdated) || !slices.Contains(methods, proxysdk.NotifyTurnCompleted) {
		t.Fatalf("R13-P1-1 violation: expected plan.updated and turn.completed, got %v", methods)
	}
	for i, sq := range seqs {
		if sq != i+1 {
			t.Fatalf("R13-P1-1 violation: non-monotonic seqs: %v", seqs)
		}
	}
}

// TestR13_P1_2_OversizedInteractionFieldsBoundedAndReversible reproduces Round 13 P1-2 on Kimi:
// (a) Kimi Web 16 MiB interaction_id is mapped to a bounded disjoint wire ID (< 16 MiB) and
//
//	interaction.respond POSTs to the exact escaped 16 MiB native interaction_id.
//
// (b) Kimi ACP permission option with 3,145,728 copies of U+2028 in Name and oversized OptionID
//
//	emits a bounded interaction.requested (< 16 MiB) and maps back to exact native OptionID.
func TestR13_P1_2_OversizedInteractionFieldsBoundedAndReversible(t *testing.T) {
	t.Run("web_16mib_interaction_id", func(t *testing.T) {
		hugeNativeID := "int-" + strings.Repeat("A", 16*1024*1024)
		var (
			mu          sync.Mutex
			gotPath     string
			gotWireID   string
			gotComplete bool
		)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/interactions/") {
				mu.Lock()
				gotPath = r.URL.RawPath
				if gotPath == "" {
					gotPath = r.URL.Path
				}
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
		}))
		srv.Config.MaxHeaderBytes = 20 * 1024 * 1024
		srv.Start()
		defer srv.Close()

		p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
			raw, merr := proxysdk.MarshalCompactJSON(struct {
				JSONRPC string `json:"jsonrpc"`
				Method  string `json:"method"`
				Params  any    `json:"params"`
			}{JSONRPC: proxysdk.JSONRPCVersion, Method: method, Params: params})
			if merr != nil {
				t.Errorf("MarshalCompactJSON: %v", merr)
				return
			}
			if len(raw)+1 > proxysdk.MaxNDJSONLineBytes {
				t.Errorf("R13-P1-2 violation: Kimi Web frame %s exceeded 16 MiB (%d bytes)", method, len(raw)+1)
			}
			if method == proxysdk.NotifyInteractionRequested {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
						mu.Lock()
						gotWireID = id.InteractionID
						mu.Unlock()
					}
				}
			}
			if method == proxysdk.NotifyTurnCompleted {
				mu.Lock()
				gotComplete = true
				mu.Unlock()
			}
		})

		turn := newStubActiveTurn("t-r13-w12", "p-r13-w12")
		turn.ownedTools["tc-w12"] = true
		p.mu.Lock()
		sess.activeTurn = turn
		sess.state = "running"
		p.mu.Unlock()

		p.onWebFrame(map[string]any{
			"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
			"interaction_id": hugeNativeID, "tool_call_id": "tc-w12", "kind": "approval", "status": "pending",
		})

		mu.Lock()
		wireID := gotWireID
		mu.Unlock()
		if wireID == "" || len(wireID) > 512 {
			t.Fatalf("R13-P1-2 violation: expected compact wire interactionId, got len=%d", len(wireID))
		}
		if _, err := dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
			"sessionId": sess.id, "streamId": sess.streamID, "turnId": turn.turnID,
			"responseId": "resp-w12", "interactionId": wireID, "actionId": "approved", "values": map[string]any{},
		}, nil); err != nil {
			t.Fatalf("interaction.respond: %v", err)
		}
		p.onWebFrame(map[string]any{
			"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main",
			"turn_id": "nt-1", "turn": map[string]any{"turn_id": "nt-1", "status": "ended", "outcome": "completed"},
		})

		mu.Lock()
		path := gotPath
		done := gotComplete
		mu.Unlock()
		wantSuffix := "/interactions/" + url.PathEscape(hugeNativeID)
		if !strings.HasSuffix(path, wantSuffix) {
			t.Fatalf("R13-P1-2 violation: expected POST path suffix len=%d, got len=%d", len(wantSuffix), len(path))
		}
		if !done {
			t.Fatal("R13-P1-2 violation: expected turn.completed after responding to oversized interaction_id")
		}
	})

	t.Run("acp_u2028_option_name", func(t *testing.T) {
		reqCh := make(chan proxysdk.InteractionRequestedData, 1)
		sink := newOrderedStreamSink(func(method string, params any) {
			raw, merr := proxysdk.MarshalCompactJSON(struct {
				JSONRPC string `json:"jsonrpc"`
				Method  string `json:"method"`
				Params  any    `json:"params"`
			}{JSONRPC: proxysdk.JSONRPCVersion, Method: method, Params: params})
			if merr != nil {
				t.Errorf("MarshalCompactJSON: %v", merr)
				return
			}
			if len(raw)+1 > proxysdk.MaxNDJSONLineBytes {
				t.Errorf("R13-P1-2 violation: Kimi ACP frame %s exceeded 16 MiB (%d bytes)", method, len(raw)+1)
			}
			if method == proxysdk.NotifyInteractionRequested {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
						reqCh <- id
					}
				}
			}
		})
		notifier := proxysdk.NewNotifier(sink.Emit, proxysdk.NewStreamSequencer())
		fakeBin := makeFakeKimiWrapper(t)
		lane := NewACPLane(fakeBin, "0.5.6", nil, os.Getenv, notifier, sink)
		client := acp.NewClient(acp.ClientOptions{BinaryPath: fakeBin, Args: []string{"acp"}, ClientInfo: acp.ClientInfo{Name: "test", Version: "0.5.6"}})
		if _, err := client.EnsureStarted(context.Background()); err != nil {
			t.Fatalf("EnsureStarted: %v", err)
		}
		defer func() { _ = client.Stop() }()
		gen := client.ActiveGeneration()
		turn := &acpTurn{
			turnID: "t-r13-acp12", sourceTurnID: "t-r13-acp12",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			activityOpen: make(map[string]string), perms: make(map[string]*acpPendingPerm),
		}
		s := &acpSession{
			id: "kimi-acp-r13-12", streamID: "st-kimi-acp-r13-12", nativeSessionID: "nat-acp-12",
			state: "running", client: client, clientGen: gen, turn: turn,
		}
		lane.mu.Lock()
		lane.sessions[s.id] = s
		lane.byNative[s.nativeSessionID] = s
		lane.mu.Unlock()

		hugeOptID := "kimi-native-opt-" + strings.Repeat("Z", 1024)
		hugeOptName := strings.Repeat("\u2028", 3145728)
		resCh := make(chan acp.PermissionResponse, 1)
		go func() {
			resCh <- lane.onPermissionRequest(client, acp.PermissionRequest{
				SessionID: s.nativeSessionID,
				ToolCall:  map[string]any{"toolCallId": "tc-1", "title": "Shell"},
				Options:   []acp.PermissionOption{{OptionID: hugeOptID, Kind: "allow_once", Name: hugeOptName}},
			})
		}()

		var reqData proxysdk.InteractionRequestedData
		select {
		case reqData = <-reqCh:
		case <-time.After(5 * time.Second):
			t.Fatal("R13-P1-2 violation: timed out waiting for Kimi ACP interaction.requested")
		}
		if len(reqData.Actions) != 1 {
			t.Fatalf("expected 1 action, got %+v", reqData.Actions)
		}
		if err := lane.RespondInteraction(proxysdk.InteractionRespondParams{
			SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID,
			InteractionID: reqData.InteractionID, ResponseID: "resp-acp-12",
			ActionID: reqData.Actions[0].ID, Values: map[string]any{},
		}); err != nil {
			t.Fatalf("RespondInteraction: %v", err)
		}
		resp := <-resCh
		if resp.Outcome["outcome"] != "selected" || resp.Outcome["optionId"] != hugeOptID {
			t.Fatalf("R13-P1-2 violation: expected native optionId roundtrip (len=%d), got %+v", len(hugeOptID), resp.Outcome)
		}
	})
}

// TestR13_P1_3_DisjointACPToolActivityIDsNeverCollide reproduces Round 13 P1-3 on Kimi ACP:
// Supplying 513 'L' characters followed by literal "kimi-tc:h:<sha256(first)>" MUST produce
// two strictly distinct wire activity IDs and complete both independently without collision.
func TestR13_P1_3_DisjointACPToolActivityIDsNeverCollide(t *testing.T) {
	var (
		mu       sync.Mutex
		running  []string
		finished []string
	)
	sink := newOrderedStreamSink(func(method string, params any) {
		if method != proxysdk.NotifyActivityUpdated {
			return
		}
		tp, ok := params.(proxysdk.TurnNotificationParams)
		if !ok {
			return
		}
		ad, ok := tp.Data.(proxysdk.ActivityUpdatedData)
		if !ok {
			return
		}
		mu.Lock()
		switch ad.Status {
		case "running":
			running = append(running, ad.ActivityID)
		case "succeeded":
			finished = append(finished, ad.ActivityID)
		}
		mu.Unlock()
	})
	notifier := proxysdk.NewNotifier(sink.Emit, proxysdk.NewStreamSequencer())
	fakeBin := makeFakeKimiWrapper(t)
	lane := NewACPLane(fakeBin, "0.5.6", nil, os.Getenv, notifier, sink)
	client := acp.NewClient(acp.ClientOptions{BinaryPath: fakeBin, Args: []string{"acp"}, ClientInfo: acp.ClientInfo{Name: "test", Version: "0.5.6"}})
	if _, err := client.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}
	defer func() { _ = client.Stop() }()
	gen := client.ActiveGeneration()
	turn := &acpTurn{
		turnID: "t-r13-acp13", sourceTurnID: "t-r13-acp13",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		activityOpen: make(map[string]string), perms: make(map[string]*acpPendingPerm),
	}
	s := &acpSession{
		id: "kimi-acp-r13-13", streamID: "st-kimi-acp-r13-13", nativeSessionID: "nat-acp-13",
		state: "running", client: client, clientGen: gen, turn: turn,
	}
	lane.mu.Lock()
	lane.sessions[s.id] = s
	lane.byNative[s.nativeSessionID] = s
	lane.mu.Unlock()

	longID := strings.Repeat("L", 513)
	sum := sha256.Sum256([]byte(longID))
	spoofID := "kimi-tc:h:" + hex.EncodeToString(sum[:])

	for _, upd := range []map[string]any{
		{"sessionUpdate": "tool_call", "toolCallId": longID, "title": "Read", "status": "in_progress"},
		{"sessionUpdate": "tool_call", "toolCallId": spoofID, "title": "Read", "status": "in_progress"},
		{"sessionUpdate": "tool_call_update", "toolCallId": longID, "title": "Read", "status": "completed"},
		{"sessionUpdate": "tool_call_update", "toolCallId": spoofID, "title": "Read", "status": "completed"},
	} {
		rawUpd, _ := json.Marshal(upd)
		lane.onSessionUpdate(client, acp.SessionNotification{
			SessionID: s.nativeSessionID,
			Update:    rawUpd,
		})
	}

	mu.Lock()
	defer mu.Unlock()
	if len(running) != 2 || len(finished) != 2 {
		t.Fatalf("R13-P1-3 violation: expected 2 running and 2 succeeded tool updates, got running=%v finished=%v", running, finished)
	}
	if running[0] == running[1] {
		t.Fatalf("R13-P1-3 violation: Kimi ACP tool activity IDs collided: %q", running[0])
	}
	if finished[0] != running[0] || finished[1] != running[1] {
		t.Fatalf("R13-P1-3 violation: Kimi ACP finished IDs %v did not match running IDs %v", finished, running)
	}
}

// TestR13_P1_4_RejectedContentNeverPublishedAsCompleted reproduces Round 13 P1-4 on Kimi Web:
// Streaming "earlier" followed by authoritative "corrected" (via item.ended OR running snapshot
// hydration) MUST fail closed with turn.failed and NEVER emit content.completed carrying "earlier"
// or any non-empty content field, while valid prefix extensions still complete cleanly.
func TestR13_P1_4_RejectedContentNeverPublishedAsCompleted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wantFail bool
		wantText string
		trigger  func(p *Proxy, sess *kimiSession, promptID string)
	}{
		{
			name:     "item_ended_divergence_no_stale_completed",
			wantFail: true,
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "corrected"},
				})
			},
		},
		{
			name:     "hydration_divergence_no_stale_completed",
			wantFail: true,
			trigger: func(p *Proxy, sess *kimiSession, promptID string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "turns", "session_id": sess.nativeSessionID, "agent_id": "main",
					"turns": []any{
						map[string]any{
							"turn_id": "nt-1", "prompt_id": promptID, "status": "running",
							"items": []any{
								map[string]any{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []any{promptID}},
								map[string]any{"item_id": "reply", "type": "assistant_message", "text": "corrected"},
							},
						},
					},
				})
			},
		},
		{
			name:     "valid_prefix_extension_succeeds",
			wantFail: false,
			wantText: "earlier++",
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier++"},
				})
				p.onWebFrame(map[string]any{
					"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"turn": map[string]any{"turn_id": "nt-1", "status": "ended", "outcome": "completed"},
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
			}))
			defer srv.Close()

			var (
				mu             sync.Mutex
				methods        []string
				seqs           []int
				completedTexts []string
			)
			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				mu.Lock()
				defer mu.Unlock()
				methods = append(methods, method)
				switch tp := params.(type) {
				case proxysdk.TurnNotificationParams:
					seqs = append(seqs, tp.Sequence)
					if method == proxysdk.NotifyContentCompleted {
						if cd, ok := tp.Data.(proxysdk.ContentCompletedData); ok && cd.Content != "" {
							completedTexts = append(completedTexts, cd.Content)
						}
					}
				case proxysdk.SessionNotificationParams:
					seqs = append(seqs, tp.Sequence)
				}
			})

			turn := newStubActiveTurn("t-r13-p14-"+tc.name, "p-r13-p14")
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
			p.notifier.TurnStarted(scope)
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
				State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})

			tc.trigger(p, sess, turn.promptID)

			mu.Lock()
			defer mu.Unlock()
			for i, sq := range seqs {
				if sq != i+1 {
					t.Fatalf("R13-P1-4 violation (%s): non-monotonic seqs: %v", tc.name, seqs)
				}
			}
			if tc.wantFail {
				if !slices.Contains(methods, proxysdk.NotifyTurnFailed) || slices.Contains(methods, proxysdk.NotifyTurnCompleted) {
					t.Fatalf("R13-P1-4 violation (%s): expected turn.failed and NO turn.completed, got %v", tc.name, methods)
				}
				if len(completedTexts) != 0 {
					t.Fatalf("R13-P1-4 violation (%s): stale rejected text published in content.completed: %q", tc.name, completedTexts)
				}
			} else {
				if slices.Contains(methods, proxysdk.NotifyTurnFailed) || !slices.Contains(methods, proxysdk.NotifyTurnCompleted) {
					t.Fatalf("R13-P1-4 violation (%s): expected turn.completed, got %v", tc.name, methods)
				}
				if len(completedTexts) != 1 || completedTexts[0] != tc.wantText {
					t.Fatalf("R13-P1-4 violation (%s): expected completed text %q, got %q", tc.name, tc.wantText, completedTexts)
				}
			}
		})
	}
}

// TestR13_P1_5_CrossKindItemMismatchFailsTurnClosed reproduces Round 13 P1-5 on Kimi Web:
// Starting an item with one canonical kind (e.g. assistant_message "reply" with "earlier") and
// later delivering the same item_id as another kind (e.g. tool_call via item.ended or snapshot,
// or reverse tool_call -> assistant_message) MUST fail closed with turn.failed without emitting
// activity.updated or stale completed content.
func TestR13_P1_5_CrossKindItemMismatchFailsTurnClosed(t *testing.T) {
	for _, tc := range []struct {
		name             string
		forbidActivities bool
		forbidDeltas     bool
		trigger          func(p *Proxy, sess *kimiSession, promptID string)
	}{
		{
			name:             "assistant_then_ended_tool_call",
			forbidActivities: true,
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "tool_call", "name": "Shell", "status": "ended", "outcome": "completed"},
				})
			},
		},
		{
			name:             "assistant_then_snapshot_tool_call",
			forbidActivities: true,
			trigger: func(p *Proxy, sess *kimiSession, promptID string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "turns", "session_id": sess.nativeSessionID, "agent_id": "main",
					"turns": []any{
						map[string]any{
							"turn_id": "nt-1", "prompt_id": promptID, "status": "running",
							"items": []any{
								map[string]any{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []any{promptID}},
								map[string]any{"item_id": "reply", "type": "tool_call", "name": "Shell", "status": "running"},
							},
						},
					},
				})
			},
		},
		{
			name:         "tool_call_then_assistant_message",
			forbidDeltas: true,
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "item-x", "type": "tool_call", "name": "Read", "status": "running"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "item-x", "type": "assistant_message", "text": "injected"},
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
			}))
			defer srv.Close()

			var (
				mu             sync.Mutex
				methods        []string
				seqs           []int
				completedTexts []string
			)
			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				mu.Lock()
				defer mu.Unlock()
				methods = append(methods, method)
				switch tp := params.(type) {
				case proxysdk.TurnNotificationParams:
					seqs = append(seqs, tp.Sequence)
					if method == proxysdk.NotifyContentCompleted {
						if cd, ok := tp.Data.(proxysdk.ContentCompletedData); ok && cd.Content != "" {
							completedTexts = append(completedTexts, cd.Content)
						}
					}
				case proxysdk.SessionNotificationParams:
					seqs = append(seqs, tp.Sequence)
				}
			})

			turn := newStubActiveTurn("t-r13-p15-"+tc.name, "p-r13-p15")
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
			p.notifier.TurnStarted(scope)
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
				State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})

			tc.trigger(p, sess, turn.promptID)

			mu.Lock()
			defer mu.Unlock()
			for i, sq := range seqs {
				if sq != i+1 {
					t.Fatalf("R13-P1-5 violation (%s): non-monotonic seqs: %v", tc.name, seqs)
				}
			}
			if !slices.Contains(methods, proxysdk.NotifyTurnFailed) || slices.Contains(methods, proxysdk.NotifyTurnCompleted) {
				t.Fatalf("R13-P1-5 violation (%s): expected turn.failed and NO turn.completed, got %v", tc.name, methods)
			}
			if len(completedTexts) != 0 {
				t.Fatalf("R13-P1-5 violation (%s): stale content published in content.completed: %q", tc.name, completedTexts)
			}
			if tc.forbidActivities && slices.Contains(methods, proxysdk.NotifyActivityUpdated) {
				t.Fatalf("R13-P1-5 violation (%s): unexpected activity.updated emitted on cross-kind mismatch: %v", tc.name, methods)
			}
			if tc.forbidDeltas && slices.Contains(methods, proxysdk.NotifyContentDelta) {
				t.Fatalf("R13-P1-5 violation (%s): unexpected content.delta emitted on cross-kind mismatch: %v", tc.name, methods)
			}
		})
	}
}

// TestR13_P1_6_ACPToolPresentationIncludesCanonicalName reproduces Round 13 P1-6 on Kimi ACP:
// Normal ACP tool_call (toolCallId:"short", title:"Read", status:"in_progress"), oversized tool_call,
// and blank-title tool_call MUST ALL emit presentation.type="tool" with a non-empty presentation.data.name.
func TestR13_P1_6_ACPToolPresentationIncludesCanonicalName(t *testing.T) {
	var (
		mu   sync.Mutex
		acts []proxysdk.ActivityUpdatedData
	)
	sink := newOrderedStreamSink(func(method string, params any) {
		if method != proxysdk.NotifyActivityUpdated {
			return
		}
		if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
			if ad, ok := tp.Data.(proxysdk.ActivityUpdatedData); ok {
				mu.Lock()
				acts = append(acts, ad)
				mu.Unlock()
			}
		}
	})
	notifier := proxysdk.NewNotifier(sink.Emit, proxysdk.NewStreamSequencer())
	fakeBin := makeFakeKimiWrapper(t)
	lane := NewACPLane(fakeBin, "0.5.6", nil, os.Getenv, notifier, sink)
	client := acp.NewClient(acp.ClientOptions{BinaryPath: fakeBin, Args: []string{"acp"}, ClientInfo: acp.ClientInfo{Name: "test", Version: "0.5.6"}})
	if _, err := client.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}
	defer func() { _ = client.Stop() }()
	gen := client.ActiveGeneration()
	turn := &acpTurn{
		turnID: "t-r13-acp16", sourceTurnID: "t-r13-acp16",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		activityOpen: make(map[string]string), perms: make(map[string]*acpPendingPerm),
	}
	s := &acpSession{
		id: "kimi-acp-r13-16", streamID: "st-kimi-acp-r13-16", nativeSessionID: "nat-acp-16",
		state: "running", client: client, clientGen: gen, turn: turn,
	}
	lane.mu.Lock()
	lane.sessions[s.id] = s
	lane.byNative[s.nativeSessionID] = s
	lane.mu.Unlock()

	for _, upd := range []map[string]any{
		{"sessionUpdate": "tool_call", "toolCallId": "short", "title": "Read", "status": "in_progress"},
		{
			"sessionUpdate": "tool_call", "toolCallId": "big", "title": "Read", "status": "in_progress",
			"rawInput": strings.Repeat("X", 2*1024*1024),
		},
		{"sessionUpdate": "tool_call", "toolCallId": "blank", "title": "   ", "status": "in_progress"},
	} {
		rawUpd, _ := json.Marshal(upd)
		lane.onSessionUpdate(client, acp.SessionNotification{
			SessionID: s.nativeSessionID,
			Update:    rawUpd,
		})
	}

	mu.Lock()
	defer mu.Unlock()
	if len(acts) != 3 {
		t.Fatalf("expected 3 activity.updated events, got %d", len(acts))
	}
	wantNames := []string{"Read", "Read", "Tool"}
	for i, ad := range acts {
		if ad.Presentation.Type != "tool" {
			t.Fatalf("R13-P1-6 violation [%d]: expected presentation.type=tool, got %q", i, ad.Presentation.Type)
		}
		dataMap, ok := ad.Presentation.Data.(map[string]any)
		if !ok {
			t.Fatalf("R13-P1-6 violation [%d]: expected presentation.data map, got %T", i, ad.Presentation.Data)
		}
		name, _ := dataMap["name"].(string)
		if name != wantNames[i] {
			t.Fatalf("R13-P1-6 violation [%d]: expected presentation.data.name=%q, got %q (data=%+v)", i, wantNames[i], name, dataMap)
		}
	}
}

// TestR14_P1_1_KimiWebTerminalActivityIDMatchesRunningID reproduces Round 14 P1-1:
// Starting a tool_call in Kimi Web and terminating the turn (completed or failed) without an
// explicit item.ended for the tool MUST close the activity using the EXACT SAME wire activityId
// that was emitted when running (never recomputing a different ID format at cleanup time).
func TestR14_P1_1_KimiWebTerminalActivityIDMatchesRunningID(t *testing.T) {
	for _, tc := range []struct {
		name       string
		outcome    string
		wantTerm   string
		wantStatus string
	}{
		{name: "turn_completed_orphan_tool", outcome: "completed", wantTerm: proxysdk.NotifyTurnCompleted, wantStatus: "cancelled"},
		{name: "turn_failed_orphan_tool", outcome: "failed", wantTerm: proxysdk.NotifyTurnFailed, wantStatus: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
			}))
			defer srv.Close()

			var (
				mu      sync.Mutex
				acts    []proxysdk.ActivityUpdatedData
				methods []string
				seqs    []int
			)
			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				mu.Lock()
				defer mu.Unlock()
				methods = append(methods, method)
				switch tp := params.(type) {
				case proxysdk.TurnNotificationParams:
					seqs = append(seqs, tp.Sequence)
					if method == proxysdk.NotifyActivityUpdated {
						if ad, ok := tp.Data.(proxysdk.ActivityUpdatedData); ok {
							acts = append(acts, ad)
						}
					}
				case proxysdk.SessionNotificationParams:
					seqs = append(seqs, tp.Sequence)
				}
			})

			turn := newStubActiveTurn("t-r14-p11-"+tc.name, "p-r14-p11")
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
			p.notifier.TurnStarted(scope)
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
				State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})

			p.onWebFrame(map[string]any{
				"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
				"item": map[string]any{"item_id": "tc-orphan", "type": "tool_call", "name": "Shell", "status": "running"},
			})
			p.onWebFrame(map[string]any{
				"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
				"turn": map[string]any{"turn_id": "nt-1", "status": "ended", "outcome": tc.outcome},
			})

			mu.Lock()
			defer mu.Unlock()
			if len(acts) != 2 {
				t.Fatalf("R14-P1-1 violation (%s): expected 2 activity.updated events (running + terminal), got %d: %+v", tc.name, len(acts), acts)
			}
			if acts[0].Status != "running" || acts[1].Status != tc.wantStatus {
				t.Fatalf("R14-P1-1 violation (%s): expected statuses [running, %s], got [%s, %s]", tc.name, tc.wantStatus, acts[0].Status, acts[1].Status)
			}
			if acts[0].ActivityID != acts[1].ActivityID {
				t.Fatalf("R14-P1-1 violation (%s): terminal activityId %q did not match running activityId %q", tc.name, acts[1].ActivityID, acts[0].ActivityID)
			}
			if !slices.Contains(methods, tc.wantTerm) {
				t.Fatalf("R14-P1-1 violation (%s): expected %s, got %v", tc.name, tc.wantTerm, methods)
			}
			for i, sq := range seqs {
				if sq != i+1 {
					t.Fatalf("R14-P1-1 violation (%s): non-monotonic seqs: %v", tc.name, seqs)
				}
			}
		})
	}
}

// TestR14_P1_2_NativeInteractionIDCannotAliasWireID reproduces Round 14 P1-2:
// Pending native interaction "A" projects to wire ID wireA. Receiving an upstream ended event
// from another owned tool whose NATIVE interaction_id literally equals wireA MUST NOT resolve "A",
// and a subsequent Host interaction.respond for wireA MUST succeed and POST to native "A".
func TestR14_P1_2_NativeInteractionIDCannotAliasWireID(t *testing.T) {
	var (
		mu          sync.Mutex
		postedPaths []string
		wireA       string
		resolved    []proxysdk.InteractionResolvedData
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/interactions/") {
			mu.Lock()
			postedPaths = append(postedPaths, r.URL.Path)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
	}))
	defer srv.Close()

	p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
		tp, ok := params.(proxysdk.TurnNotificationParams)
		if !ok {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case proxysdk.NotifyInteractionRequested:
			if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
				wireA = id.InteractionID
			}
		case proxysdk.NotifyInteractionResolved:
			if rd, ok := tp.Data.(proxysdk.InteractionResolvedData); ok {
				resolved = append(resolved, rd)
			}
		}
	})

	turn := newStubActiveTurn("t-r14-p12", "p-r14-p12")
	turn.ownedTools["tc-a"] = true
	turn.ownedTools["tc-b"] = true
	p.mu.Lock()
	sess.activeTurn = turn
	sess.state = "running"
	p.mu.Unlock()

	p.onWebFrame(map[string]any{
		"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
		"interaction_id": "A", "tool_call_id": "tc-a", "kind": "approval", "status": "pending",
	})

	mu.Lock()
	gotWireA := wireA
	mu.Unlock()
	if gotWireA == "" || gotWireA == "A" {
		t.Fatalf("expected disjoint wire ID for native 'A', got %q", gotWireA)
	}

	// Deliver an upstream ended event from another owned tool whose NATIVE ID literally equals gotWireA!
	p.onWebFrame(map[string]any{
		"type": "interaction", "session_id": sess.nativeSessionID, "agent_id": "main",
		"interaction_id": gotWireA, "tool_call_id": "tc-b", "kind": "approval", "status": "ended",
	})

	mu.Lock()
	prematureResolved := len(resolved)
	mu.Unlock()
	if prematureResolved != 0 {
		t.Fatalf("R14-P1-2 violation: unrelated native ID matching wireA prematurely resolved A: %+v", resolved)
	}
	p.mu.Lock()
	st := sess.state
	p.mu.Unlock()
	if st != "waiting_interaction" {
		t.Fatalf("R14-P1-2 violation: expected session state waiting_interaction, got %q", st)
	}

	// Legitimate Host response for wireA MUST still succeed and POST to native "A"!
	if _, err := dispatchKimi(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.id, "streamId": sess.streamID, "turnId": turn.turnID,
		"responseId": "resp-r14-a", "interactionId": gotWireA, "actionId": "approved", "values": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("R14-P1-2 violation: legitimate Host response for A was rejected: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(resolved) != 1 || resolved[0].InteractionID != gotWireA || resolved[0].Outcome != "submitted" {
		t.Fatalf("R14-P1-2 violation: expected exactly 1 submitted resolution for %q, got %+v", gotWireA, resolved)
	}
	if len(postedPaths) != 1 || !strings.HasSuffix(postedPaths[0], "/interactions/A") {
		t.Fatalf("R14-P1-2 violation: expected POST to native /interactions/A, got %v", postedPaths)
	}
}

// TestR14_P1_3_ACPInteractionCompactsLosslesslyAndFailsClosed reproduces Round 14 P1-3 on Kimi ACP:
// (a) 300 ACP options with 4,096-byte labels and sole reject_once last MUST preserve ALL 300
//
//	options including reject_once and round-trip the 300th native OptionID cleanly.
//
// (b) An unrepresentable option count (40,000 options > 1 MiB even at minimal floor) MUST fail
//
//	closed cleanly with turn.failed -> session.updated:idle and ZERO interaction.requested.
func TestR14_P1_3_ACPInteractionCompactsLosslesslyAndFailsClosed(t *testing.T) {
	t.Run("300_options_preserves_reject_once", func(t *testing.T) {
		reqCh := make(chan proxysdk.InteractionRequestedData, 1)
		sink := newOrderedStreamSink(func(method string, params any) {
			raw, merr := proxysdk.MarshalCompactJSON(struct {
				JSONRPC string `json:"jsonrpc"`
				Method  string `json:"method"`
				Params  any    `json:"params"`
			}{JSONRPC: proxysdk.JSONRPCVersion, Method: method, Params: params})
			if merr != nil {
				t.Errorf("MarshalCompactJSON: %v", merr)
				return
			}
			if len(raw)+1 > proxysdk.MaxNDJSONLineBytes {
				t.Errorf("R14-P1-3 violation: Kimi ACP frame %s exceeded 16 MiB (%d bytes)", method, len(raw)+1)
			}
			if method == proxysdk.NotifyInteractionRequested {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
						reqCh <- id
					}
				}
			}
		})
		notifier := proxysdk.NewNotifier(sink.Emit, proxysdk.NewStreamSequencer())
		fakeBin := makeFakeKimiWrapper(t)
		lane := NewACPLane(fakeBin, "0.5.6", nil, os.Getenv, notifier, sink)
		client := acp.NewClient(acp.ClientOptions{BinaryPath: fakeBin, Args: []string{"acp"}, ClientInfo: acp.ClientInfo{Name: "test", Version: "0.5.6"}})
		if _, err := client.EnsureStarted(context.Background()); err != nil {
			t.Fatalf("EnsureStarted: %v", err)
		}
		defer func() { _ = client.Stop() }()
		gen := client.ActiveGeneration()
		turn := &acpTurn{
			turnID: "t-r14-acp-300", sourceTurnID: "t-r14-acp-300",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			activityOpen: make(map[string]string), perms: make(map[string]*acpPendingPerm),
		}
		s := &acpSession{
			id: "kimi-acp-r14-300", streamID: "st-kimi-acp-r14-300", nativeSessionID: "nat-acp-300",
			state: "running", client: client, clientGen: gen, turn: turn,
		}
		lane.mu.Lock()
		lane.sessions[s.id] = s
		lane.byNative[s.nativeSessionID] = s
		lane.mu.Unlock()

		opts := make([]acp.PermissionOption, 300)
		for i := 0; i < 299; i++ {
			opts[i] = acp.PermissionOption{
				OptionID: fmt.Sprintf("allow-opt-%03d", i+1),
				Kind:     "allow_once",
				Name:     fmt.Sprintf("Allow-%03d-%s", i+1, strings.Repeat("A", 4096)),
			}
		}
		opts[299] = acp.PermissionOption{
			OptionID: "sole-reject-once",
			Kind:     "reject_once",
			Name:     "Reject-" + strings.Repeat("R", 4096),
		}

		resCh := make(chan acp.PermissionResponse, 1)
		go func() {
			resCh <- lane.onPermissionRequest(client, acp.PermissionRequest{
				SessionID: s.nativeSessionID,
				ToolCall:  map[string]any{"toolCallId": "tc-300", "title": "Shell"},
				Options:   opts,
			})
		}()

		var reqData proxysdk.InteractionRequestedData
		select {
		case reqData = <-reqCh:
		case <-time.After(5 * time.Second):
			t.Fatal("R14-P1-3 violation: timed out waiting for Kimi ACP 300-option interaction.requested")
		}
		if len(reqData.Actions) != 300 {
			t.Fatalf("R14-P1-3 violation: expected ALL 300 Kimi ACP options preserved, got %d", len(reqData.Actions))
		}
		lastAct := reqData.Actions[299]
		if lastAct.Style != "danger" {
			t.Fatalf("R14-P1-3 violation: expected last Kimi ACP action style=danger, got %+v", lastAct)
		}
		if err := lane.RespondInteraction(proxysdk.InteractionRespondParams{
			SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID,
			InteractionID: reqData.InteractionID, ResponseID: "resp-acp-300",
			ActionID: lastAct.ID, Values: map[string]any{},
		}); err != nil {
			t.Fatalf("RespondInteraction: %v", err)
		}
		resp := <-resCh
		if resp.Outcome["outcome"] != "selected" || resp.Outcome["optionId"] != "sole-reject-once" {
			t.Fatalf("R14-P1-3 violation: expected sole-reject-once native OptionID roundtrip, got %+v", resp.Outcome)
		}
	})

	t.Run("impossible_option_count_fails_closed", func(t *testing.T) {
		var (
			mu      sync.Mutex
			methods []string
			seqs    []int
		)
		sink := newOrderedStreamSink(func(method string, params any) {
			mu.Lock()
			defer mu.Unlock()
			methods = append(methods, method)
			switch tp := params.(type) {
			case proxysdk.TurnNotificationParams:
				seqs = append(seqs, tp.Sequence)
			case proxysdk.SessionNotificationParams:
				seqs = append(seqs, tp.Sequence)
			}
		})
		notifier := proxysdk.NewNotifier(sink.Emit, proxysdk.NewStreamSequencer())
		fakeBin := makeFakeKimiWrapper(t)
		lane := NewACPLane(fakeBin, "0.5.6", nil, os.Getenv, notifier, sink)
		client := acp.NewClient(acp.ClientOptions{BinaryPath: fakeBin, Args: []string{"acp"}, ClientInfo: acp.ClientInfo{Name: "test", Version: "0.5.6"}})
		if _, err := client.EnsureStarted(context.Background()); err != nil {
			t.Fatalf("EnsureStarted: %v", err)
		}
		defer func() { _ = client.Stop() }()
		gen := client.ActiveGeneration()
		turn := &acpTurn{
			turnID: "t-r14-acp-fail", sourceTurnID: "t-r14-acp-fail",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			activityOpen: make(map[string]string), perms: make(map[string]*acpPendingPerm),
		}
		s := &acpSession{
			id: "kimi-acp-r14-fail", streamID: "st-kimi-acp-r14-fail", nativeSessionID: "nat-acp-fail",
			state: "running", client: client, clientGen: gen, turn: turn,
		}
		lane.mu.Lock()
		lane.sessions[s.id] = s
		lane.byNative[s.nativeSessionID] = s
		lane.mu.Unlock()

		scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
		notifier.TurnStarted(scope)
		notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})

		opts := make([]acp.PermissionOption, 40000)
		for i := range opts {
			opts[i] = acp.PermissionOption{OptionID: fmt.Sprintf("o-%d", i), Kind: "allow_once", Name: "Allow"}
		}
		resp := lane.onPermissionRequest(client, acp.PermissionRequest{
			SessionID: s.nativeSessionID,
			ToolCall:  map[string]any{"toolCallId": "tc-huge", "title": "Shell"},
			Options:   opts,
		})
		if resp.Outcome["outcome"] != "cancelled" {
			t.Fatalf("R14-P1-3 violation: expected cancelled outcome, got %+v", resp.Outcome)
		}
		mu.Lock()
		defer mu.Unlock()
		if slices.Contains(methods, proxysdk.NotifyInteractionRequested) {
			t.Fatalf("R14-P1-3 violation: unrepresentable Kimi ACP options MUST NOT emit interaction.requested: %v", methods)
		}
		if !slices.Contains(methods, proxysdk.NotifyTurnFailed) || slices.Contains(methods, proxysdk.NotifyTurnCompleted) {
			t.Fatalf("R14-P1-3 violation: expected turn.failed and NO turn.completed, got %v", methods)
		}
		for i, sq := range seqs {
			if sq != i+1 {
				t.Fatalf("R14-P1-3 violation: non-monotonic seqs: %v", seqs)
			}
		}
	})
}

// TestR14_P1_4_MissingCanonicalKindFailsClosedNoStaleCompleted reproduces Round 14 P1-4:
// Streaming assistant item "reply" containing "earlier", then delivering item.ended or a hydrated
// snapshot for "reply" with text "corrected" and omitted/blank type MUST fail closed with turn.failed
// and NEVER publish "earlier" in content.completed or turn.completed.
func TestR14_P1_4_MissingCanonicalKindFailsClosedNoStaleCompleted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger func(p *Proxy, sess *kimiSession, promptID string)
	}{
		{
			name: "live_item_ended_omitted_type",
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "text": "corrected"},
				})
				p.onWebFrame(map[string]any{
					"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"turn": map[string]any{"turn_id": "nt-1", "status": "ended", "outcome": "completed"},
				})
			},
		},
		{
			name: "live_item_ended_blank_type",
			trigger: func(p *Proxy, sess *kimiSession, _ string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "   ", "text": "corrected"},
				})
			},
		},
		{
			name: "hydrated_snapshot_omitted_type",
			trigger: func(p *Proxy, sess *kimiSession, promptID string) {
				p.onWebFrame(map[string]any{
					"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
					"item": map[string]any{"item_id": "reply", "type": "assistant_message", "text": "earlier"},
				})
				p.onWebFrame(map[string]any{
					"type": "turns", "session_id": sess.nativeSessionID, "agent_id": "main",
					"turns": []any{
						map[string]any{
							"turn_id": "nt-1", "status": "ended", "outcome": "completed",
							"items": []any{
								map[string]any{"item_id": "u-1", "type": "user_message", "placement": "opener", "prompt_ids": []any{promptID}},
								map[string]any{"item_id": "reply", "status": "ended", "text": "corrected"},
							},
						},
					},
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{}})
			}))
			defer srv.Close()

			var (
				mu             sync.Mutex
				methods        []string
				seqs           []int
				completedTexts []string
			)
			p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
				mu.Lock()
				defer mu.Unlock()
				methods = append(methods, method)
				switch tp := params.(type) {
				case proxysdk.TurnNotificationParams:
					seqs = append(seqs, tp.Sequence)
					if method == proxysdk.NotifyContentCompleted {
						if cd, ok := tp.Data.(proxysdk.ContentCompletedData); ok && cd.Content != "" {
							completedTexts = append(completedTexts, cd.Content)
						}
					}
				case proxysdk.SessionNotificationParams:
					seqs = append(seqs, tp.Sequence)
				}
			})

			turn := newStubActiveTurn("t-r14-p14-"+tc.name, "p-r14-p14")
			p.mu.Lock()
			sess.activeTurn = turn
			sess.state = "running"
			p.mu.Unlock()

			scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
			p.notifier.TurnStarted(scope)
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}, proxysdk.SessionUpdatedData{
				State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})

			tc.trigger(p, sess, turn.promptID)

			mu.Lock()
			defer mu.Unlock()
			for i, sq := range seqs {
				if sq != i+1 {
					t.Fatalf("R14-P1-4 violation (%s): non-monotonic seqs: %v", tc.name, seqs)
				}
			}
			if !slices.Contains(methods, proxysdk.NotifyTurnFailed) || slices.Contains(methods, proxysdk.NotifyTurnCompleted) {
				t.Fatalf("R14-P1-4 violation (%s): expected turn.failed and NO turn.completed, got %v", tc.name, methods)
			}
			if len(completedTexts) != 0 {
				t.Fatalf("R14-P1-4 violation (%s): stale content published in content.completed: %q", tc.name, completedTexts)
			}
		})
	}
}
