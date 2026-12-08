package k8s

import (
	"testing"

	"k8s.io/client-go/rest"
)

func TestApplyClientRateLimit(t *testing.T) {
	cfg := &rest.Config{}
	if err := applyClientRateLimit(cfg); err != nil || cfg.QPS != 50 || cfg.Burst != 100 {
		t.Fatalf("defaults: QPS=%v Burst=%v err=%v, want 50/100", cfg.QPS, cfg.Burst, err)
	}
	t.Setenv("GC_K8S_CLIENT_QPS", "20")
	t.Setenv("GC_K8S_CLIENT_BURST", "40")
	if err := applyClientRateLimit(cfg); err != nil || cfg.QPS != 20 || cfg.Burst != 40 {
		t.Fatalf("override: QPS=%v Burst=%v err=%v, want 20/40", cfg.QPS, cfg.Burst, err)
	}
	t.Setenv("GC_K8S_CLIENT_QPS", "0")
	if err := applyClientRateLimit(cfg); err == nil {
		t.Fatal("QPS=0 accepted, want an error")
	}
}
