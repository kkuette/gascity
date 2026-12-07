package config

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

func TestK8sVolumeMountsParseAndValidate(t *testing.T) {
	cfg, err := Parse([]byte(`
[session.k8s]
volume_mounts = [
  { claim = "data-example-city-0", mount_path = "/workspace", sub_path = "cities/example-city" },
  { claim = "shared-cache", mount_path = "/cache", read_only = true },
]
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []K8sVolumeMount{
		{Claim: "data-example-city-0", MountPath: "/workspace", SubPath: "cities/example-city"},
		{Claim: "shared-cache", MountPath: "/cache", ReadOnly: true},
	}
	got := cfg.Session.K8s.VolumeMounts
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("VolumeMounts = %#v, want %#v", got, want)
	}
	if err := ValidateK8sVolumeMountsConfig(cfg, "city.toml"); err != nil {
		t.Fatalf("ValidateK8sVolumeMountsConfig: %v", err)
	}
}

func TestValidateK8sVolumeMountsAcceptsAbsentSetting(t *testing.T) {
	if err := ValidateK8sVolumeMountsConfig(&City{}, "city.toml"); err != nil {
		t.Fatalf("absent volume_mounts: %v", err)
	}
	if err := ValidateK8sVolumeMountsConfig(nil, ""); err != nil {
		t.Fatalf("nil city: %v", err)
	}
}

func TestValidateK8sVolumeMountsRejectsMalformedEntries(t *testing.T) {
	tests := []struct {
		name string
		k8s  K8sConfig
		want string
	}{
		{"blank claim", K8sConfig{VolumeMounts: []K8sVolumeMount{{MountPath: "/data"}}}, "non-blank"},
		{"blank mount path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c"}}}, "non-blank"},
		{"invalid claim name", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "Bad_Claim", MountPath: "/data"}}}, "PersistentVolumeClaim name"},
		{"relative mount path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "data"}}}, "absolute"},
		{"unclean mount path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/data/"}}}, "clean path"},
		{"dot-dot mount path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/data/../etc"}}}, "clean path"},
		{"container root", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/"}}}, "container root"},
		{"duplicate mount path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "a", MountPath: "/data"}, {Claim: "b", MountPath: "/data"}}}, "duplicated"},
		{"staging path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/city-stage"}}}, "/city-stage"},
		{"under staging path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/city-stage/x"}}}, "/city-stage"},
		{"default secret mount", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/tmp/claude-secret"}}}, "Secret mount"},
		{"under default secret mount", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/tmp/claude-secret/x"}}}, "Secret mount"},
		{"configured secret mount", K8sConfig{
			SecretMounts: []K8sSecretMount{{Secret: "s", MountPath: "/run/service"}},
			VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/run/service"}},
		}, "Secret mount"},
		{"over configured secret mount", K8sConfig{
			SecretMounts: []K8sSecretMount{{Secret: "s", MountPath: "/run/service"}},
			VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/run"}},
		}, "Secret mount"},
		{"absolute sub path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/data", SubPath: "/abs"}}}, "relative"},
		{"dot-dot sub path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/data", SubPath: "a/../b"}}}, ".."},
		{"leading dot-dot sub path", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/data", SubPath: ".."}}}, ".."},
		{"read-only city", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/workspace", ReadOnly: true}}}, "read_only"},
		{"read-only inside city", K8sConfig{VolumeMounts: []K8sVolumeMount{{Claim: "c", MountPath: "/workspace/rigs/x", ReadOnly: true}}}, "read_only"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateK8sVolumeMountsConfig(&City{Session: SessionConfig{K8s: tt.k8s}}, "city.toml")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validation error = %v, want text %q", err, tt.want)
			}
			if !strings.Contains(err.Error(), "city.toml: [session.k8s].volume_mounts[") {
				t.Fatalf("validation error = %q, want it to name the source and the entry", err)
			}
		})
	}
}

func TestValidateK8sVolumeMountsAcceptsNeighborPaths(t *testing.T) {
	// Siblings that share a name prefix with a reserved or configured path do
	// not overlap it, and a path outside /workspace may be read-only.
	cfg := &City{Session: SessionConfig{K8s: K8sConfig{
		SecretMounts: []K8sSecretMount{{Secret: "s", MountPath: "/run/service"}},
		VolumeMounts: []K8sVolumeMount{
			{Claim: "a", MountPath: "/run/service-data"},
			{Claim: "b", MountPath: "/city-stage-old"},
			{Claim: "c", MountPath: "/workspace-cache", ReadOnly: true},
			{Claim: "d", MountPath: "/workspace/rigs/x", SubPath: "rigs/x"},
		},
	}}}
	if err := ValidateK8sVolumeMountsConfig(cfg, "city.toml"); err != nil {
		t.Fatalf("ValidateK8sVolumeMountsConfig: %v", err)
	}
}

func TestValidateK8sVolumeMountsFieldNamesTheEnvironmentVariable(t *testing.T) {
	err := ValidateK8sVolumeMounts([]K8sVolumeMount{{Claim: "c", MountPath: "data"}}, nil, "GC_K8S_VOLUME_MOUNTS")
	if err == nil || !strings.HasPrefix(err.Error(), "GC_K8S_VOLUME_MOUNTS[0].mount_path") {
		t.Fatalf("error = %v, want it to start with GC_K8S_VOLUME_MOUNTS[0].mount_path", err)
	}
}

func TestLoadWithIncludesValidatesK8sVolumeMounts(t *testing.T) {
	load := func(volumeMounts string) error {
		fs := fsys.NewFake()
		fs.Files["/city/city.toml"] = []byte(`
[workspace]
name = "test"

[session.k8s]
volume_mounts = [` + volumeMounts + `]

[[agent]]
name = "mayor"
`)
		_, _, err := LoadWithIncludes(fs, "/city/city.toml")
		return err
	}
	if err := load(`{ claim = "data", mount_path = "/workspace", sub_path = "cities/test" }`); err != nil {
		t.Fatalf("valid volume_mounts rejected at load: %v", err)
	}
	err := load(`{ claim = "data", mount_path = "relative" }`)
	if err == nil || !strings.Contains(err.Error(), "volume_mounts[0].mount_path") {
		t.Fatalf("load error = %v, want the volume_mounts[0].mount_path refusal", err)
	}
}
