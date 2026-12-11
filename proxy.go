package main

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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

	acc, err := p.pool.Pick(info.ConversationID)
	if err != nil {
		if errors.Is(err, errAllAccountsResting) {
			w.Header().Set("Retry-After", strconv.Itoa(p.pool.SoonestWakeSeconds()))
			w.WriteHeader(http.StatusTooManyRequests)
			p.logRequest(reqPath, -1, "", http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		p.logRequest(reqPath, -1, "", http.StatusServiceUnavailable)
		return
	}

	var resp *http.Response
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
			if attempt == 0 {
				nextAcc, ok := p.pool.RestAndPickNext(info.ConversationID, acc.AuthIndex)
				if ok {
					_ = resp.Body.Close()
					acc = nextAcc
					continue
				}
				// No other non-resting account: pass this 429 through as-is.
				break
			}
			// Already retried once: rest this account too and pass 429 through.
			p.pool.MarkResting(acc.AuthIndex)
			break
		}
		break
	}
	defer resp.Body.Close()

	// Copy response headers minus hop-by-hop headers.
	dstHeader := w.Header()
	copyFilteredHeaders(dstHeader, resp.Header)
	if _, hasCT := resp.Header["Content-Type"]; !hasCT {
		dstHeader["Content-Type"] = nil
	}

	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	sniffer := newResponseQuotaSniffer(resp.StatusCode, resp.Header)
	defer sniffer.Close()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified {
		buf := make([]byte, 32*1024)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				sniffer.Write(buf[:n])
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

	if resp.StatusCode != http.StatusTooManyRequests && sniffer.QuotaExhausted() {
		p.pool.MarkResting(acc.AuthIndex)
	}

	p.logRequest(reqPath, acc.ListIndex, acc.AuthIndex, resp.StatusCode)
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
