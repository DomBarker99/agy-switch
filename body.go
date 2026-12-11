package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxQuotaSniffBytes  = 64 * 1024
	overloadDefaultRest = 30 * time.Second
	// overloadMaxRest mirrors CLIProxyAPI 8.1.20 antigravityRetryDelayCeiling (240s)
	// in internal/runtime/executor/antigravity_executor_credits.go:62.
	overloadMaxRest = 240 * time.Second
)

type byteSpan struct {
	Start int
	End   int
}

type bodyInfo struct {
	ConversationID  string
	Model           string
	ProjectSpans    []byteSpan
	ProjectValues   []string
	ProjectIsString []bool
}

// inspectJSONBody scans a JSON object body without mutating it, extracting:
//   - ConversationID: top-level "sessionId", or else "request"."labels"."cascade_id"
//   - Model: top-level "model"
//   - exact byte spans of any top-level "project" values for surgical replacement.
func inspectJSONBody(body []byte) bodyInfo {
	if len(body) == 0 || !json.Valid(body) {
		return bodyInfo{}
	}
	i := skipJSONSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return bodyInfo{}
	}

	var info bodyInfo
	var sessionID string
	var requestVal []byte

	walkJSONObjectTopLevel(body, i, func(key string, valStart, valEnd int) {
		switch key {
		case "project":
			info.ProjectSpans = append(info.ProjectSpans, byteSpan{Start: valStart, End: valEnd})
			var s string
			if err := json.Unmarshal(body[valStart:valEnd], &s); err == nil {
				info.ProjectValues = append(info.ProjectValues, s)
				info.ProjectIsString = append(info.ProjectIsString, true)
			} else {
				info.ProjectValues = append(info.ProjectValues, "")
				info.ProjectIsString = append(info.ProjectIsString, false)
			}
		case "model":
			var s string
			if err := json.Unmarshal(body[valStart:valEnd], &s); err == nil {
				if m := strings.TrimSpace(s); m != "" {
					info.Model = m
				}
			}
		case "sessionId":
			var s string
			if err := json.Unmarshal(body[valStart:valEnd], &s); err == nil && strings.TrimSpace(s) != "" {
				sessionID = s
			}
		case "request":
			requestVal = body[valStart:valEnd]
		}
	})

	if sessionID != "" {
		info.ConversationID = sessionID
	} else if len(requestVal) > 0 {
		info.ConversationID = extractRequestCascadeID(requestVal)
	}
	return info
}

func extractRequestCascadeID(reqObj []byte) string {
	i := skipJSONSpace(reqObj, 0)
	if i >= len(reqObj) || reqObj[i] != '{' {
		return ""
	}
	var labelsVal []byte
	walkJSONObjectTopLevel(reqObj, i, func(key string, valStart, valEnd int) {
		if key == "labels" {
			labelsVal = reqObj[valStart:valEnd]
		}
	})
	if len(labelsVal) == 0 {
		return ""
	}
	j := skipJSONSpace(labelsVal, 0)
	if j >= len(labelsVal) || labelsVal[j] != '{' {
		return ""
	}
	var cascadeID string
	walkJSONObjectTopLevel(labelsVal, j, func(key string, valStart, valEnd int) {
		if key == "cascade_id" {
			var s string
			if err := json.Unmarshal(labelsVal[valStart:valEnd], &s); err == nil && strings.TrimSpace(s) != "" {
				cascadeID = s
			}
		}
	})
	return cascadeID
}

// patchProjectInBody replaces only the top-level "project" JSON value when it exists
// and differs from accountProjectID, leaving every other byte in body untouched.
func patchProjectInBody(body []byte, info bodyInfo, accountProjectID string) []byte {
	if accountProjectID == "" || len(info.ProjectSpans) == 0 {
		return body
	}
	needsPatch := false
	for idx := range info.ProjectSpans {
		if !info.ProjectIsString[idx] || info.ProjectValues[idx] != accountProjectID {
			needsPatch = true
			break
		}
	}
	if !needsPatch {
		return body
	}

	encoded := encodeJSONStringNoEscape(accountProjectID)
	var out bytes.Buffer
	out.Grow(len(body) + len(encoded)*len(info.ProjectSpans))
	cursor := 0
	for idx, span := range info.ProjectSpans {
		if info.ProjectIsString[idx] && info.ProjectValues[idx] == accountProjectID {
			continue
		}
		out.Write(body[cursor:span.Start])
		out.Write(encoded)
		cursor = span.End
	}
	out.Write(body[cursor:])
	return out.Bytes()
}

func encodeJSONStringNoEscape(s string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	b := buf.Bytes()
	return bytes.TrimSuffix(b, []byte("\n"))
}

// walkJSONObjectTopLevel walks direct key/value pairs of a validated JSON object starting at openBrace.
func walkJSONObjectTopLevel(data []byte, openBrace int, fn func(key string, valStart, valEnd int)) {
	i := skipJSONSpace(data, openBrace+1)
	if i >= len(data) || data[i] == '}' {
		return
	}
	for i < len(data) {
		i = skipJSONSpace(data, i)
		if i >= len(data) || data[i] != '"' {
			return
		}
		keyStart := i
		keyEnd := skipJSONString(data, i)
		if keyEnd <= keyStart {
			return
		}
		var key string
		if err := json.Unmarshal(data[keyStart:keyEnd], &key); err != nil {
			return
		}
		i = skipJSONSpace(data, keyEnd)
		if i >= len(data) || data[i] != ':' {
			return
		}
		i = skipJSONSpace(data, i+1)
		if i >= len(data) {
			return
		}
		valStart := i
		valEnd := skipJSONValue(data, valStart)
		if valEnd <= valStart {
			return
		}
		fn(key, valStart, valEnd)
		i = skipJSONSpace(data, valEnd)
		if i >= len(data) {
			return
		}
		if data[i] == ',' {
			i++
			continue
		}
		if data[i] == '}' {
			return
		}
		return
	}
}

func skipJSONSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func skipJSONString(data []byte, start int) int {
	if start >= len(data) || data[start] != '"' {
		return start
	}
	for i := start + 1; i < len(data); i++ {
		if data[i] == '\\' {
			i++
			continue
		}
		if data[i] == '"' {
			return i + 1
		}
	}
	return start
}

func skipJSONValue(data []byte, start int) int {
	if start >= len(data) {
		return start
	}
	switch data[start] {
	case '"':
		return skipJSONString(data, start)
	case '{', '[':
		depth := 0
		for i := start; i < len(data); i++ {
			switch data[i] {
			case '"':
				end := skipJSONString(data, i)
				if end <= i {
					return start
				}
				i = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return start
	default:
		i := start
		for i < len(data) {
			switch data[i] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				return i
			default:
				i++
			}
		}
		return i
	}
}

// --- Refusal sorting and reset-delay parsing ---
//
// Rules adapted from CLIProxyAPI 8.1.20 (MIT licensed):
//   - internal/runtime/executor/antigravity_executor_credits.go (lines 62, 91-102, 213-230, 980-1111)
//   - internal/runtime/executor/helps/antigravity_rpc_error.go (lines 65-80, 364-388, 407-617)
//   - internal/runtime/executor/helps/json_retry_helpers.go (lines 18, 45-56, 360-372, 415-562)

type refusalKind int

const (
	refusalNone refusalKind = iota
	refusalOverload
	refusalQuota
)

type refusalInfo struct {
	Kind     refusalKind
	Delay    time.Duration
	HasDelay bool
}

func computeRestDuration(ref refusalInfo, fallbackQuotaRest time.Duration) time.Duration {
	switch ref.Kind {
	case refusalQuota:
		if ref.HasDelay && ref.Delay > 0 {
			return ref.Delay
		}
		if fallbackQuotaRest > 0 {
			return fallbackQuotaRest
		}
		return time.Duration(defaultRestSeconds) * time.Second
	case refusalOverload:
		if ref.HasDelay && ref.Delay > 0 {
			if ref.Delay > overloadMaxRest {
				return overloadMaxRest
			}
			return ref.Delay
		}
		return overloadDefaultRest
	default:
		return 0
	}
}

var (
	// Adapted from CLIProxyAPI 8.1.20 internal/runtime/executor/helps/json_retry_helpers.go:18.
	reGoogleMessageRetryDuration = regexp.MustCompile(`(?i)\b(?:after|retry\s+in|resets?\s+in)\s+(\d+(?:\.\d+)?(?:h|ms|m|s)(?:\d+(?:\.\d+)?(?:ms|m|s))*)\b`)

	// Adapted from CLIProxyAPI 8.1.20 internal/runtime/executor/helps/antigravity_rpc_error.go:445-447.
	reAntigravityDailyGoogleHost = regexp.MustCompile(`(?i)[a-z0-9.-]*daily[a-z0-9.-]*\.googleapis\.com|\bdaily-cloudcode-pa\b`)
	reAntigravityDailyCamelCase  = regexp.MustCompile(`(?:^|[^A-Za-z0-9])Daily[A-Z]|[A-Za-z0-9]Daily(?:[A-Z]|$|[^a-z0-9])`)
	reAntigravityDailySnakeCase  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])daily_|_daily(?:$|[^a-z0-9])`)

	// Adapted from CLIProxyAPI 8.1.20 internal/runtime/executor/helps/antigravity_rpc_error.go:65-80.
	antigravityHardQuotaMessageMarkers = [...]string{
		"per day",
		"billing account",
		"individual quota reached",
		"quota reached",
		"quota is reached",
		"generate_content_tokens_per_model_per_user",
		"https://one.google.com/ai",
		"https://aistudio.google.com/docs/billing#project-spend-caps",
		"https://aistudio.google.com/docs/billing#tier-spend-caps",
		"https://aistudio.google.com/docs/billing#prepay",
		"https://ai.google.dev/gemini-api/docs/billing#project-spend-caps",
		"https://ai.google.dev/gemini-api/docs/billing#tier-spend-caps",
		"https://ai.google.dev/gemini-api/docs/billing#prepay",
		"https://ai.studio/spend",
		"https://ai.studio/billing",
		"https://ai.studio/projects",
	}

	// Adapted from CLIProxyAPI 8.1.20 internal/runtime/executor/antigravity_executor_credits.go:91-102.
	antigravityQuotaExhaustedKeywords = [...]string{
		"quota_exhausted",
		"quota exhausted",
		"quota_endpoint_exhausted",
		"quota_product_exhausted",
		"quota_recipe_exhausted",
		"gemini_enterprise_user_quota_exhausted",
		"individual quota reached",
		"quota reached",
		"quota is reached",
	}

	// Adapted from CLIProxyAPI 8.1.20 internal/runtime/executor/antigravity_executor_credits.go:213-230.
	antigravityOverloadReasons = map[string]struct{}{
		"RATE_LIMIT_EXCEEDED":                                          {},
		"MODEL_CAPACITY_EXHAUSTED":                                     {},
		"PREFILL_QUEUE_OVERLOADED":                                     {},
		"OVERLOADED PREFILL QUEUE":                                     {},
		"PREFILL_QUEUE_PREEMPTED":                                      {},
		"OVERLOADED LOCAL RECOVERY QUEUE":                              {},
		"OVERLOADED_TOO_MANY_RETRIES_PER_REQUEST":                      {},
		"OVERLOADED_TOO_MANY_RETRIES_PER_STUB":                         {},
		"THREAD IS CANCELLED BEFORE WE GET PREFILL RESULTS":            {},
		"PONY ADDRESS RESOLUTION FAILED":                               {},
		"DECODE_PREEMPTED":                                             {},
		"PREEMPTED OUT OF DECODE QUEUE":                                {},
		"TPU DEVICE RETURNED ERROR":                                    {},
		"TPU_EXECUTE_ERROR":                                            {},
		"THROTTLED_TASK_LIMIT":                                         {},
		"INCOMPLETE ENVELOPE: UNEXPECTED EOF":                          {},
		"MODEL UNREACHABLE DUE TO INCOMPLETE ENVELOPE: UNEXPECTED EOF": {},
	}

	quotaResetTimestampKeys = [...]string{
		"quotaResetTimeStamp",
		"quotaResetTimestamp",
		"quota_reset_timestamp",
		"quota_reset_time_stamp",
		"quotaResetTime",
		"quota_reset_time",
	}
)

type googleRPCError struct {
	Code    int               `json:"code"`
	Status  string            `json:"status"`
	Message string            `json:"message"`
	Details []json.RawMessage `json:"details"`
}

type googleErrorWrapper struct {
	Error    *googleRPCError `json:"error"`
	Response *struct {
		Error *googleRPCError `json:"error"`
	} `json:"response"`
}

type parsedQuotaViolation struct {
	QuotaID          string `json:"quotaId"`
	QuotaIDSnake     string `json:"quota_id"`
	QuotaMetric      string `json:"quotaMetric"`
	QuotaMetricSnake string `json:"quota_metric"`
	Subject          string `json:"subject"`
	Description      string `json:"description"`
}

type parsedHelpLink struct {
	URL         string `json:"url"`
	Description string `json:"description"`
}

type parsedGoogleDetail struct {
	Type            string
	Reason          string
	RetryDelay      string
	RetryDelaySnake string
	Message         string
	Metadata        map[string]any
	Violations      []parsedQuotaViolation
	Links           []parsedHelpLink
}

func parseGoogleRPCDetail(raw json.RawMessage) (parsedGoogleDetail, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return parsedGoogleDetail{}, false
	}
	var d parsedGoogleDetail
	if v, ok := fields["@type"]; ok {
		_ = json.Unmarshal(v, &d.Type)
	}
	if v, ok := fields["reason"]; ok {
		_ = json.Unmarshal(v, &d.Reason)
	}
	if v, ok := fields["retryDelay"]; ok {
		_ = json.Unmarshal(v, &d.RetryDelay)
	}
	if v, ok := fields["retry_delay"]; ok {
		_ = json.Unmarshal(v, &d.RetryDelaySnake)
	}
	if v, ok := fields["message"]; ok {
		_ = json.Unmarshal(v, &d.Message)
	}
	if v, ok := fields["metadata"]; ok {
		_ = json.Unmarshal(v, &d.Metadata)
	}
	if v, ok := fields["violations"]; ok {
		_ = json.Unmarshal(v, &d.Violations)
	}
	if v, ok := fields["links"]; ok {
		_ = json.Unmarshal(v, &d.Links)
	}
	return d, true
}

func parseGoogleRPCDetails(raws []json.RawMessage) []parsedGoogleDetail {
	if len(raws) == 0 {
		return nil
	}
	out := make([]parsedGoogleDetail, 0, len(raws))
	for _, raw := range raws {
		if d, ok := parseGoogleRPCDetail(raw); ok {
			out = append(out, d)
		}
	}
	return out
}

func isErrorInfoType(detailType string) bool {
	t := strings.TrimSpace(detailType)
	return t == "" || t == "type.googleapis.com/google.rpc.ErrorInfo"
}

func isRetryInfoType(detailType string) bool {
	t := strings.TrimSpace(detailType)
	return t == "" || t == "type.googleapis.com/google.rpc.RetryInfo"
}

// isAntigravityHardBillingReason is adapted from CLIProxyAPI 8.1.20
// internal/runtime/executor/helps/antigravity_rpc_error.go:364-388.
func isAntigravityHardBillingReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "MONETIZATION_DENIED",
		"USER_SPEND_CAP_EXCEEDED",
		"USER_SPEND_CAP_EXHAUSTED",
		"PREPAID_BALANCE_EXCEEDED",
		"PREPAID_BALANCE_EXHAUSTED",
		"PROJECT_SPEND_CAP_EXCEEDED",
		"PROJECT_SPEND_CAP_EXHAUSTED",
		"INSUFFICIENT_CREDITS",
		"INSUFFICIENT_G1_CREDITS_BALANCE",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		"CREDITS_EXHAUSTED",
		"FREE_TIER_LIMIT_EXCEEDED",
		"FREE_TIER_LIMIT_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED":
		return true
	default:
		return false
	}
}

func isQuotaExhaustedReason(reason string) bool {
	upper := strings.ToUpper(strings.TrimSpace(reason))
	switch upper {
	case "QUOTA_EXHAUSTED",
		"QUOTA_ENDPOINT_EXHAUSTED",
		"QUOTA_PRODUCT_EXHAUSTED",
		"QUOTA_RECIPE_EXHAUSTED":
		return true
	default:
		return isAntigravityHardBillingReason(upper)
	}
}

func isOverloadCapacityReason(reason string) bool {
	_, ok := antigravityOverloadReasons[strings.ToUpper(strings.TrimSpace(reason))]
	return ok
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func isASCIIAlpha(b byte) bool {
	return b >= 'a' && b <= 'z'
}

// containsStandaloneDailyWord is adapted from CLIProxyAPI 8.1.20
// internal/runtime/executor/helps/antigravity_rpc_error.go:411-442.
func containsStandaloneDailyWord(lower string) bool {
	const needle = "daily"
	offset := 0
	for {
		idx := strings.Index(lower[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		validBefore := true
		if start > 0 {
			prev := lower[start-1]
			if isASCIIAlphaNum(prev) || prev == '_' || prev == '-' || prev == '.' || prev == '/' {
				validBefore = false
			}
		}
		validAfter := true
		if end < len(lower) {
			next := lower[end]
			if isASCIIAlphaNum(next) || next == '_' || next == '-' {
				validAfter = false
			} else if next == '.' && end+1 < len(lower) && isASCIIAlpha(lower[end+1]) {
				validAfter = false
			}
		}
		if validBefore && validAfter {
			return true
		}
		offset = end
	}
}

func stripAntigravityDailyGoogleHosts(text string) string {
	if text == "" || !strings.Contains(strings.ToLower(text), "daily") {
		return text
	}
	return reAntigravityDailyGoogleHost.ReplaceAllString(text, " ")
}

// containsDailyQuotaToken is adapted from CLIProxyAPI 8.1.20
// internal/runtime/executor/helps/antigravity_rpc_error.go:464-506.
func containsDailyQuotaToken(text string) bool {
	const n = len("daily")
	for i := 0; i+n <= len(text); i++ {
		if !strings.EqualFold(text[i:i+n], "daily") {
			continue
		}
		tok := text[i : i+n]
		validBefore := true
		if i > 0 {
			prev := text[i-1]
			isPrevLower := prev >= 'a' && prev <= 'z'
			isPrevUpper := prev >= 'A' && prev <= 'Z'
			isPrevDigit := prev >= '0' && prev <= '9'
			if isPrevLower || isPrevUpper || isPrevDigit {
				isStartUpper := tok[0] >= 'A' && tok[0] <= 'Z'
				isSecondLower := tok[1] >= 'a' && tok[1] <= 'z'
				validBefore = (isPrevLower && isStartUpper) || ((isPrevUpper || isPrevDigit) && isStartUpper && isSecondLower)
			} else if prev == '.' {
				validBefore = false
			}
		}
		validAfter := true
		end := i + n
		if end < len(text) {
			next := text[end]
			isNextLower := next >= 'a' && next <= 'z'
			isNextUpper := next >= 'A' && next <= 'Z'
			isNextDigit := next >= '0' && next <= '9'
			if isNextLower || isNextUpper || isNextDigit {
				validAfter = tok[n-1] >= 'a' && tok[n-1] <= 'z' && isNextUpper
			} else if next == '.' && end+1 < len(text) {
				afterDot := text[end+1]
				if (afterDot >= 'a' && afterDot <= 'z') || (afterDot >= 'A' && afterDot <= 'Z') {
					validAfter = false
				}
			}
		}
		if validBefore && validAfter {
			return true
		}
	}
	return false
}

func matchesStructuredQuotaMarker(text string) bool {
	if text == "" {
		return false
	}
	cleaned := stripAntigravityDailyGoogleHosts(text)
	if containsDailyQuotaToken(cleaned) {
		return true
	}
	lower := strings.ToLower(cleaned)
	for _, marker := range antigravityHardQuotaMessageMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func matchesHardQuotaMarker(text string) bool {
	if text == "" {
		return false
	}
	cleaned := stripAntigravityDailyGoogleHosts(text)
	lower := strings.ToLower(cleaned)
	if containsStandaloneDailyWord(lower) ||
		reAntigravityDailyCamelCase.MatchString(cleaned) ||
		reAntigravityDailySnakeCase.MatchString(cleaned) {
		return true
	}
	for _, marker := range antigravityHardQuotaMessageMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func matchesQuotaExhaustedKeyword(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, kw := range antigravityQuotaExhaustedKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// isHardQuotaExhaustedRPCError is adapted from CLIProxyAPI 8.1.20
// internal/runtime/executor/helps/antigravity_rpc_error.go:550-617.
func isHardQuotaExhaustedRPCError(e *googleRPCError, details []parsedGoogleDetail) bool {
	if e == nil {
		return false
	}
	if matchesHardQuotaMarker(e.Message) {
		return true
	}
	for _, d := range details {
		switch strings.TrimSpace(d.Type) {
		case "", "type.googleapis.com/google.rpc.ErrorInfo":
			if matchesStructuredQuotaMarker(d.Reason) {
				return true
			}
			if d.Metadata != nil {
				for _, field := range []string{"quota_metric", "quotaMetric", "quota_limit", "quotaLimit"} {
					if v := stringField(d.Metadata, field); v != "" && matchesStructuredQuotaMarker(v) {
						return true
					}
				}
				if v := stringField(d.Metadata, "description"); v != "" && matchesHardQuotaMarker(v) {
					return true
				}
			}
		case "type.googleapis.com/google.rpc.QuotaFailure":
			for _, v := range d.Violations {
				for _, field := range []string{v.QuotaID, v.QuotaIDSnake, v.QuotaMetric, v.QuotaMetricSnake, v.Subject} {
					if matchesStructuredQuotaMarker(field) {
						return true
					}
				}
				if matchesHardQuotaMarker(v.Description) {
					return true
				}
			}
		case "type.googleapis.com/google.rpc.Help":
			for _, link := range d.Links {
				if matchesHardQuotaMarker(link.URL) || matchesHardQuotaMarker(link.Description) {
					return true
				}
			}
		case "type.googleapis.com/google.rpc.LocalizedMessage":
			if matchesHardQuotaMarker(d.Message) {
				return true
			}
		}
	}
	return false
}

func isQuotaRPCError(e *googleRPCError) bool {
	if e == nil {
		return false
	}
	// HTTP 429 or gRPC code 8 (RESOURCE_EXHAUSTED).
	if e.Code == http.StatusTooManyRequests || e.Code == 8 {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(e.Status), "RESOURCE_EXHAUSTED") {
		return true
	}
	for _, raw := range e.Details {
		d, ok := parseGoogleRPCDetail(raw)
		if !ok || !isErrorInfoType(d.Type) {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(d.Reason)) {
		case "QUOTA_EXHAUSTED",
			"QUOTA_ENDPOINT_EXHAUSTED",
			"QUOTA_PRODUCT_EXHAUSTED",
			"QUOTA_RECIPE_EXHAUSTED",
			"RATE_LIMIT_EXCEEDED":
			return true
		}
	}
	return false
}

func extractGoogleRPCError(payload []byte, status int) (*googleRPCError, bool) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) > 0 {
		switch trimmed[0] {
		case '{':
			var wrap googleErrorWrapper
			if err := json.Unmarshal(trimmed, &wrap); err == nil {
				if isQuotaRPCError(wrap.Error) {
					return wrap.Error, true
				}
				if wrap.Response != nil && isQuotaRPCError(wrap.Response.Error) {
					return wrap.Response.Error, true
				}
				if status == http.StatusTooManyRequests {
					if wrap.Error != nil {
						return wrap.Error, true
					}
					if wrap.Response != nil && wrap.Response.Error != nil {
						return wrap.Response.Error, true
					}
				}
			}
		case '[':
			var arr []googleErrorWrapper
			if err := json.Unmarshal(trimmed, &arr); err == nil {
				var firstAny *googleRPCError
				for i := range arr {
					if isQuotaRPCError(arr[i].Error) {
						return arr[i].Error, true
					}
					if arr[i].Response != nil && isQuotaRPCError(arr[i].Response.Error) {
						return arr[i].Response.Error, true
					}
					if firstAny == nil {
						if arr[i].Error != nil {
							firstAny = arr[i].Error
						} else if arr[i].Response != nil && arr[i].Response.Error != nil {
							firstAny = arr[i].Response.Error
						}
					}
				}
				if status == http.StatusTooManyRequests && firstAny != nil {
					return firstAny, true
				}
			}
		}
	}
	if status == http.StatusTooManyRequests {
		return nil, true
	}
	return nil, false
}

func classifyRefusalKind(e *googleRPCError, details []parsedGoogleDetail, plainBody []byte) refusalKind {
	if e == nil {
		if len(plainBody) > 0 {
			s := string(plainBody)
			if matchesHardQuotaMarker(s) || matchesQuotaExhaustedKeyword(s) {
				return refusalQuota
			}
		}
		return refusalOverload
	}

	// Hard billing/tier-quota reasons take precedence (CPA antigravity_executor_credits.go:1022-1029).
	for _, d := range details {
		if isErrorInfoType(d.Type) && isAntigravityHardBillingReason(d.Reason) {
			return refusalQuota
		}
	}

	// Hard quota message or quota metadata markers take precedence over generic rate-limit reasons
	// (CPA antigravity_executor_credits.go:1031-1035).
	if isHardQuotaExhaustedRPCError(e, details) {
		return refusalQuota
	}

	// Structured ErrorInfo reasons (CPA antigravity_executor_credits.go:1042-1088).
	hasOverload := false
	for _, d := range details {
		if !isErrorInfoType(d.Type) {
			continue
		}
		if isQuotaExhaustedReason(d.Reason) {
			return refusalQuota
		}
		if isOverloadCapacityReason(d.Reason) {
			hasOverload = true
		}
	}
	if hasOverload {
		return refusalOverload
	}

	// Quota-exhausted keyword fallback on message / LocalizedMessage
	// (CPA antigravity_executor_credits.go:1094-1107).
	if matchesQuotaExhaustedKeyword(e.Message) {
		return refusalQuota
	}
	for _, d := range details {
		if strings.TrimSpace(d.Type) == "type.googleapis.com/google.rpc.LocalizedMessage" && matchesQuotaExhaustedKeyword(d.Message) {
			return refusalQuota
		}
	}

	return refusalOverload
}

func parsePositiveDurationString(raw string) (time.Duration, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	d, err := time.ParseDuration(strings.ToLower(s))
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

func parseResetTimestampDelay(v any, now time.Time) (time.Duration, bool) {
	if ts, ok := parseTimeValue(v); ok && !ts.IsZero() {
		if d := ts.Sub(now); d > 0 {
			return d, true
		}
		return 0, false
	}
	if s, ok := v.(string); ok {
		if ts, err := http.ParseTime(strings.TrimSpace(s)); err == nil {
			if d := ts.Sub(now); d > 0 {
				return d, true
			}
		}
	}
	return 0, false
}

// getHeaderValueCaseInsensitive and parseRetryAfterHeaderDuration are adapted from
// CLIProxyAPI 8.1.20 internal/runtime/executor/helps/json_retry_helpers.go:451-511.
func getHeaderValueCaseInsensitive(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if raw := strings.TrimSpace(headers.Get(name)); raw != "" {
		return raw
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func parseRetryAfterHeaderDuration(headers http.Header, now time.Time) (time.Duration, bool) {
	if headers == nil {
		return 0, false
	}
	if rawMS := getHeaderValueCaseInsensitive(headers, "retry-after-ms"); rawMS != "" {
		if millis, err := strconv.ParseInt(rawMS, 10, 64); err == nil && millis > 0 {
			if millis > int64(math.MaxInt64)/int64(time.Millisecond) {
				return time.Duration(math.MaxInt64), true
			}
			return time.Duration(millis) * time.Millisecond, true
		}
	}
	raw := getHeaderValueCaseInsensitive(headers, "Retry-After")
	if raw == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if seconds <= 0 {
			return 0, false
		}
		if seconds > int64(math.MaxInt64)/int64(time.Second) {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if deadline, err := http.ParseTime(raw); err == nil {
		if delay := deadline.Sub(now); delay > 0 {
			return delay, true
		}
	}
	return 0, false
}

// parseFirstGoogleMessageRetryDuration is adapted from CLIProxyAPI 8.1.20
// internal/runtime/executor/helps/json_retry_helpers.go:513-527.
func parseFirstGoogleMessageRetryDuration(message string) (time.Duration, bool) {
	if message == "" {
		return 0, false
	}
	for _, matches := range reGoogleMessageRetryDuration.FindAllStringSubmatch(message, -1) {
		if len(matches) < 2 || matches[1] == "" {
			continue
		}
		if d, ok := parsePositiveDurationString(matches[1]); ok {
			return d, true
		}
	}
	return 0, false
}

// extractRefusalDelay extracts a positive reset/retry delay in priority order:
//  1. RetryInfo retryDelay / retry_delay in details
//  2. ErrorInfo metadata quotaResetDelay / quota_reset_delay, then quotaResetTimeStamp
//  3. HTTP retry-after-ms / Retry-After header
//  4. Duration phrase in error.message, LocalizedMessage.message, or plain 429 body
//
// Follows CLIProxyAPI 8.1.20 internal/runtime/executor/helps/json_retry_helpers.go:45-56.
func extractRefusalDelay(e *googleRPCError, details []parsedGoogleDetail, headers http.Header, plainBody []byte, now time.Time) (time.Duration, bool) {
	// 1. RetryInfo retryDelay / retry_delay.
	for _, d := range details {
		if !isRetryInfoType(d.Type) {
			continue
		}
		if dur, ok := parsePositiveDurationString(d.RetryDelay); ok {
			return dur, true
		}
		if dur, ok := parsePositiveDurationString(d.RetryDelaySnake); ok {
			return dur, true
		}
	}

	// 2a. ErrorInfo metadata quotaResetDelay / quota_reset_delay.
	for _, d := range details {
		if !isErrorInfoType(d.Type) || d.Metadata == nil {
			continue
		}
		for _, key := range []string{"quotaResetDelay", "quota_reset_delay"} {
			if dur, ok := parsePositiveDurationString(stringField(d.Metadata, key)); ok {
				return dur, true
			}
		}
	}

	// 2b. ErrorInfo metadata quota reset timestamp.
	for _, d := range details {
		if !isErrorInfoType(d.Type) || d.Metadata == nil {
			continue
		}
		for _, key := range quotaResetTimestampKeys {
			if v, exists := d.Metadata[key]; exists {
				if dur, ok := parseResetTimestampDelay(v, now); ok {
					return dur, true
				}
			}
		}
	}

	// 3. HTTP retry-after-ms / Retry-After header.
	if dur, ok := parseRetryAfterHeaderDuration(headers, now); ok {
		return dur, true
	}

	// 4. Error message / LocalizedMessage / plain-text 429 body.
	if e != nil {
		if dur, ok := parseFirstGoogleMessageRetryDuration(strings.TrimSpace(e.Message)); ok {
			return dur, true
		}
		for _, d := range details {
			if strings.TrimSpace(d.Type) == "type.googleapis.com/google.rpc.LocalizedMessage" {
				if dur, ok := parseFirstGoogleMessageRetryDuration(strings.TrimSpace(d.Message)); ok {
					return dur, true
				}
			}
		}
		return 0, false
	}
	if len(plainBody) > 0 {
		if dur, ok := parseFirstGoogleMessageRetryDuration(string(plainBody)); ok {
			return dur, true
		}
	}
	return 0, false
}

func classifyRefusalJSON(payload []byte, headers http.Header, now time.Time) refusalInfo {
	rpcErr, isRef := extractGoogleRPCError(payload, 0)
	if !isRef {
		return refusalInfo{}
	}
	details := parseGoogleRPCDetails(rpcErr.Details)
	kind := classifyRefusalKind(rpcErr, details, nil)
	delay, hasDelay := extractRefusalDelay(rpcErr, details, headers, nil, now)
	return refusalInfo{Kind: kind, Delay: delay, HasDelay: hasDelay}
}

func classifyRefusalResponse(status int, headers http.Header, body []byte, now time.Time) refusalInfo {
	ce := ""
	if headers != nil {
		ce = headers.Get("Content-Encoding")
	}
	return classifyRefusalBody(status, headers, ce, body, now)
}

func classifyRefusalBody(status int, headers http.Header, contentEncoding string, body []byte, now time.Time) refusalInfo {
	if status != http.StatusTooManyRequests && len(body) == 0 {
		return refusalInfo{}
	}
	plain := body
	if len(body) > 0 && strings.Contains(strings.ToLower(contentEncoding), "gzip") {
		if gz, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
			decoded, errRead := io.ReadAll(io.LimitReader(gz, maxQuotaSniffBytes))
			_ = gz.Close()
			if errRead == nil && len(decoded) > 0 {
				plain = decoded
			}
		}
	}

	// If an HTTP 429 arrives as SSE frames, extract the structured JSON from data: lines.
	if status == http.StatusTooManyRequests && len(plain) > 0 {
		trimmed := bytes.TrimSpace(plain)
		if len(trimmed) > 0 && trimmed[0] != '{' && trimmed[0] != '[' && bytes.Contains(trimmed, []byte("data:")) {
			for _, line := range bytes.Split(trimmed, []byte("\n")) {
				line = bytes.TrimSpace(line)
				if !bytes.HasPrefix(line, []byte("data:")) {
					continue
				}
				payload := bytes.TrimSpace(line[len("data:"):])
				if rpcErr, ok := extractGoogleRPCError(payload, status); ok && rpcErr != nil {
					details := parseGoogleRPCDetails(rpcErr.Details)
					kind := classifyRefusalKind(rpcErr, details, nil)
					delay, hasDelay := extractRefusalDelay(rpcErr, details, headers, nil, now)
					return refusalInfo{Kind: kind, Delay: delay, HasDelay: hasDelay}
				}
			}
		}
	}

	rpcErr, isRef := extractGoogleRPCError(plain, status)
	if !isRef {
		return refusalInfo{}
	}
	var details []parsedGoogleDetail
	if rpcErr != nil {
		details = parseGoogleRPCDetails(rpcErr.Details)
	}
	kind := classifyRefusalKind(rpcErr, details, plain)
	delay, hasDelay := extractRefusalDelay(rpcErr, details, headers, plain, now)
	return refusalInfo{Kind: kind, Delay: delay, HasDelay: hasDelay}
}

// isQuotaErrorJSON inspects a JSON payload for a structured Google RPC error
// indicating HTTP 429 or quota exhaustion. Normal model text payloads without
// a structured "error" object return false.
func isQuotaErrorJSON(payload []byte) bool {
	return classifyRefusalJSON(payload, nil, time.Now()).Kind != refusalNone
}

func isQuotaErrorBody(status int, contentEncoding string, body []byte) bool {
	return classifyRefusalBody(status, nil, contentEncoding, body, time.Now()).Kind != refusalNone
}

// responseQuotaSniffer inspects streamed response bytes without buffering or altering output.
type responseQuotaSniffer struct {
	status          int
	header          http.Header
	contentType     string
	contentEncoding string
	nowFn           func() time.Time
	isSSE           bool
	found           bool
	refusal         refusalInfo
	lineBuf         []byte
	lineOverflow    bool
	errBuf          []byte

	// Optional streaming gzip pipeline for gzip-encoded SSE responses.
	gzWriter   *io.PipeWriter
	gzDone     chan struct{}
	gzDisabled bool
	gzRefusal  refusalInfo
}

func newResponseQuotaSniffer(status int, header http.Header, nowFn func() time.Time) *responseQuotaSniffer {
	if nowFn == nil {
		nowFn = time.Now
	}
	hdrClone := header.Clone()
	ct := strings.ToLower(hdrClone.Get("Content-Type"))
	ce := strings.ToLower(hdrClone.Get("Content-Encoding"))
	isSSE := strings.Contains(ct, "text/event-stream")
	isGzip := strings.Contains(ce, "gzip")

	s := &responseQuotaSniffer{
		status:          status,
		header:          hdrClone,
		contentType:     ct,
		contentEncoding: ce,
		nowFn:           nowFn,
		isSSE:           isSSE && !isGzip,
	}
	if status >= 200 && status < 300 && isSSE && isGzip {
		pr, pw := io.Pipe()
		done := make(chan struct{})
		s.gzWriter = pw
		s.gzDone = done
		go func() {
			defer close(done)
			defer pr.Close()
			gz, err := gzip.NewReader(pr)
			if err != nil {
				return
			}
			defer gz.Close()
			inner := &responseQuotaSniffer{status: status, header: hdrClone, nowFn: nowFn, isSSE: true}
			buf := make([]byte, 8*1024)
			for {
				n, rerr := gz.Read(buf)
				if n > 0 {
					inner.feedSSE(buf[:n])
					if inner.found {
						s.gzRefusal = inner.refusal
						return
					}
				}
				if rerr != nil {
					break
				}
			}
			if ref := inner.Refusal(); ref.Kind != refusalNone {
				s.gzRefusal = ref
			}
		}()
	}
	return s
}

func (s *responseQuotaSniffer) Close() {
	if s.gzWriter != nil {
		_ = s.gzWriter.Close()
		<-s.gzDone
		s.gzWriter = nil
	}
}

func (s *responseQuotaSniffer) Write(chunk []byte) {
	if s.found || len(chunk) == 0 {
		return
	}
	if s.gzWriter != nil {
		if !s.gzDisabled {
			if _, err := s.gzWriter.Write(chunk); err != nil {
				s.gzDisabled = true
			}
		}
		return
	}
	if s.status >= 400 {
		rem := maxQuotaSniffBytes - len(s.errBuf)
		if rem > 0 {
			if len(chunk) > rem {
				chunk = chunk[:rem]
			}
			s.errBuf = append(s.errBuf, chunk...)
		}
		return
	}
	if s.isSSE {
		s.feedSSE(chunk)
		return
	}
	// For non-SSE 2xx JSON responses (small error wrappers), keep up to maxQuotaSniffBytes.
	if strings.Contains(s.contentType, "json") && len(s.errBuf) < maxQuotaSniffBytes {
		rem := maxQuotaSniffBytes - len(s.errBuf)
		if len(chunk) > rem {
			chunk = chunk[:rem]
		}
		s.errBuf = append(s.errBuf, chunk...)
	}
}

func (s *responseQuotaSniffer) feedSSE(chunk []byte) {
	for len(chunk) > 0 && !s.found {
		nl := bytes.IndexByte(chunk, '\n')
		if nl < 0 {
			if !s.lineOverflow {
				if len(s.lineBuf)+len(chunk) > maxQuotaSniffBytes {
					s.lineBuf = s.lineBuf[:0]
					s.lineOverflow = true
				} else {
					s.lineBuf = append(s.lineBuf, chunk...)
				}
			}
			return
		}
		part := chunk[:nl]
		chunk = chunk[nl+1:]
		if s.lineOverflow {
			s.lineOverflow = false
			s.lineBuf = s.lineBuf[:0]
			continue
		}
		if len(s.lineBuf)+len(part) <= maxQuotaSniffBytes {
			s.lineBuf = append(s.lineBuf, part...)
			s.checkSSELine(s.lineBuf)
		}
		s.lineBuf = s.lineBuf[:0]
	}
}

func (s *responseQuotaSniffer) checkSSELine(line []byte) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if ref := classifyRefusalJSON(payload, s.header, s.nowFn()); ref.Kind != refusalNone {
		s.found = true
		s.refusal = ref
	}
}

func (s *responseQuotaSniffer) Refusal() refusalInfo {
	s.Close()
	if s.found {
		return s.refusal
	}
	if s.gzRefusal.Kind != refusalNone {
		return s.gzRefusal
	}
	if s.isSSE && !s.lineOverflow && len(s.lineBuf) > 0 {
		s.checkSSELine(s.lineBuf)
		s.lineBuf = s.lineBuf[:0]
		if s.found {
			return s.refusal
		}
	}
	if s.status >= 400 || len(s.errBuf) > 0 {
		return classifyRefusalBody(s.status, s.header, s.contentEncoding, s.errBuf, s.nowFn())
	}
	return refusalInfo{}
}

func (s *responseQuotaSniffer) QuotaExhausted() bool {
	return s.Refusal().Kind != refusalNone
}
