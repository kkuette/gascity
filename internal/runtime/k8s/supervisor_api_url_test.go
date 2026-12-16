package k8s

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/gastownhall/gascity/internal/runtime"
)

const (
	testSupervisorAPIURL = "http://supervisor.test:8372"
	apiURLEnvName        = "GC_REMOTE_STAGE_API_URL"
)

func supervisorPodConfig(city string, extra map[string]string) runtime.Config {
	env := map[string]string{"GC_AGENT": "mayor", "GC_CITY": city}
	for k, v := range extra {
		env[k] = v
	}
	return runtime.Config{Command: "claude", WorkDir: city, Env: env}
}

func marshalPod(t *testing.T, pod *corev1.Pod) string {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestBuildPodPublishesTheSupervisorAPIURL: the whole serialized pod carries
// the variable and its literal value when the address is set, and not even the
// name when it is not.
func TestBuildPodPublishesTheSupervisorAPIURL(t *testing.T) {
	city := absentHostPath(t, "city")
	for _, prebaked := range []bool{false, true} {
		p := newProviderWithOps(newFakeK8sOps())
		p.cityName = "pod-city"
		p.prebaked = prebaked
		p.supervisorAPIURL = testSupervisorAPIURL
		pod, err := buildPod("gc-sess-a", supervisorPodConfig(city, nil), p)
		if err != nil {
			t.Fatal(err)
		}
		var got *corev1.EnvVar
		for i, e := range pod.Spec.Containers[0].Env {
			if e.Name == apiURLEnvName {
				got = &pod.Spec.Containers[0].Env[i]
			}
		}
		if got == nil {
			t.Fatalf("prebaked=%v: no %s among the agent container's env", prebaked, apiURLEnvName)
		}
		if got.Value != testSupervisorAPIURL || got.ValueFrom != nil {
			t.Errorf("prebaked=%v: %s = %+v, want the literal value %q", prebaked, apiURLEnvName, got, testSupervisorAPIURL)
		}
		if !strings.Contains(marshalPod(t, pod), testSupervisorAPIURL) {
			t.Errorf("prebaked=%v: the marshaled pod lacks the address", prebaked)
		}
	}
}

func TestBuildPodWithoutTheKeyNamesNoSupervisorAPIURL(t *testing.T) {
	city := absentHostPath(t, "city")
	for _, prebaked := range []bool{false, true} {
		p := newProviderWithOps(newFakeK8sOps())
		p.cityName = "pod-city"
		p.prebaked = prebaked
		pod, err := buildPod("gc-sess-a", supervisorPodConfig(city, nil), p)
		if err != nil {
			t.Fatal(err)
		}
		if raw := marshalPod(t, pod); strings.Contains(raw, apiURLEnvName) || strings.Contains(raw, "API_URL") {
			t.Errorf("prebaked=%v: the marshaled pod names the variable without the key", prebaked)
		}
	}
}

// TestBuildPodPublishesNoSupervisorAPIURLWithoutAControllerCity: the address
// rides with the remote-stage identity and is never set without it.
func TestBuildPodPublishesNoSupervisorAPIURLWithoutAControllerCity(t *testing.T) {
	p := newProviderWithOps(newFakeK8sOps())
	p.supervisorAPIURL = testSupervisorAPIURL
	pod, err := buildPod("gc-sess-a", runtime.Config{Command: "claude", Env: map[string]string{"GC_AGENT": "mayor"}}, p)
	if err != nil {
		t.Fatal(err)
	}
	if raw := marshalPod(t, pod); strings.Contains(raw, apiURLEnvName) || strings.Contains(raw, testSupervisorAPIURL) {
		t.Error("a pod without a controller city carries the supervisor address")
	}
}

// TestLinuxUsernameAgentCarriesTheSupervisorAPIURL: su - clears the pod's
// environment, so the launch re-exports the address with the remote-stage pair.
func TestLinuxUsernameAgentCarriesTheSupervisorAPIURL(t *testing.T) {
	city := absentHostPath(t, "city")
	exports := suRemoteStageExports("pod-city", city, testSupervisorAPIURL)
	if want := "export " + apiURLEnvName + "='" + testSupervisorAPIURL + "'; "; !strings.Contains(exports, want) {
		t.Errorf("su exports %q lack %q", exports, want)
	}
	if got := suRemoteStageExports("pod-city", city, ""); strings.Contains(got, "API_URL") {
		t.Errorf("su exports without the key name the variable: %q", got)
	}
	p := newProviderWithOps(newFakeK8sOps())
	p.cityName = "pod-city"
	p.supervisorAPIURL = testSupervisorAPIURL
	pod, err := buildPod("gc-sess-a", supervisorPodConfig(city, map[string]string{"LINUX_USERNAME": "alice"}), p)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(pod.Spec.Containers[0].Args, "\n"); !strings.Contains(got, "export "+apiURLEnvName+"=") {
		t.Errorf("the dynamic-user launch does not re-export %s", apiURLEnvName)
	}
}

// TestInitCityInPodKeepsTheSupervisorAPIURLOnlyWithTheKey: the cleared-env
// `gc init` carries the variable when an address is published, and the command
// does not name it otherwise.
func TestInitCityInPodKeepsTheSupervisorAPIURLOnlyWithTheKey(t *testing.T) {
	for _, tc := range []struct {
		name, apiURL string
		want         bool
	}{
		{"with the key", testSupervisorAPIURL, true},
		{"without the key", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeK8sOps()
			if err := initCityInPod(context.Background(), fake, "gc-sess-a", absentHostPath(t, "city"), "", nil, tc.apiURL); err != nil {
				t.Fatalf("initCityInPod: %v", err)
			}
			var launcher string
			for _, call := range fake.calls {
				if call.method == "execInPod" && len(call.cmd) >= 4 && call.cmd[0] == "sh" && call.cmd[3] == "gc" {
					launcher = call.cmd[2]
				}
			}
			if launcher == "" {
				t.Fatal("gc init command was not issued")
			}
			has := strings.Contains(launcher, apiURLEnvName+`="$`+apiURLEnvName+`"`)
			if has != tc.want {
				t.Errorf("launcher %q: names the variable = %v, want %v", launcher, has, tc.want)
			}
			if !tc.want && strings.Contains(launcher, "API_URL") {
				t.Errorf("launcher names the variable without the key: %q", launcher)
			}
		})
	}
}

func TestResolveSupervisorAPIURL(t *testing.T) {
	t.Setenv("GC_K8S_API_URL", "")
	if got, err := resolveSupervisorAPIURL(""); err != nil || got != "" {
		t.Fatalf("nothing set = %q, %v, want empty and no error", got, err)
	}
	if got, err := resolveSupervisorAPIURL(" http://supervisor.test:8372/ "); err != nil || got != testSupervisorAPIURL {
		t.Fatalf("configured = %q, %v, want %q (trimmed, no trailing slash)", got, err, testSupervisorAPIURL)
	}
	t.Setenv("GC_K8S_API_URL", "https://other.test")
	if got, err := resolveSupervisorAPIURL(testSupervisorAPIURL); err != nil || got != "https://other.test" {
		t.Fatalf("environment over configured = %q, %v, want the environment's value", got, err)
	}
	t.Setenv("GC_K8S_API_URL", "   ")
	if got, err := resolveSupervisorAPIURL(testSupervisorAPIURL); err != nil || got != testSupervisorAPIURL {
		t.Fatalf("blank environment = %q, %v, want the configured value", got, err)
	}
}

func TestResolveSupervisorAPIURLRefusesWithoutEchoingTheValue(t *testing.T) {
	for _, tc := range []struct{ name, bad string }{
		{"scheme", "ftp://supervisor.test"},
		{"credentials", "http://user-x:pw-secret@supervisor.test"},
		{"path", "http://supervisor.test/v0"},
		{"query", "http://supervisor.test?x=1"},
	} {
		t.Run(tc.name+"/configured", func(t *testing.T) {
			t.Setenv("GC_K8S_API_URL", "")
			_, err := resolveSupervisorAPIURL(tc.bad)
			if err == nil || !strings.Contains(err.Error(), "session.k8s.api_url") {
				t.Fatalf("error = %v, want a refusal naming session.k8s.api_url", err)
			}
			for _, leak := range []string{"user-x", "pw-secret", "supervisor.test"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error %q echoes %q", err, leak)
				}
			}
		})
		t.Run(tc.name+"/environment", func(t *testing.T) {
			t.Setenv("GC_K8S_API_URL", tc.bad)
			_, err := resolveSupervisorAPIURL("")
			if err == nil || !strings.Contains(err.Error(), "GC_K8S_API_URL") {
				t.Fatalf("error = %v, want a refusal naming GC_K8S_API_URL", err)
			}
		})
	}
}

func fixtureKubeconfig(t *testing.T) {
	t.Helper()
	kubeconfig := "apiVersion: v1\nkind: Config\nclusters:\n- name: fixture\n  cluster:\n    server: https://k8s-fixture.invalid\ncontexts:\n- name: context-a\n  context:\n    cluster: fixture\ncurrent-context: context-a\n"
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(kubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("GC_K8S_CONTEXT", "context-a")
	clearSchedulingEnv(t)
	clearDoltAndCityEnv(t)
}

// TestNewSeamBackedWithConfigResolvesTheSupervisorAPIURL: the option carries
// the configured address, GC_K8S_API_URL wins over it, and a bad value fails
// the construction.
func TestNewSeamBackedWithConfigResolvesTheSupervisorAPIURL(t *testing.T) {
	fixtureKubeconfig(t)
	build := func(opts ...Option) (*Provider, error) {
		wrapped, err := NewSeamBackedWithConfig(PodSecurityConfig{}, nil, nil, nil, opts...)
		if err != nil {
			return nil, err
		}
		return wrapped.(*seamBackedProvider).raw, nil
	}

	t.Setenv("GC_K8S_API_URL", "")
	p, err := build(WithCityName("pod-city"))
	if err != nil || p.supervisorAPIURL != "" {
		t.Fatalf("without the key: %q, %v, want no address", p.supervisorAPIURL, err)
	}
	if p, err = build(WithSupervisorAPIURL(testSupervisorAPIURL)); err != nil || p.supervisorAPIURL != testSupervisorAPIURL {
		t.Fatalf("configured: %v, %v, want %q", p, err, testSupervisorAPIURL)
	}
	t.Setenv("GC_K8S_API_URL", "https://other.test")
	if p, err = build(WithSupervisorAPIURL(testSupervisorAPIURL)); err != nil || p.supervisorAPIURL != "https://other.test" {
		t.Fatalf("environment over configured: %v, %v", p, err)
	}
	t.Setenv("GC_K8S_API_URL", "")
	_, err = build(WithSupervisorAPIURL("http://user-x:pw-secret@supervisor.test"))
	if err == nil || !strings.Contains(err.Error(), "session.k8s.api_url") || strings.Contains(err.Error(), "pw-secret") {
		t.Fatalf("bad configured value: error = %v, want a refusal that does not echo the value", err)
	}
	t.Setenv("GC_K8S_API_URL", "http://supervisor.test/v0")
	if _, err = NewProvider(); err == nil || !strings.Contains(err.Error(), "GC_K8S_API_URL") {
		t.Fatalf("bad environment value on NewProvider: error = %v, want a refusal naming GC_K8S_API_URL", err)
	}
}
