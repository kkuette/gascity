package config

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

func TestK8sFSGroupChangePolicyParses(t *testing.T) {
	cfg, err := Parse([]byte(`
[session.k8s]
fs_group = 34567
fs_group_change_policy = "OnRootMismatch"
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Session.K8s.FSGroupChangePolicy; got != "OnRootMismatch" {
		t.Fatalf("FSGroupChangePolicy = %q, want OnRootMismatch", got)
	}
	if err := ValidateK8sFSGroupChangePolicyConfig(cfg, "city.toml"); err != nil {
		t.Fatalf("ValidateK8sFSGroupChangePolicyConfig: %v", err)
	}
}

func TestValidateK8sFSGroupChangePolicy(t *testing.T) {
	for _, valid := range []string{"", "Always", "OnRootMismatch"} {
		if err := ValidateK8sFSGroupChangePolicy(valid, "field"); err != nil {
			t.Errorf("ValidateK8sFSGroupChangePolicy(%q) = %v, want nil", valid, err)
		}
	}
	for _, invalid := range []string{"always", "onrootmismatch", "Never", " Always"} {
		err := ValidateK8sFSGroupChangePolicy(invalid, "GC_K8S_FS_GROUP_CHANGE_POLICY")
		if err == nil ||
			!strings.Contains(err.Error(), "GC_K8S_FS_GROUP_CHANGE_POLICY") ||
			!strings.Contains(err.Error(), invalid) ||
			!strings.Contains(err.Error(), "OnRootMismatch") {
			t.Errorf("ValidateK8sFSGroupChangePolicy(%q) = %v, want an error naming the field, the value, and the valid values", invalid, err)
		}
	}
}

func TestValidateK8sFSGroupChangePolicyAcceptsAbsentSetting(t *testing.T) {
	if err := ValidateK8sFSGroupChangePolicyConfig(&City{}, "city.toml"); err != nil {
		t.Fatalf("unset fs_group_change_policy: %v", err)
	}
	if err := ValidateK8sFSGroupChangePolicyConfig(nil, ""); err != nil {
		t.Fatalf("nil city: %v", err)
	}
}

func TestLoadWithIncludesValidatesK8sFSGroupChangePolicy(t *testing.T) {
	load := func(policy string) error {
		fs := fsys.NewFake()
		fs.Files["/city/city.toml"] = []byte(`
[workspace]
name = "test"

[session.k8s]
fs_group = 34567
fs_group_change_policy = "` + policy + `"

[[agent]]
name = "mayor"
`)
		_, _, err := LoadWithIncludes(fs, "/city/city.toml")
		return err
	}
	for _, valid := range []string{"Always", "OnRootMismatch"} {
		if err := load(valid); err != nil {
			t.Fatalf("valid fs_group_change_policy %q rejected at load: %v", valid, err)
		}
	}
	err := load("Sometimes")
	if err == nil ||
		!strings.Contains(err.Error(), "/city/city.toml") ||
		!strings.Contains(err.Error(), "fs_group_change_policy") ||
		!strings.Contains(err.Error(), "Sometimes") {
		t.Fatalf("load error = %v, want the fs_group_change_policy refusal naming the file and value", err)
	}
}
