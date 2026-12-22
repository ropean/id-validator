package main

import (
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// The page has inline scripts and handlers, and takes its font from Google.
const contentSecurityPolicy = "default-src 'none'; script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; " +
	"img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// accessLog writes the path only, never the query or the body: they may hold
// an ID number. Health checks are left out.
func accessLog(t trustedProxies, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		fmt.Printf("%s %s %s %s %d %dms\n", start.UTC().Format(time.RFC3339), t.clientIP(r), r.Method,
			strconv.Quote(r.URL.Path), sw.status, time.Since(start).Milliseconds())
	})
}

// rateLimiter counts requests per client in one-minute windows. An IPv6
// client is its /64: one customer has a whole one.
type rateLimiter struct {
	limit  int
	now    func() time.Time
	mu     sync.Mutex
	window time.Time
	counts map[netip.Prefix]int
}

func newRateLimiter(limit int) *rateLimiter {
	return &rateLimiter{limit: limit, now: time.Now, counts: map[netip.Prefix]int{}}
}

// allow returns 0, or the seconds until the client may try again.
func (l *rateLimiter) allow(a netip.Addr) int {
	bits := 32
	if a.Is6() {
		bits = 64
	}
	key, _ := a.Prefix(bits)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.window) >= time.Minute {
		l.window = now
		clear(l.counts)
	}
	if l.counts[key] >= l.limit {
		return int(l.window.Add(time.Minute).Sub(now)/time.Second) + 1
	}
	l.counts[key]++
	return 0
}
