package config

import "fmt"

// K8sFSGroupChangePolicies lists the values accepted for
// [session.k8s] fs_group_change_policy and GC_K8S_FS_GROUP_CHANGE_POLICY.
var K8sFSGroupChangePolicies = []string{"Always", "OnRootMismatch"}

// ValidateK8sFSGroupChangePolicy reports whether policy is empty (unset) or one
// of the Kubernetes fsGroupChangePolicy values. field names the setting in the
// error.
func ValidateK8sFSGroupChangePolicy(policy, field string) error {
	if policy == "" {
		return nil
	}
	for _, valid := range K8sFSGroupChangePolicies {
		if policy == valid {
			return nil
		}
	}
	return fmt.Errorf("%s %q is not valid: use %q or %q", field, policy, K8sFSGroupChangePolicies[0], K8sFSGroupChangePolicies[1])
}

// ValidateK8sFSGroupChangePolicyConfig validates [session.k8s]
// fs_group_change_policy. It runs at configuration load.
// GC_K8S_FS_GROUP_CHANGE_POLICY is validated by the provider when it overrides
// this value.
func ValidateK8sFSGroupChangePolicyConfig(cfg *City, source string) error {
	if cfg == nil {
		return nil
	}
	field := "[session.k8s].fs_group_change_policy"
	if source != "" {
		field = source + ": " + field
	}
	return ValidateK8sFSGroupChangePolicy(cfg.Session.K8s.FSGroupChangePolicy, field)
}
