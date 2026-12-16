package config

import (
	"fmt"
	"net/url"
	"strings"
)

// ValidateK8sAPIURL reports whether raw is empty (unset) or the base address of
// a supervisor API as session pods receive it: http or https, a host, an
// optional port, and nothing else (no credentials, no path beyond "/", no
// query, no fragment). field names the setting in the error.
//
// The error names the setting and the rule that was broken, never the value:
// the value may carry credentials the operator typed by mistake, and a
// configuration error is logged. Credentials are refused because the pod
// definition that carries the address is readable by anyone who can get pods.
func ValidateK8sAPIURL(raw, field string) error {
	if raw == "" {
		return nil
	}
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%s must not be blank: leave it unset to publish no address", field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL: use http(s)://<host>[:<port>]", field)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return fmt.Errorf("%s must use the scheme http or https: use http(s)://<host>[:<port>]", field)
	case u.Opaque != "" || u.Hostname() == "":
		return fmt.Errorf("%s must name a host: use http(s)://<host>[:<port>]", field)
	case u.User != nil:
		return fmt.Errorf("%s must not carry credentials: the pod definition is readable by anyone who can get pods", field)
	case u.Path != "" && u.Path != "/":
		return fmt.Errorf("%s must not carry a path: use http(s)://<host>[:<port>]", field)
	case u.RawQuery != "" || u.ForceQuery:
		return fmt.Errorf("%s must not carry a query: use http(s)://<host>[:<port>]", field)
	case strings.Contains(raw, "#"):
		return fmt.Errorf("%s must not carry a fragment: use http(s)://<host>[:<port>]", field)
	}
	return nil
}

// ValidateK8sAPIURLConfig validates [session.k8s] api_url. It runs at
// configuration load. GC_K8S_API_URL is validated by the provider when it
// overrides this value.
func ValidateK8sAPIURLConfig(cfg *City, source string) error {
	if cfg == nil {
		return nil
	}
	field := "[session.k8s].api_url"
	if source != "" {
		field = source + ": " + field
	}
	return ValidateK8sAPIURL(cfg.Session.K8s.APIURL, field)
}
