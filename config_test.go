package main

import (
	"strings"
	"testing"
)

const testCallerSecret = "test-caller-secret-0123456789abcdef"

func TestParsePluginConfigDefaults(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("caller_secret: \"" + testCallerSecret + "\"\n"))
	if err != nil {
		t.Fatalf("parsePluginConfig with only caller_secret unexpected error: %v", err)
	}
	if cfg.Listen != "127.0.0.1:8331" {
		t.Fatalf("default listen = %q, want %q", cfg.Listen, "127.0.0.1:8331")
	}
	if cfg.RestSeconds != 3600 {
		t.Fatalf("default rest_seconds = %d, want 3600", cfg.RestSeconds)
	}
	if cfg.CallerSecret != testCallerSecret {
		t.Fatalf("caller_secret mismatch")
	}
	if strings.Contains(cfg.String(), testCallerSecret) {
		t.Fatalf("pluginConfig.String() leaked caller_secret: %q", cfg.String())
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
caller_secret: "` + testCallerSecret + `" # required secret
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
	if cfg.CallerSecret != testCallerSecret {
		t.Fatalf("caller_secret mismatch")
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
		cfgYAML := []byte("listen: \"" + addr + "\"\ncaller_secret: \"" + testCallerSecret + "\"\n")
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
		cfg, err := parsePluginConfig([]byte("listen: \"" + tc.in + "\"\ncaller_secret: \"" + testCallerSecret + "\"\n"))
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
		full := raw + "caller_secret: \"" + testCallerSecret + "\"\n"
		if _, err := parsePluginConfig([]byte(full)); err == nil {
			t.Errorf("parsePluginConfig(%q) succeeded, want error", raw)
		}
	}
}

func TestParsePluginConfigCallerSecretValidation(t *testing.T) {
	shortSecret := "short-secret-only-31-chars-1234"
	if len(shortSecret) != 31 {
		t.Fatalf("shortSecret length = %d, want 31", len(shortSecret))
	}
	badConfigs := []struct {
		name      string
		raw       []byte
		noLeakStr string
	}{
		{name: "nil config", raw: nil},
		{name: "empty config", raw: []byte("   \n")},
		{name: "missing caller_secret", raw: []byte("listen: \"127.0.0.1:8331\"\nrest_seconds: 60\n")},
		{name: "empty caller_secret", raw: []byte("caller_secret: \"\"\n")},
		{name: "nested caller_secret ignored", raw: []byte("store:\n  caller_secret: \"" + testCallerSecret + "\"\n")},
		{name: "31-char caller_secret rejected", raw: []byte("caller_secret: \"" + shortSecret + "\"\n"), noLeakStr: shortSecret},
		{name: "1-char caller_secret rejected", raw: []byte("caller_secret: \"x\"\n")},
		{name: "31-rune multibyte caller_secret rejected", raw: []byte("caller_secret: \"" + strings.Repeat("é", 31) + "\"\n"), noLeakStr: strings.Repeat("é", 31)},
		{name: "whitespace-only 32-char caller_secret rejected", raw: []byte("caller_secret: \"" + strings.Repeat(" ", 32) + "\"\n")},
		{name: "leading/trailing whitespace rejected", raw: []byte("caller_secret: \" " + testCallerSecret + " \"\n"), noLeakStr: testCallerSecret},
		{name: "control char rejected", raw: []byte("caller_secret: \"" + testCallerSecret + "\\n\"\n"), noLeakStr: testCallerSecret},
	}
	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parsePluginConfig(tc.raw)
			if err == nil {
				t.Fatalf("parsePluginConfig succeeded, want error")
			}
			if tc.noLeakStr != "" && strings.Contains(err.Error(), tc.noLeakStr) {
				t.Fatalf("error leaked caller_secret: %q", err.Error())
			}
		})
	}

	// Exactly 32 characters and longer values succeed (including quoted # and colon and hyphenated key).
	exact32 := "0123456789abcdef0123456789abcdef"
	goodConfigs := []struct {
		name string
		raw  string
	}{
		{name: "exact 32 chars", raw: "caller_secret: \"" + exact32 + "\"\n"},
		{name: "unquoted with comment", raw: "caller_secret: " + testCallerSecret + " # trailing comment\n"},
		{name: "quoted with hash and colon", raw: "caller_secret: \"part1:part2#0123456789abcdefghijkl\"\n"},
		{name: "hyphenated key", raw: "caller-secret: \"" + testCallerSecret + "\"\n"},
	}
	for _, tc := range goodConfigs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parsePluginConfig([]byte(tc.raw)); err != nil {
				t.Fatalf("parsePluginConfig unexpected error: %v", err)
			}
		})
	}
}
