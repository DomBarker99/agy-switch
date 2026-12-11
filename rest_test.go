package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(t time.Time) *testClock {
	return &testClock{now: t}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type restTestHarness struct {
	t        *testing.T
	clock    *testClock
	pool     *accountPool
	proxySrv *httptest.Server
	client   *http.Client
	doneCh   chan struct{}
}

func newRestTestHarness(t *testing.T, restDur time.Duration, start time.Time, accountCount int, handler http.HandlerFunc) *restTestHarness {
	t.Helper()
	clock := newTestClock(start)
	entries := make([]fakeAuthEntry, 0, accountCount)
	for i := 0; i < accountCount; i++ {
		entries = append(entries, makeAntigravityEntry(
			fmt.Sprintf("idx-%d", i),
			fmt.Sprintf("u%d@example.com", i),
			fmt.Sprintf("tok-%d", i),
			fmt.Sprintf("proj-%d", i),
			start.Add(240*time.Hour),
			false,
		))
	}
	fh := &fakeHost{entries: entries}
	installFakeHost(t, fh)

	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)

	pool := newAccountPool(restDur)
	pool.now = clock.Now
	doneCh := make(chan struct{}, 64)
	logFn := func(path string, accountIndex int, authIndex string, status int) {
		emitHostLog(path, accountIndex, authIndex, status)
		select {
		case doneCh <- struct{}{}:
		default:
		}
	}

	targetURL := mustParseURL(t, upstream.URL)
	proxy := newTestSwitchProxy(pool, upstreams{
		cloudCode: targetURL,
		aiCode:    targetURL,
		userInfo:  targetURL,
	}, newTestTransport(), logFn)
	proxySrv := httptest.NewServer(proxy)
	t.Cleanup(proxySrv.Close)

	return &restTestHarness{
		t:        t,
		clock:    clock,
		pool:     pool,
		proxySrv: proxySrv,
		client:   &http.Client{Transport: newTestTransport()},
		doneCh:   doneCh,
	}
}

func (h *restTestHarness) post(path, body string) (int, http.Header, string) {
	h.t.Helper()
	resp, err := authedPost(h.client, h.proxySrv.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		h.t.Fatalf("POST %s failed: %v", path, err)
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		h.t.Fatalf("read POST %s body: %v", path, err)
	}
	select {
	case <-h.doneCh:
	case <-time.After(2 * time.Second):
		h.t.Fatalf("timed out waiting for ServeHTTP completion on %s", path)
	}
	return resp.StatusCode, resp.Header.Clone(), string(b)
}

func TestRestQuotaRetryInfo90s(t *testing.T) {
	start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var auths []string
	var rejectFirst atomic.Bool
	rejectFirst.Store(true)

	h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		auths = append(auths, auth)
		mu.Unlock()
		if auth == "Bearer tok-0" && rejectFirst.CompareAndSwap(true, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"90s"}]}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"auth":%q}`, auth)
	})

	reqBody := `{"model":"gemini-4-neon","project":"aicode-consumers"}`

	// Request 1: tok-0 gets 429 QUOTA_EXHAUSTED with RetryInfo 90s -> retries once on tok-1 -> 200.
	status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
		t.Fatalf("req 1: status=%d body=%q, want 200 from tok-1", status, body)
	}

	// At +89s, idx-0 must still be resting for gemini-4-neon -> uses tok-1.
	h.clock.Advance(89 * time.Second)
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
		t.Fatalf("req 2 (+89s): status=%d body=%q, want 200 from tok-1 (idx-0 still resting)", status, body)
	}

	// At +91s (well under 1h rest_seconds!), idx-0 must wake up -> uses tok-0 again.
	h.clock.Advance(2 * time.Second)
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
		t.Fatalf("req 3 (+91s): status=%d body=%q, want 200 from tok-0 (idx-0 should wake at 90s, not 1h)", status, body)
	}
}

func TestRestQuotaResetsInMessage3723s(t *testing.T) {
	start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	var rejectFirst atomic.Bool
	rejectFirst.Store(true)

	h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer tok-0" && rejectFirst.CompareAndSwap(true, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			// Matches the exact shape Google sent on 11 Dec (p3c-plain.err), with 1h2m3s = 3723s.
			_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 1h2m3s."}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"auth":%q}`, auth)
	})

	reqBody := `{"model":"gemini-4-neon","project":"aicode-consumers"}`

	status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
		t.Fatalf("req 1: status=%d body=%q, want 200 from tok-1", status, body)
	}

	// At +3722s (past 3600s rest_seconds, 1s before 1h2m3s = 3723s!), idx-0 must STILL be resting.
	h.clock.Advance(3722 * time.Second)
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
		t.Fatalf("req 2 (+3722s): status=%d body=%q, want 200 from tok-1 (idx-0 still resting until 3723s)", status, body)
	}

	// At +3724s, idx-0 wakes up -> uses tok-0.
	h.clock.Advance(2 * time.Second)
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
		t.Fatalf("req 3 (+3724s): status=%d body=%q, want 200 from tok-0 (idx-0 should wake at 3723s)", status, body)
	}
}

func TestRestRateLimitRetryDelay5sAndDefault30s(t *testing.T) {
	t.Run("retryDelay 5s rests 5s", func(t *testing.T) {
		start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
		var rejectFirst atomic.Bool
		rejectFirst.Store(true)

		h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if auth == "Bearer tok-0" && rejectFirst.CompareAndSwap(true, false) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"5s"}]}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"auth":%q}`, auth)
		})

		reqBody := `{"model":"claude-sonnet-5-5","project":"aicode-consumers"}`
		status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
			t.Fatalf("req 1: status=%d body=%q, want 200 from tok-1", status, body)
		}

		h.clock.Advance(4 * time.Second)
		status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
			t.Fatalf("req 2 (+4s): status=%d body=%q, want 200 from tok-1", status, body)
		}

		h.clock.Advance(2 * time.Second)
		status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
			t.Fatalf("req 3 (+6s): status=%d body=%q, want 200 from tok-0 (rate-limit 5s expired)", status, body)
		}
	})

	t.Run("rate limit with no delay rests 30s", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{
				name: "RATE_LIMIT_EXCEEDED without delay",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			},
			{
				name: "MODEL_CAPACITY_EXHAUSTED without delay",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`,
			},
			{
				name: "plain 429 without quota reason or delay",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource has been exhausted (e.g. check quota)."}}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
				var rejectFirst atomic.Bool
				rejectFirst.Store(true)

				h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
					auth := r.Header.Get("Authorization")
					if auth == "Bearer tok-0" && rejectFirst.CompareAndSwap(true, false) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, `{"auth":%q}`, auth)
				})

				reqBody := `{"model":"claude-sonnet-5-5"}`
				status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
				if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
					t.Fatalf("req 1: status=%d body=%q, want 200 from tok-1", status, body)
				}

				h.clock.Advance(29 * time.Second)
				status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
				if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
					t.Fatalf("req 2 (+29s): status=%d body=%q, want 200 from tok-1", status, body)
				}

				h.clock.Advance(2 * time.Second)
				status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
				if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
					t.Fatalf("req 3 (+31s): status=%d body=%q, want 200 from tok-0 (default 30s expired)", status, body)
				}
			})
		}
	})
}

func TestRestRateLimitDelayCappedAt240s(t *testing.T) {
	cases := []struct {
		name       string
		retryAfter string
		body       string
	}{
		{
			name: "RATE_LIMIT_EXCEEDED with RetryInfo 3600s",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","domain":"daily-cloudcode-pa.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3600s"}]}}`,
		},
		{
			name:       "RATE_LIMIT_EXCEEDED with Retry-After 3600 header",
			retryAfter: "3600",
			body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
		},
		{
			name: "MODEL_CAPACITY_EXHAUSTED with RetryInfo 1h",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1h"}]}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
			var rejectFirst atomic.Bool
			rejectFirst.Store(true)

			h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				if auth == "Bearer tok-0" && rejectFirst.CompareAndSwap(true, false) {
					w.Header().Set("Content-Type", "application/json")
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, `{"auth":%q}`, auth)
			})

			reqBody := `{"model":"gemini-4-neon"}`
			status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
			if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
				t.Fatalf("req 1: status=%d body=%q, want 200 from tok-1", status, body)
			}

			// At +239s, idx-0 is still resting.
			h.clock.Advance(239 * time.Second)
			status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
			if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
				t.Fatalf("req 2 (+239s): status=%d body=%q, want 200 from tok-1", status, body)
			}

			// At +241s, the 240s ceiling has expired -> idx-0 wakes up!
			h.clock.Advance(2 * time.Second)
			status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
			if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
				t.Fatalf("req 3 (+241s): status=%d body=%q, want 200 from tok-0 (delay capped at 240s)", status, body)
			}
		})
	}
}

func TestRestPerModelIsolationAndNoModelWholeAccount(t *testing.T) {
	start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	var rejectModelA atomic.Bool
	rejectModelA.Store(true)
	var rejectNoModel atomic.Bool

	h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &payload)

		if auth == "Bearer tok-0" && payload.Model == "gemini-4-neon" && rejectModelA.CompareAndSwap(true, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"600s"}]}}`))
			return
		}
		if auth == "Bearer tok-0" && payload.Model == "" && rejectNoModel.CompareAndSwap(true, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"120s"}]}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"auth":%q,"model":%q}`, auth, payload.Model)
	})

	// 1. Refusal for gemini-4-neon on tok-0 -> retries on tok-1 and rests (idx-0, gemini-4-neon).
	status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"gemini-4-neon"}`)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1","model":"gemini-4-neon"}` {
		t.Fatalf("model A req 1: status=%d body=%q", status, body)
	}

	// 2. Model B (claude-sonnet-5-5) MUST STILL use tok-0!
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"claude-sonnet-5-5"}`)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-0","model":"claude-sonnet-5-5"}` {
		t.Fatalf("model B req while model A rested: status=%d body=%q, want tok-0", status, body)
	}

	// 3. Model-less request MUST STILL use tok-0!
	status, _, body = h.post("/v1internal:loadCodeAssist", `{"metadata":{}}`)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-0","model":""}` {
		t.Fatalf("no-model req while model A rested: status=%d body=%q, want tok-0", status, body)
	}

	// 4. Another request for model A still routes to tok-1.
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"gemini-4-neon"}`)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1","model":"gemini-4-neon"}` {
		t.Fatalf("model A req 2: status=%d body=%q, want tok-1", status, body)
	}

	// 5. A refusal on a request with NO model rests the whole account (including model B) for 120s.
	rejectNoModel.Store(true)
	status, _, body = h.post("/v1internal:loadCodeAssist", `{"metadata":{}}`)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1","model":""}` {
		t.Fatalf("no-model refusal retry: status=%d body=%q, want tok-1", status, body)
	}
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"claude-sonnet-5-5"}`)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1","model":"claude-sonnet-5-5"}` {
		t.Fatalf("model B while whole account rested: status=%d body=%q, want tok-1", status, body)
	}

	// After 121s, whole-account rest expires so model B returns to tok-0, while model A (600s) stays on tok-1.
	h.clock.Advance(121 * time.Second)
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"claude-sonnet-5-5"}`)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-0","model":"claude-sonnet-5-5"}` {
		t.Fatalf("model B after 121s: status=%d body=%q, want tok-0", status, body)
	}
	status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"gemini-4-neon"}`)
	if status != http.StatusOK || body != `{"auth":"Bearer tok-1","model":"gemini-4-neon"}` {
		t.Fatalf("model A after 121s: status=%d body=%q, want tok-1 (still resting until 600s)", status, body)
	}
}

func TestRestAllRestingSingleAccountStillGoesUpstream(t *testing.T) {
	start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	var hits atomic.Int32

	const googleBody1 = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 102h59m53s."}}`
	const googleBody2 = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 102h59m40s."}}`

	h := newRestTestHarness(t, time.Hour, start, 1, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		switch n {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Google-Attempt", "one")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(googleBody1))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Google-Attempt", "two")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(googleBody2))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Google-Attempt", "three")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":"recovered"}`))
		}
	})

	reqBody := `{"model":"gemini-4-neon"}`

	// Request 1: only account gets Google's 429 -> passed through unchanged, account rests 102h59m53s.
	status, hdr, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusTooManyRequests || hdr.Get("X-Google-Attempt") != "one" || body != googleBody1 {
		t.Fatalf("req 1: status=%d hdr=%q body=%q", status, hdr.Get("X-Google-Attempt"), body)
	}

	// Request 2 while resting: plugin MUST NOT refuse on its own; request goes upstream and Google's exact 429 reaches caller!
	h.clock.Advance(13 * time.Second)
	status, hdr, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if hits.Load() != 2 {
		t.Fatalf("req 2 hits = %d, want 2 (plugin refused on its own instead of forwarding)", hits.Load())
	}
	if status != http.StatusTooManyRequests || hdr.Get("X-Google-Attempt") != "two" || body != googleBody2 {
		t.Fatalf("req 2: status=%d hdr=%q body=%q, want Google's exact second 429", status, hdr.Get("X-Google-Attempt"), body)
	}

	// Request 3 while still resting: if Google answers 200 OK, caller gets Google's 200 OK unchanged!
	h.clock.Advance(5 * time.Second)
	status, hdr, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if hits.Load() != 3 {
		t.Fatalf("req 3 hits = %d, want 3", hits.Load())
	}
	if status != http.StatusOK || hdr.Get("X-Google-Attempt") != "three" || body != `{"ok":"recovered"}` {
		t.Fatalf("req 3: status=%d hdr=%q body=%q, want 200 recovered", status, hdr.Get("X-Google-Attempt"), body)
	}
}

func TestRestAllRestingMultiAccountPicksSoonestWaking(t *testing.T) {
	start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var auths []string
	var phase atomic.Int32 // 0 = both refuse (idx-0 2h, idx-1 15s), 1 = succeed and record chosen account

	h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		auths = append(auths, auth)
		mu.Unlock()
		if phase.Load() == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			if auth == "Bearer tok-0" {
				_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 2h."}}`))
			} else {
				_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"15s"}]}}`))
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"chosen":%q}`, auth)
	})

	reqBody := `{"model":"gemini-4-neon"}`

	// Request 1: idx-0 refuses (rests 2h) -> retries once on idx-1 -> idx-1 refuses (rests 15s) -> 429 passed through.
	status, _, _ := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusTooManyRequests {
		t.Fatalf("req 1 status = %d, want 429", status)
	}

	// Now both idx-0 (wakes at +2h) and idx-1 (wakes at +15s) are resting.
	// Request 2 at +1s MUST go upstream on idx-1 (soonest-waking)!
	phase.Store(1)
	h.clock.Advance(1 * time.Second)
	status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
	if status != http.StatusOK || body != `{"chosen":"Bearer tok-1"}` {
		t.Fatalf("req 2 while all resting: status=%d body=%q, want 200 on soonest-waking tok-1", status, body)
	}
}

func TestRestDelayPrecedenceAndTimestampAndMidStream(t *testing.T) {
	t.Run("quota delay source precedence", func(t *testing.T) {
		start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
		ts180 := start.Add(180 * time.Second).Format(time.RFC3339)

		cases := []struct {
			name       string
			restSec    time.Duration
			retryAfter string
			body       string
			wantDelay  time.Duration
		}{
			{
				name:       "RetryInfo beats ErrorInfo metadata, Retry-After, and message",
				restSec:    time.Hour,
				retryAfter: "240",
				body:       fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 300s.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetDelay":"120s","quotaResetTimeStamp":%q}},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"90s"}]}}`, ts180),
				wantDelay:  90 * time.Second,
			},
			{
				name:       "ErrorInfo quotaResetDelay beats timestamp, Retry-After, and message",
				restSec:    time.Hour,
				retryAfter: "240",
				body:       fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 300s.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetDelay":"120s","quotaResetTimeStamp":%q}}]}}`, ts180),
				wantDelay:  120 * time.Second,
			},
			{
				name:       "ErrorInfo quotaResetTimeStamp beats Retry-After and message",
				restSec:    time.Hour,
				retryAfter: "240",
				body:       fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 300s.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":%q}}]}}`, ts180),
				wantDelay:  180 * time.Second,
			},
			{
				name:       "Retry-After beats message",
				restSec:    time.Hour,
				retryAfter: "240",
				body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 300s.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
				wantDelay:  240 * time.Second,
			},
			{
				name:      "LocalizedMessage Resets in beats fallback rest_seconds",
				restSec:   time.Hour,
				body:      `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Resets in 300s."}]}}`,
				wantDelay: 300 * time.Second,
			},
			{
				name:      "no delay falls back to configured rest_seconds",
				restSec:   150 * time.Second,
				body:      `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
				wantDelay: 150 * time.Second,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var rejectFirst atomic.Bool
				rejectFirst.Store(true)

				h := newRestTestHarness(t, tc.restSec, start, 2, func(w http.ResponseWriter, r *http.Request) {
					auth := r.Header.Get("Authorization")
					if auth == "Bearer tok-0" && rejectFirst.CompareAndSwap(true, false) {
						w.Header().Set("Content-Type", "application/json")
						if tc.retryAfter != "" {
							w.Header().Set("Retry-After", tc.retryAfter)
						}
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, `{"auth":%q}`, auth)
				})

				reqBody := `{"model":"gemini-4-neon"}`
				status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
				if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
					t.Fatalf("req 1: status=%d body=%q, want 200 from tok-1", status, body)
				}

				h.clock.Advance(tc.wantDelay - time.Second)
				status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
				if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
					t.Fatalf("req 2 (at %v): status=%d body=%q, want tok-1 still active", tc.wantDelay-time.Second, status, body)
				}

				h.clock.Advance(2 * time.Second)
				status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqBody)
				if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
					t.Fatalf("req 3 (at %v): status=%d body=%q, want tok-0 awake after %v", tc.wantDelay+time.Second, status, body, tc.wantDelay)
				}
			})
		}
	})

	t.Run("mid-stream SSE rate limit rests 10s for that model only", func(t *testing.T) {
		start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
		var rejectFirst atomic.Bool
		rejectFirst.Store(true)

		h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if auth == "Bearer tok-0" && rejectFirst.CompareAndSwap(true, false) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}}\n\n"))
				_, _ = w.Write([]byte("data: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\",\"details\":[{\"@type\":\"type.googleapis.com/google.rpc.ErrorInfo\",\"reason\":\"RATE_LIMIT_EXCEEDED\"},{\"@type\":\"type.googleapis.com/google.rpc.RetryInfo\",\"retryDelay\":\"10s\"}]}}\n\n"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"auth":%q}`, auth)
		})

		reqA := `{"model":"model-A"}`
		reqB := `{"model":"model-B"}`

		status, _, _ := h.post("/v1internal:streamGenerateContent?alt=sse", reqA)
		if status != http.StatusOK {
			t.Fatalf("mid-stream req 1 status=%d, want 200", status)
		}

		// Model B still uses tok-0.
		status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", reqB)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
			t.Fatalf("model B after mid-stream refusal on model A: status=%d body=%q, want tok-0", status, body)
		}

		// At +9s, model A uses tok-1.
		h.clock.Advance(9 * time.Second)
		status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqA)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
			t.Fatalf("model A at +9s: status=%d body=%q, want tok-1", status, body)
		}

		// At +11s, model A wakes up on tok-0!
		h.clock.Advance(2 * time.Second)
		status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqA)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
			t.Fatalf("model A at +11s: status=%d body=%q, want tok-0", status, body)
		}
	})

	t.Run("gzipped 429 classified and passed through unchanged when single account", func(t *testing.T) {
		start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
		var gzBuf bytes.Buffer
		gw := gzip.NewWriter(&gzBuf)
		_, _ = gw.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"75s"}]}}`))
		_ = gw.Close()
		rawGzip := gzBuf.Bytes()

		var rejectFirst atomic.Bool
		rejectFirst.Store(true)

		h := newRestTestHarness(t, time.Hour, start, 1, func(w http.ResponseWriter, r *http.Request) {
			if rejectFirst.CompareAndSwap(true, false) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "gzip")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write(rawGzip)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		req, _ := http.NewRequest(http.MethodPost, h.proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(`{"model":"gemini-4-neon"}`))
		req.Header.Set("Authorization", "Bearer "+testCallerSecret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatalf("gzipped 429 request failed: %v", err)
		}
		gotBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		<-h.doneCh
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(gotBytes, rawGzip) {
			t.Fatalf("gzipped 429 altered: status=%d ce=%q equal=%v", resp.StatusCode, resp.Header.Get("Content-Encoding"), bytes.Equal(gotBytes, rawGzip))
		}

		// Even while resting, the next request on the single account still reaches upstream.
		status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"gemini-4-neon"}`)
		if status != http.StatusOK || body != `{"ok":true}` {
			t.Fatalf("second request after gzipped 429: status=%d body=%q, want 200", status, body)
		}
	})

	t.Run("large 429 body over 64 KiB passes through untruncated when not retried", func(t *testing.T) {
		start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
		padding := strings.Repeat("x", maxQuotaSniffBytes+20000)
		largeBody := fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 10m.","padding":%q}}`, padding)

		h := newRestTestHarness(t, time.Hour, start, 1, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(largeBody))
		})

		status, _, gotBody := h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"gemini-4-neon"}`)
		if status != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", status)
		}
		if len(gotBody) != len(largeBody) || gotBody != largeBody {
			t.Fatalf("large 429 body truncated/altered: got len %d, want %d", len(gotBody), len(largeBody))
		}
	})

	t.Run("non-429 structured 403 QUOTA_EXHAUSTED honors RetryInfo 90s for model only", func(t *testing.T) {
		start := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
		var rejectFirst atomic.Bool
		rejectFirst.Store(true)

		h := newRestTestHarness(t, time.Hour, start, 2, func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if auth == "Bearer tok-0" && rejectFirst.CompareAndSwap(true, false) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"90s"}]}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"auth":%q}`, auth)
		})

		reqA := `{"model":"model-A"}`
		status, _, _ := h.post("/v1internal:streamGenerateContent?alt=sse", reqA)
		if status != http.StatusForbidden {
			t.Fatalf("req 1 status = %d, want 403 passed through", status)
		}

		// Model B still uses tok-0.
		status, _, body := h.post("/v1internal:streamGenerateContent?alt=sse", `{"model":"model-B"}`)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
			t.Fatalf("model B: status=%d body=%q, want tok-0", status, body)
		}

		// At +89s model A uses tok-1.
		h.clock.Advance(89 * time.Second)
		status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqA)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-1"}` {
			t.Fatalf("model A (+89s): status=%d body=%q, want tok-1", status, body)
		}

		// At +91s model A wakes on tok-0!
		h.clock.Advance(2 * time.Second)
		status, _, body = h.post("/v1internal:streamGenerateContent?alt=sse", reqA)
		if status != http.StatusOK || body != `{"auth":"Bearer tok-0"}` {
			t.Fatalf("model A (+91s): status=%d body=%q, want tok-0", status, body)
		}
	})
}
