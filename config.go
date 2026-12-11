package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultListen      = "127.0.0.1:8331"
	defaultRestSeconds = 3600
	minCallerSecretLen = 32
)

type pluginConfig struct {
	Listen       string
	RestSeconds  int
	CallerSecret string
}

func (c pluginConfig) String() string {
	return fmt.Sprintf("pluginConfig{Listen:%q, RestSeconds:%d, CallerSecret:<redacted>}", c.Listen, c.RestSeconds)
}

func defaultPluginConfig() pluginConfig {
	return pluginConfig{
		Listen:      defaultListen,
		RestSeconds: defaultRestSeconds,
	}
}

func (c pluginConfig) restDuration() time.Duration {
	if c.RestSeconds <= 0 {
		return time.Duration(defaultRestSeconds) * time.Second
	}
	return time.Duration(c.RestSeconds) * time.Second
}

// parsePluginConfig parses the flat YAML mapping passed by CPA for plugins.configs.<id>.
func parsePluginConfig(raw []byte) (pluginConfig, error) {
	cfg := defaultPluginConfig()
	if len(strings.TrimSpace(string(raw))) > 0 {
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		for _, line := range lines {
			// Skip indented nested blocks (e.g. CPA's store: section) so nested keys cannot shadow top-level keys.
			if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
				continue
			}
			trimmed := strings.TrimSpace(stripYAMLComment(line))
			if trimmed == "" || strings.HasPrefix(trimmed, "-") || trimmed == "---" || trimmed == "..." {
				continue
			}
			colon := strings.IndexByte(trimmed, ':')
			if colon < 0 {
				continue
			}
			key := normalizeYAMLKey(trimmed[:colon])
			val := unquoteYAMLScalar(strings.TrimSpace(trimmed[colon+1:]))

			switch key {
			case "enabled", "priority", "store":
				// Host-owned CPA fields under plugins.configs.<id>.
			case "listen":
				if val == "" {
					continue
				}
				validated, err := validateLoopbackListen(val)
				if err != nil {
					return pluginConfig{}, err
				}
				cfg.Listen = validated
			case "rest_seconds":
				if val == "" {
					continue
				}
				secs, err := strconv.Atoi(val)
				if err != nil || secs <= 0 {
					return pluginConfig{}, fmt.Errorf("invalid rest_seconds %q: must be a positive integer", val)
				}
				cfg.RestSeconds = secs
			case "caller_secret":
				cfg.CallerSecret = val
			}
		}
	}

	validated, err := validateLoopbackListen(cfg.Listen)
	if err != nil {
		return pluginConfig{}, err
	}
	cfg.Listen = validated

	if err := validateCallerSecret(cfg.CallerSecret); err != nil {
		return pluginConfig{}, err
	}
	return cfg, nil
}

func validateCallerSecret(secret string) error {
	if secret == "" {
		return errors.New("caller_secret is required (at least 32 characters)")
	}
	if strings.TrimSpace(secret) != secret {
		return errors.New("caller_secret must not have leading or trailing whitespace")
	}
	for i := 0; i < len(secret); i++ {
		if secret[i] < 0x20 || secret[i] == 0x7f {
			return errors.New("caller_secret must not contain control characters")
		}
	}
	if utf8.RuneCountInString(secret) < minCallerSecretLen {
		return fmt.Errorf("caller_secret must be at least %d characters", minCallerSecretLen)
	}
	return nil
}

// validateLoopbackListen ensures addr is a valid host:port whose host is strictly loopback.
// "localhost" is normalized to 127.0.0.1 so external /etc/hosts entries cannot bind non-loopback interfaces.
func validateLoopbackListen(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return "", fmt.Errorf("invalid listen port in %q", addr)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("refusing non-loopback listen address %q: host is required", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || !ip.IsLoopback() {
		return "", fmt.Errorf("refusing non-loopback listen address %q: only loopback addresses are allowed", addr)
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
}

func normalizeYAMLKey(k string) string {
	k = strings.ToLower(strings.TrimSpace(k))
	return strings.ReplaceAll(k, "-", "_")
}

func stripYAMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && ch == '\\' {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '#' && !inSingle && !inDouble {
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

func unquoteYAMLScalar(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if s[0] == '"' && s[len(s)-1] == '"' {
			if unq, err := strconv.Unquote(s); err == nil {
				return unq
			}
			return s[1 : len(s)-1]
		}
		if s[0] == '\'' && s[len(s)-1] == '\'' {
			return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
		}
	}
	return s
}
