package main

import (
	"testing"
)

func TestParsePluginConfigDefaults(t *testing.T) {
	cfg, err := parsePluginConfig(nil)
	if err != nil {
		t.Fatalf("parsePluginConfig(nil) unexpected error: %v", err)
	}
	if cfg.Listen != "127.0.0.1:8331" {
		t.Fatalf("default listen = %q, want %q", cfg.Listen, "127.0.0.1:8331")
	}
	if cfg.RestSeconds != 3600 {
		t.Fatalf("default rest_seconds = %d, want 3600", cfg.RestSeconds)
	}
}

func TestParsePluginConfigYAML(t *testing.T) {
	yaml := []byte(`
# CPA host fields and plugin settings
enabled: true
priority: 5
store:
  version: "1.0.0"
listen: "[::1]:9444" # IPv6 loopback
rest_seconds: 120 # 2 minutes
`)
	cfg, err := parsePluginConfig(yaml)
	if err != nil {
		t.Fatalf("parsePluginConfig error: %v", err)
	}
	if cfg.Listen != "[::1]:9444" {
		t.Fatalf("listen = %q, want [::1]:9444", cfg.Listen)
	}
	if cfg.RestSeconds != 120 {
		t.Fatalf("rest_seconds = %d, want 120", cfg.RestSeconds)
	}
}

func TestParsePluginConfigRefusesNonLoopback(t *testing.T) {
	badAddresses := []string{
		"0.0.0.0:8331",
		":8331",
		"[::]:8331",
		"192.168.1.10:8331",
		"10.0.0.1:8331",
		"example.com:8331",
		"[fe80::1%en0]:8331",
		"127.0.0.1",
		"127.0.0.1:99999",
		"127.0.0.1:-1",
		"127.0.0.1:notaport",
	}
	for _, addr := range badAddresses {
		cfgYAML := []byte("listen: \"" + addr + "\"\n")
		if _, err := parsePluginConfig(cfgYAML); err == nil {
			t.Errorf("parsePluginConfig(%q) succeeded, want error refusing non-loopback/invalid address", addr)
		}
	}
}

func TestParsePluginConfigAcceptsLoopbackAddresses(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"127.0.0.1:8331", "127.0.0.1:8331"},
		{"127.0.0.2:0", "127.0.0.2:0"},
		{"[::1]:8331", "[::1]:8331"},
		{"localhost:8331", "127.0.0.1:8331"},
	}
	for _, tc := range cases {
		cfg, err := parsePluginConfig([]byte("listen: \"" + tc.in + "\"\n"))
		if err != nil {
			t.Errorf("parsePluginConfig(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if cfg.Listen != tc.want {
			t.Errorf("parsePluginConfig(%q).Listen = %q, want %q", tc.in, cfg.Listen, tc.want)
		}
	}
}

func TestParsePluginConfigInvalidRestSeconds(t *testing.T) {
	for _, raw := range []string{"rest_seconds: 0\n", "rest_seconds: -10\n", "rest_seconds: abc\n"} {
		if _, err := parsePluginConfig([]byte(raw)); err == nil {
			t.Errorf("parsePluginConfig(%q) succeeded, want error", raw)
		}
	}
}
