package main

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"testing"
	"time"
)

func TestInspectJSONBodyConversationID(t *testing.T) {
	t.Run("top-level sessionId wins over cascade_id", func(t *testing.T) {
		raw := []byte(`{"sessionId":"sess-top","request":{"labels":{"cascade_id":"casc-nested"}}}`)
		info := inspectJSONBody(raw)
		if info.ConversationID != "sess-top" {
			t.Fatalf("ConversationID = %q, want %q", info.ConversationID, "sess-top")
		}
	})

	t.Run("falls back to request.labels.cascade_id", func(t *testing.T) {
		raw := []byte(`{"project":"aicode-consumers","request":{"contents":[],"labels":{"cascade_id":"14b7b5aa-c63d-438b-8537-2725cb803e05","trajectory_id":"0e08304f"}}}`)
		info := inspectJSONBody(raw)
		if info.ConversationID != "14b7b5aa-c63d-438b-8537-2725cb803e05" {
			t.Fatalf("ConversationID = %q, want cascade_id", info.ConversationID)
		}
	})

	t.Run("no conversation id", func(t *testing.T) {
		raw := []byte(`{"project":"aicode-consumers"}`)
		info := inspectJSONBody(raw)
		if info.ConversationID != "" {
			t.Fatalf("ConversationID = %q, want empty", info.ConversationID)
		}
	})

	t.Run("invalid json returns empty", func(t *testing.T) {
		info := inspectJSONBody([]byte(`{not valid`))
		if info.ConversationID != "" || len(info.ProjectSpans) != 0 {
			t.Fatalf("expected empty bodyInfo for invalid JSON, got %+v", info)
		}
	})
}

func TestPatchProjectInBodyByteExact(t *testing.T) {
	// Deliberately unsorted keys, custom whitespace, HTML chars, float formatting,
	// nested "project" key, embedded JSON string mentioning "project", and trailing newline.
	original := []byte("{\n  \"z_first\": 1.00,\n  \"html\": \"<a>&b</a>\",\n  \"project\":  \"aicode-consumers\",\n  \"nested\": {\"project\": \"aicode-consumers\", \"note\": \"{\\\"project\\\":\\\"x\\\"}\"},\n  \"a_last\": true\n}\n")

	t.Run("matching project leaves every byte untouched", func(t *testing.T) {
		info := inspectJSONBody(original)
		out := patchProjectInBody(original, info, "aicode-consumers")
		if !bytes.Equal(out, original) {
			t.Fatalf("body modified when project matched:\ngot:  %q\nwant: %q", out, original)
		}
	})

	t.Run("differing project replaces only top-level value preserving every other byte", func(t *testing.T) {
		info := inspectJSONBody(original)
		out := patchProjectInBody(original, info, "my-other-proj-42")
		want := []byte("{\n  \"z_first\": 1.00,\n  \"html\": \"<a>&b</a>\",\n  \"project\":  \"my-other-proj-42\",\n  \"nested\": {\"project\": \"aicode-consumers\", \"note\": \"{\\\"project\\\":\\\"x\\\"}\"},\n  \"a_last\": true\n}\n")
		if !bytes.Equal(out, want) {
			t.Fatalf("patched body mismatch:\ngot:  %q\nwant: %q", out, want)
		}
	})

	t.Run("empty account project leaves body untouched", func(t *testing.T) {
		info := inspectJSONBody(original)
		out := patchProjectInBody(original, info, "")
		if !bytes.Equal(out, original) {
			t.Fatalf("body modified when account project_id empty")
		}
	})

	t.Run("body without top-level project is untouched even if nested project exists", func(t *testing.T) {
		nestedOnly := []byte(`{"metadata":{"ideType":"ANTIGRAVITY","project":"aicode-consumers"}}`)
		info := inspectJSONBody(nestedOnly)
		out := patchProjectInBody(nestedOnly, info, "other-proj")
		if !bytes.Equal(out, nestedOnly) {
			t.Fatalf("body without top-level project was modified:\ngot:  %q\nwant: %q", out, nestedOnly)
		}
	})

	t.Run("unicode escaped top-level project key is recognized", func(t *testing.T) {
		escaped := []byte(`{"\u0070roject":"old-p","keep":1.00}`)
		info := inspectJSONBody(escaped)
		out := patchProjectInBody(escaped, info, "new-p")
		want := []byte(`{"\u0070roject":"new-p","keep":1.00}`)
		if !bytes.Equal(out, want) {
			t.Fatalf("got %q, want %q", out, want)
		}
	})
}

func TestIsQuotaErrorDetection(t *testing.T) {
	quotaPayloads := []string{
		`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded"}}`,
		`{"error":{"code":8,"message":"Resource has been exhausted"}}`,
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
		`{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}}`,
		`[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}]`,
	}
	for _, p := range quotaPayloads {
		if !isQuotaErrorJSON([]byte(p)) {
			t.Errorf("isQuotaErrorJSON(%s) = false, want true", p)
		}
	}

	nonQuotaPayloads := []string{
		// Normal model response mentioning quota words in assistant text must NOT rest an account!
		`{"response":{"candidates":[{"content":{"parts":[{"text":"Handle RESOURCE_EXHAUSTED and QUOTA_EXHAUSTED and 429 errors."}]}}]}}`,
		`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"bad field"}}`,
		`{"error":{"code":500,"status":"INTERNAL","message":"internal error"}}`,
	}
	for _, p := range nonQuotaPayloads {
		if isQuotaErrorJSON([]byte(p)) {
			t.Errorf("isQuotaErrorJSON(%s) = true, want false", p)
		}
	}

	// Gzipped non-2xx quota error body
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write([]byte(`{"error":{"code":403,"status":"RESOURCE_EXHAUSTED","message":"You have exhausted your capacity"}}`))
	_ = gw.Close()
	if !isQuotaErrorBody(403, "gzip", gz.Bytes()) {
		t.Fatalf("isQuotaErrorBody failed to detect gzipped quota error")
	}
}

func TestIsQuotaErrorStructuredOnlyNoFreeTextMatch(t *testing.T) {
	// Free-text error bodies and JSON error.message text must NEVER trigger quota rest.
	nonQuotaCases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "404 HTML echoing quota_exhausted path",
			status: 404,
			body:   `<p>The requested URL <code>/v1internal:quota_exhausted</code> was not found.</p>`,
		},
		{
			name:   "404 HTML echoing resource_exhausted path",
			status: 404,
			body:   `<p>Not found: resource_exhausted</p>`,
		},
		{
			name:   "400 plain text quota exceeded",
			status: 400,
			body:   `bad request: quota exceeded`,
		},
		{
			name:   "500 plain text rate limit exceeded",
			status: 500,
			body:   `internal error: rate limit exceeded / exhausted your capacity`,
		},
		{
			name:   "400 structured JSON with quota words only in message",
			status: 400,
			body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Quota exceeded: resource_exhausted"}}`,
		},
		{
			name:   "403 structured JSON with quota words only in message",
			status: 403,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"You have exhausted your capacity"}}`,
		},
		{
			name:   "403 response.error with quota words only in message",
			status: 403,
			body:   `{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","message":"insufficient quota / out of quota"}}}`,
		},
		{
			name:   "400 JSON array error with quota words only in message",
			status: 400,
			body:   `[{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Quota exhausted"}}]`,
		},
		{
			name:   "200 JSON error wrapper with quota words only in message",
			status: 200,
			body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Resource has been exhausted"}}`,
		},
		{
			name:   "403 JSON with unlisted details reason",
			status: 403,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"quota exceeded","details":[{"reason":"API_KEY_INVALID"}]}}`,
		},
	}

	for _, tc := range nonQuotaCases {
		t.Run(tc.name, func(t *testing.T) {
			if isQuotaErrorBody(tc.status, "", []byte(tc.body)) {
				t.Errorf("isQuotaErrorBody(%d, %q) = true, want false", tc.status, tc.body)
			}
			if isQuotaErrorJSON([]byte(tc.body)) {
				t.Errorf("isQuotaErrorJSON(%q) = true, want false", tc.body)
			}
			// Also check gzipped form.
			var gz bytes.Buffer
			gw := gzip.NewWriter(&gz)
			_, _ = gw.Write([]byte(tc.body))
			_ = gw.Close()
			if isQuotaErrorBody(tc.status, "gzip", gz.Bytes()) {
				t.Errorf("isQuotaErrorBody(%d, gzip, %q) = true, want false", tc.status, tc.body)
			}
		})
	}

	// Structured signals that MUST still match:
	// HTTP 429 (even empty/plain body), code 429, code 8, status RESOURCE_EXHAUSTED, and all 5 listed reasons.
	if !isQuotaErrorBody(429, "", nil) {
		t.Errorf("HTTP 429 with empty body = false, want true")
	}
	if !isQuotaErrorBody(429, "", []byte("slow down")) {
		t.Errorf("HTTP 429 with plain body = false, want true")
	}
	structuredQuota := []string{
		`{"error":{"code":429}}`,
		`{"error":{"code":8}}`,
		`{"error":{"code":403,"status":"RESOURCE_EXHAUSTED"}}`,
		`{"response":{"error":{"code":8}}}`,
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"QUOTA_EXHAUSTED"}]}}`,
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"QUOTA_ENDPOINT_EXHAUSTED"}]}}`,
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"QUOTA_PRODUCT_EXHAUSTED"}]}}`,
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"QUOTA_RECIPE_EXHAUSTED"}]}}`,
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`,
	}
	for _, payload := range structuredQuota {
		if !isQuotaErrorBody(403, "", []byte(payload)) {
			t.Errorf("isQuotaErrorBody(403, %s) = false, want true", payload)
		}
	}
}

func TestInspectJSONBodyModel(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"top-level model", `{"model":"gemini-4-neon-low","project":"aicode-consumers"}`, "gemini-4-neon-low"},
		{"trimmed model", `{"model":"  claude-sonnet-5-5-low  "}`, "claude-sonnet-5-5-low"},
		{"unicode escaped key", `{"\u006dodel":"gemini-4-neon"}`, "gemini-4-neon"},
		{"nested model ignored", `{"request":{"model":"inner"}}`, ""},
		{"non-string model ignored", `{"model":42}`, ""},
		{"empty model", `{"model":"   "}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := inspectJSONBody([]byte(tc.raw))
			if info.Model != tc.want {
				t.Fatalf("inspectJSONBody(%s).Model = %q, want %q", tc.raw, info.Model, tc.want)
			}
		})
	}
}

func TestClassifyRefusalSortingAndDelayParsing(t *testing.T) {
	now := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	fallback := time.Hour

	cases := []struct {
		name     string
		status   int
		headers  http.Header
		body     string
		wantKind refusalKind
		wantRest time.Duration
	}{
		{
			name:     "real 11 Dec Google quota refusal Resets in 102h59m53s",
			status:   429,
			body:     `{"error":{"code":429,"message":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 102h59m53s.","status":"RESOURCE_EXHAUSTED"}}`,
			wantKind: refusalQuota,
			wantRest: 102*time.Hour + 59*time.Minute + 53*time.Second,
		},
		{
			name:     "real Google RATE_LIMIT_EXCEEDED with capacity ui message stays overload",
			status:   429,
			body:     `{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 0s.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","domain":"cloudcode-pa.googleapis.com","metadata":{"model":"claude-opus-4-6-thinking","quotaResetDelay":"479.417207ms","quotaResetTimeStamp":"2026-04-20T09:19:49Z","uiMessage":"true"}},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.479417207s"}]}}`,
			wantKind: refusalOverload,
			wantRest: 479417207 * time.Nanosecond,
		},
		{
			name:     "daily-cloudcode-pa hostname does not trigger daily hard quota",
			status:   429,
			body:     `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Too many requests on daily-cloudcode-pa.googleapis.com","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","domain":"daily-cloudcode-pa.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12s"}]}}`,
			wantKind: refusalOverload,
			wantRest: 12 * time.Second,
		},
		{
			name:     "standalone daily quota word triggers quota rest",
			status:   429,
			body:     `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Daily limit reached. Resets in 5h."}}`,
			wantKind: refusalQuota,
			wantRest: 5 * time.Hour,
		},
		{
			name:     "hard billing reason INSUFFICIENT_CREDITS triggers quota rest",
			status:   429,
			body:     `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_CREDITS"}]}}`,
			wantKind: refusalQuota,
			wantRest: fallback,
		},
		{
			name:     "transient TPU reason PREFILL_QUEUE_OVERLOADED stays overload",
			status:   429,
			body:     `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PREFILL_QUEUE_OVERLOADED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"7s"}]}}`,
			wantKind: refusalOverload,
			wantRest: 7 * time.Second,
		},
		{
			name:     "Retry-After HTTP-date parsed relative to now",
			status:   429,
			headers:  http.Header{"Retry-After": []string{now.Add(5 * time.Minute).UTC().Format(http.TimeFormat)}},
			body:     `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
			wantKind: refusalQuota,
			wantRest: 5 * time.Minute,
		},
		{
			name:     "retry-after-ms takes precedence over Retry-After",
			status:   429,
			headers:  http.Header{"Retry-After-Ms": []string{"2500"}, "Retry-After": []string{"90"}},
			body:     `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			wantKind: refusalOverload,
			wantRest: 2500 * time.Millisecond,
		},
		{
			name:     "zero retryDelay and past timestamp ignored in favor of message duration",
			status:   429,
			body:     `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 20m.","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":"2026-12-11T05:00:00Z"}}]}}`,
			wantKind: refusalQuota,
			wantRest: 20 * time.Minute,
		},
		{
			name:     "non-duration unit words like 2steps or 3models are ignored",
			status:   429,
			body:     `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Quota resets in 2steps or reset in 3models."}}`,
			wantKind: refusalQuota,
			wantRest: fallback,
		},
		{
			name:     "non-429 403 PERMISSION_DENIED with quota message text is NOT a refusal (F3 preserved)",
			status:   403,
			body:     `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Individual quota reached. Resets in 1h."}}`,
			wantKind: refusalNone,
			wantRest: 0,
		},
		{
			name:     "array wrapped error skips code 0 element and reads 429 element",
			status:   200,
			body:     `[{"error":{"code":0}},{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"45s"}]}}]`,
			wantKind: refusalQuota,
			wantRest: 45 * time.Second,
		},
		{
			name:     "plain text empty 429 defaults to overload 30s",
			status:   429,
			body:     "",
			wantKind: refusalOverload,
			wantRest: 30 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := classifyRefusalResponse(tc.status, tc.headers, []byte(tc.body), now)
			if ref.Kind != tc.wantKind {
				t.Fatalf("Kind = %v, want %v (ref=%+v)", ref.Kind, tc.wantKind, ref)
			}
			gotRest := computeRestDuration(ref, fallback)
			if gotRest != tc.wantRest {
				t.Fatalf("computeRestDuration = %v, want %v (ref=%+v)", gotRest, tc.wantRest, ref)
			}
		})
	}
}
