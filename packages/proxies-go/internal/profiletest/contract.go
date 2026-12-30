// Package profiletest drives the same session contract through each offline provider.
package profiletest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type Call func(string, any) (map[string]any, map[string]any)

func Object(v any) map[string]any {
	b, _ := json.Marshal(v)
	var result map[string]any
	_ = json.Unmarshal(b, &result)
	return result
}

func Direct(dispatch func(string, any) (any, error)) Call {
	return func(method string, params any) (map[string]any, map[string]any) {
		result, err := dispatch(method, params)
		if err != nil {
			return nil, Object(err)
		}
		return Object(result), nil
	}
}

const RecordEnv = "GIAN_TEST_PROFILE_DIR"

func Setup(t *testing.T) string {
	dir := t.TempDir()
	t.Setenv(RecordEnv, dir)
	return dir
}

// Record is called only by the fake subprocesses.
func Record(key string, v any) {
	if dir := os.Getenv(RecordEnv); dir != "" {
		b, _ := json.Marshal(v)
		_ = os.WriteFile(filepath.Join(dir, key+".json"), b, 0600)
	}
}

func Read(t *testing.T, key string) map[string]any {
	t.Helper()
	path := filepath.Join(os.Getenv(RecordEnv), key+".json")
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		b, err := os.ReadFile(path)
		var obj map[string]any
		if err == nil && json.Unmarshal(b, &obj) == nil {
			return obj
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("missing fake runtime record: %s", key)
	return nil
}

// Capture a fresh provider launch, excluding only per-attachment identifiers.
type Capture func(session map[string]any) any

func Create(t *testing.T, call Call, tier string, capture Capture) map[string]any {
	t.Helper()
	init, err := call("initialize", map[string]any{"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}}, "host": map[string]any{"name": "test", "version": "0.9.0"}})
	if err != nil {
		t.Fatal(err)
	}
	caps := Object(init["capabilities"])
	if caps["session.toolProfile"] != float64(1) || caps["session.toolProfile.host_only."+tier] != float64(1) {
		t.Fatal(caps)
	}
	dir := t.TempDir()
	params := map[string]any{"sessionId": "legacy", "workspace": map[string]any{"cwd": dir, "roots": []string{dir}}, "config": map[string]any{},
		"hostServices": []map[string]any{{"id": "gian", "protocol": "mcp", "transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8888/mcp"}}}}
	for _, bad := range []any{"other", "", nil, 1, false} {
		params["toolProfile"] = bad
		if _, err := call("session.create", params); err == nil {
			t.Fatalf("accepted invalid profile %v", bad)
		}
	}
	delete(params, "toolProfile")
	legacy, err := call("session.create", params)
	if err != nil {
		t.Fatal(err)
	}
	before, errJSON := json.Marshal(capture(Object(legacy["session"])))
	if errJSON != nil {
		t.Fatal(errJSON)
	}
	params["toolProfile"] = "full"
	full, err := call("session.create", params)
	if err != nil || Object(full["session"])["streamId"] != Object(legacy["session"])["streamId"] || Object(full["session"])["toolProfile"] != nil {
		t.Fatalf("full changed legacy replay: %v %v", full, err)
	}
	params["sessionId"] = "explicit-full"
	fresh, err := call("session.create", params)
	if err != nil {
		t.Fatal(err)
	}
	after, errJSON := json.Marshal(capture(Object(fresh["session"])))
	if errJSON != nil || !bytes.Equal(before, after) {
		t.Fatal("explicit full changed provider launch")
	}
	params["toolProfile"] = "host_only"
	if _, err := call("session.create", params); err == nil {
		t.Fatal("profile changed on replay")
	}
	params["sessionId"] = "isolated"
	params["nativeSession"] = map[string]any{"id": "untrusted"}
	if _, err := call("session.create", params); err == nil {
		t.Fatal("host_only accepted native history")
	}
	delete(params, "nativeSession")
	res, err := call("session.create", params)
	if err != nil {
		t.Fatal(err)
	}
	s := Object(res["session"])
	if s["toolProfile"] != "host_only" {
		t.Fatal(s)
	}
	return s
}

func Turn(t *testing.T, call Call, s map[string]any, text string, config map[string]any) {
	t.Helper()
	_, err := call("turn.start", map[string]any{"sessionId": s["id"], "streamId": s["streamId"], "turnId": text, "input": []map[string]any{{"type": "text", "text": text}}, "config": config})
	if err != nil {
		t.Fatal(err)
	}
}
