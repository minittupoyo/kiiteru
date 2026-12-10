package main

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limits are the abuse guards. Zero disables a limit.
type Limits struct {
	DailyListens   int // listens one user may add per rolling 24h
	MBQueuePerUser int // unresolved listens one user may have queued for MusicBrainz
	MaxUsers       int // cap on accounts (safety valve for open signup)
}

type bucket struct {
	tokens float64
	last   time.Time
}

// limiter is an in-memory token bucket per key.
type limiter struct {
	mu          sync.Mutex
	m           map[string]*bucket
	rate, burst float64
}

func newLimiter(rate, burst float64) *limiter {
	l := &limiter{m: map[string]*bucket{}, rate: rate, burst: burst}
	go func() {
		for range time.Tick(5 * time.Minute) {
			l.mu.Lock()
			for k, b := range l.m {
				if time.Since(b.last) > 10*time.Minute {
					delete(l.m, k)
				}
			}
			l.mu.Unlock()
		}
	}()
	return l
}

func (l *limiter) allow(key string) (bool, time.Duration) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.m[key]
	if b == nil {
		b = &bucket{tokens: l.burst, last: now}
		l.m[key] = b
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// clientIP prefers Cloudflare's header. It can be spoofed if the origin port is
// reachable without going through Cloudflare, which only weakens the per-IP
// limit; per-token limits are unaffected.
func clientIP(r *http.Request) string {
	if v := net.ParseIP(strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))); v != nil {
		return v.String()
	}
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func tooMany(w http.ResponseWriter, d time.Duration, msg string) {
	secs := int(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	apiErr(w, 429, msg)
}

// limitMW applies, in order: a per-IP limit on everything but static assets, a
// stricter per-IP limit on /auth/*, and a per-token limit on submit-listens.
func limitMW(next http.Handler) http.Handler {
	perIP := newLimiter(10, 100)
	perAuth := newLimiter(0.2, 10)
	perToken := newLimiter(2, 30)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/assets/") || p == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		ip := clientIP(r)
		if ok, d := perIP.allow(ip); !ok {
			tooMany(w, d, "Rate limit exceeded. Try again later.")
			return
		}
		if strings.HasPrefix(p, "/auth/") {
			if ok, d := perAuth.allow(ip); !ok {
				tooMany(w, d, "Too many login attempts. Try again later.")
				return
			}
		}
		if p == "/1/submit-listens" {
			if h := r.Header.Get("Authorization"); h != "" {
				if ok, d := perToken.allow(h); !ok {
					tooMany(w, d, "Rate limit exceeded. Try again later.")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
