package k8s

import "github.com/gastownhall/gascity/internal/runtime"

// MountsCityVolume reports whether mounts (as [ResolveVolumeMounts] returns
// them) put a volume at /workspace, which holds the controller's own city
// directory (see [Provider.cityVolume]). A session pod then reads, under
// /workspace, the files the controller writes into that directory.
//
// It is a declaration-based inference: the provider never reads the cluster,
// so it cannot tell that the claim really is the controller's city volume, only
// that the configuration says so, as everything else keyed on cityVolume does.
// It says nothing about paths outside the city directory (a pack cache, a rig
// kept elsewhere), which the pod does not see.
func MountsCityVolume(mounts []runtime.K8sVolumeMount) bool {
	return hasCityVolume(mounts)
}
