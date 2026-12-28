package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	rateLimitClientTTL         = 10 * time.Minute
	rateLimitCleanupInterval   = 5 * time.Minute
	rateLimitMaxClients        = 10000
	rateLimitErrorType         = "rate_limit_error"
	rateLimitExceededErrorCode = "rate_limit_exceeded"
)

type requestRateLimiter struct {
	mu          sync.Mutex
	limit       int
	window      time.Duration
	clients     map[string]*rateLimitClient
	lastCleanup time.Time
}

type rateLimitClient struct {
	requests []time.Time
	lastSeen time.Time
}

func newRequestRateLimiter(limit int, window time.Duration) *requestRateLimiter {
	if limit <= 0 || window <= 0 {
		return nil
	}

	return &requestRateLimiter{
		limit:   limit,
		window:  window,
		clients: make(map[string]*rateLimitClient),
	}
}

func (rl *requestRateLimiter) middleware(server *Server) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startedAt := time.Now()
			if shouldSkipRateLimit(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}

			now := time.Now()
			allowed, retryAfter := rl.allowWithLimit(clientRateLimitKey(r), now, rl.limit)
			if allowed {
				if principal, ok := authenticatedPrincipal(r.Context()); ok && principal.ServicePrefix != "" {
					allowed, retryAfter = rl.allowWithLimit("service:"+principal.ServicePrefix, now, rl.limit*4)
				}
			}
			if !allowed {
				w.Header().Set("Retry-After", strconv.FormatInt(int64(retryAfter.Round(time.Second)/time.Second), 10))
				server.observeRejectedRequest(r, http.StatusTooManyRequests, time.Since(startedAt), rateLimitExceededErrorCode)
				server.writeAPIError(
					w,
					r,
					http.StatusTooManyRequests,
					fmt.Sprintf("request rate limit exceeded; retry in %s", retryAfter.Round(time.Second)),
					rateLimitErrorType,
					rateLimitExceededErrorCode,
					"",
				)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func (rl *requestRateLimiter) allow(clientKey string, now time.Time) (bool, time.Duration) {
	return rl.allowWithLimit(clientKey, now, rl.limit)
}

func (rl *requestRateLimiter) allowWithLimit(clientKey string, now time.Time, limit int) (bool, time.Duration) {
	if strings.TrimSpace(clientKey) == "" {
		clientKey = "unknown"
	}
	if limit <= 0 {
		limit = rl.limit
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()

	rl.cleanupStaleClients(now)

	client := rl.clients[clientKey]
	if client == nil {
		if len(rl.clients) >= rateLimitMaxClients {
			rl.evictOldestClient(now)
		}
		client = &rateLimitClient{}
		rl.clients[clientKey] = client
	}

	windowStart := now.Add(-rl.window)
	pruned := client.requests[:0]
	for _, requestTime := range client.requests {
		if !requestTime.Before(windowStart) {
			pruned = append(pruned, requestTime)
		}
	}
	client.requests = pruned
	client.lastSeen = now

	if len(client.requests) >= limit {
		retryAfter := client.requests[0].Add(rl.window).Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return false, retryAfter
	}

	client.requests = append(client.requests, now)
	return true, 0
}

func (rl *requestRateLimiter) evictOldestClient(now time.Time) {
	for clientKey, client := range rl.clients {
		if now.Sub(client.lastSeen) > rateLimitClientTTL {
			delete(rl.clients, clientKey)
		}
	}
	if len(rl.clients) < rateLimitMaxClients {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	for clientKey, client := range rl.clients {
		if oldestKey == "" || client.lastSeen.Before(oldestTime) {
			oldestKey = clientKey
			oldestTime = client.lastSeen
		}
	}
	if oldestKey != "" {
		delete(rl.clients, oldestKey)
	}
}

func (rl *requestRateLimiter) cleanupStaleClients(now time.Time) {
	if !rl.lastCleanup.IsZero() && now.Sub(rl.lastCleanup) < rateLimitCleanupInterval {
		return
	}

	for clientKey, client := range rl.clients {
		if now.Sub(client.lastSeen) > rateLimitClientTTL {
			delete(rl.clients, clientKey)
		}
	}

	rl.lastCleanup = now
}

func shouldSkipRateLimit(path string) bool {
	return path == "/healthz"
}

func clientRateLimitKey(r *http.Request) string {
	if subject := authenticatedSubject(r.Context()); subject != "" {
		return "subject:" + subject
	}

	address := resolvedClientIP(r)
	if address == "" {
		return "unknown"
	}
	return "ip:" + address
}
