package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxBodyBytes = 32 << 20 // 32 MiB

	defaultCloudCodeUpstream = "https://daily-cloudcode-pa.googleapis.com"
	defaultAICodeUpstream    = "https://aicode.googleapis.com"
	defaultUserInfoUpstream  = "https://www.googleapis.com"
)

type upstreams struct {
	cloudCode *url.URL
	aiCode    *url.URL
	userInfo  *url.URL
}

func defaultUpstreams() upstreams {
	cc, _ := url.Parse(defaultCloudCodeUpstream)
	ai, _ := url.Parse(defaultAICodeUpstream)
	ui, _ := url.Parse(defaultUserInfoUpstream)
	return upstreams{
		cloudCode: cc,
		aiCode:    ai,
		userInfo:  ui,
	}
}

func defaultTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		TLSClientConfig:       &tls.Config{NextProtos: []string{"http/1.1"}},
		DisableCompression:    true,
		MaxIdleConns:          64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

type switchProxy struct {
	pool      *accountPool
	upstreams upstreams
	transport http.RoundTripper
	logFn     func(path string, accountIndex int, authIndex string, status int)

	wallMu       sync.RWMutex
	expectedAuth []byte
	expectedHash [sha256.Size]byte
	hasSecret    bool
	boundPort    int
	boundAddr    string
}

func newSwitchProxy(pool *accountPool, ups upstreams, transport http.RoundTripper, logFn func(string, int, string, int)) *switchProxy {
	if transport == nil {
		transport = defaultTransport()
	}
	return &switchProxy{
		pool:      pool,
		upstreams: ups,
		transport: transport,
		logFn:     logFn,
	}
}

func (p *switchProxy) SetCallerSecret(secret string) {
	p.wallMu.Lock()
	p.setCallerSecretLocked(secret)
	p.wallMu.Unlock()
}

func (p *switchProxy) SetCallerWall(secret string, boundPort int, boundAddr string) {
	p.wallMu.Lock()
	p.setCallerSecretLocked(secret)
	p.boundPort = boundPort
	p.boundAddr = boundAddr
	p.wallMu.Unlock()
}

func (p *switchProxy) setCallerSecretLocked(secret string) {
	if validateCallerSecret(secret) != nil {
		p.expectedAuth = nil
		p.expectedHash = [sha256.Size]byte{}
		p.hasSecret = false
		return
	}
	auth := []byte("Bearer " + secret)
	p.expectedAuth = auth
	p.expectedHash = sha256.Sum256(auth)
	p.hasSecret = true
}

func (p *switchProxy) checkCallerAuth(r *http.Request) bool {
	p.wallMu.RLock()
	hasSecret := p.hasSecret
	expectedAuth := p.expectedAuth
	expectedHash := p.expectedHash
	p.wallMu.RUnlock()

	if !hasSecret || len(expectedAuth) == 0 {
		return false
	}
	var authVals []string
	for k, vals := range r.Header {
		if strings.EqualFold(k, "authorization") {
			authVals = append(authVals, vals...)
		}
	}
	if len(authVals) != 1 {
		return false
	}
	got := []byte(authVals[0])
	gotHash := sha256.Sum256(got)
	if subtle.ConstantTimeCompare(gotHash[:], expectedHash[:]) != 1 {
		return false
	}
	return subtle.ConstantTimeCompare(got, expectedAuth) == 1
}

func (p *switchProxy) effectiveListenTarget(r *http.Request) (int, string) {
	p.wallMu.RLock()
	port := p.boundPort
	addr := p.boundAddr
	p.wallMu.RUnlock()
	if port > 0 {
		return port, addr
	}
	if localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok && localAddr != nil && localAddr.Port > 0 && localAddr.IP.IsLoopback() {
		return localAddr.Port, localAddr.String()
	}
	return 0, ""
}

func isAllowedHost(host string, boundPort int, boundAddr string) bool {
	if host == "" || boundPort <= 0 {
		return false
	}
	portStr := strconv.Itoa(boundPort)
	if host == "127.0.0.1:"+portStr || host == "[::1]:"+portStr || strings.EqualFold(host, "localhost:"+portStr) {
		return true
	}
	if boundAddr != "" && host == boundAddr {
		return true
	}
	return false
}

func hasBrowserMark(h http.Header) bool {
	for k, vals := range h {
		if len(vals) == 0 {
			continue
		}
		lk := strings.ToLower(k)
		switch {
		case lk == "origin", lk == "cookie", lk == "referer":
			return true
		case strings.HasPrefix(lk, "sec-fetch-"):
			return true
		}
	}
	return false
}

func (p *switchProxy) logRequest(path string, accountIndex int, authIndex string, status int) {
	if p.logFn != nil {
		p.logFn(path, accountIndex, authIndex, status)
	}
}

func (p *switchProxy) routeTarget(path string) *url.URL {
	if hasDotDotSegment(path) {
		return nil
	}
	switch {
	case strings.HasPrefix(path, "/v1internal:"):
		return p.upstreams.cloudCode
	case strings.HasPrefix(path, "/v1alpha:"):
		return p.upstreams.aiCode
	case path == "/oauth2/v2/userinfo":
		return p.upstreams.userInfo
	default:
		return nil
	}
}

func hasDotDotSegment(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func (p *switchProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqPath := r.URL.Path

	if !p.checkCallerAuth(r) {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusForbidden)
		p.logRequest(reqPath, -1, "", http.StatusForbidden)
		return
	}

	boundPort, boundAddr := p.effectiveListenTarget(r)
	if !isAllowedHost(r.Host, boundPort, boundAddr) {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusForbidden)
		p.logRequest(reqPath, -1, "", http.StatusForbidden)
		return
	}

	if hasBrowserMark(r.Header) {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusForbidden)
		p.logRequest(reqPath, -1, "", http.StatusForbidden)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Connection", "close")
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		p.logRequest(reqPath, -1, "", http.StatusMethodNotAllowed)
		return
	}

	targetBase := p.routeTarget(reqPath)
	if targetBase == nil {
		w.WriteHeader(http.StatusNotFound)
		p.logRequest(reqPath, -1, "", http.StatusNotFound)
		return
	}

	if r.ContentLength > maxBodyBytes {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		p.logRequest(reqPath, -1, "", http.StatusRequestEntityTooLarge)
		return
	}

	var rawBody []byte
	if r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			p.logRequest(reqPath, -1, "", http.StatusBadRequest)
			return
		}
		if int64(len(b)) > maxBodyBytes {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			p.logRequest(reqPath, -1, "", http.StatusRequestEntityTooLarge)
			return
		}
		rawBody = b
	}

	info := inspectJSONBody(rawBody)

	acc, err := p.pool.Pick(info.ConversationID, info.Model)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		p.logRequest(reqPath, -1, "", http.StatusServiceUnavailable)
		return
	}

	var resp *http.Response
	var respPrefix []byte
	var respPrefixErr error
	for attempt := 0; attempt < 2; attempt++ {
		outBody := patchProjectInBody(rawBody, info, acc.ProjectID)
		outReq, buildErr := buildUpstreamRequest(r, targetBase, outBody, acc.AccessToken)
		if buildErr != nil {
			w.WriteHeader(http.StatusBadGateway)
			p.logRequest(reqPath, acc.ListIndex, acc.AuthIndex, http.StatusBadGateway)
			return
		}

		var rtErr error
		resp, rtErr = p.transport.RoundTrip(outReq)
		if rtErr != nil {
			w.WriteHeader(http.StatusBadGateway)
			p.logRequest(reqPath, acc.ListIndex, acc.AuthIndex, http.StatusBadGateway)
			return
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			prefix, readErr := readUpTo(resp.Body, maxQuotaSniffBytes)
			ref := classifyRefusalResponse(resp.StatusCode, resp.Header, prefix, p.pool.Now())
			restDur := p.pool.RestDurationFor(ref)
			if attempt == 0 {
				nextAcc, ok := p.pool.RestAndPickNext(info.ConversationID, info.Model, acc.AuthIndex, restDur)
				if ok {
					_ = resp.Body.Close()
					acc = nextAcc
					continue
				}
				// No other non-resting account: pass this 429 through as-is.
				respPrefix = prefix
				respPrefixErr = readErr
				break
			}
			// Already retried once: rest this account too and pass 429 through.
			p.pool.MarkRestingFor(acc.AuthIndex, info.Model, restDur)
			respPrefix = prefix
			respPrefixErr = readErr
			break
		}
		break
	}
	defer resp.Body.Close()

	// Copy response headers minus hop-by-hop and Access-Control-* headers.
	dstHeader := w.Header()
	copyFilteredResponseHeaders(dstHeader, resp.Header)
	if _, hasCT := resp.Header["Content-Type"]; !hasCT {
		dstHeader["Content-Type"] = nil
	}

	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	var sniffer *responseQuotaSniffer
	if resp.StatusCode != http.StatusTooManyRequests {
		sniffer = newResponseQuotaSniffer(resp.StatusCode, resp.Header, p.pool.Now)
		defer sniffer.Close()
	}

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified {
		writeOK := true
		if len(respPrefix) > 0 {
			if _, writeErr := w.Write(respPrefix); writeErr != nil {
				writeOK = false
			} else {
				_ = rc.Flush()
			}
		}
		if writeOK && respPrefixErr == nil {
			buf := make([]byte, 32*1024)
			for {
				n, readErr := resp.Body.Read(buf)
				if n > 0 {
					if sniffer != nil {
						sniffer.Write(buf[:n])
					}
					if _, writeErr := w.Write(buf[:n]); writeErr != nil {
						break
					}
					_ = rc.Flush()
				}
				if readErr != nil {
					break
				}
			}
		}
	}

	if sniffer != nil {
		if ref := sniffer.Refusal(); ref.Kind != refusalNone {
			p.pool.MarkRestingFor(acc.AuthIndex, info.Model, p.pool.RestDurationFor(ref))
		}
	}

	p.logRequest(reqPath, acc.ListIndex, acc.AuthIndex, resp.StatusCode)
}

func readUpTo(r io.Reader, limit int) ([]byte, error) {
	if r == nil || limit <= 0 {
		return nil, io.EOF
	}
	var buf bytes.Buffer
	tmp := make([]byte, 4096)
	for buf.Len() < limit {
		want := limit - buf.Len()
		if want > len(tmp) {
			want = len(tmp)
		}
		n, err := r.Read(tmp[:want])
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf.Bytes(), io.EOF
			}
			return buf.Bytes(), err
		}
	}
	return buf.Bytes(), nil
}

func buildUpstreamRequest(r *http.Request, targetBase *url.URL, outBody []byte, accessToken string) (*http.Request, error) {
	outURL := *targetBase
	outURL.Path = r.URL.Path
	outURL.RawPath = r.URL.RawPath
	outURL.RawQuery = r.URL.RawQuery

	var bodyReader io.Reader
	var contentLength int64
	if len(outBody) > 0 {
		bodyReader = bytes.NewReader(outBody)
		contentLength = int64(len(outBody))
	} else if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		if r.Header.Get("Content-Length") != "" {
			bodyReader = http.NoBody
			contentLength = 0
		}
	}

	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), bodyReader)
	if err != nil {
		return nil, err
	}
	outReq.URL.Path = r.URL.Path
	outReq.URL.RawPath = r.URL.RawPath
	outReq.URL.RawQuery = r.URL.RawQuery
	outReq.ContentLength = contentLength
	outReq.Host = targetBase.Host

	outReq.Header = make(http.Header, len(r.Header)+2)
	copyFilteredHeaders(outReq.Header, r.Header)
	outReq.Header.Del("Content-Length")

	// Prevent Go's http.Transport from injecting "User-Agent: Go-http-client/1.1" when the client omitted it.
	if _, hadUA := r.Header["User-Agent"]; !hadUA {
		outReq.Header["User-Agent"] = []string{""}
	}

	outReq.Header.Set("Authorization", "Bearer "+accessToken)
	return outReq, nil
}

func copyFilteredHeaders(dst, src http.Header) {
	connTokens := connectionHeaderTokens(src)
	for k, vals := range src {
		lk := strings.ToLower(k)
		if isHopByHopHeader(lk) {
			continue
		}
		if _, listed := connTokens[lk]; listed {
			continue
		}
		cp := make([]string, len(vals))
		copy(cp, vals)
		dst[k] = cp
	}
}

func copyFilteredResponseHeaders(dst, src http.Header) {
	connTokens := connectionHeaderTokens(src)
	for k, vals := range src {
		lk := strings.ToLower(k)
		if isHopByHopHeader(lk) {
			continue
		}
		if _, listed := connTokens[lk]; listed {
			continue
		}
		if strings.HasPrefix(lk, "access-control-") {
			continue
		}
		cp := make([]string, len(vals))
		copy(cp, vals)
		dst[k] = cp
	}
}

func connectionHeaderTokens(h http.Header) map[string]struct{} {
	vals := h.Values("Connection")
	if len(vals) == 0 {
		return nil
	}
	tokens := make(map[string]struct{})
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			tok := strings.ToLower(strings.TrimSpace(part))
			if tok != "" {
				tokens[tok] = struct{}{}
			}
		}
	}
	return tokens
}

func isHopByHopHeader(lowerName string) bool {
	if strings.HasPrefix(lowerName, "proxy-") {
		return true
	}
	switch lowerName {
	case "connection",
		"keep-alive",
		"te",
		"trailer",
		"transfer-encoding",
		"upgrade":
		return true
	default:
		return false
	}
}
