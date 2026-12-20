package proxy

import (
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/axiom-nz/corsway/internal/config"
	"github.com/axiom-nz/corsway/internal/middleware"
)

const (
	defaultAccept         = "text/html,application/xhtml+xml,application/xml;q=0.9,image/webp,*/*;q=0.8"
	defaultAcceptLanguage = "en-US,en;q=0.9"
)

// defaultUserAgent is the fallback User-Agent string used when no UserAgents
// pool is configured: a compatible product token (RFC 9110 §10.1.4),
// identifying the software rather than impersonating a browser.
const defaultUserAgent = "Mozilla/5.0 (compatible; corsway/1.0; +https://2677929.xyz/)"

// userAgent returns a User-Agent string, chosen at random from the configured
// pool, falling back to defaultUserAgent when none is configured.
func (s *Server) userAgent() string {
	pool := s.Config.UserAgents
	if len(pool) == 0 {
		return defaultUserAgent
	}
	return pool[rand.IntN(len(pool))]
}

// hopByHopHeaders are connection-specific headers that must not be
// forwarded between the client and the proxied server.
var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Connection":    true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
}

type Server struct {
	Config *config.Config
	Client *http.Client
	Logger *log.Logger

	handler http.Handler
}

func NewProxy(cfg *config.Config, logger *log.Logger) *Server {
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   100,
			MaxConnsPerHost:       100,
		},
	}

	server := &Server{
		Config: cfg,
		Client: client,
		Logger: logger,
	}

	server.handler = middleware.Chain(cfg, server.handleProxy)

	return server
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	s.setCORSHeaders(w, r)

	if r.Method == "OPTIONS" {
		if method := r.Header.Get("Access-Control-Request-Method"); method != "" &&
			!slices.Contains(allowedMethods, method) {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	// Get URL from query path
	targetURL := strings.TrimPrefix(r.RequestURI, "/")
	if targetURL == "" {
		log.Printf("Missing URL in query path from %s", r.RemoteAddr)
		http.Error(w, "URL is required in query path", http.StatusBadRequest)
		return
	}

	preparedURL, err := PrepareURL(targetURL)
	if err != nil {
		log.Printf("Invalid URL %q from %s: %v", targetURL, r.RemoteAddr, err)
		http.Error(w, fmt.Sprintf("Invalid URL: %v", err), http.StatusBadRequest)
		return
	}

	log.Printf("Proxying request to %q from %s", preparedURL, r.RemoteAddr)

	// Create request using same method as original
	req, err := http.NewRequestWithContext(r.Context(), r.Method, preparedURL, r.Body)
	if err != nil {
		log.Printf("Failed to create request for %q: %v", preparedURL, err)
		http.Error(w, "Failed to create request", http.StatusInternalServerError)
		return
	}

	s.setProxyHeaders(req, r)

	// Make request
	resp, err := s.Client.Do(req)
	if err != nil {
		log.Printf("Failed to fetch %q: %v", preparedURL, err)
		if strings.Contains(err.Error(), "no such host") {
			http.Error(w, "Invalid host", http.StatusBadGateway)
		} else if strings.Contains(err.Error(), "timeout") {
			http.Error(w, "Request timed out", http.StatusGatewayTimeout)
		} else {
			http.Error(w, "Failed to fetch URL", http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()

	// Copy response headers, skipping hop-by-hop headers
	for key, values := range resp.Header {
		if hopByHopHeaders[http.CanonicalHeaderKey(key)] {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	// Override response cors headers
	s.setCORSHeaders(w, r)
	w.WriteHeader(resp.StatusCode)

	// Copy response body
	written, err := io.Copy(w, resp.Body)
	if err != nil {
		log.Printf("Error copying response for %q after %d bytes: %v", preparedURL, written, err)
		return
	}

	log.Printf("Proxied %d bytes from %q", written, preparedURL)
}

// forwardedRequestHeaders are inbound request headers forwarded verbatim
// when present on the incoming request.
var forwardedRequestHeaders = []string{
	"Cookie",
	"Authorization",
	"Range",
	"If-None-Match",
	"If-Modified-Since",
	"Cache-Control",
	"Pragma",
	"X-Requested-With",
}

func (s *Server) setProxyHeaders(outReq, inReq *http.Request) {
	outReq.Header.Set("User-Agent", s.userAgent())

	for _, h := range forwardedRequestHeaders {
		if v := inReq.Header.Get(h); v != "" {
			outReq.Header.Set(h, v)
		}
	}

	accept := inReq.Header.Get("Accept")
	if accept == "" || accept == "*/*" {
		accept = defaultAccept
	}
	outReq.Header.Set("Accept", accept)

	acceptLanguage := inReq.Header.Get("Accept-Language")
	if acceptLanguage == "" {
		acceptLanguage = defaultAcceptLanguage
	}
	outReq.Header.Set("Accept-Language", acceptLanguage)

	if ct := inReq.Header.Get("Content-Type"); ct != "" {
		outReq.Header.Set("Content-Type", ct)
	}
}

// allowedMethods are the HTTP methods accepted in Access-Control-Request-Method
// preflights and advertised in Access-Control-Allow-Methods.
var allowedMethods = []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"}

func (s *Server) setCORSHeaders(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if slices.Contains(s.Config.OriginWhitelist, origin) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		// setCORSHeaders runs twice per proxied request (up front, then
		// again before writing the upstream status); add Vary only when
		// Origin is absent so it is never duplicated.
		if !slices.Contains(w.Header().Values("Vary"), "Origin") {
			w.Header().Add("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Credentials", "true")
	} else {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	w.Header().Set("Access-Control-Max-Age", "86400")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Expose-Headers", "*")

	if reqHeaders := r.Header.Get("Access-Control-Request-Headers"); reqHeaders != "" {
		w.Header().Set("Access-Control-Allow-Headers", reqHeaders)
	} else {
		w.Header().Set("Access-Control-Allow-Headers", "*")
	}
}
