package main

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeAuthEntry struct {
	AuthIndex string
	Provider  string
	Type      string
	Status    string
	Disabled  bool
	Email     string
	ProjectID string
	RawJSON   map[string]any
}

type fakeHostLogEntry struct {
	Level   string         `json:"level"`
	Message string         `json:"message"`
	Fields  map[string]any `json:"fields"`
}

type fakeHost struct {
	mu        sync.Mutex
	entries   []fakeAuthEntry
	listCalls int
	getCalls  int
	logs      []fakeHostLogEntry
}

func installFakeHost(t *testing.T, fh *fakeHost) {
	t.Helper()
	prev := callHostFunc
	callHostFunc = fh.call
	t.Cleanup(func() {
		callHostFunc = prev
	})
}

func (f *fakeHost) call(method string, payload any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch method {
	case "host.auth.list":
		f.listCalls++
		type fileEntry struct {
			AuthIndex string `json:"auth_index,omitempty"`
			Name      string `json:"name"`
			Type      string `json:"type,omitempty"`
			Provider  string `json:"provider,omitempty"`
			Status    string `json:"status,omitempty"`
			Disabled  bool   `json:"disabled,omitempty"`
			Email     string `json:"email,omitempty"`
			ProjectID string `json:"project_id,omitempty"`
		}
		files := make([]fileEntry, 0, len(f.entries))
		for i, e := range f.entries {
			files = append(files, fileEntry{
				AuthIndex: e.AuthIndex,
				Name:      fmt.Sprintf("%s-%d.json", e.Provider, i),
				Type:      e.Type,
				Provider:  e.Provider,
				Status:    e.Status,
				Disabled:  e.Disabled,
				Email:     e.Email,
				ProjectID: e.ProjectID,
			})
		}
		raw, _ := json.Marshal(map[string]any{"files": files})
		return raw, nil

	case "host.auth.get":
		f.getCalls++
		rawReq, _ := json.Marshal(payload)
		var req struct {
			AuthIndex string `json:"auth_index"`
		}
		_ = json.Unmarshal(rawReq, &req)
		for _, e := range f.entries {
			if e.AuthIndex == req.AuthIndex {
				bodyBytes, _ := json.Marshal(e.RawJSON)
				raw, _ := json.Marshal(map[string]any{
					"auth_index": e.AuthIndex,
					"json":       json.RawMessage(bodyBytes),
				})
				return raw, nil
			}
		}
		return nil, fmt.Errorf("auth not found: %s", req.AuthIndex)

	case "host.log":
		rawReq, _ := json.Marshal(payload)
		var entry fakeHostLogEntry
		_ = json.Unmarshal(rawReq, &entry)
		f.logs = append(f.logs, entry)
		return json.RawMessage(`{}`), nil

	default:
		return nil, fmt.Errorf("unsupported host method %s", method)
	}
}

func (f *fakeHost) counts() (listCalls, getCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls, f.getCalls
}

func (f *fakeHost) logSnapshot() []fakeHostLogEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeHostLogEntry, len(f.logs))
	copy(out, f.logs)
	return out
}

func makeAntigravityEntry(authIdx, email, token, projectID string, expiresAt time.Time, disabled bool) fakeAuthEntry {
	raw := map[string]any{
		"type":         "antigravity",
		"access_token": token,
		"email":        email,
		"project_id":   projectID,
		"expired":      expiresAt.UTC().Format(time.RFC3339),
	}
	if disabled {
		raw["disabled"] = true
	}
	status := "active"
	if disabled {
		status = "disabled"
	}
	return fakeAuthEntry{
		AuthIndex: authIdx,
		Provider:  "antigravity",
		Type:      "antigravity",
		Status:    status,
		Disabled:  disabled,
		Email:     email,
		ProjectID: projectID,
		RawJSON:   raw,
	}
}

func TestAccountPoolFilteringOrderAndRefreshCadence(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			// Non-antigravity entry must be ignored.
			{
				AuthIndex: "claude-0",
				Provider:  "claude",
				Type:      "claude",
				RawJSON:   map[string]any{"type": "claude", "access_token": "tok-claude"},
			},
			// Disabled antigravity entry must be ignored.
			makeAntigravityEntry("ag-disabled", "dis@example.com", "tok-dis", "proj-dis", now.Add(time.Hour), true),
			// Enabled accounts in CPA list order: second before first alphabetically to verify CPA order is kept.
			makeAntigravityEntry("ag-z", "z@example.com", "tok-z-v1", "proj-z", now.Add(time.Hour), false),
			makeAntigravityEntry("ag-a", "a@example.com", "tok-a-v1", "proj-a", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }

	// First Pick loads from host and chooses first enabled antigravity account in CPA list order (ag-z).
	acc, err := pool.Pick("", "")
	if err != nil {
		t.Fatalf("first Pick error: %v", err)
	}
	if acc.AuthIndex != "ag-z" || acc.AccessToken != "tok-z-v1" || acc.ProjectID != "proj-z" || acc.ListIndex != 0 {
		t.Fatalf("got account %+v, want ag-z / tok-z-v1 / proj-z / index 0", acc)
	}
	listN, _ := fh.counts()
	if listN != 1 {
		t.Fatalf("listCalls = %d, want 1", listN)
	}

	// Within 30s and token not near expiry: should NOT re-read from host.
	now = now.Add(20 * time.Second)
	fh.mu.Lock()
	fh.entries[2].RawJSON["access_token"] = "tok-z-v2"
	fh.mu.Unlock()

	acc, err = pool.Pick("", "")
	if err != nil {
		t.Fatalf("second Pick error: %v", err)
	}
	if acc.AccessToken != "tok-z-v1" {
		t.Fatalf("expected cached token within 30s, got %q", acc.AccessToken)
	}
	listN, _ = fh.counts()
	if listN != 1 {
		t.Fatalf("listCalls within 30s = %d, want 1", listN)
	}

	// Past 30s: MUST re-read before choosing.
	now = now.Add(15 * time.Second) // total 35s since first refresh
	acc, err = pool.Pick("", "")
	if err != nil {
		t.Fatalf("third Pick error: %v", err)
	}
	if acc.AccessToken != "tok-z-v2" {
		t.Fatalf("expected refreshed token after 30s, got %q", acc.AccessToken)
	}
	listN, _ = fh.counts()
	if listN != 2 {
		t.Fatalf("listCalls after 30s = %d, want 2", listN)
	}
}

func TestAccountPoolRefreshesWhenWithinTwoMinutesOfExpiry(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			// Expires in 2m10s (not within 2m yet at t=0, within 2m at t=+15s even though <30s since load!).
			makeAntigravityEntry("ag-0", "u0@example.com", "tok-old", "proj-0", now.Add(2*time.Minute+10*time.Second), false),
		},
	}
	installFakeHost(t, fh)

	pool := newAccountPool(time.Hour)
	pool.now = func() time.Time { return now }

	acc, err := pool.Pick("", "")
	if err != nil {
		t.Fatalf("initial Pick error: %v", err)
	}
	if acc.AccessToken != "tok-old" {
		t.Fatalf("got %q, want tok-old", acc.AccessToken)
	}

	// Simulate CPA proactively renewing the token on disk while only 15s have elapsed (<30s refresh interval),
	// and our cached token is now 1m55s from expiry (within 2 minutes!).
	now = now.Add(15 * time.Second)
	fh.mu.Lock()
	fh.entries[0].RawJSON["access_token"] = "tok-renewed"
	fh.entries[0].RawJSON["expired"] = now.Add(time.Hour).UTC().Format(time.RFC3339)
	fh.mu.Unlock()

	acc, err = pool.Pick("", "")
	if err != nil {
		t.Fatalf("near-expiry Pick error: %v", err)
	}
	if acc.AccessToken != "tok-renewed" {
		t.Fatalf("expected near-expiry re-read to pick up tok-renewed, got %q", acc.AccessToken)
	}
	listN, _ := fh.counts()
	if listN != 2 {
		t.Fatalf("listCalls = %d, want 2 (forced re-read within 2m of expiry)", listN)
	}
}

func TestAccountPoolConversationStickinessRestAndBoundedEviction(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			makeAntigravityEntry("ag-0", "u0@example.com", "tok-0", "proj-0", now.Add(time.Hour), false),
			makeAntigravityEntry("ag-1", "u1@example.com", "tok-1", "proj-1", now.Add(time.Hour), false),
		},
	}
	installFakeHost(t, fh)

	pool := newAccountPool(10 * time.Minute)
	pool.now = func() time.Time { return now }
	pool.maxConvs = 3

	// conv-1 starts on ag-0.
	acc, err := pool.Pick("conv-1", "")
	if err != nil || acc.AuthIndex != "ag-0" {
		t.Fatalf("conv-1 start: got (%+v, %v), want ag-0", acc, err)
	}

	// Rest ag-0 -> conv-2 starts on ag-1; conv-1 moves to ag-1 because its account rests.
	pool.MarkResting("ag-0")
	acc, err = pool.Pick("conv-2", "")
	if err != nil || acc.AuthIndex != "ag-1" {
		t.Fatalf("conv-2 while ag-0 resting: got (%+v, %v), want ag-1", acc, err)
	}
	acc, err = pool.Pick("conv-1", "")
	if err != nil || acc.AuthIndex != "ag-1" {
		t.Fatalf("conv-1 after ag-0 rested: got (%+v, %v), want ag-1", acc, err)
	}

	// After rest_seconds elapse, ag-0 wakes up and becomes current account again.
	// Unpinned requests use ag-0, but conv-2 MUST STAY on ag-1 because ag-1 is NOT resting!
	now = now.Add(11 * time.Minute)
	acc, err = pool.Pick("", "")
	if err != nil || acc.AuthIndex != "ag-0" {
		t.Fatalf("current account after ag-0 wakes: got (%+v, %v), want ag-0", acc, err)
	}
	acc, err = pool.Pick("conv-2", "")
	if err != nil || acc.AuthIndex != "ag-1" {
		t.Fatalf("conv-2 should keep ag-1 after ag-0 wakes: got (%+v, %v), want ag-1", acc, err)
	}

	// Bounded map eviction (maxConvs = 3): conv-1 was pinned to ag-1 earlier, conv-2 was just used.
	// Adding conv-3 and conv-4 must evict oldest (conv-1), so conv-1 re-pins to current account (ag-0).
	if _, err := pool.Pick("conv-3", ""); err != nil {
		t.Fatalf("conv-3 error: %v", err)
	}
	if _, err := pool.Pick("conv-4", ""); err != nil {
		t.Fatalf("conv-4 error: %v", err)
	}
	acc, err = pool.Pick("conv-1", "")
	if err != nil || acc.AuthIndex != "ag-0" {
		t.Fatalf("evicted conv-1 should move to current account ag-0, got (%+v, %v)", acc, err)
	}
}

func TestAccountPoolTimestampPlusExpiresInAndAllResting(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	fh := &fakeHost{
		entries: []fakeAuthEntry{
			{
				AuthIndex: "ag-rel",
				Provider:  "antigravity",
				Type:      "antigravity",
				Status:    "active",
				RawJSON: map[string]any{
					"type":         "antigravity",
					"access_token": "tok-rel-v1",
					"project_id":   "proj-rel",
					// 2m10s remaining via timestamp (ms) + expires_in (s), no "expired" field.
					"timestamp":  now.UnixMilli(),
					"expires_in": 130,
				},
			},
		},
	}
	installFakeHost(t, fh)

	pool := newAccountPool(5 * time.Minute)
	pool.now = func() time.Time { return now }

	acc, err := pool.Pick("", "")
	if err != nil || acc.AccessToken != "tok-rel-v1" {
		t.Fatalf("initial Pick = (%+v, %v), want tok-rel-v1", acc, err)
	}

	// Advance 15s -> 115s left (< 2m), must re-read even though < 30s since last refresh.
	now = now.Add(15 * time.Second)
	fh.mu.Lock()
	fh.entries[0].RawJSON["access_token"] = "tok-rel-v2"
	fh.entries[0].RawJSON["timestamp"] = now.UnixMilli()
	fh.entries[0].RawJSON["expires_in"] = 3600
	fh.mu.Unlock()

	acc, err = pool.Pick("", "")
	if err != nil || acc.AccessToken != "tok-rel-v2" {
		t.Fatalf("near-expiry Pick = (%+v, %v), want tok-rel-v2", acc, err)
	}

	// Mark only account resting -> Pick still returns that soonest-waking account (never refuses on its own).
	pool.MarkResting("ag-rel")
	acc, err = pool.Pick("", "")
	if err != nil || acc.AuthIndex != "ag-rel" {
		t.Fatalf("Pick with all resting = (%+v, %v), want (ag-rel, nil)", acc, err)
	}
}

