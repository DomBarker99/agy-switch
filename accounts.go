package main

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	providerAntigravity    = "antigravity"
	defaultRefreshInterval = 30 * time.Second
	defaultExpiryLead      = 2 * time.Minute
	defaultMaxConvs        = 10000
)

var (
	errNoAccounts         = errors.New("no antigravity accounts available")
	errAllAccountsResting = errors.New("all antigravity accounts are resting")
)

var expiryFieldKeys = [...]string{"expired", "expire", "expires_at", "expiresAt", "expiry", "expires"}

type account struct {
	ListIndex   int
	AuthIndex   string
	AccessToken string
	ProjectID   string
	ExpiresAt   time.Time
	HasExpiry   bool
}

func (a account) nearExpiry(now time.Time, lead time.Duration) bool {
	if !a.HasExpiry || a.ExpiresAt.IsZero() {
		return false
	}
	return !a.ExpiresAt.After(now.Add(lead))
}

type convEntry struct {
	convID    string
	authIndex string
}

type accountPool struct {
	refreshMu sync.Mutex

	mu          sync.Mutex
	accounts    []account
	lastRefresh time.Time
	restUntil   map[string]time.Time
	restDur     time.Duration
	convOrder   *list.List
	convMap     map[string]*list.Element

	now             func() time.Time
	refreshInterval time.Duration
	expiryLead      time.Duration
	maxConvs        int
}

func newAccountPool(restDuration time.Duration) *accountPool {
	if restDuration <= 0 {
		restDuration = time.Duration(defaultRestSeconds) * time.Second
	}
	return &accountPool{
		restUntil:       make(map[string]time.Time),
		restDur:         restDuration,
		convOrder:       list.New(),
		convMap:         make(map[string]*list.Element),
		now:             time.Now,
		refreshInterval: defaultRefreshInterval,
		expiryLead:      defaultExpiryLead,
		maxConvs:        defaultMaxConvs,
	}
}

func (p *accountPool) SetRestDuration(d time.Duration) {
	if d <= 0 {
		return
	}
	p.mu.Lock()
	p.restDur = d
	p.mu.Unlock()
}

func (p *accountPool) MarkResting(authIndex string) {
	if authIndex == "" {
		return
	}
	p.mu.Lock()
	p.restUntil[authIndex] = p.now().Add(p.restDur)
	p.mu.Unlock()
}

func (p *accountPool) SoonestWakeSeconds() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	var soonest time.Time
	for _, acc := range p.accounts {
		until, ok := p.restUntil[acc.AuthIndex]
		if !ok || !now.Before(until) {
			continue
		}
		if soonest.IsZero() || until.Before(soonest) {
			soonest = until
		}
	}
	if soonest.IsZero() {
		return 1
	}
	secs := int(math.Ceil(soonest.Sub(now).Seconds()))
	if secs < 1 {
		return 1
	}
	return secs
}

// Pick selects the account for convID (or current account if convID is empty).
// Refreshes accounts from CPA at most every refreshInterval (30s) before choosing,
// and forces one re-read whenever the chosen account's token is within expiryLead (2m) of expiry.
func (p *accountPool) Pick(convID string) (account, error) {
	refreshed, _ := p.refreshIfNeeded(false)

	p.mu.Lock()
	acc, err := p.pickLocked(convID, "")
	lead := p.expiryLead
	now := p.now()
	p.mu.Unlock()
	if err != nil {
		return account{}, err
	}

	if !refreshed && acc.nearExpiry(now, lead) {
		_, _ = p.refreshIfNeeded(true)
		p.mu.Lock()
		acc, err = p.pickLocked(convID, "")
		p.mu.Unlock()
		if err != nil {
			return account{}, err
		}
	}
	return acc, nil
}

// RestAndPickNext marks failedAuthIndex resting and chooses the next non-resting account
// (updating convID's sticky binding if convID is non-empty).
func (p *accountPool) RestAndPickNext(convID, failedAuthIndex string) (account, bool) {
	p.mu.Lock()
	if failedAuthIndex != "" {
		p.restUntil[failedAuthIndex] = p.now().Add(p.restDur)
	}
	acc, err := p.pickLocked(convID, failedAuthIndex)
	lead := p.expiryLead
	now := p.now()
	p.mu.Unlock()
	if err != nil {
		return account{}, false
	}

	if acc.nearExpiry(now, lead) {
		_, _ = p.refreshIfNeeded(true)
		p.mu.Lock()
		acc, err = p.pickLocked(convID, failedAuthIndex)
		p.mu.Unlock()
		if err != nil {
			return account{}, false
		}
	}
	return acc, true
}

func (p *accountPool) refreshIfNeeded(force bool) (bool, error) {
	if !force {
		p.mu.Lock()
		fresh := !p.lastRefresh.IsZero() && p.now().Sub(p.lastRefresh) < p.refreshInterval
		p.mu.Unlock()
		if fresh {
			return false, nil
		}
	}

	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()

	if !force {
		p.mu.Lock()
		fresh := !p.lastRefresh.IsZero() && p.now().Sub(p.lastRefresh) < p.refreshInterval
		p.mu.Unlock()
		if fresh {
			return false, nil
		}
	}

	loaded, err := loadAccountsFromHost()
	if err != nil {
		return false, err
	}

	p.mu.Lock()
	p.accounts = loaded
	p.lastRefresh = p.now()
	p.mu.Unlock()
	return true, nil
}

func (p *accountPool) pickLocked(convID, excludeAuthIndex string) (account, error) {
	if len(p.accounts) == 0 {
		return account{}, errNoAccounts
	}
	now := p.now()
	for k, until := range p.restUntil {
		if !now.Before(until) {
			delete(p.restUntil, k)
		}
	}

	if convID != "" {
		if elem, ok := p.convMap[convID]; ok {
			entry := elem.Value.(*convEntry)
			if entry.authIndex != excludeAuthIndex && !p.isRestingLocked(entry.authIndex, now) {
				if acc, exists := p.findAccountLocked(entry.authIndex); exists {
					p.convOrder.MoveToBack(elem)
					return acc, nil
				}
			}
		}
	}

	for _, acc := range p.accounts {
		if acc.AuthIndex == excludeAuthIndex || p.isRestingLocked(acc.AuthIndex, now) {
			continue
		}
		if convID != "" {
			p.pinConversationLocked(convID, acc.AuthIndex)
		}
		return acc, nil
	}

	return account{}, errAllAccountsResting
}

func (p *accountPool) isRestingLocked(authIndex string, now time.Time) bool {
	until, ok := p.restUntil[authIndex]
	return ok && now.Before(until)
}

func (p *accountPool) findAccountLocked(authIndex string) (account, bool) {
	for _, acc := range p.accounts {
		if acc.AuthIndex == authIndex {
			return acc, true
		}
	}
	return account{}, false
}

func (p *accountPool) pinConversationLocked(convID, authIndex string) {
	if elem, ok := p.convMap[convID]; ok {
		elem.Value.(*convEntry).authIndex = authIndex
		p.convOrder.MoveToBack(elem)
		return
	}
	capLimit := p.maxConvs
	if capLimit <= 0 {
		capLimit = defaultMaxConvs
	}
	for p.convOrder.Len() >= capLimit {
		oldest := p.convOrder.Front()
		if oldest == nil {
			break
		}
		p.convOrder.Remove(oldest)
		delete(p.convMap, oldest.Value.(*convEntry).convID)
	}
	elem := p.convOrder.PushBack(&convEntry{convID: convID, authIndex: authIndex})
	p.convMap[convID] = elem
}

// --- CPA host.auth.list / host.auth.get wire types and parsing ---

type hostAuthListResponse struct {
	Files []hostAuthFileEntry `json:"files"`
}

type hostAuthFileEntry struct {
	AuthIndex string `json:"auth_index,omitempty"`
	Type      string `json:"type,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Status    string `json:"status,omitempty"`
	Disabled  bool   `json:"disabled,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
}

type hostAuthGetRequest struct {
	AuthIndex string `json:"auth_index"`
}

type hostAuthGetResponse struct {
	AuthIndex string          `json:"auth_index"`
	JSON      json.RawMessage `json:"json"`
}

func loadAccountsFromHost() ([]account, error) {
	raw, err := callHost("host.auth.list", struct{}{})
	if err != nil {
		return nil, fmt.Errorf("host.auth.list: %w", err)
	}
	var resp hostAuthListResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode host.auth.list: %w", err)
	}

	out := make([]account, 0, len(resp.Files))
	for _, entry := range resp.Files {
		if !isAntigravityEntry(entry) {
			continue
		}
		if entry.Disabled || strings.EqualFold(strings.TrimSpace(entry.Status), "disabled") {
			continue
		}
		authIdx := strings.TrimSpace(entry.AuthIndex)
		if authIdx == "" {
			continue
		}
		rawGet, errGet := callHost("host.auth.get", hostAuthGetRequest{AuthIndex: authIdx})
		if errGet != nil {
			continue
		}
		var getResp hostAuthGetResponse
		if err := json.Unmarshal(rawGet, &getResp); err != nil || len(getResp.JSON) == 0 {
			continue
		}
		var meta map[string]any
		if err := json.Unmarshal(getResp.JSON, &meta); err != nil || meta == nil {
			continue
		}
		if disabled, ok := parseJSONBool(meta["disabled"]); ok && disabled {
			continue
		}
		token := extractAccessToken(meta)
		if token == "" {
			continue
		}
		projectID := strings.TrimSpace(stringField(meta, "project_id"))
		if projectID == "" {
			projectID = strings.TrimSpace(entry.ProjectID)
		}
		expAt, hasExp := parseExpiryFromMap(meta)

		out = append(out, account{
			ListIndex:   len(out),
			AuthIndex:   authIdx,
			AccessToken: token,
			ProjectID:   projectID,
			ExpiresAt:   expAt,
			HasExpiry:   hasExp,
		})
	}
	return out, nil
}

func isAntigravityEntry(e hostAuthFileEntry) bool {
	p := strings.TrimSpace(e.Provider)
	if p != "" {
		return strings.EqualFold(p, providerAntigravity)
	}
	return strings.EqualFold(strings.TrimSpace(e.Type), providerAntigravity)
}

func extractAccessToken(meta map[string]any) string {
	if tok := strings.TrimSpace(stringField(meta, "access_token")); tok != "" {
		return tok
	}
	for _, nestedKey := range []string{"token", "Token"} {
		if sub, ok := meta[nestedKey].(map[string]any); ok {
			if tok := strings.TrimSpace(stringField(sub, "access_token")); tok != "" {
				return tok
			}
		}
	}
	return ""
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return v
}

func parseJSONBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		return b, err == nil
	default:
		return false, false
	}
}

func parseJSONInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f), true
		}
		return 0, false
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func parseTimeValue(v any) (time.Time, bool) {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts, true
			}
		}
		if n, ok := parseJSONInt64(s); ok && n > 0 {
			return unixTimestampToTime(n), true
		}
		return time.Time{}, false
	default:
		if n, ok := parseJSONInt64(v); ok && n > 0 {
			return unixTimestampToTime(n), true
		}
		return time.Time{}, false
	}
}

func unixTimestampToTime(n int64) time.Time {
	// Millisecond timestamps (e.g. CPA's now.UnixMilli()) are > 1e12.
	if n >= 1_000_000_000_000 {
		return time.UnixMilli(n).UTC()
	}
	return time.Unix(n, 0).UTC()
}

func parseExpiryFromMap(meta map[string]any) (time.Time, bool) {
	if meta == nil {
		return time.Time{}, false
	}
	for _, key := range expiryFieldKeys {
		if v, exists := meta[key]; exists {
			if ts, ok := parseTimeValue(v); ok && !ts.IsZero() {
				return ts, true
			}
		}
	}
	if expiresIn, okIn := parseJSONInt64(meta["expires_in"]); okIn && expiresIn > 0 {
		for _, tsKey := range []string{"timestamp", "last_refresh", "lastRefresh", "issued_at", "issuedAt"} {
			if v, exists := meta[tsKey]; exists {
				if base, okTs := parseTimeValue(v); okTs && !base.IsZero() {
					return base.Add(time.Duration(expiresIn) * time.Second), true
				}
			}
		}
	}
	for _, nestedKey := range []string{"token", "Token"} {
		if sub, ok := meta[nestedKey].(map[string]any); ok {
			if ts, okSub := parseExpiryFromMap(sub); okSub {
				return ts, true
			}
		}
	}
	return time.Time{}, false
}
