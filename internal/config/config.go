package config

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Port             int
	RateLimit        int
	RateLimitWindow  time.Duration
	MaxRequestBytes  int64
	MaxResponseBytes int64
	OriginWhitelist  []string
	TrustProxy       bool
	AllowPrivate     bool
	// UserAgents holds User-Agent strings to rotate through per request.
	// When empty, the proxy uses its built-in pool.
	UserAgents []string
}

// Load initialises the application configuration by processing inputs from
// multiple sources. It applies the following order of precedence (highest to lowest):
//
//  1. Command-line flags (e.g., --port=9000)
//  2. Environment variables (e.g., PORT=9000)
//  3. Internal hardcoded defaults
func Load(args []string) (*Config, error) {
	cfg := Config{
		Port:             8080,
		RateLimit:        20,
		RateLimitWindow:  5 * time.Minute,
		MaxRequestBytes:  10 << 20,
		MaxResponseBytes: 50 << 20,
		TrustProxy:       false,
	}

	var whitelist string
	var userAgents string

	fs := flag.NewFlagSet("corsway", flag.ContinueOnError)
	fs.IntVar(&cfg.Port, "port", cfg.Port, "Port to listen on")
	fs.IntVar(&cfg.RateLimit, "rate-limit", cfg.RateLimit, "Maximum number of requests per rate-limit-window to allow")
	fs.DurationVar(&cfg.RateLimitWindow, "rate-limit-window", cfg.RateLimitWindow, "Duration of the rate-limit window")
	fs.Int64Var(&cfg.MaxRequestBytes, "max-request-bytes", cfg.MaxRequestBytes, "Maximum size of the request body in bytes")
	fs.Int64Var(&cfg.MaxResponseBytes, "max-response-bytes", cfg.MaxResponseBytes, "Maximum size of the response body in bytes")
	fs.StringVar(&whitelist, "whitelist", "", "Comma-separated list of Origins to allow")
	fs.StringVar(&userAgents, "user-agents", "", "User-Agent strings: a file path (one per line) or a comma-separated list")
	fs.BoolVar(&cfg.TrustProxy, "trust-proxy", cfg.TrustProxy, "Trust X-Forwarded-For headers (use only behind a trusted proxy)")
	fs.BoolVar(&cfg.AllowPrivate, "allow-private", cfg.AllowPrivate, "Allow proxying to private/loopback hosts")

	if portVal := os.Getenv("PORT"); portVal != "" {
		port, err := strconv.Atoi(portVal)
		if err != nil {
			return nil, fmt.Errorf("invalid PORT environment variable: %v", err)
		}
		cfg.Port = port
	}

	if rateLimitVal := os.Getenv("RATE_LIMIT"); rateLimitVal != "" {
		rateLimit, err := strconv.Atoi(rateLimitVal)
		if err != nil {
			return nil, fmt.Errorf("invalid RATE_LIMIT environment variable: %v", err)
		}
		cfg.RateLimit = rateLimit
	}

	if rateLimitWindowVal := os.Getenv("RATE_LIMIT_WINDOW"); rateLimitWindowVal != "" {
		rateLimitWindow, err := time.ParseDuration(rateLimitWindowVal)
		if err != nil {
			return nil, fmt.Errorf("invalid RATE_LIMIT_WINDOW environment variable: %v", err)
		}
		cfg.RateLimitWindow = rateLimitWindow
	}

	if maxRequestBytesVal := os.Getenv("MAX_REQUEST_BYTES"); maxRequestBytesVal != "" {
		maxRequestBytes, err := strconv.ParseInt(maxRequestBytesVal, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid MAX_REQUEST_BYTES environment variable: %v", err)
		}
		cfg.MaxRequestBytes = maxRequestBytes
	}

	if maxResponseBytesVal := os.Getenv("MAX_RESPONSE_BYTES"); maxResponseBytesVal != "" {
		maxResponseBytes, err := strconv.ParseInt(maxResponseBytesVal, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid MAX_RESPONSE_BYTES environment variable: %v", err)
		}
		cfg.MaxResponseBytes = maxResponseBytes
	}

	if whitelistVal := os.Getenv("WHITELIST"); whitelistVal != "" {
		whitelist = whitelistVal
	}

	if trustProxyVal := os.Getenv("TRUST_PROXY"); trustProxyVal != "" {
		trustProxy, err := strconv.ParseBool(trustProxyVal)
		if err != nil {
			return nil, fmt.Errorf("invalid TRUST_PROXY environment variable: %v", err)
		}
		cfg.TrustProxy = trustProxy
	}

	if allowPrivateVal := os.Getenv("ALLOW_PRIVATE"); allowPrivateVal != "" {
		allowPrivate, err := strconv.ParseBool(allowPrivateVal)
		if err != nil {
			return nil, fmt.Errorf("invalid ALLOW_PRIVATE environment variable: %v", err)
		}
		cfg.AllowPrivate = allowPrivate
	}

	if userAgentsVal := os.Getenv("USER_AGENTS"); userAgentsVal != "" {
		userAgents = userAgentsVal
	}

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	if trimmed := strings.TrimSpace(whitelist); trimmed != "" {
		for _, entry := range strings.Split(trimmed, ",") {
			if entry = strings.TrimSpace(entry); entry != "" {
				cfg.OriginWhitelist = append(cfg.OriginWhitelist, entry)
			}
		}
	}

	if trimmed := strings.TrimSpace(userAgents); trimmed != "" {
		agents, err := parseUserAgents(trimmed)
		if err != nil {
			return nil, err
		}
		cfg.UserAgents = agents
	}

	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("port must be between 1 and 65535, got %d", cfg.Port)
	}
	if cfg.RateLimit < 0 {
		return nil, fmt.Errorf("rate-limit must be >= 0, got %d", cfg.RateLimit)
	}
	if cfg.RateLimitWindow <= 0 {
		return nil, fmt.Errorf("rate-limit-window must be > 0, got %v", cfg.RateLimitWindow)
	}
	if cfg.MaxRequestBytes <= 0 {
		return nil, fmt.Errorf("max-request-bytes must be > 0, got %d", cfg.MaxRequestBytes)
	}
	if cfg.MaxResponseBytes < 0 {
		return nil, fmt.Errorf("max-response-bytes must be >= 0, got %d", cfg.MaxResponseBytes)
	}

	return &cfg, nil
}

// parseUserAgents parses the -user-agents value, which is either a file path
// (one User-Agent per line, blank lines and #-comments ignored) or a
// comma-separated list. A value that is not a readable file is treated as a
// comma-separated list; any other read failure is reported rather than
// silently becoming a User-Agent string.
func parseUserAgents(value string) ([]string, error) {
	var agents []string

	data, err := os.ReadFile(value)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("cannot read user-agents file %q: %w", value, err)
		}
		// Not a file: treat as a comma-separated list.
		for _, entry := range strings.Split(value, ",") {
			if entry = strings.TrimSpace(entry); entry != "" {
				agents = append(agents, entry)
			}
		}
		return agents, nil
	}

	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			agents = append(agents, line)
		}
	}
	return agents, nil
}
