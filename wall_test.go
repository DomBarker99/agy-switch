package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setupWallService(t *testing.T, secret string, entries []fakeAuthEntry, upstreamHandler http.HandlerFunc) (*switchService, *fakeHost, string, *httptest.Server) {
	t.Helper()
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{entries: entries}
	installFakeHost(t, fh)

	upstream := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstream.Close)

	svc := newSwitchService()
	t.Cleanup(svc.shutdown)

	svc.pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, upstream.URL)
	svc.proxy.upstreams = upstreams{
		cloudCode: targetURL,
		aiCode:    targetURL,
		userInfo:  targetURL,
	}
	svc.proxy.transport = newTestTransport()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(fmt.Sprintf("listen: \"127.0.0.1:0\"\ncaller_secret: %q\n", secret)),
		"schema_version": 12,
	})
	if _, err := svc.handleMethod("plugin.register", regReq); err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	addr := svc.ListenAddr()
	if addr == "" {
		t.Fatalf("ListenAddr() is empty after register")
	}
	return svc, fh, addr, upstream
}

func TestWallRegisterAndReconfigureRequireCallerSecret(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "owner@example.com", "ya29.OWNER", "proj-0", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	svc := newSwitchService()
	defer svc.shutdown()
	svc.pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, upstream.URL)
	svc.proxy.upstreams = upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}
	svc.proxy.transport = newTestTransport()

	// 1. plugin.register fails when caller_secret is missing or shorter than 32 chars.
	shortSec := "too-short-secret-only-31-chars!"
	if len(shortSec) != 31 {
		t.Fatalf("shortSec len = %d, want 31", len(shortSec))
	}
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{"empty", ""},
		{"missing", "listen: \"127.0.0.1:0\"\n"},
		{"short", fmt.Sprintf("listen: \"127.0.0.1:0\"\ncaller_secret: %q\n", shortSec)},
	} {
		req, _ := json.Marshal(map[string]any{"config_yaml": []byte(tc.yaml), "schema_version": 12})
		_, err := svc.handleMethod("plugin.register", req)
		if err == nil {
			t.Fatalf("plugin.register(%s) succeeded, want error", tc.name)
		}
		if strings.Contains(err.Error(), shortSec) {
			t.Fatalf("plugin.register(%s) leaked secret in error: %q", tc.name, err.Error())
		}
		if svc.ListenAddr() != "" {
			t.Fatalf("plugin.register(%s) started listener despite error", tc.name)
		}
	}

	// 2. Valid plugin.register starts listener.
	secret1 := "first-caller-secret-0123456789abcdef"
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(fmt.Sprintf("listen: \"127.0.0.1:0\"\ncaller_secret: %q\n", secret1)),
		"schema_version": 12,
	})
	if _, err := svc.handleMethod("plugin.register", regReq); err != nil {
		t.Fatalf("valid plugin.register failed: %v", err)
	}
	addr1 := svc.ListenAddr()

	// 3. plugin.reconfigure rejects missing/short caller_secret without leaking or breaking running listener.
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{"missing", fmt.Sprintf("listen: %q\n", addr1)},
		{"short", fmt.Sprintf("listen: %q\ncaller_secret: %q\n", addr1, shortSec)},
	} {
		req, _ := json.Marshal(map[string]any{"config_yaml": []byte(tc.yaml), "schema_version": 12})
		_, err := svc.handleMethod("plugin.reconfigure", req)
		if err == nil {
			t.Fatalf("plugin.reconfigure(%s) succeeded, want error", tc.name)
		}
		if strings.Contains(err.Error(), shortSec) {
			t.Fatalf("plugin.reconfigure(%s) leaked secret in error: %q", tc.name, err.Error())
		}
	}

	// secret1 still works after rejected reconfigure.
	client := &http.Client{Transport: newTestTransport()}
	req1, _ := http.NewRequest(http.MethodGet, "http://"+addr1+"/oauth2/v2/userinfo", nil)
	req1.Header.Set("Authorization", "Bearer "+secret1)
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatalf("request with secret1 after rejected reconfigure failed: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("status with secret1 = %d, want 200", resp1.StatusCode)
	}

	// 4. Valid plugin.reconfigure rotates caller_secret live on same listener.
	secret2 := "second-caller-secret-fedcba9876543210"
	reconfReq, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(fmt.Sprintf("listen: %q\ncaller_secret: %q\n", addr1, secret2)),
		"schema_version": 12,
	})
	if _, err := svc.handleMethod("plugin.reconfigure", reconfReq); err != nil {
		t.Fatalf("valid plugin.reconfigure (secret rotation) failed: %v", err)
	}

	// Old secret1 must now get 403.
	reqOld, _ := http.NewRequest(http.MethodGet, "http://"+addr1+"/oauth2/v2/userinfo", nil)
	reqOld.Header.Set("Authorization", "Bearer "+secret1)
	respOld, err := client.Do(reqOld)
	if err != nil {
		t.Fatalf("request with old secret1 failed: %v", err)
	}
	_ = respOld.Body.Close()
	if respOld.StatusCode != http.StatusForbidden {
		t.Fatalf("old secret1 status = %d, want 403", respOld.StatusCode)
	}

	// New secret2 succeeds.
	reqNew, _ := http.NewRequest(http.MethodGet, "http://"+addr1+"/oauth2/v2/userinfo", nil)
	reqNew.Header.Set("Authorization", "Bearer "+secret2)
	respNew, err := client.Do(reqNew)
	if err != nil {
		t.Fatalf("request with new secret2 failed: %v", err)
	}
	_ = respNew.Body.Close()
	if respNew.StatusCode != http.StatusOK {
		t.Fatalf("new secret2 status = %d, want 200", respNew.StatusCode)
	}

	// 5. Reconfigure to a new loopback port updates allowed Host port.
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe free port: %v", err)
	}
	newListen := probeLn.Addr().String()
	_ = probeLn.Close()

	reconfPort, _ := json.Marshal(map[string]any{
		"config_yaml":    []byte(fmt.Sprintf("listen: %q\ncaller_secret: %q\n", newListen, secret2)),
		"schema_version": 12,
	})
	if _, err := svc.handleMethod("plugin.reconfigure", reconfPort); err != nil {
		t.Fatalf("reconfigure to new port failed: %v", err)
	}
	addr2 := svc.ListenAddr()
	if addr2 == "" || addr2 == addr1 {
		t.Fatalf("expected new bound address after reconfigure, got addr1=%q addr2=%q", addr1, addr2)
	}
	reqOldHost, _ := http.NewRequest(http.MethodGet, "http://"+addr2+"/oauth2/v2/userinfo", nil)
	reqOldHost.Host = addr1
	reqOldHost.Header.Set("Authorization", "Bearer "+secret2)
	respOldHost, err := client.Do(reqOldHost)
	if err != nil {
		t.Fatalf("request with old port Host failed: %v", err)
	}
	_ = respOldHost.Body.Close()
	if respOldHost.StatusCode != http.StatusForbidden {
		t.Fatalf("old port Host on new listener got %d, want 403", respOldHost.StatusCode)
	}

	reqNewHost, _ := http.NewRequest(http.MethodGet, "http://"+addr2+"/oauth2/v2/userinfo", nil)
	reqNewHost.Header.Set("Authorization", "Bearer "+secret2)
	respNewHost, err := client.Do(reqNewHost)
	if err != nil {
		t.Fatalf("request with new port Host failed: %v", err)
	}
	_ = respNewHost.Body.Close()
	if respNewHost.StatusCode != http.StatusOK {
		t.Fatalf("new port Host status = %d, want 200", respNewHost.StatusCode)
	}
}

func TestWallCallerSecretRequiredConstantTimeAndEarlyRefusal(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	const secret = "wall-secret-0123456789abcdef0123456789"
	var upstreamHits atomic.Int32

	_, fh, addr, _ := setupWallService(t, secret, []fakeAuthEntry{
		makeAntigravityEntry("idx-0", "owner@example.com", "ya29.REAL_OWNER_TOKEN", "proj-0", now.Add(time.Hour), false),
	}, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	client := &http.Client{Transport: newTestTransport()}
	badAuths := []struct {
		name   string
		values []string
	}{
		{"missing", nil},
		{"empty", []string{""}},
		{"wrong secret", []string{"Bearer wrong-secret-0123456789abcdef012345"}},
		{"prefix of secret", []string{"Bearer " + secret[:len(secret)-1]}},
		{"secret with trailing char", []string{"Bearer " + secret + "x"}},
		{"lowercase bearer", []string{"bearer " + secret}},
		{"double space after Bearer", []string{"Bearer  " + secret}},
		{"Basic scheme", []string{"Basic " + secret}},
		{"raw secret without Bearer", []string{secret}},
		{"duplicate Authorization headers", []string{"Bearer " + secret, "Bearer extra"}},
	}

	for _, tc := range badAuths {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(`{"project":"x"}`))
			for _, v := range tc.values {
				req.Header.Add("Authorization", v)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("status = %d, want 403 (must not be 401 or 200); body=%q", resp.StatusCode, string(body))
			}
			if strings.Contains(string(body), secret) {
				t.Errorf("response body leaked secret")
			}
		})
	}

	// Refusal must happen BEFORE reading body (prove via raw TCP sending headers with Content-Length: 100000 and 0 body bytes).
	t.Run("refused before reading body", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))

		rawReq := fmt.Sprintf("POST /v1internal:streamGenerateContent HTTP/1.1\r\nHost: %s\r\nContent-Length: 100000\r\n\r\n", addr)
		if _, err := io.WriteString(conn, rawReq); err != nil {
			t.Fatalf("write raw headers: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("expected immediate 403 before body is sent, got error: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", resp.StatusCode)
		}
	})

	// Refused requests must NEVER pick an account (no host.auth.list/get) and NEVER hit upstream.
	listCalls, getCalls := fh.counts()
	if listCalls != 0 || getCalls != 0 {
		t.Fatalf("refused requests queried host accounts: listCalls=%d getCalls=%d, want 0/0", listCalls, getCalls)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("refused requests contacted upstream: hits=%d, want 0", upstreamHits.Load())
	}

	// Unauthenticated request to unknown path also gets 403 (before routing).
	respUnknown, err := client.Get("http://" + addr + "/unknown")
	if err != nil {
		t.Fatalf("GET /unknown failed: %v", err)
	}
	_ = respUnknown.Body.Close()
	if respUnknown.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthenticated GET /unknown status = %d, want 403", respUnknown.StatusCode)
	}

	// Secret must never appear in host logs.
	rawLogs, _ := json.Marshal(fh.logSnapshot())
	if strings.Contains(string(rawLogs), secret) {
		t.Fatalf("host.log leaked caller_secret: %s", string(rawLogs))
	}

	// Valid secret succeeds and hits upstream once.
	reqOK, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/oauth2/v2/userinfo", nil)
	reqOK.Header.Set("Authorization", "Bearer "+secret)
	respOK, err := client.Do(reqOK)
	if err != nil {
		t.Fatalf("valid request failed: %v", err)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK || upstreamHits.Load() != 1 {
		t.Fatalf("valid request got status=%d upstreamHits=%d, want 200/1", respOK.StatusCode, upstreamHits.Load())
	}
	rawLogsAfter, _ := json.Marshal(fh.logSnapshot())
	if strings.Contains(string(rawLogsAfter), secret) {
		t.Fatalf("host.log leaked caller_secret after valid request: %s", string(rawLogsAfter))
	}
}

func TestWallHostMustMatchBoundLoopbackAddress(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	const secret = "host-check-secret-0123456789abcdef0123"
	var upstreamHits atomic.Int32

	_, fh, addr, _ := setupWallService(t, secret, []fakeAuthEntry{
		makeAntigravityEntry("idx-0", "owner@example.com", "ya29.OWNER", "proj-0", now.Add(time.Hour), false),
	}, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", addr, err)
	}
	portNum, _ := strconv.Atoi(portStr)
	otherPort := strconv.Itoa(portNum + 1)
	if portNum >= 65535 {
		otherPort = strconv.Itoa(portNum - 1)
	}

	client := &http.Client{Transport: newTestTransport()}

	badHosts := []string{
		"rebind.attacker.example:" + portStr,
		"127.0.0.1:" + otherPort,
		"localhost:" + otherPort,
		"[::1]:" + otherPort,
		"127.0.0.1",
		"localhost",
		"[::1]",
		"[127.0.0.1]:" + portStr,
		"[localhost]:" + portStr,
		"127.0.0.2:" + portStr,
		"0.0.0.0:" + portStr,
		"localhost.attacker.example:" + portStr,
		"127.0.0.1.attacker.example:" + portStr,
		"127.0.0.1:0" + portStr,
	}
	for _, h := range badHosts {
		t.Run("reject_"+h, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/oauth2/v2/userinfo", nil)
			req.Host = h
			req.Header.Set("Authorization", "Bearer "+secret)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request with Host=%q failed: %v", h, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("Host=%q status = %d, want 403", h, resp.StatusCode)
			}
		})
	}

	// Empty Host header via raw HTTP/1.1 -> 403.
	t.Run("reject_empty_host", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		rawReq := fmt.Sprintf("GET /oauth2/v2/userinfo HTTP/1.1\r\nHost:\r\nAuthorization: Bearer %s\r\nConnection: close\r\n\r\n", secret)
		_, _ = io.WriteString(conn, rawReq)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("empty Host status = %d, want 403", resp.StatusCode)
		}
	})

	listCalls, _ := fh.counts()
	if listCalls != 0 || upstreamHits.Load() != 0 {
		t.Fatalf("bad Host requests reached pool or upstream: listCalls=%d upstreamHits=%d", listCalls, upstreamHits.Load())
	}

	// Allowed loopback Hosts for the bound port all succeed.
	goodHosts := []string{
		"127.0.0.1:" + portStr,
		"localhost:" + portStr,
		"LOCALHOST:" + portStr,
		"[::1]:" + portStr,
	}
	for _, h := range goodHosts {
		t.Run("allow_"+h, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/oauth2/v2/userinfo", nil)
			req.Host = h
			req.Header.Set("Authorization", "Bearer "+secret)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request with Host=%q failed: %v", h, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("Host=%q status = %d, want 200", h, resp.StatusCode)
			}
		})
	}
}

func TestWallBrowserMarksRefusedWith403(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	const secret = "browser-mark-secret-0123456789abcdef01"
	var upstreamHits atomic.Int32

	_, fh, addr, _ := setupWallService(t, secret, []fakeAuthEntry{
		makeAntigravityEntry("idx-0", "owner@example.com", "ya29.OWNER", "proj-0", now.Add(time.Hour), false),
	}, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	client := &http.Client{Transport: newTestTransport()}
	marks := []struct {
		header string
		value  string
	}{
		{"Origin", "https://evil.example"},
		{"Origin", "null"},
		{"Origin", ""},
		{"Cookie", "sid=abc"},
		{"Referer", "https://evil.example/page"},
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "same-origin"},
		{"Sec-Fetch-Mode", "cors"},
		{"Sec-Fetch-Dest", "empty"},
		{"Sec-Fetch-User", "?1"},
		{"Sec-Fetch-Custom", "1"},
	}

	for _, m := range marks {
		t.Run(m.header+"="+m.value, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1internal:loadCodeAssist", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+secret)
			req.Header.Set(m.header, m.value)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("header %s=%q status = %d, want 403", m.header, m.value, resp.StatusCode)
			}
		})
	}

	listCalls, _ := fh.counts()
	if listCalls != 0 || upstreamHits.Load() != 0 {
		t.Fatalf("browser-marked requests reached pool or upstream: listCalls=%d upstreamHits=%d", listCalls, upstreamHits.Load())
	}
}

func TestWallOnlyGetAndPostAllowed(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	const secret = "method-check-secret-0123456789abcdef01"
	const ownerToken = "ya29.NEVER_LEAK_BY_TRACE"
	var upstreamHits atomic.Int32

	_, fh, addr, _ := setupWallService(t, secret, []fakeAuthEntry{
		makeAntigravityEntry("idx-0", "owner@example.com", ownerToken, "proj-0", now.Add(time.Hour), false),
	}, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Method == http.MethodTrace {
			w.WriteHeader(http.StatusOK)
			_ = r.Header.Write(w)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	client := &http.Client{Transport: newTestTransport()}
	disallowed := []string{
		http.MethodOptions,
		http.MethodTrace,
		http.MethodPut,
		http.MethodDelete,
		http.MethodPatch,
		http.MethodHead,
	}
	for _, method := range disallowed {
		t.Run(method, func(t *testing.T) {
			req, _ := http.NewRequest(method, "http://"+addr+"/v1internal:loadCodeAssist", nil)
			req.Header.Set("Authorization", "Bearer "+secret)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s request failed: %v", method, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
			}
			if strings.Contains(string(body), ownerToken) {
				t.Errorf("%s leaked upstream token", method)
			}
		})
	}

	// CONNECT over raw TCP -> 405, never forwarded.
	t.Run("CONNECT", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		rawReq := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: close\r\n\r\n", addr, addr, secret)
		_, _ = io.WriteString(conn, rawReq)
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatalf("read CONNECT response: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("CONNECT status = %d, want 405", resp.StatusCode)
		}
	})

	// Unauthenticated CORS preflight OPTIONS gets 403 (auth runs first) and no Access-Control-* headers.
	t.Run("unauthenticated_OPTIONS_preflight", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodOptions, "http://"+addr+"/v1internal:generateContent", nil)
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Access-Control-Request-Method", "POST")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("OPTIONS preflight failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("unauthenticated OPTIONS preflight status = %d, want 403", resp.StatusCode)
		}
		for k := range resp.Header {
			if strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Errorf("preflight response unexpectedly set %s", k)
			}
		}
	})

	listCalls, _ := fh.counts()
	if listCalls != 0 || upstreamHits.Load() != 0 {
		t.Fatalf("disallowed methods reached pool or upstream: listCalls=%d upstreamHits=%d", listCalls, upstreamHits.Load())
	}
}

func TestWallStripsUpstreamAccessControlHeaders(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	const secret = "cors-strip-secret-0123456789abcdef0123"

	_, _, addr, _ := setupWallService(t, secret, []fakeAuthEntry{
		makeAntigravityEntry("idx-0", "owner@example.com", "ya29.OWNER", "proj-0", now.Add(time.Hour), false),
	}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Keep", "kept")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		w.Header().Set("Access-Control-Expose-Headers", "X-Upstream-Keep")
		w.Header().Set("Access-Control-Max-Age", "600")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	client := &http.Client{Transport: newTestTransport()}
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/oauth2/v2/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("X-Upstream-Keep") != "kept" {
		t.Errorf("X-Upstream-Keep = %q, want kept", resp.Header.Get("X-Upstream-Keep"))
	}
	for k, v := range resp.Header {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("upstream CORS header leaked to caller: %s=%v", k, v)
		}
	}
}

func TestF3FreeTextQuotaErrorsDoNotRestAccounts(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	const secret = "f3-quota-test-secret-0123456789abcdef0"

	var mu sync.Mutex
	var seenAuths []string
	_, _, addr, _ := setupWallService(t, secret, []fakeAuthEntry{
		makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
		makeAntigravityEntry("idx-1", "u1@example.com", "tok-1", "proj-1", now.Add(time.Hour), false),
	}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		mu.Unlock()
		switch r.URL.Path {
		case "/v1internal:quota_exhausted":
			w.Header().Set("Content-Type", "text/html; charset=UTF-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, "<p>The requested URL <code>%s</code> was not found.</p>", r.URL.Path)
		case "/v1internal:bad_arg":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Quota exceeded / resource_exhausted in input"}}`))
		case "/v1internal:perm_denied":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"You have exhausted your capacity"}}`))
		case "/v1internal:plain_500":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("resource_exhausted: rate limit exceeded"))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	client := &http.Client{Transport: newTestTransport()}
	doReq := func(method, path string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+addr+path, nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp
	}

	// Send several >=400 free-text quota errors; none may rest idx-0!
	for _, p := range []string{
		"/v1internal:quota_exhausted",
		"/v1internal:quota_exhausted",
		"/v1internal:bad_arg",
		"/v1internal:perm_denied",
		"/v1internal:plain_500",
	} {
		_ = doReq(http.MethodGet, p)
	}

	// Subsequent legitimate request MUST succeed on idx-0 (tok-0), proving neither idx-0 nor idx-1 rested.
	resp := doReq(http.MethodPost, "/v1internal:loadCodeAssist")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("legitimate request failed after free-text >=400 errors: status=%d Retry-After=%q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	mu.Lock()
	defer mu.Unlock()
	for i, auth := range seenAuths {
		if auth != "Bearer tok-0" {
			t.Errorf("request %d used %q instead of Bearer tok-0 (an account was falsely rested!)", i, auth)
		}
	}
}

func TestWallUnconfiguredProxyFailsClosed(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "owner@example.com", "ya29.OWNER", "proj-0", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, upstream.URL)
	// Intentionally do NOT set caller_secret on switchProxy.
	proxy := newSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	client := &http.Client{Transport: newTestTransport()}
	req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/oauth2/v2/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+testCallerSecret)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unconfigured proxy status = %d, want 403", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Fatalf("unconfigured proxy hit upstream %d times, want 0", hits.Load())
	}

	// Setting a short (<32 char) secret also fails closed.
	proxy.SetCallerSecret("short-secret")
	req2, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/oauth2/v2/userinfo", nil)
	req2.Header.Set("Authorization", "Bearer short-secret")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("short-secret request failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden || hits.Load() != 0 {
		t.Fatalf("short-secret proxy got status=%d hits=%d, want 403/0", resp2.StatusCode, hits.Load())
	}
}

func TestWallConcurrentSecretRotationNoRace(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	secretA := "concurrent-secret-A-0123456789abcdef01"
	secretB := "concurrent-secret-B-fedcba987654321098"

	svc, _, addr, _ := setupWallService(t, secretA, []fakeAuthEntry{
		makeAntigravityEntry("idx-0", "owner@example.com", "ya29.OWNER", "proj-0", now.Add(time.Hour), false),
	}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	client := &http.Client{Transport: newTestTransport()}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			sec := secretB
			if i%2 == 1 {
				sec = secretA
			}
			req, _ := json.Marshal(map[string]any{
				"config_yaml":    []byte(fmt.Sprintf("listen: %q\ncaller_secret: %q\n", addr, sec)),
				"schema_version": 12,
			})
			_, _ = svc.handleMethod("plugin.reconfigure", req)
		}
	}()

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sec := secretA
			if id%2 == 1 {
				sec = secretB
			}
			for j := 0; j < 10; j++ {
				req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/oauth2/v2/userinfo", nil)
				req.Header.Set("Authorization", "Bearer "+sec)
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("concurrent request error: %v", err)
					return
				}
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusForbidden {
					t.Errorf("unexpected status %d during secret rotation", resp.StatusCode)
				}
			}
		}(i)
	}
	wg.Wait()
}
