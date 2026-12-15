package k8s

import (
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

func TestMountsCityVolume(t *testing.T) {
	cases := []struct {
		name   string
		mounts []runtime.K8sVolumeMount
		want   bool
	}{
		{"none", nil, false},
		{"city at /workspace", []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/workspace"}}, true},
		{"city among others", []runtime.K8sVolumeMount{{Claim: "d", MountPath: "/data"}, {Claim: "c", MountPath: "/workspace"}}, true},
		{"nested below /workspace", []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/workspace/data"}}, false},
		{"elsewhere", []runtime.K8sVolumeMount{{Claim: "c", MountPath: "/data"}}, false},
	}
	for _, c := range cases {
		if got := MountsCityVolume(c.mounts); got != c.want {
			t.Errorf("%s: MountsCityVolume = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestMountsCityVolumeAgreesWithProvider pins that the declaration cmd/gc
// reads is the one the provider branches on for "city in place".
func TestMountsCityVolumeAgreesWithProvider(t *testing.T) {
	for _, mounts := range [][]runtime.K8sVolumeMount{
		nil,
		{{Claim: "c", MountPath: "/workspace"}},
		{{Claim: "c", MountPath: "/workspace/data"}},
	} {
		p := &Provider{volumeMounts: mounts}
		if got, want := MountsCityVolume(mounts), p.cityVolume(); got != want {
			t.Errorf("mounts %v: MountsCityVolume = %v, Provider.cityVolume = %v", mounts, got, want)
		}
	}
}
