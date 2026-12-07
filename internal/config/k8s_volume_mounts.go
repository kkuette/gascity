package config

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// K8sWorkspaceMountPath is where session pods see the city root. A volume
// mounted exactly here holds the city, so the provider skips copying it.
const K8sWorkspaceMountPath = "/workspace"

// k8sStageMountPath is the staging init container's view of the city volume;
// Gas City owns it, so no PersistentVolumeClaim may land on or under it.
const k8sStageMountPath = "/city-stage"

// K8sDefaultSecretMountPath is where the default Secret mount lands when
// [session.k8s] secret_mounts is empty.
const K8sDefaultSecretMountPath = "/tmp/claude-secret"

var k8sClaimNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// K8sMountPathsOverlap reports whether two clean absolute mount paths are the
// same or one contains the other.
func K8sMountPathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// K8sPathUnderWorkspace reports whether a clean mount path is the workspace
// root or inside it.
func K8sPathUnderWorkspace(p string) bool {
	return p == K8sWorkspaceMountPath || strings.HasPrefix(p, K8sWorkspaceMountPath+"/")
}

// ValidateK8sVolumeMounts validates PersistentVolumeClaim mounts without
// reading anything from the cluster. field names the setting in errors, such
// as "[session.k8s].volume_mounts" or "GC_K8S_VOLUME_MOUNTS". secretMountPaths
// are the paths Secrets are mounted at, which a volume may not overlap.
//
// A mount at /workspace holds the city and a mount below it holds part of the
// city, and Gas City writes there while it prepares the pod, so none of them
// may be read-only.
func ValidateK8sVolumeMounts(mounts []K8sVolumeMount, secretMountPaths []string, field string) error {
	seen := make(map[string]struct{}, len(mounts))
	for i, item := range mounts {
		at := fmt.Sprintf("%s[%d]", field, i)
		if strings.TrimSpace(item.Claim) == "" || strings.TrimSpace(item.MountPath) == "" {
			return fmt.Errorf("%s requires non-blank claim and mount_path", at)
		}
		if len(item.Claim) > 253 || !k8sClaimNamePattern.MatchString(item.Claim) {
			return fmt.Errorf("%s.claim %q is not a valid PersistentVolumeClaim name", at, item.Claim)
		}
		if !path.IsAbs(item.MountPath) {
			return fmt.Errorf("%s.mount_path %q must be absolute", at, item.MountPath)
		}
		if path.Clean(item.MountPath) != item.MountPath {
			return fmt.Errorf("%s.mount_path %q must be a clean path (no trailing slash, \".\" or \"..\")", at, item.MountPath)
		}
		if item.MountPath == "/" {
			return fmt.Errorf("%s.mount_path must not be the container root", at)
		}
		if K8sMountPathsOverlap(item.MountPath, k8sStageMountPath) {
			return fmt.Errorf("%s.mount_path %q overlaps %s, which Gas City uses to stage the city", at, item.MountPath, k8sStageMountPath)
		}
		if _, exists := seen[item.MountPath]; exists {
			return fmt.Errorf("%s.mount_path %q is duplicated", at, item.MountPath)
		}
		seen[item.MountPath] = struct{}{}
		for _, secretPath := range secretMountPaths {
			if K8sMountPathsOverlap(item.MountPath, path.Clean(secretPath)) {
				return fmt.Errorf("%s.mount_path %q overlaps the Secret mount at %q", at, item.MountPath, secretPath)
			}
		}
		if item.SubPath != "" {
			if strings.TrimSpace(item.SubPath) == "" || path.IsAbs(item.SubPath) {
				return fmt.Errorf("%s.sub_path %q must be a relative path", at, item.SubPath)
			}
			for _, part := range strings.Split(item.SubPath, "/") {
				if part == ".." {
					return fmt.Errorf("%s.sub_path %q must not contain \"..\"", at, item.SubPath)
				}
			}
		}
		if item.ReadOnly && K8sPathUnderWorkspace(item.MountPath) {
			return fmt.Errorf("%s.mount_path %q is the city or inside it, where Gas City writes while it prepares the pod; read_only is not supported there", at, item.MountPath)
		}
	}
	return nil
}

// K8sSecretMountPaths returns the paths the Secret mounts of cfg land on,
// including the default mount when none are configured.
func K8sSecretMountPaths(cfg K8sConfig) []string {
	if len(cfg.SecretMounts) == 0 {
		return []string{K8sDefaultSecretMountPath}
	}
	paths := make([]string, 0, len(cfg.SecretMounts))
	for _, item := range cfg.SecretMounts {
		paths = append(paths, item.MountPath)
	}
	return paths
}

// ValidateK8sVolumeMountsConfig validates [session.k8s] volume_mounts. It runs
// at configuration load, after secret_mounts is validated. GC_K8S_VOLUME_MOUNTS
// is validated by the provider when it replaces this list.
func ValidateK8sVolumeMountsConfig(cfg *City, source string) error {
	if cfg == nil {
		return nil
	}
	field := "[session.k8s].volume_mounts"
	if source != "" {
		field = source + ": " + field
	}
	return ValidateK8sVolumeMounts(cfg.Session.K8s.VolumeMounts, K8sSecretMountPaths(cfg.Session.K8s), field)
}
