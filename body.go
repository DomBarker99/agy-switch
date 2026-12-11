package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const maxQuotaSniffBytes = 64 * 1024

type byteSpan struct {
	Start int
	End   int
}

type bodyInfo struct {
	ConversationID  string
	ProjectSpans    []byteSpan
	ProjectValues   []string
	ProjectIsString []bool
}

// inspectJSONBody scans a JSON object body without mutating it, extracting:
//   - ConversationID: top-level "sessionId", or else "request"."labels"."cascade_id"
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

// --- Quota error detection ---

type googleRPCError struct {
	Code    int    `json:"code"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Details []struct {
		Reason string `json:"reason"`
	} `json:"details"`
}

type googleErrorWrapper struct {
	Error    *googleRPCError `json:"error"`
	Response *struct {
		Error *googleRPCError `json:"error"`
	} `json:"response"`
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
	for _, d := range e.Details {
		switch strings.ToUpper(strings.TrimSpace(d.Reason)) {
		case "QUOTA_EXHAUSTED",
			"QUOTA_ENDPOINT_EXHAUSTED",
			"QUOTA_PRODUCT_EXHAUSTED",
			"QUOTA_RECIPE_EXHAUSTED",
			"RATE_LIMIT_EXCEEDED":
			return true
		}
	}
	return containsQuotaPhrase(e.Message)
}

func containsQuotaPhrase(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, phrase := range []string{
		"quota exceeded",
		"quota exhausted",
		"resource has been exhausted",
		"exhausted your capacity",
		"insufficient quota",
		"out of quota",
		"rate limit exceeded",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// isQuotaErrorJSON inspects a JSON payload for a structured Google RPC error
// indicating HTTP 429 or quota exhaustion. Normal model text payloads without
// a structured "error" object return false.
func isQuotaErrorJSON(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '{':
		var wrap googleErrorWrapper
		if err := json.Unmarshal(trimmed, &wrap); err != nil {
			return false
		}
		if isQuotaRPCError(wrap.Error) {
			return true
		}
		if wrap.Response != nil && isQuotaRPCError(wrap.Response.Error) {
			return true
		}
		return false
	case '[':
		var arr []googleErrorWrapper
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return false
		}
		for i := range arr {
			if isQuotaRPCError(arr[i].Error) {
				return true
			}
			if arr[i].Response != nil && isQuotaRPCError(arr[i].Response.Error) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func isQuotaErrorBody(status int, contentEncoding string, body []byte) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	if len(body) == 0 {
		return false
	}
	plain := body
	if strings.Contains(strings.ToLower(contentEncoding), "gzip") {
		if gz, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
			decoded, errRead := io.ReadAll(io.LimitReader(gz, maxQuotaSniffBytes))
			_ = gz.Close()
			if errRead == nil && len(decoded) > 0 {
				plain = decoded
			}
		}
	}
	if isQuotaErrorJSON(plain) {
		return true
	}
	if status >= 400 {
		lower := strings.ToLower(string(plain))
		for _, marker := range []string{"resource_exhausted", "quota_exhausted"} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
		return containsQuotaPhrase(lower)
	}
	return false
}

// responseQuotaSniffer inspects streamed response bytes without buffering or altering output.
type responseQuotaSniffer struct {
	status          int
	contentType     string
	contentEncoding string
	isSSE           bool
	found           bool
	lineBuf         []byte
	lineOverflow    bool
	errBuf          []byte

	// Optional streaming gzip pipeline for gzip-encoded SSE responses.
	gzWriter   *io.PipeWriter
	gzDone     chan struct{}
	gzDisabled bool
	gzFound    bool
}

func newResponseQuotaSniffer(status int, header http.Header) *responseQuotaSniffer {
	ct := strings.ToLower(header.Get("Content-Type"))
	ce := strings.ToLower(header.Get("Content-Encoding"))
	isSSE := strings.Contains(ct, "text/event-stream")
	isGzip := strings.Contains(ce, "gzip")

	s := &responseQuotaSniffer{
		status:          status,
		contentType:     ct,
		contentEncoding: ce,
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
			inner := &responseQuotaSniffer{status: status, isSSE: true}
			buf := make([]byte, 8*1024)
			for {
				n, rerr := gz.Read(buf)
				if n > 0 {
					inner.feedSSE(buf[:n])
					if inner.found {
						s.gzFound = true
						return
					}
				}
				if rerr != nil {
					break
				}
			}
			if inner.QuotaExhausted() {
				s.gzFound = true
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
	if isQuotaErrorJSON(payload) {
		s.found = true
	}
}

func (s *responseQuotaSniffer) QuotaExhausted() bool {
	s.Close()
	if s.found || s.gzFound {
		return true
	}
	if s.isSSE && !s.lineOverflow && len(s.lineBuf) > 0 {
		s.checkSSELine(s.lineBuf)
		s.lineBuf = s.lineBuf[:0]
		if s.found {
			return true
		}
	}
	if s.status >= 400 {
		return isQuotaErrorBody(s.status, s.contentEncoding, s.errBuf)
	}
	if len(s.errBuf) > 0 {
		return isQuotaErrorBody(s.status, s.contentEncoding, s.errBuf)
	}
	return false
}
