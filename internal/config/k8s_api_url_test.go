package config

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

func TestK8sAPIURLParses(t *testing.T) {
	cfg, err := Parse([]byte(`
[session.k8s]
api_url = "http://supervisor.test:8372"
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Session.K8s.APIURL; got != "http://supervisor.test:8372" {
		t.Fatalf("APIURL = %q, want http://supervisor.test:8372", got)
	}
	if err := ValidateK8sAPIURLConfig(cfg, "city.toml"); err != nil {
		t.Fatalf("ValidateK8sAPIURLConfig: %v", err)
	}
}

func TestValidateK8sAPIURLAccepts(t *testing.T) {
	for _, valid := range []string{
		"",
		"http://supervisor.test",
		"http://supervisor.test/",
		"http://supervisor.test:8372",
		"https://supervisor.test",
		"https://supervisor.test:8443/",
		"http://127.0.0.1:8372",
		"http://[::1]:8372",
		"http://supervisor.svc.cluster.test:8372",
	} {
		if err := ValidateK8sAPIURL(valid, "field"); err != nil {
			t.Errorf("ValidateK8sAPIURL(%q) = %v, want nil", valid, err)
		}
	}
}

func TestValidateK8sAPIURLRefusesWithoutEchoingTheValue(t *testing.T) {
	for _, tc := range []struct {
		name, raw, rule string
	}{
		{"scheme", "ftp://supervisor.test", "http or https"},
		{"no scheme", "supervisor.test:8372", "http or https"},
		{"no host", "http://", "host"},
		{"credentials", "http://user-x:pw-secret@supervisor.test", "credentials"},
		{"user only", "http://user-x@supervisor.test", "credentials"},
		{"path", "http://supervisor.test/v0", "path"},
		{"query", "http://supervisor.test?k=v-secret", "query"},
		{"fragment", "http://supervisor.test#frag-secret", "fragment"},
		{"opaque", "http:supervisor.test", "host"},
		{"blank", "   ", "blank"},
		{"unparsable", "http://supervisor.test:port-secret", "valid URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateK8sAPIURL(tc.raw, "GC_K8S_API_URL")
			if err == nil {
				t.Fatalf("ValidateK8sAPIURL(%q) = nil, want a refusal", tc.raw)
			}
			msg := err.Error()
			if !strings.Contains(msg, "GC_K8S_API_URL") || !strings.Contains(msg, tc.rule) {
				t.Errorf("error %q must name the field and the rule %q", msg, tc.rule)
			}
			for _, leak := range []string{"user-x", "pw-secret", "frag-secret", "port-secret", "supervisor.test"} {
				if strings.Contains(msg, leak) {
					t.Errorf("error %q echoes part of the value (%q)", msg, leak)
				}
			}
		})
	}
}

func TestValidateK8sAPIURLConfigAcceptsAbsentSetting(t *testing.T) {
	if err := ValidateK8sAPIURLConfig(&City{}, "city.toml"); err != nil {
		t.Fatalf("unset api_url: %v", err)
	}
	if err := ValidateK8sAPIURLConfig(nil, ""); err != nil {
		t.Fatalf("nil city: %v", err)
	}
}

func TestLoadWithIncludesValidatesK8sAPIURL(t *testing.T) {
	load := func(apiURL string) error {
		fs := fsys.NewFake()
		fs.Files["/city/city.toml"] = []byte(`
[workspace]
name = "test"

[session.k8s]
api_url = "` + apiURL + `"

[[agent]]
name = "mayor"
`)
		_, _, err := LoadWithIncludes(fs, "/city/city.toml")
		return err
	}
	for _, valid := range []string{"http://supervisor.test:8372", "https://supervisor.test"} {
		if err := load(valid); err != nil {
			t.Fatalf("valid api_url %q rejected at load: %v", valid, err)
		}
	}
	err := load("http://user-x:pw-secret@supervisor.test")
	if err == nil ||
		!strings.Contains(err.Error(), "/city/city.toml") ||
		!strings.Contains(err.Error(), "[session.k8s].api_url") {
		t.Fatalf("load error = %v, want the api_url refusal naming the file and the key", err)
	}
	if strings.Contains(err.Error(), "pw-secret") || strings.Contains(err.Error(), "user-x") {
		t.Fatalf("load error %q echoes the credentials", err)
	}
}
