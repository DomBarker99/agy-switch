package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type capturedReq struct {
	Method      string
	RequestURI  string
	Host        string
	Header      http.Header
	Body        []byte
	Proto       string
}

func newTestTransport() *http.Transport {
	tr := defaultTransport()
	tr.Proxy = nil
	return tr
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url %q: %v", raw, err)
	}
	return u
}

func newTestSwitchProxy(pool *accountPool, ups upstreams, transport http.RoundTripper, logFn func(string, int, string, int)) *switchProxy {
	p := newSwitchProxy(pool, ups, transport, logFn)
	p.SetCallerSecret(testCallerSecret)
	return p
}

func authedGet(client *http.Client, rawURL string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+testCallerSecret)
	return client.Do(req)
}

func authedPost(client *http.Client, rawURL, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, rawURL, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Authorization", "Bearer "+testCallerSecret)
	return client.Do(req)
}

func TestProxyRoutingPrefixesAnd404(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "user0@example.com", "secret-tok-0", "proj-0", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var gotCloud, gotAI, gotUser string
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCloud = r.Method + " " + r.URL.RequestURI()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"from":"cloud"}`))
	}))
	defer cloudSrv.Close()

	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAI = r.Method + " " + r.URL.RequestURI()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"from":"aicode"}`))
	}))
	defer aiSrv.Close()

	userSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser = r.Method + " " + r.URL.RequestURI()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"from":"userinfo"}`))
	}))
	defer userSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	proxy := newTestSwitchProxy(pool, upstreams{
		cloudCode: mustParseURL(t, cloudSrv.URL),
		aiCode:    mustParseURL(t, aiSrv.URL),
		userInfo:  mustParseURL(t, userSrv.URL),
	}, newTestTransport(), emitHostLog)

	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	client := &http.Client{Transport: newTestTransport()}

	// 1. /v1internal:* with query
	resp, err := authedPost(client, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(`{"metadata":{}}`))
	if err != nil {
		t.Fatalf("v1internal request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != `{"from":"cloud"}` || gotCloud != "POST /v1internal:streamGenerateContent?alt=sse" {
		t.Fatalf("v1internal mismatch: status=%d body=%q gotCloud=%q", resp.StatusCode, body, gotCloud)
	}

	// 2. /v1alpha:*
	resp, err = authedGet(client, proxySrv.URL+"/v1alpha:fetchConfig?foo=bar")
	if err != nil {
		t.Fatalf("v1alpha request failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != `{"from":"aicode"}` || gotAI != "GET /v1alpha:fetchConfig?foo=bar" {
		t.Fatalf("v1alpha mismatch: status=%d body=%q gotAI=%q", resp.StatusCode, body, gotAI)
	}

	// 3. /oauth2/v2/userinfo
	resp, err = authedGet(client, proxySrv.URL+"/oauth2/v2/userinfo")
	if err != nil {
		t.Fatalf("userinfo request failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != `{"from":"userinfo"}` || gotUser != "GET /oauth2/v2/userinfo" {
		t.Fatalf("userinfo mismatch: status=%d body=%q gotUser=%q", resp.StatusCode, body, gotUser)
	}

	// 4. Anything else -> 404 from plugin itself.
	for _, unknownPath := range []string{"/", "/v1/models", "/v1beta:generateContent", "/oauth2/v2/userinfo/extra", "/v1internal:foo/../bar"} {
		resp, err = authedGet(client, proxySrv.URL+unknownPath)
		if err != nil {
			t.Fatalf("GET %s failed: %v", unknownPath, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", unknownPath, resp.StatusCode)
		}
	}
}

func TestProxyHeadersInAndOutExact(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "user0@example.com", "real-google-token-xyz", "proj-0", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var mu sync.Mutex
	var captured []capturedReq
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedReq{
			Method:     r.Method,
			RequestURI: r.URL.RequestURI(),
			Host:       r.Host,
			Header:     r.Header.Clone(),
			Body:       b,
			Proto:      r.Proto,
		})
		mu.Unlock()
		// Return normal + hop-by-hop response headers.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Echo", "exact-value-123")
		w.Header().Add("X-Multi", "v1")
		w.Header().Add("X-Multi", "v2")
		w.Header().Set("Connection", "X-Resp-Hop")
		w.Header().Set("X-Resp-Hop", "must-drop")
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("Proxy-Authenticate", "Basic")
		w.Header().Set("Proxy-Custom", "drop-me")
		w.Header().Set("Upgrade", "h2c")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{
		cloudCode: targetURL,
		aiCode:    targetURL,
		userInfo:  targetURL,
	}, newTestTransport(), emitHostLog)

	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	client := &http.Client{Transport: newTestTransport()}

	// Request 1: full agy-style headers + hop-by-hop headers to drop.
	const agyUA = "antigravity/cli/1.5.28 (aidev_client; os_type=darwin; arch=arm64; cl=1040625269; auth_method=consumer)"
	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:loadCodeAssist", strings.NewReader(`{"metadata":{"ideType":"ANTIGRAVITY"}}`))
	req.Header.Set("Authorization", "Bearer "+testCallerSecret)
	req.Header.Set("User-Agent", agyUA)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("X-Custom-Header", "keep-exact-bytes")
	req.Header.Add("X-Multi-In", "one")
	req.Header.Add("X-Multi-In", "two")
	req.Header.Set("Connection", "keep-alive, X-Custom-Hop")
	req.Header.Set("X-Custom-Hop", "should-be-dropped")
	req.Header.Set("Keep-Alive", "timeout=5")
	req.Header.Set("Proxy-Authorization", "Basic secret")
	req.Header.Set("Proxy-Connection", "keep-alive")
	req.Header.Set("Proxy-Extra", "drop-too")
	req.Header.Set("Te", "trailers")
	req.Header.Set("Trailer", "X-Trail")
	req.Header.Set("Upgrade", "websocket")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	mu.Lock()
	if len(captured) != 1 {
		mu.Unlock()
		t.Fatalf("captured %d requests, want 1", len(captured))
	}
	got := captured[0]
	mu.Unlock()

	if got.Host != targetURL.Host {
		t.Errorf("upstream Host = %q, want %q", got.Host, targetURL.Host)
	}
	if got.Header.Get("Authorization") != "Bearer real-google-token-xyz" {
		t.Errorf("upstream Authorization = %q, want Bearer real-google-token-xyz", got.Header.Get("Authorization"))
	}
	if got.Header.Get("User-Agent") != agyUA {
		t.Errorf("upstream User-Agent = %q, want %q", got.Header.Get("User-Agent"), agyUA)
	}
	if got.Header.Get("Accept-Encoding") != "gzip" {
		t.Errorf("upstream Accept-Encoding = %q, want gzip", got.Header.Get("Accept-Encoding"))
	}
	if got.Header.Get("Content-Type") != "application/json" {
		t.Errorf("upstream Content-Type = %q, want application/json", got.Header.Get("Content-Type"))
	}
	if got.Header.Get("X-Custom-Header") != "keep-exact-bytes" {
		t.Errorf("upstream X-Custom-Header = %q", got.Header.Get("X-Custom-Header"))
	}
	if gotMulti := got.Header.Values("X-Multi-In"); len(gotMulti) != 2 || gotMulti[0] != "one" || gotMulti[1] != "two" {
		t.Errorf("upstream X-Multi-In = %v, want [one two]", gotMulti)
	}
	// Dropped hop-by-hop and never-added headers:
	for _, forbidden := range []string{
		"X-Forwarded-For", "Via", "Connection", "Keep-Alive",
		"Proxy-Authorization", "Proxy-Connection", "Proxy-Extra",
		"Te", "Trailer", "Transfer-Encoding", "Upgrade", "X-Custom-Hop",
	} {
		if v := got.Header.Values(forbidden); len(v) > 0 {
			t.Errorf("upstream unexpectedly received header %s: %v", forbidden, v)
		}
	}

	// Response headers:
	if resp.Header.Get("X-Upstream-Echo") != "exact-value-123" {
		t.Errorf("response X-Upstream-Echo = %q", resp.Header.Get("X-Upstream-Echo"))
	}
	if gotMulti := resp.Header.Values("X-Multi"); len(gotMulti) != 2 || gotMulti[0] != "v1" || gotMulti[1] != "v2" {
		t.Errorf("response X-Multi = %v, want [v1 v2]", gotMulti)
	}
	for _, forbidden := range []string{"Keep-Alive", "Proxy-Authenticate", "Proxy-Custom", "Upgrade", "X-Resp-Hop"} {
		if v := resp.Header.Values(forbidden); len(v) > 0 {
			t.Errorf("response unexpectedly kept hop-by-hop header %s: %v", forbidden, v)
		}
	}

	// Request 2: no User-Agent and no Accept-Encoding sent -> upstream must NOT receive Go's default User-Agent or Accept-Encoding!
	req2, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/v1alpha:fetchConfig", nil)
	req2.Header.Set("Authorization", "Bearer "+testCallerSecret)
	req2.Header["User-Agent"] = []string{""} // suppress test client's own default UA
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()

	mu.Lock()
	got2 := captured[1]
	mu.Unlock()
	if v := got2.Header.Values("User-Agent"); len(v) > 0 {
		t.Errorf("proxy added User-Agent when client omitted it: %v", v)
	}
	if v := got2.Header.Values("Accept-Encoding"); len(v) > 0 {
		t.Errorf("proxy added Accept-Encoding when client omitted it: %v", v)
	}
	if v := got2.Header.Values("X-Forwarded-For"); len(v) > 0 {
		t.Errorf("proxy added X-Forwarded-For: %v", v)
	}
}

func TestProxyBodyProjectPatchOnlyWhenDiffers(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-account-0", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var lastBody []byte
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	client := &http.Client{Transport: newTestTransport()}

	// Case 1: matching project -> byte-identical!
	same := []byte("{\"z\": 1.00, \"project\":  \"proj-account-0\", \"a\": \"<tag>\"}\n")
	resp, err := authedPost(client, proxySrv.URL+"/v1internal:fetchAvailableModels", "application/json", bytes.NewReader(same))
	if err != nil {
		t.Fatalf("case 1 request failed: %v", err)
	}
	_ = resp.Body.Close()
	if !bytes.Equal(lastBody, same) {
		t.Fatalf("matching project body changed:\ngot:  %q\nwant: %q", lastBody, same)
	}

	// Case 2: differing project -> only that value replaced, every other byte intact!
	diff := []byte("{\"z\": 1.00, \"project\":  \"aicode-consumers\", \"nested\": {\"project\": \"aicode-consumers\"}, \"a\": \"<tag>\"}\n")
	want := []byte("{\"z\": 1.00, \"project\":  \"proj-account-0\", \"nested\": {\"project\": \"aicode-consumers\"}, \"a\": \"<tag>\"}\n")
	resp, err = authedPost(client, proxySrv.URL+"/v1internal:fetchAvailableModels", "application/json", bytes.NewReader(diff))
	if err != nil {
		t.Fatalf("case 2 request failed: %v", err)
	}
	_ = resp.Body.Close()
	if !bytes.Equal(lastBody, want) {
		t.Fatalf("differing project body mismatch:\ngot:  %q\nwant: %q", lastBody, want)
	}
}

func TestProxyStreamingArrivesBeforeUpstreamFinishes(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	releaseChunk2 := make(chan struct{})
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"chunk\":1}\n\n"))
		if fl != nil {
			fl.Flush()
		}
		<-releaseChunk2
		_, _ = w.Write([]byte("data: {\"chunk\":2}\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	client := &http.Client{Transport: newTestTransport()}
	resp, err := authedPost(client, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(`{"project":"proj-0"}`))
	if err != nil {
		t.Fatalf("SSE request failed: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	lineCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		line, err := reader.ReadString('\n')
		if err != nil {
			errCh <- err
			return
		}
		lineCh <- line
	}()

	select {
	case line := <-lineCh:
		if line != "data: {\"chunk\":1}\n" {
			t.Fatalf("first chunk = %q, want data: {\"chunk\":1}\\n", line)
		}
	case err := <-errCh:
		t.Fatalf("error reading first chunk: %v", err)
	case <-time.After(3 * time.Second):
		close(releaseChunk2)
		t.Fatalf("timed out waiting for first streamed chunk before upstream finished")
	}

	// Only NOW unblock chunk 2 on upstream!
	close(releaseChunk2)
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading remaining SSE bytes: %v", err)
	}
	if !strings.Contains(string(rest), `data: {"chunk":2}`) {
		t.Fatalf("missing second chunk in remaining stream: %q", rest)
	}
}

func TestProxy429RestAndSingleRetryAndMidStreamPassthrough(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
			makeAntigravityEntry("idx-1", "u1@example.com", "tok-1", "proj-1", now.Add(time.Hour), false),
			makeAntigravityEntry("idx-2", "u2@example.com", "tok-2", "proj-2", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var mu sync.Mutex
	var calls []struct {
		auth string
		body string
	}
	mode := "retry-once"
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		auth := r.Header.Get("Authorization")
		mu.Lock()
		calls = append(calls, struct {
			auth string
			body string
		}{auth: auth, body: string(b)})
		curMode := mode
		mu.Unlock()

		switch curMode {
		case "retry-once":
			if auth == "Bearer tok-0" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":"from-retry"}`))

		case "both-429":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`))

		case "midstream-429":
			if auth == "Bearer tok-1" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fl, _ := w.(http.Flusher)
				_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hello\"}]}}]}}\n\n"))
				if fl != nil {
					fl.Flush()
				}
				_, _ = w.Write([]byte("data: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\",\"message\":\"Quota exceeded\"}}\n\n"))
				if fl != nil {
					fl.Flush()
				}
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":"on-next-account"}`))
		}
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	client := &http.Client{Transport: newTestTransport()}

	// Part 1: Pre-byte 429 on tok-0 -> rests idx-0 -> retries ONCE on tok-1 (with proj-1 patched!) -> returns 200.
	resp, err := authedPost(client, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", "application/json",
		strings.NewReader(`{"project":"aicode-consumers","sessionId":"conv-retry"}`))
	if err != nil {
		t.Fatalf("retry-once request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != `{"ok":"from-retry"}` {
		t.Fatalf("retry-once got status=%d body=%q, want 200 from-retry", resp.StatusCode, body)
	}
	mu.Lock()
	if len(calls) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 upstream attempts, got %d", len(calls))
	}
	if calls[0].auth != "Bearer tok-0" || !strings.Contains(calls[0].body, `"project":"proj-0"`) {
		t.Errorf("attempt 1 mismatch: %+v", calls[0])
	}
	if calls[1].auth != "Bearer tok-1" || !strings.Contains(calls[1].body, `"project":"proj-1"`) {
		t.Errorf("attempt 2 mismatch: %+v", calls[1])
	}
	// Part 2: Mid-stream 429 AFTER bytes written on tok-1 -> passed through unchanged (no retry!),
	// AND rests idx-1 so the NEXT request for conv-retry moves to idx-2!
	mode = "midstream-429"
	calls = nil
	mu.Unlock()

	resp, err = authedPost(client, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", "application/json",
		strings.NewReader(`{"project":"aicode-consumers","sessionId":"conv-retry"}`))
	if err != nil {
		t.Fatalf("midstream-429 request failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("midstream-429 status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), `"hello"`) || !strings.Contains(string(body), `"code":429`) {
		t.Fatalf("midstream-429 body was not passed through intact: %q", body)
	}
	mu.Lock()
	if len(calls) != 1 {
		mu.Unlock()
		t.Fatalf("midstream-429 must NOT retry after bytes were written; got %d upstream calls", len(calls))
	}
	calls = nil
	mu.Unlock()

	// Next request for conv-retry must move to idx-2 (tok-2) because idx-1 rested after the mid-stream 429.
	resp, err = authedPost(client, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", "application/json",
		strings.NewReader(`{"project":"aicode-consumers","sessionId":"conv-retry"}`))
	if err != nil {
		t.Fatalf("post-midstream request failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != `{"ok":"on-next-account"}` {
		t.Fatalf("post-midstream got status=%d body=%q", resp.StatusCode, body)
	}
	mu.Lock()
	if len(calls) != 1 || calls[0].auth != "Bearer tok-2" {
		t.Fatalf("expected next request on tok-2, got %+v", calls)
	}
	mu.Unlock()

	// Part 3: When BOTH initial account and retry account return 429, only ONE retry happens and 429 is passed through.
	now = now.Add(2 * time.Hour) // all 3 accounts wake up
	mu.Lock()
	mode = "both-429"
	calls = nil
	mu.Unlock()
	resp, err = authedPost(client, proxySrv.URL+"/v1internal:loadCodeAssist", "application/json", strings.NewReader(`{"metadata":{}}`))
	if err != nil {
		t.Fatalf("both-429 request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("both-429 status = %d, want 429", resp.StatusCode)
	}
	mu.Lock()
	if len(calls) != 2 {
		t.Fatalf("both-429 made %d upstream calls, want exactly 2 (initial + 1 retry)", len(calls))
	}
	mu.Unlock()
}

func TestProxyConversationStickinessAcrossRequests(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
			makeAntigravityEntry("idx-1", "u1@example.com", "tok-1", "proj-1", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var lastAuth atomic.Value
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(10 * time.Minute)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	client := &http.Client{Transport: newTestTransport()}

	send := func(body string) string {
		t.Helper()
		resp, err := authedPost(client, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		return lastAuth.Load().(string)
	}

	// Start cascade-A on tok-0 (using request.labels.cascade_id as real agy does).
	if got := send(`{"request":{"labels":{"cascade_id":"cascade-A"}}}`); got != "Bearer tok-0" {
		t.Fatalf("cascade-A turn 1 = %q, want Bearer tok-0", got)
	}
	// Rest idx-0; start cascade-B -> gets tok-1.
	pool.MarkResting("idx-0")
	if got := send(`{"request":{"labels":{"cascade_id":"cascade-B"}}}`); got != "Bearer tok-1" {
		t.Fatalf("cascade-B turn 1 = %q, want Bearer tok-1", got)
	}
	// Wake idx-0 up: current account is idx-0 again, but cascade-B MUST keep tok-1!
	now = now.Add(11 * time.Minute)
	if got := send(`{"request":{"labels":{"cascade_id":"cascade-B"}}}`); got != "Bearer tok-1" {
		t.Fatalf("cascade-B turn 2 after idx-0 woke = %q, want Bearer tok-1", got)
	}
	// Request without conversation uses current account (tok-0).
	if got := send(`{"metadata":{"ideType":"ANTIGRAVITY"}}`); got != "Bearer tok-0" {
		t.Fatalf("no-conv request = %q, want Bearer tok-0", got)
	}
	// Now rest idx-1: cascade-B MUST move to current account (tok-0).
	pool.MarkResting("idx-1")
	if got := send(`{"request":{"labels":{"cascade_id":"cascade-B"}}}`); got != "Bearer tok-0" {
		t.Fatalf("cascade-B after idx-1 rested = %q, want Bearer tok-0", got)
	}
}

func TestProxyBodySizeLimit32MiB(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var upstreamHits atomic.Int32
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		n, _ := io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "%d", n)
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	client := &http.Client{Transport: newTestTransport()}

	// Exact 32 MiB body -> accepted (200).
	exact := bytes.Repeat([]byte("a"), maxBodyBytes)
	resp, err := authedPost(client, proxySrv.URL+"/v1internal:loadCodeAssist", "application/octet-stream", bytes.NewReader(exact))
	if err != nil {
		t.Fatalf("32 MiB request failed: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(b) != fmt.Sprintf("%d", maxBodyBytes) {
		t.Fatalf("32 MiB exact: status=%d body=%q", resp.StatusCode, b)
	}

	// 32 MiB + 1 byte -> 413 from plugin, upstream NOT called!
	tooBig := bytes.Repeat([]byte("a"), maxBodyBytes+1)
	resp, err = authedPost(client, proxySrv.URL+"/v1internal:loadCodeAssist", "application/octet-stream", bytes.NewReader(tooBig))
	if err != nil {
		t.Fatalf("32 MiB+1 request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("32 MiB+1 status = %d, want 413", resp.StatusCode)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("upstreamHits = %d, want 1 (413 must not reach upstream)", upstreamHits.Load())
	}

	// Chunked (unknown Content-Length) 32 MiB + 1 byte -> also 413 from plugin!
	pr, pw := io.Pipe()
	go func() {
		chunk := bytes.Repeat([]byte("b"), 1<<20)
		for i := 0; i < 32; i++ {
			if _, err := pw.Write(chunk); err != nil {
				return
			}
		}
		_, _ = pw.Write([]byte("x"))
		_ = pw.Close()
	}()
	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:loadCodeAssist", pr)
	req.Header.Set("Authorization", "Bearer "+testCallerSecret)
	req.ContentLength = -1
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("chunked 32 MiB+1 request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked 32 MiB+1 status = %d, want 413", resp.StatusCode)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("upstreamHits after chunked 413 = %d, want 1", upstreamHits.Load())
	}
}

func TestProxyLoggingNoTokenEmailHeaderOrBody(t *testing.T) {
	const (
		secretToken  = "ya29.SUPER_SECRET_ACCESS_TOKEN_987654321"
		secretEmail  = "private.owner@example.com"
		secretHeader = "SECRET_HEADER_VALUE_XYZ"
		secretBody   = "SECRET_PROMPT_BODY_CONTENT"
		clientToken  = "CLIENT_PLACEHOLDER_TOKEN_ABC_0123456789"
		wrongToken   = "WRONG_CALLER_TOKEN_XYZ_0123456789ABCDEF"
	)
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-00", secretEmail, secretToken, "proj-0", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxy.SetCallerSecret(clientToken)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	client := &http.Client{Transport: newTestTransport()}

	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:loadCodeAssist?secret_q=dontlog", strings.NewReader(`{"note":"`+secretBody+`"}`))
	req.Header.Set("Authorization", "Bearer "+clientToken)
	req.Header.Set("X-Sensitive", secretHeader)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()

	// Also send an authenticated 404 request and a refused 403 request to verify neither leaks secrets.
	req404, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/not-a-valid-route", nil)
	req404.Header.Set("Authorization", "Bearer "+clientToken)
	resp404, err := client.Do(req404)
	if err != nil {
		t.Fatalf("404 request failed: %v", err)
	}
	_ = resp404.Body.Close()

	req403, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/oauth2/v2/userinfo", nil)
	req403.Header.Set("Authorization", "Bearer "+wrongToken)
	resp403, err := client.Do(req403)
	if err != nil {
		t.Fatalf("403 request failed: %v", err)
	}
	_ = resp403.Body.Close()

	logs := fh.logSnapshot()
	if len(logs) != 3 {
		t.Fatalf("got %d host.log calls, want 3 (one per request)", len(logs))
	}

	// Verify first log has path, account_index, status.
	first := logs[0]
	if first.Fields["path"] != "/v1internal:loadCodeAssist" {
		t.Errorf("log[0] path = %v, want /v1internal:loadCodeAssist", first.Fields["path"])
	}
	if first.Fields["status"] != float64(200) {
		t.Errorf("log[0] status = %v, want 200", first.Fields["status"])
	}
	if first.Fields["account_index"] != float64(0) {
		t.Errorf("log[0] account_index = %v, want 0", first.Fields["account_index"])
	}

	// Verify NO log line contains any secret!
	rawLogs, _ := json.Marshal(logs)
	for _, secret := range []string{secretToken, secretEmail, secretHeader, secretBody, clientToken, wrongToken, "dontlog"} {
		if strings.Contains(string(rawLogs), secret) {
			t.Errorf("host.log leaked forbidden string %q in logs: %s", secret, string(rawLogs))
		}
	}
}

func TestProxyNon429QuotaErrorRestsAccountAndPassesThrough(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
			makeAntigravityEntry("idx-1", "u1@example.com", "tok-1", "proj-1", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var mu sync.Mutex
	var auths []string
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		auths = append(auths, auth)
		mu.Unlock()
		if auth == "Bearer tok-0" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":"from-idx-1"}`))
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	client := &http.Client{Transport: newTestTransport()}

	// First request gets 403 QUOTA_EXHAUSTED: passed through as-is (no retry), AND idx-0 rests.
	resp, err := authedPost(client, proxySrv.URL+"/v1internal:loadCodeAssist", "application/json", strings.NewReader(`{"metadata":{}}`))
	if err != nil {
		t.Fatalf("req 1 failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "QUOTA_EXHAUSTED") {
		t.Fatalf("req 1 got status=%d body=%q, want 403 QUOTA_EXHAUSTED", resp.StatusCode, body)
	}

	// Second request moves to idx-1 because idx-0 rested.
	resp, err = authedPost(client, proxySrv.URL+"/v1internal:loadCodeAssist", "application/json", strings.NewReader(`{"metadata":{}}`))
	if err != nil {
		t.Fatalf("req 2 failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":"from-idx-1"}` {
		t.Fatalf("req 2 got status=%d body=%q, want 200 from-idx-1", resp.StatusCode, body)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(auths) != 2 || auths[0] != "Bearer tok-0" || auths[1] != "Bearer tok-1" {
		t.Fatalf("upstream auth sequence = %v, want [Bearer tok-0, Bearer tok-1]", auths)
	}
}

func TestProxyGzippedSSEPassesThroughRawBytesAndRestsOnMidStream429(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
			makeAntigravityEntry("idx-1", "u1@example.com", "tok-1", "proj-1", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	var gzPayload bytes.Buffer
	gw := gzip.NewWriter(&gzPayload)
	_, _ = gw.Write([]byte("data: {\"response\":{\"candidates\":[]}}\n\n"))
	_, _ = gw.Write([]byte("data: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n"))
	_ = gw.Close()
	rawGzipped := gzPayload.Bytes()

	var mu sync.Mutex
	var auths []string
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		auths = append(auths, auth)
		mu.Unlock()
		if auth == "Bearer tok-0" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(rawGzipped)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":"switched"}`))
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	client := &http.Client{Transport: newTestTransport()}

	// Request 1: raw gzipped SSE bytes arrive unchanged (not decompressed by proxy), and idx-0 rests.
	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(`{"project":"proj-0"}`))
	req.Header.Set("Authorization", "Bearer "+testCallerSecret)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("req 1 failed: %v", err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(gotBody, rawGzipped) {
		t.Fatalf("gzipped SSE was altered: status=%d ce=%q bytesEqual=%v", resp.StatusCode, resp.Header.Get("Content-Encoding"), bytes.Equal(gotBody, rawGzipped))
	}

	// Request 2: must move to idx-1 because gzipped mid-stream 429 rested idx-0.
	resp, err = authedPost(client, proxySrv.URL+"/v1internal:loadCodeAssist", "application/json", strings.NewReader(`{"metadata":{}}`))
	if err != nil {
		t.Fatalf("req 2 failed: %v", err)
	}
	body2, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body2) != `{"ok":"switched"}` {
		t.Fatalf("req 2 got status=%d body=%q, want 200 switched", resp.StatusCode, body2)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auths) != 2 || auths[0] != "Bearer tok-0" || auths[1] != "Bearer tok-1" {
		t.Fatalf("auths = %v, want [Bearer tok-0, Bearer tok-1]", auths)
	}
}

func TestProxyNoAccounts503AllResting429AndConcurrentRace(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{}
	installFakeHost(t, fh)

	var hits atomic.Int32
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer cloudSrv.Close()

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }
	targetURL := mustParseURL(t, cloudSrv.URL)
	proxy := newTestSwitchProxy(pool, upstreams{cloudCode: targetURL, aiCode: targetURL, userInfo: targetURL}, newTestTransport(), emitHostLog)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	client := &http.Client{Transport: newTestTransport()}

	// 0 accounts -> 503 without hitting upstream.
	resp, err := authedPost(client, proxySrv.URL+"/v1internal:loadCodeAssist", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("0-accounts request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("0 accounts status = %d, want 503", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hit with 0 accounts")
	}

	// Add 2 accounts, advance past 30s so pool refreshes, then rest both -> plugin STILL sends upstream
	// on the soonest-waking account (never refuses on its own) and passes upstream's answer through.
	fh.mu.Lock()
	fh.entries = []fakeAuthEntry{
		makeAntigravityEntry("idx-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
		makeAntigravityEntry("idx-1", "u1@example.com", "tok-1", "proj-1", now.Add(time.Hour), false),
	}
	fh.mu.Unlock()
	now = now.Add(31 * time.Second)
	pool.MarkRestingFor("idx-0", "", time.Hour)
	pool.MarkRestingFor("idx-1", "", 10*time.Second)

	resp, err = authedPost(client, proxySrv.URL+"/v1internal:loadCodeAssist", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("all-resting request failed: %v", err)
	}
	allRestBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(allRestBody) != `{"ok":true}` {
		t.Fatalf("all resting: status=%d body=%q, want upstream 200 pass-through", resp.StatusCode, string(allRestBody))
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1 (all-resting request must still go upstream)", hits.Load())
	}

	// Wake accounts up and run 16 concurrent requests under -race.
	now = now.Add(2 * time.Hour)
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"project":"aicode-consumers","sessionId":"conv-%d"}`, n%4)
			r, err := authedPost(client, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", "application/json", strings.NewReader(body))
			if err != nil {
				errCh <- err
				return
			}
			_, _ = io.ReadAll(r.Body)
			_ = r.Body.Close()
			if r.StatusCode != 200 {
				errCh <- fmt.Errorf("got status %d", r.StatusCode)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent request error: %v", err)
	}
}


