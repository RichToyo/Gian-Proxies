package kimi

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestQuotaHTTPFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"rate limited", 429, "<html>slow down</html>", "rate_limited"},
		{"stall after throttling", 429, "", "rate_limited"},
		{"failed success envelope", 503, `{"code":0,"data":{"managed_provider":{"status":"authenticated","name":"managed:kimi-code"}}}`, "unavailable"},
		{"null auth", 200, `{"code":0,"data":null}`, "invalid_response"},
		{"deadline", 200, "", "timeout"},
		{"gateway", 502, "<html>bad gateway</html>", "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/auth" {
					fmt.Fprint(w, `{"code":0,"data":{}}`)
					return
				}
				w.WriteHeader(tc.status)
				if tc.body == "" {
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			web := NewWebRuntime("", nil, nil, nil, nil, nil)
			web.endpoint = &WebEndpoint{BaseURL: srv.URL, Token: "test"}
			web.ws = &wsClient{}
			timeout := time.Second
			if tc.name == "deadline" {
				timeout = 50 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			home := t.TempDir()
			got := ReadOfficialQuota(ctx, web, func(string) string { return home }, proxysdk.QuotaReadParams{IdentityNonce: strings.Repeat("0", 64)})
			code := ""
			if got.Error != nil {
				code = *got.Error
			}
			if got.Status != "error" || code != tc.want || len(got.Windows)+len(got.Balances) != 0 {
				t.Fatalf("expected empty error %s, got status %s, error %q", tc.want, got.Status, code)
			}
		})
	}
}

func TestModelRequestRejectsRedirect(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		fmt.Fprint(w, `{"code":0,"data":{"items":[]}}`)
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	web := NewWebRuntime("", nil, nil, nil, nil, nil)
	_, err := web.requestWithEndpoint(t.Context(), WebEndpoint{BaseURL: srv.URL, Token: "test"}, http.MethodGet, "/api/v1/models", nil, nil, time.Second)
	if reached.Load() || err == nil {
		t.Fatal("followed or accepted a model catalog redirect")
	}
}

func TestQuotaMalformedFields(t *testing.T) {
	for name, quota := range map[string]any{
		"NaN":              map[string]any{"usages": map[string]any{"limit5h": map[string]any{"usedRatio": math.NaN()}}},
		"negative reset":   map[string]any{"usages": map[string]any{"limit5h": map[string]any{"usedRatio": 0.5, "resetAt": "1969-12-31T23:59:59Z"}}},
		"invalid currency": map[string]any{"extraUsage": map[string]any{"currency": "usd", "balanceCents": 123.0}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, code := NormalizeKimiOfficialQuota(map[string]any{"kind": "ok", "quota": quota})
			if code != "invalid_response" {
				t.Fatal("accepted invalid quota")
			}
		})
	}
}
