package main

import (
	"bytes"
	"compress/gzip"
	"testing"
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
