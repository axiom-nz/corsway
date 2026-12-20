package middleware

import (
	"log"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/axiom-nz/corsway/internal/config"
)

// Chain applies rate limiting, origin whitelisting, and request size limits to the given handler.
// The done channel signals the rate limiter's cleanup goroutine to stop.
func Chain(cfg *config.Config, next http.HandlerFunc, done <-chan struct{}) http.HandlerFunc {
	return limitRate(cfg, limitSources(cfg, limitSize(cfg, next)), done)
}

func limitSize(cfg *config.Config, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxRequestBytes)
		next(w, r)
	}
}

func limitSources(cfg *config.Config, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if len(cfg.OriginWhitelist) == 0 {
			next(w, r)
			return
		}

		if slices.Contains(cfg.OriginWhitelist, r.Header.Get("Origin")) {
			next(w, r)
			return
		}

		log.Printf("Blocked request from %s", r.RemoteAddr)
		http.Error(w, "Blocked request", http.StatusForbidden)
		return
	}
}

// getClientIP returns the client IP address from the request headers
// If the TrustProxy flag is set, it will first check the X-Forwarded-For header
func getClientIP(cfg *config.Config, r *http.Request) string {
	if cfg.TrustProxy {
		forwardedFor := r.Header.Get("X-Forwarded-For")
		if forwardedFor != "" {
			// If multiple proxies are used, take the rightmost entry, which
			// is the one appended by the closest (most trusted) proxy.
			// Split returns the entire string when no comma is present.
			parts := strings.Split(forwardedFor, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}

	return host
}
