package capi

import (
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// ClientLimiterRegistry manages rate limiters for clients, optionally applying rate limits per-endpoint.
// It keeps track of rate limiters for each client (by IP) and optionally for each endpoint they access.
// Access to clients is protected by a mutex to ensure thread safety.
type ClientLimiterRegistry struct {
	perEndpoint bool // Whether to apply rate limiting per-endpoint instead of globally per client.
	maxBurst    int  // Requests are allowed in bursts up until this amount.

	clients map[string]*rate.Limiter // Client IP -> rate limiter for that client (and optionally per-endpoint if perEndpoint is true).
	mu      sync.Mutex               // Protects access to the clients map.
}

func NewClientLimiterRegistry(perEndpoint bool, maxBurst uint8) *ClientLimiterRegistry {
	return &ClientLimiterRegistry{
		perEndpoint: perEndpoint,
		maxBurst:    int(maxBurst),
		clients:     make(map[string]*rate.Limiter),
	}
}

func (reg *ClientLimiterRegistry) allow(req *http.Request, rpm int) bool {
	limiter := reg.limiterFor(req, rpm)
	return limiter.Allow()
}

// Returns the client's rate limiter for the input request, creating one if it doesn't exist.
//
// The key used to identify the client is derived from the client's IP address.
// If per-endpoint rate limiting is enabled, the endpoint path is appended to the key,
// constructed as "clientIP@<endpoint>", otherwise just "clientIP".
//
// The rate limiter is created with the specified requests per minute (rpm) and the max burst configured for the registry.
func (reg *ClientLimiterRegistry) limiterFor(req *http.Request, rpm int) *rate.Limiter {
	key := getClientIP(req)
	if reg.perEndpoint {
		endpoint := req.URL.Path
		key += "@" + endpoint
	}

	reg.mu.Lock()
	defer reg.mu.Unlock()

	limiter, exists := reg.clients[key]
	if !exists {
		interval := rate.Every(time.Minute / time.Duration(rpm)) // interval per request
		limiter = rate.NewLimiter(interval, reg.maxBurst)
		reg.clients[key] = limiter
	}

	return limiter
}
