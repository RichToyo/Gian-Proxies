package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestEffortForwardedToCodex(t *testing.T) {
	const model = "gpt-6.3-astra"
	tiers := []string{"ultra", "max", "none", "xhigh", "Future-Tier.v2"}
	for i, tier := range append(tiers, "inherited") {
		t.Run(tier, func(t *testing.T) {
			record := filepath.Join(t.TempDir(), "calls.jsonl")
			script := writeCustomFakeCodexScript(t, `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) result='{}' ;;
    *'"method":"model/list"'*) result='{"data":[{"id":"gpt-6.3-astra","supportedReasoningEfforts":["high"]}]}' ;;
    *'"method":"skills/list"'*) result='{"data":[]}' ;;
    *'"method":"thread/start"'*) result='{"thread":{"id":"thread-1"}}' ;;
    *'"method":"turn/start"'*) result='{"turn":{"id":"turn-1"}}' ;;
    *) continue ;;
  esac
  printf '%s\n' "$line" >> "`+record+`"
  printf '{"id":%s,"result":%s}\n' "$id" "$result"
done
`)
			p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: func(string, any) {}})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			initStage2AProxy(t, p)
			sess := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "s", "workspace": map[string]any{"cwd": t.TempDir()},
				"config": proxysdk.ConfigMap{"model": model, "effort": " " + tier + " "},
			}).(proxysdk.SessionResult)

			// A stale model/list must not veto an explicit turn override.
			mustCallProxy(t, p, proxysdk.MethodCatalogList, map[string]any{})
			override := tiers[(i+1)%len(tiers)]
			turnConfig := proxysdk.ConfigMap{"model": model, "effort": " " + override + " "}
			if tier == "inherited" {
				delete(turnConfig, "effort")
				override = tier
			}
			mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "s", "streamId": sess.Session.StreamID, "turnId": "turn-1",
				"input":  []map[string]any{{"type": "text", "text": "test"}},
				"config": turnConfig,
			})

			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			var threadEffort, turnEffort any
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var call struct {
					Method string
					Params struct {
						Config proxysdk.ConfigMap
						Effort string
					}
				}
				if err := json.Unmarshal([]byte(line), &call); err != nil {
					t.Fatal(err)
				}
				switch call.Method {
				case "thread/start":
					threadEffort = call.Params.Config["model_reasoning_effort"]
				case "turn/start":
					turnEffort = call.Params.Effort
				}
			}
			if threadEffort != tier || turnEffort != override {
				t.Fatalf("thread effort = %v, turn effort = %v; want %q, %q", threadEffort, turnEffort, tier, override)
			}
		})
	}
}

func TestEffortInputHygiene(t *testing.T) {
	p := &Proxy{}
	for _, bad := range []any{"", "   ", "bad\x00tier", "bad\ntier", "max\t", "\x7f", strings.Repeat("a", 129), 42, true} {
		cfg := proxysdk.ConfigMap{"effort": bad}
		_, err := p.validateSessionConfig(cfg)
		assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)
		_, _, err = p.validateTurnConfig(cfg)
		assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)
	}
	for _, opts := range [][]proxysdk.ConfigOption{nil, defaultCatalogOptions()} {
		p.advertisedOptions = opts
		want := strings.Repeat("a", 128)
		cfg, resolved, err := p.validateTurnConfig(proxysdk.ConfigMap{"effort": " " + want + " "})
		if err != nil || cfg["effort"] != want || resolved["effort"] != want {
			t.Fatalf("effort without advertised choices: %v, %v, %v", cfg, resolved, err)
		}
	}
}

func TestEffortValidationPreservesCatalog(t *testing.T) {
	p := &Proxy{advertisedOptions: []proxysdk.ConfigOption{
		{ID: "effort", Binding: "turn", Control: "select", DefaultValue: "high", Choices: []proxysdk.ConfigChoice{{Value: "high"}}},
	}}
	_, err := p.validateSessionConfig(proxysdk.ConfigMap{"effort": "ultra"})
	assertDomainErrCode(t, err, proxysdk.DomainConfigBindingInvalid)
	_, _, err = p.validateTurnConfig(proxysdk.ConfigMap{"effort": "bad\nvalue"})
	assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)
	_, resolved, err := p.validateTurnConfig(nil)
	if err != nil || resolved["effort"] != "high" || p.advertisedOptions[0].Control != "select" {
		t.Fatalf("changed catalog or defaults: %+v, %v, %v", p.advertisedOptions, resolved, err)
	}
}
