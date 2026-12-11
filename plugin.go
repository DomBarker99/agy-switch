package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	pluginName    = "agy-switch"
	pluginVersion = "0.1.0"
	pluginAuthor  = "agent-shellter"
	pluginRepoURL = "https://local/agy-switch"

	abiVersion    uint32 = 1
	schemaVersion uint32 = 12

	methodPluginRegister     = "plugin.register"
	methodPluginReconfigure  = "plugin.reconfigure"
	methodPluginQuiesce      = "plugin.quiesce"
	methodPluginShutdown     = "plugin.shutdown"
	methodManagementRegister = "management.register"
	methodManagementHandle   = "management.handle"
)

// --- RPC wire types matching CPA v8.1.20 sdk/pluginabi & sdk/pluginapi ---

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type pluginError struct {
	Code       string
	Message    string
	HTTPStatus int
	Retryable  bool
}

func (e *pluginError) Error() string { return e.Message }

func (e *pluginError) envelopeError() *envelopeError {
	return &envelopeError{
		Code:       e.Code,
		Message:    e.Message,
		Retryable:  e.Retryable,
		HTTPStatus: e.HTTPStatus,
	}
}

func asPluginError(err error) *pluginError {
	if err == nil {
		return &pluginError{Code: "plugin_error", Message: "unknown error", HTTPStatus: 500}
	}
	var pe *pluginError
	if errors.As(err, &pe) {
		return pe
	}
	return &pluginError{Code: "plugin_error", Message: err.Error(), HTTPStatus: 500}
}

func pError(code, msg string, status int) error {
	return &pluginError{Code: code, Message: msg, HTTPStatus: status}
}

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func mustErrorEnvelope(pe *pluginError) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: pe.envelopeError()})
	return raw
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type registration struct {
	SchemaVersion uint32                  `json:"schema_version"`
	Metadata      pluginMetadata          `json:"metadata"`
	Capabilities  registrationCapability  `json:"capabilities"`
}

// CPA's pluginapi.Metadata and pluginapi.ConfigField have no json tags (PascalCase keys).
type pluginMetadata struct {
	Name             string
	Version          string
	Author           string
	GitHubRepository string
	Logo             string
	ConfigFields     []configField
}

type configField struct {
	Name        string
	Type        string
	Default     any
	EnumValues  []string
	Description string
}

// Minimum capability accepted by CPA for a plugin that uses host callbacks: management_api only.
type registrationCapability struct {
	ManagementAPI bool `json:"management_api"`
}

type managementRegistrationResponse struct {
	Routes    []any `json:"routes,omitempty"`
	Resources []any `json:"resources,omitempty"`
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type hostLogRequest struct {
	Level   string         `json:"level,omitempty"`
	Message string         `json:"message,omitempty"`
	Fields  map[string]any `json:"fields,omitempty"`
}

func emitHostLog(path string, accountIndex int, authIndex string, status int) {
	fields := map[string]any{
		"path":          path,
		"account_index": accountIndex,
		"status":        status,
	}
	if authIndex != "" {
		fields["auth_index"] = authIndex
	}
	_, _ = callHost("host.log", hostLogRequest{
		Level:   "info",
		Message: pluginName,
		Fields:  fields,
	})
}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: schemaVersion,
		Metadata: pluginMetadata{
			Name:             pluginName,
			Version:          pluginVersion,
			Author:           pluginAuthor,
			GitHubRepository: pluginRepoURL,
			ConfigFields: []configField{
				{
					Name:        "listen",
					Type:        "string",
					Default:     defaultListen,
					Description: "Loopback HTTP/1.1 address for agy requests (default: 127.0.0.1:8331).",
				},
				{
					Name:        "rest_seconds",
					Type:        "integer",
					Default:     defaultRestSeconds,
					Description: "Fallback seconds an account rests after a quota-used-up refusal when Google names no reset delay (default: 3600).",
				},
				{
					Name:        "caller_secret",
					Type:        "string",
					Description: "Required shared secret (at least 32 characters) expected in Authorization: Bearer <caller_secret>.",
				},
			},
		},
		Capabilities: registrationCapability{
			ManagementAPI: true,
		},
	}
}

// --- Plugin runtime service ---

type switchService struct {
	mu         sync.Mutex
	cfg        pluginConfig
	pool       *accountPool
	proxy      *switchProxy
	server     *http.Server
	listener   net.Listener
	listenAddr string
	configured string
	doneCh     chan struct{}
}

func newSwitchService() *switchService {
	cfg := defaultPluginConfig()
	pool := newAccountPool(cfg.restDuration())
	proxy := newSwitchProxy(pool, defaultUpstreams(), defaultTransport(), emitHostLog)
	return &switchService{
		cfg:   cfg,
		pool:  pool,
		proxy: proxy,
	}
}

var service = newSwitchService()

func (s *switchService) ListenAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listenAddr
}

func (s *switchService) handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case methodPluginRegister, methodPluginReconfigure:
		var req lifecycleRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, pError("invalid_config", "decode plugin configuration: "+err.Error(), http.StatusBadRequest)
			}
		}
		cfg, err := parsePluginConfig(req.ConfigYAML)
		if err != nil {
			return nil, pError("invalid_config", err.Error(), http.StatusBadRequest)
		}
		if err := s.applyConfig(cfg); err != nil {
			return nil, pError("listen_failed", err.Error(), http.StatusInternalServerError)
		}
		return okEnvelope(pluginRegistration())

	case methodPluginQuiesce:
		s.quiesce()
		return okEnvelope(struct{}{})

	case methodPluginShutdown:
		s.shutdown()
		return okEnvelope(struct{}{})

	case methodManagementRegister:
		return okEnvelope(managementRegistrationResponse{})

	case methodManagementHandle:
		return okEnvelope(managementResponse{StatusCode: http.StatusNotFound})

	default:
		return nil, pError("unknown_method", fmt.Sprintf("unknown plugin method %q", method), http.StatusNotFound)
	}
}

func (s *switchService) applyConfig(cfg pluginConfig) error {
	if err := validateCallerSecret(cfg.CallerSecret); err != nil {
		return err
	}
	validatedListen, err := validateLoopbackListen(cfg.Listen)
	if err != nil {
		return err
	}
	cfg.Listen = validatedListen

	s.mu.Lock()
	defer s.mu.Unlock()

	// Keep existing listener running if already serving on the same configured or bound address.
	if s.server != nil && (s.configured == cfg.Listen || s.listenAddr == cfg.Listen) {
		s.pool.SetRestDuration(cfg.restDuration())
		s.proxy.SetCallerSecret(cfg.CallerSecret)
		s.cfg = cfg
		return nil
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Listen, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() {
		_ = ln.Close()
		return fmt.Errorf("refusing non-loopback bound address %v", ln.Addr())
	}

	// Only stop the old listener after the new loopback bind succeeds.
	s.stopServerLocked()

	s.pool.SetRestDuration(cfg.restDuration())
	s.proxy.SetCallerWall(cfg.CallerSecret, tcpAddr.Port, tcpAddr.String())
	s.cfg = cfg

	var protos http.Protocols
	protos.SetHTTP1(true)

	srv := &http.Server{
		Handler:           s.proxy,
		Protocols:         &protos,
		TLSNextProto:      make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		ReadHeaderTimeout: 30 * time.Second,
	}
	doneCh := make(chan struct{})
	s.server = srv
	s.listener = ln
	s.listenAddr = ln.Addr().String()
	s.configured = cfg.Listen
	s.doneCh = doneCh

	go func() {
		defer close(doneCh)
		_ = srv.Serve(ln)
	}()
	return nil
}

func (s *switchService) stopServerLocked() {
	srv := s.server
	ln := s.listener
	done := s.doneCh
	s.server = nil
	s.listener = nil
	s.listenAddr = ""
	s.configured = ""
	s.doneCh = nil

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
		cancel()
	} else if ln != nil {
		_ = ln.Close()
	}
	if done != nil {
		<-done
	}
}

func (s *switchService) quiesce() {
	s.mu.Lock()
	s.stopServerLocked()
	s.mu.Unlock()
}

func (s *switchService) shutdown() {
	s.mu.Lock()
	s.stopServerLocked()
	s.mu.Unlock()
	disableHostCallbacks()
}

func handleMethod(method string, request []byte) ([]byte, error) {
	return service.handleMethod(method, request)
}

func shutdownPlugin() {
	service.shutdown()
}
