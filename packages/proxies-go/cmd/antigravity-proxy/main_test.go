package main

import (
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/antigravity"
)

func TestBuildProxyQualificationSubscriptionOnly(t *testing.T) {
	if q := buildProxyQualification(func(string) string { return "" }); q != nil {
		t.Fatalf("expected nil override when subscription-only env is unset, got %+v", q)
	}
	q := buildProxyQualification(func(k string) string {
		if k == "GIAN_AGY_SUBSCRIPTION_ONLY" {
			return "1"
		}
		return ""
	})
	if q == nil {
		t.Fatal("expected restricted QualificationConfig when GIAN_AGY_SUBSCRIPTION_ONLY=1")
	}
	if len(q.RelayBuilds) != 1 || q.RelayBuilds[0].SHA256 != antigravity.DefaultSubscriptionOnlyBuild.SHA256 {
		t.Fatalf("expected RelayBuilds restricted strictly to DefaultSubscriptionOnlyBuild, got %+v", q.RelayBuilds)
	}
	qStrict := buildProxyQualification(func(k string) string {
		if k == antigravity.StrictSHA256Env {
			return "1"
		}
		return ""
	})
	if qStrict == nil || !qStrict.StrictSHA256 {
		t.Fatalf("expected StrictSHA256=true when %s=1, got %+v", antigravity.StrictSHA256Env, qStrict)
	}
}
