package policy

import "testing"

const baseline = `
version: 1
filesystem_policy:
  include_workdir: true
  read_only: [/bin, /usr, /lib, /etc]
  read_write: [/tmp, /tmp/work]
process:
  run_as_user: 1001
  run_as_group: 1001
network_policies:
  openai_inference:
    name: openai_inference
    endpoints:
      - host: api.openai.com
        port: 443
        protocol: rest
        access: read-only
`

func TestCompileAllowlist(t *testing.T) {
	p, err := Compile("network-baseline", baseline, 3)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if p.Revision != 3 {
		t.Fatalf("revision = %d", p.Revision)
	}
	if p.EgressMode() != "allowlist" {
		t.Fatalf("egress = %s", p.EgressMode())
	}
	if len(p.EgressPorts) != 1 || p.EgressPorts[0] != 443 {
		t.Fatalf("ports = %v", p.EgressPorts)
	}
	if len(p.Hosts) != 1 || p.Hosts[0] != "api.openai.com" {
		t.Fatalf("hosts = %v", p.Hosts)
	}
	if p.RunAsUser == nil || *p.RunAsUser != 1001 {
		t.Fatalf("runAsUser = %v", p.RunAsUser)
	}
	if len(p.WritablePaths) != 2 || p.WritablePaths[0] != "/tmp" || p.WritablePaths[1] != "/tmp/work" {
		t.Fatalf("writable = %v", p.WritablePaths)
	}
}

func TestCompileAirlock(t *testing.T) {
	p, err := Compile("airlocked-lab", "version: 1\nnetwork_policies: {}\n", 0)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if p.EgressMode() != "deny-all" {
		t.Fatalf("egress = %s", p.EgressMode())
	}
	if len(p.EgressPorts) != 0 {
		t.Fatalf("ports = %v", p.EgressPorts)
	}
	if p.Revision != 1 {
		t.Fatalf("default revision = %d", p.Revision)
	}
}

func TestCompileRejectsUnenforceableEndpoint(t *testing.T) {
	if _, err := Compile("udp", "version: 1\nnetwork_policies:\n  dns:\n    endpoints:\n      - host: example.com\n        port: 53\n        protocol: udp\n", 1); err == nil {
		t.Fatal("expected unsupported protocol error")
	}
	if _, err := Compile("audit", "version: 1\nnetwork_policies:\n  web:\n    endpoints:\n      - host: example.com\n        port: 443\n        enforcement: audit\n", 1); err == nil {
		t.Fatal("expected non-enforced endpoint error")
	}
}

func TestCompileRejectsUnsafeWritablePath(t *testing.T) {
	if _, err := Compile("bad", "version: 1\nfilesystem_policy:\n  read_write: [/etc]\nnetwork_policies: {}\n", 1); err == nil {
		t.Fatal("expected unsafe writable path error")
	}
	if _, err := Compile("bad", "version: 1\nfilesystem_policy:\n  read_write: [/tmp/../etc]\nnetwork_policies: {}\n", 1); err == nil {
		t.Fatal("expected unsafe normalized path error")
	}
}

func TestCompileRejectsBadDocument(t *testing.T) {
	if _, err := Compile("bad", "version: 9\n", 1); err == nil {
		t.Fatal("expected unsupported version error")
	}
	if _, err := Compile("bad", "version: 1\nnetwork_policies:\n  x:\n    endpoints:\n      - host: \"\"\n        port: 0\n", 1); err == nil {
		t.Fatal("expected invalid endpoint error")
	}
}
