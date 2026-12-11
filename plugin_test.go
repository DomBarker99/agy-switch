package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestPluginLifecycleAndCapabilities(t *testing.T) {
	fh := &fakeHost{}
	installFakeHost(t, fh)

	svc := newSwitchService()
	defer svc.shutdown()

	// 1. Non-loopback listen must be refused on plugin.register.
	badReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("listen: \"0.0.0.0:0\"\ncaller_secret: \"" + testCallerSecret + "\"\n"),
		"schema_version": 12,
	})
	if _, err := svc.handleMethod("plugin.register", badReq); err == nil {
		t.Fatalf("plugin.register with non-loopback address succeeded, want error")
	}

	// 2. Valid loopback listen and caller_secret on plugin.register starts HTTP/1.1 listener and returns valid schema 12 registration.
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("listen: \"127.0.0.1:0\"\nrest_seconds: 90\ncaller_secret: \"" + testCallerSecret + "\"\n"),
		"schema_version": 12,
	})
	rawResp, err := svc.handleMethod("plugin.register", regReq)
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(rawResp, &env); err != nil || !env.OK {
		t.Fatalf("invalid register envelope: err=%v raw=%s", err, rawResp)
	}
	var reg struct {
		SchemaVersion uint32         `json:"schema_version"`
		Metadata      map[string]any `json:"metadata"`
		Capabilities  map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal(env.Result, &reg); err != nil {
		t.Fatalf("unmarshal register result: %v", err)
	}
	if reg.SchemaVersion != 12 {
		t.Errorf("schema_version = %d, want 12", reg.SchemaVersion)
	}
	for _, field := range []string{"Name", "Version", "Author", "GitHubRepository"} {
		v, _ := reg.Metadata[field].(string)
		if v == "" {
			t.Errorf("metadata.%s is empty (CPA validPlugin requires it)", field)
		}
	}
	if reg.Metadata["Version"] != "0.1.0" {
		t.Errorf("metadata.Version = %v, want 0.1.0", reg.Metadata["Version"])
	}
	foundSecretField := false
	if fields, ok := reg.Metadata["ConfigFields"].([]any); ok {
		for _, item := range fields {
			if m, ok := item.(map[string]any); ok && m["Name"] == "caller_secret" {
				foundSecretField = true
				if m["Default"] != nil {
					t.Errorf("caller_secret ConfigField must not set a Default, got %v", m["Default"])
				}
			}
		}
	}
	if !foundSecretField {
		t.Errorf("metadata.ConfigFields missing caller_secret")
	}
	// Only management_api capability should be true; nothing else.
	if mgmt, _ := reg.Capabilities["management_api"].(bool); !mgmt {
		t.Errorf("capabilities.management_api = %v, want true", reg.Capabilities["management_api"])
	}
	for k, v := range reg.Capabilities {
		if k == "management_api" {
			continue
		}
		if b, ok := v.(bool); ok && b {
			t.Errorf("unexpected capability %q = true (only management_api should be enabled)", k)
		}
	}

	// 3. management.register returns empty routes & resources (no management pages).
	mgmtRaw, err := svc.handleMethod("management.register", []byte(`{}`))
	if err != nil {
		t.Fatalf("management.register failed: %v", err)
	}
	var mgmtEnv envelope
	if err := json.Unmarshal(mgmtRaw, &mgmtEnv); err != nil || !mgmtEnv.OK {
		t.Fatalf("invalid management.register envelope: %s", mgmtRaw)
	}
	var mgmtReg struct {
		Routes    []any `json:"routes"`
		Resources []any `json:"resources"`
	}
	_ = json.Unmarshal(mgmtEnv.Result, &mgmtReg)
	if len(mgmtReg.Routes) != 0 || len(mgmtReg.Resources) != 0 {
		t.Errorf("expected no management routes/resources, got routes=%d resources=%d", len(mgmtReg.Routes), len(mgmtReg.Resources))
	}

	// 4. Listener is actually serving on loopback: unauthenticated request gets 403, authenticated unknown path gets 404.
	addr := svc.ListenAddr()
	if addr == "" {
		t.Fatalf("ListenAddr() is empty after plugin.register")
	}
	client := &http.Client{Transport: newTestTransport()}
	respUnauth, err := client.Get("http://" + addr + "/unknown")
	if err != nil {
		t.Fatalf("unauthenticated GET http://%s/unknown failed: %v", addr, err)
	}
	_ = respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthenticated status = %d, want 403", respUnauth.StatusCode)
	}

	resp, err := authedGet(client, "http://"+addr+"/unknown")
	if err != nil {
		t.Fatalf("GET http://%s/unknown failed: %v", addr, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}

	// 4.5. plugin.reconfigure rejects invalid non-loopback config without killing running server,
	// and updates rest_seconds when valid.
	badReconf, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("listen: \"0.0.0.0:9999\"\ncaller_secret: \"" + testCallerSecret + "\"\n"),
		"schema_version": 12,
	})
	if _, err := svc.handleMethod("plugin.reconfigure", badReconf); err == nil {
		t.Fatalf("plugin.reconfigure with non-loopback address succeeded, want error")
	}
	// Server must still be up after rejected reconfigure.
	resp, err = authedGet(client, "http://"+addr+"/unknown")
	if err != nil {
		t.Fatalf("server died after rejected reconfigure: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status after rejected reconfigure = %d, want 404", resp.StatusCode)
	}

	goodReconf, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte("listen: \"" + addr + "\"\nrest_seconds: 45\ncaller_secret: \"" + testCallerSecret + "\"\n"),
		"schema_version": 12,
	})
	if _, err := svc.handleMethod("plugin.reconfigure", goodReconf); err != nil {
		t.Fatalf("valid plugin.reconfigure failed: %v", err)
	}

	// 5. plugin.quiesce stops the listener cleanly.
	if _, err := svc.handleMethod("plugin.quiesce", []byte(`{}`)); err != nil {
		t.Fatalf("plugin.quiesce failed: %v", err)
	}
	if _, err := client.Get("http://" + addr + "/unknown"); err == nil {
		t.Fatalf("expected connection error after plugin.quiesce, but request succeeded")
	}

	// 6. plugin.shutdown succeeds idempotently.
	if _, err := svc.handleMethod("plugin.shutdown", []byte(`{}`)); err != nil {
		t.Fatalf("plugin.shutdown failed: %v", err)
	}
}
