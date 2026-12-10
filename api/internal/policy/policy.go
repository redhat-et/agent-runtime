// Package policy parses OpenShell sandbox policy documents into the subset a
// Kubernetes workload can enforce.
package policy

import (
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

// Document is the subset of an OpenShell policy (version 1) that maps onto a
// Kubernetes workload. Unknown fields are ignored so a policy produced by the
// OpenShell advisor still round-trips.
type Document struct {
	Version    int `json:"version"`
	Filesystem struct {
		IncludeWorkdir bool     `json:"include_workdir"`
		ReadOnly       []string `json:"read_only"`
		ReadWrite      []string `json:"read_write"`
	} `json:"filesystem_policy"`
	Landlock struct {
		Compatibility string `json:"compatibility"`
	} `json:"landlock"`
	Process struct {
		RunAsUser  any `json:"run_as_user"`
		RunAsGroup any `json:"run_as_group"`
	} `json:"process"`
	NetworkPolicies map[string]Network `json:"network_policies"`
}

// Network is one named network policy.
type Network struct {
	Name      string     `json:"name"`
	Endpoints []Endpoint `json:"endpoints"`
	Binaries  []Binary   `json:"binaries"`
}

// Endpoint is one host/port rule.
type Endpoint struct {
	Host        string `json:"host"`
	Port        int32  `json:"port"`
	Protocol    string `json:"protocol"`
	Enforcement string `json:"enforcement"`
	Access      string `json:"access"`
}

// Binary scopes a rule to an executable.
type Binary struct {
	Path string `json:"path"`
}

// Resolved is the enforced form of a policy.
type Resolved struct {
	Name          string
	Revision      int32
	Document      string
	EgressPorts   []int32
	Hosts         []string
	WritablePaths []string
	RunAsUser     *int64
	RunAsGroup    *int64
}

// Compile parses a policy document. A document that cannot be parsed is a
// configuration error: an agent must not start under a policy the operator
// cannot read.
func Compile(name, document string, revision int32) (*Resolved, error) {
	var doc Document
	if err := yaml.Unmarshal([]byte(document), &doc); err != nil {
		return nil, fmt.Errorf("sandbox policy %q is not valid YAML: %w", name, err)
	}
	if doc.Version != 0 && doc.Version != 1 {
		return nil, fmt.Errorf("sandbox policy %q has unsupported version %d", name, doc.Version)
	}

	writablePaths, err := sanitizePaths(doc.Filesystem.ReadWrite)
	if err != nil {
		return nil, fmt.Errorf("sandbox policy %q: %w", name, err)
	}
	out := &Resolved{
		Name:     name,
		Revision: revision,
		Document: document,
		// Writable paths are projected onto emptyDir mounts. The root
		// filesystem itself is always read-only.
		WritablePaths: writablePaths,
		RunAsUser:     toInt64(doc.Process.RunAsUser),
		RunAsGroup:    toInt64(doc.Process.RunAsGroup),
	}
	if out.Revision == 0 {
		out.Revision = 1
	}
	if out.RunAsUser != nil && *out.RunAsUser < 1000 {
		return nil, fmt.Errorf("sandbox policy %q: run_as_user must be at least 1000", name)
	}
	if out.RunAsGroup != nil && *out.RunAsGroup < 1000 {
		return nil, fmt.Errorf("sandbox policy %q: run_as_group must be at least 1000", name)
	}

	ports := map[int32]struct{}{}
	hosts := map[string]struct{}{}
	names := make([]string, 0, len(doc.NetworkPolicies))
	for name := range doc.NetworkPolicies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, networkName := range names {
		net := doc.NetworkPolicies[networkName]
		for _, ep := range net.Endpoints {
			switch strings.ToLower(strings.TrimSpace(ep.Protocol)) {
			case "", "tcp", "rest":
			default:
				return nil, fmt.Errorf("sandbox policy %q: endpoint %q uses unsupported protocol %q", name, ep.Host, ep.Protocol)
			}
			switch strings.ToLower(strings.TrimSpace(ep.Enforcement)) {
			case "", "enforce", "enforced":
			default:
				return nil, fmt.Errorf("sandbox policy %q: endpoint %q is not enforced", name, ep.Host)
			}
			switch strings.ToLower(strings.TrimSpace(ep.Access)) {
			case "", "read-only", "read-write", "readwrite":
			default:
				return nil, fmt.Errorf("sandbox policy %q: endpoint %q has unsupported access %q", name, ep.Host, ep.Access)
			}
			if ep.Port <= 0 || ep.Port > 65535 {
				return nil, fmt.Errorf("sandbox policy %q: endpoint %q has invalid port %d", name, ep.Host, ep.Port)
			}
			host := strings.TrimSpace(ep.Host)
			if host == "" || len(host) > 253 || strings.ContainsAny(host, " \t\r\n/\\") {
				return nil, fmt.Errorf("sandbox policy %q: network policy %q has an invalid host %q", name, networkName, ep.Host)
			}
			// NetworkPolicy can express L3/L4 only. Binary scoping and HTTP
			// method access are enforced by the OpenShell proxy, not here.
			ports[ep.Port] = struct{}{}
			hosts[ep.Host] = struct{}{}
		}
	}
	for port := range ports {
		out.EgressPorts = append(out.EgressPorts, port)
	}
	sort.Slice(out.EgressPorts, func(i, j int) bool { return out.EgressPorts[i] < out.EgressPorts[j] })
	for host := range hosts {
		out.Hosts = append(out.Hosts, host)
	}
	sort.Strings(out.Hosts)
	return out, nil
}

// EgressMode maps the compiled policy onto the console's egress vocabulary.
func (r *Resolved) EgressMode() string {
	if r == nil {
		return ""
	}
	if len(r.EgressPorts) == 0 {
		return "deny-all"
	}
	return "allowlist"
}

// sanitizePaths normalizes writable paths and rejects locations that would
// shadow system directories or devices with an emptyDir. Only application-
// owned locations are accepted; duplicates are removed so the pod spec is
// deterministic.
func sanitizePaths(paths []string) ([]string, error) {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || p == "/" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("writable path %q is not absolute", p)
		}
		p = path.Clean(p)
		if !isAllowedWritablePath(p) {
			return nil, fmt.Errorf("writable path %q is not allowed; use /tmp, /var/tmp, /workspace or /home/agent", p)
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func isAllowedWritablePath(p string) bool {
	for _, root := range []string{"/tmp", "/var/tmp", "/workspace", "/home/agent"} {
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
	}
	return false
}

func toInt64(v any) *int64 {
	switch n := v.(type) {
	case nil:
		return nil
	case float64:
		if n <= 0 {
			return nil
		}
		i := int64(n)
		return &i
	case json.Number:
		i, err := n.Int64()
		if err != nil || i <= 0 {
			return nil
		}
		return &i
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil || i <= 0 {
			return nil
		}
		return &i
	default:
		return nil
	}
}
