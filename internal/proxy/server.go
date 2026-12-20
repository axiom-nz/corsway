package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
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

// DefaultUserAgent is the fallback User-Agent string used when no UserAgents
// pool is configured: a compatible product token (RFC 9110 §10.1.4),
// identifying the software rather than impersonating a browser.
const DefaultUserAgent = "Mozilla/5.0 (compatible; corsway/1.0; +https://2677929.xyz/)"

// userAgentPool resolves the User-Agent pool used for outgoing requests: the
// configured pool, or DefaultUserAgent when none is configured.
func userAgentPool(cfg *config.Config) []string {
	if len(cfg.UserAgents) == 0 {
		return []string{DefaultUserAgent}
	}
	return cfg.UserAgents
}

// userAgent returns a User-Agent string. A single-entry pool (the default
// product token, or one configured string) is returned directly; larger pools
// pick one at random.
func (s *Server) userAgent() string {
	if len(s.UserAgents) == 1 {
		return s.UserAgents[0]
	}
	return s.UserAgents[rand.IntN(len(s.UserAgents))]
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

	// UserAgents is the effective pool, resolved once from Config at
	// construction so it is never empty.
	UserAgents []string

	handler http.Handler
}

func NewProxy(cfg *config.Config, logger *log.Logger, done <-chan struct{}) *Server {
	pool := userAgentPool(cfg)
	server := &Server{
		Config:     cfg,
		Logger:     logger,
		UserAgents: pool,
	}

	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			return nil
		},
		Transport: &http.Transport{
			DialContext:           server.dialContextSSRFGuard,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   100,
			MaxConnsPerHost:       100,
		},
	}

	server.Client = client

	server.handler = middleware.Chain(cfg, server.handleProxy, done)

	return server
}

// dialTimeout is the maximum time allowed for DNS resolution in dialContextSSRFGuard.
const dialTimeout = 10 * time.Second

// dialContextSSRFGuard dials the target address after rejecting SSRF-prone
// hosts: literal or resolved IPs that are not global unicast, or that fall in
// private (RFC 1918 / IPv6 ULA) or CGNAT space, are blocked. The connection
// is made to an IP the guard has already vetted, so the check and the dial
// share a single DNS resolution: there is no second lookup for an
// attacker-controlled resolver to rebind between.
func (s *Server) dialContextSSRFGuard(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.Config.AllowPrivate {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid address %q: %w", addr, err)
	}

	var ips []net.IPAddr
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IPAddr{{IP: ip}}
	} else {
		resolveCtx, cancel := context.WithTimeout(ctx, dialTimeout)
		defer cancel()
		ips, err = net.DefaultResolver.LookupIPAddr(resolveCtx, host)
		if err != nil {
			return nil, fmt.Errorf("cannot resolve %q: %w", host, err)
		}
	}

	var target net.IP
	for _, ipAddr := range ips {
		if isBlockedIP(ipAddr.IP) {
			return nil, fmt.Errorf("blocked host %q: %s resolves to blocked address %s", host, host, ipAddr.IP)
		}
		if target == nil {
			target = ipAddr.IP
		}
	}

	var d net.Dialer
	return d.DialContext(ctx, network, net.JoinHostPort(target.String(), port))
}

// isBlockedIP reports whether ip must not be dialed: anything IsGlobalUnicast
// rejects (unspecified, loopback, multicast, link-local, broadcast), plus
// RFC 1918 / IPv6 ULA private space and CGNAT (100.64.0.0/10, RFC 6598),
// which IsGlobalUnicast still reports as unicast.
func isBlockedIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		return ip4[0] == 100 && ip4[1]&0xc0 == 64 // 100.64.0.0/10 (RFC 6598)
	}
	return false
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
	req.ContentLength = r.ContentLength

	s.setProxyHeaders(req, r)

	// Make request
	resp, err := s.Client.Do(req)
	if err != nil {
		log.Printf("Failed to fetch %q: %v", preparedURL, err)
		var dnsErr *net.DNSError
		var netErr net.Error
		switch {
		case errors.As(err, &dnsErr):
			http.Error(w, "Invalid host", http.StatusBadGateway)
		case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
			http.Error(w, "Request timed out", http.StatusGatewayTimeout)
		default:
			http.Error(w, "Failed to fetch URL", http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()

	// Reject responses that announce more bytes than the cap before any are
	// sent: once headers are flushed, truncation can only surface as a
	// transport abort. ContentLength is -1 for unknown-size bodies, which
	// still truncate mid-stream.
	if s.Config.MaxResponseBytes > 0 && resp.ContentLength > s.Config.MaxResponseBytes {
		log.Printf("Response from %q announced %d bytes, over cap of %d", preparedURL, resp.ContentLength, s.Config.MaxResponseBytes)
		http.Error(w, "Response too large", http.StatusBadGateway)
		return
	}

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

	// Copy response body, capped at MaxResponseBytes when positive; a
	// non-positive value means unlimited. The copy stops silently at the
	// cap.
	var src io.Reader = resp.Body
	if s.Config.MaxResponseBytes > 0 {
		src = io.LimitReader(resp.Body, s.Config.MaxResponseBytes)
	}
	written, err := io.Copy(w, src)
	if err != nil {
		log.Printf("Error copying response for %q after %d bytes: %v", preparedURL, written, err)
		return
	}
	if s.Config.MaxResponseBytes > 0 {
		// Probe one byte past the cap so a body of exactly the cap size
		// is not reported as truncated.
		var probe [1]byte
		if n, _ := resp.Body.Read(probe[:]); n > 0 {
			log.Printf("Response from %q truncated at %d bytes", preparedURL, written)
		}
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
