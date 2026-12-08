package s2

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

const (
	envAccessToken     = "S2_ACCESS_TOKEN"
	envAccountEndpoint = "S2_ACCOUNT_ENDPOINT"
	envBasinEndpoint   = "S2_BASIN_ENDPOINT"

	schemeHTTP       = "http"
	schemeHTTPS      = "https"
	apiPath          = "/v1"
	basinPlaceholder = "{basin}."
)

// Endpoints pairs the account and basin endpoints of an S2 deployment. Both
// must be set.
//
// Each endpoint is a host, optionally preceded by "http://" or "https://"
// and optionally followed by a port and a trailing "/". Without a scheme the
// endpoint uses https, and both endpoints must use the same scheme. The host
// is a DNS name or an IP address, with IPv6 addresses in brackets.
type Endpoints struct {
	// Account endpoint, such as "a.s2.dev" or "http://localhost:8080".
	Account string
	// Basin endpoint. A host that starts with "{basin}." gets the basin name
	// in its place, such as "{basin}.b.s2.dev". Any other basin endpoint
	// serves every basin, and requests name the basin in the s2-basin header.
	Basin string
}

var defaultEndpoints = Endpoints{Account: "a.s2.dev", Basin: "{basin}.b.s2.dev"}

type endpoint struct {
	scheme string
	// Host with brackets around an IPv6 address, and without "{basin}.".
	host             string
	port             string
	basinPlaceholder bool
}

type resolvedEndpoints struct {
	account endpoint
	basin   endpoint
}

func (e Endpoints) resolve() (resolvedEndpoints, error) {
	if e.Account == "" || e.Basin == "" {
		return resolvedEndpoints{}, newValidationError("endpoints: account and basin endpoints must be set together")
	}
	account, err := parseEndpoint(e.Account, false)
	if err != nil {
		return resolvedEndpoints{}, newValidationError(fmt.Sprintf("account endpoint %q: %v", e.Account, err))
	}
	basin, err := parseEndpoint(e.Basin, true)
	if err != nil {
		return resolvedEndpoints{}, newValidationError(fmt.Sprintf("basin endpoint %q: %v", e.Basin, err))
	}
	if account.scheme != basin.scheme {
		return resolvedEndpoints{}, newValidationError("endpoints: account and basin endpoints must use the same scheme")
	}
	return resolvedEndpoints{account: account, basin: basin}, nil
}

func (e endpoint) baseURL(basin string) string {
	host := e.host
	if e.basinPlaceholder {
		host = basin + "." + host
	}
	if e.port != "" {
		host += ":" + e.port
	}
	return e.scheme + "://" + host + apiPath
}

// parseEndpoint parses an endpoint per spec C3.
func parseEndpoint(raw string, allowPlaceholder bool) (endpoint, error) {
	ep := endpoint{scheme: schemeHTTPS}
	rest := raw
	if i := strings.Index(rest, "://"); i >= 0 {
		switch scheme := strings.ToLower(rest[:i]); scheme {
		case schemeHTTP, schemeHTTPS:
			ep.scheme = scheme
		default:
			return endpoint{}, fmt.Errorf("unsupported scheme %q", rest[:i])
		}
		rest = rest[i+len("://"):]
	}
	rest = strings.TrimSuffix(rest, "/")
	if strings.ContainsAny(rest, "/?#@%\\ \t\r\n") {
		return endpoint{}, fmt.Errorf("must be a host and an optional port, without a path, query, fragment, or user info")
	}

	if allowPlaceholder && strings.HasPrefix(rest, basinPlaceholder) {
		ep.basinPlaceholder = true
		rest = rest[len(basinPlaceholder):]
	}

	host := rest
	if strings.HasPrefix(rest, "[") {
		end := strings.Index(rest, "]")
		if end < 0 {
			return endpoint{}, fmt.Errorf("unclosed bracket in host")
		}
		host = rest[:end+1]
		rest = rest[end+1:]
		if ip := net.ParseIP(host[1:end]); ip == nil || !strings.Contains(host, ":") {
			return endpoint{}, fmt.Errorf("invalid IPv6 address %s", host)
		}
		if ep.basinPlaceholder {
			return endpoint{}, fmt.Errorf("a host after %q must be a DNS name", basinPlaceholder)
		}
		if rest != "" && !strings.HasPrefix(rest, ":") {
			return endpoint{}, fmt.Errorf("unexpected %q after host", rest)
		}
	} else {
		if i := strings.LastIndex(rest, ":"); i >= 0 {
			host = rest[:i]
		}
		rest = rest[len(host):]
		if err := validateHost(host, ep.basinPlaceholder); err != nil {
			return endpoint{}, err
		}
	}
	ep.host = host

	if rest != "" {
		port := rest[1:]
		n, err := strconv.Atoi(port)
		if err != nil || port[0] < '0' || port[0] > '9' || n < 1 || n > 65535 {
			return endpoint{}, fmt.Errorf("port must be between 1 and 65535, got %q", port)
		}
		ep.port = strconv.Itoa(n)
	}
	return ep, nil
}

const dnsLabelChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"

// validateHost accepts a DNS name or an IPv4 address. As in URL parsing, a
// host whose last label is numeric is an IPv4 address, never a DNS name.
func validateHost(host string, placeholder bool) error {
	if host == "" {
		return fmt.Errorf("host cannot be empty")
	}
	if strings.Contains(host, ":") {
		return fmt.Errorf("IPv6 addresses must be in brackets")
	}
	name := strings.TrimSuffix(host, ".")
	labels := strings.Split(name, ".")
	last := labels[len(labels)-1]
	if last != "" && strings.Trim(last, "0123456789") == "" {
		if placeholder {
			return fmt.Errorf("a host after %q must be a DNS name", basinPlaceholder)
		}
		if ip := net.ParseIP(host); ip == nil || ip.To4() == nil {
			return fmt.Errorf("invalid IPv4 address %q", host)
		}
		return nil
	}
	maxLen := 253
	if placeholder {
		// The shortest valid basin name is 8 bytes plus its separating dot.
		maxLen = 253 - 9
	}
	if len(name) > maxLen {
		return fmt.Errorf("host is longer than %d characters", maxLen)
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return fmt.Errorf("invalid DNS name %q", host)
		}
		if strings.Trim(label, dnsLabelChars) != "" || label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("invalid DNS name %q", host)
		}
	}
	return nil
}

var endpointsFromEnvOp = opScope{operation: "endpoints_from_env", readOnly: true}

// EndpointsFromEnv reads S2_ACCOUNT_ENDPOINT and S2_BASIN_ENDPOINT, treating
// empty variables as unset. It returns nil when neither is set, and fails
// with a [ValidationError] when only one is.
func EndpointsFromEnv() (*Endpoints, error) {
	endpoints, err := endpointsFromEnv()
	if err != nil {
		return nil, endpointsFromEnvOp.fail(err, 0)
	}
	return endpoints, nil
}

func endpointsFromEnv() (*Endpoints, error) {
	account := os.Getenv(envAccountEndpoint)
	basin := os.Getenv(envBasinEndpoint)
	if account == "" && basin == "" {
		return nil, nil
	}
	if account == "" || basin == "" {
		return nil, newValidationError(envAccountEndpoint + " and " + envBasinEndpoint + " must be set together")
	}
	return &Endpoints{Account: account, Basin: basin}, nil
}
