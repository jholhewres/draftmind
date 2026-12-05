package httpapi

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// fakeClock is a time the test moves by hand.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func hit(h http.Handler, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.RemoteAddr = ip + ":51234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
}

func TestRateLimitAllowsABurstThenRefusesWithRetryAfter(t *testing.T) {
	clock := &fakeClock{time.Unix(1_800_000_000, 0)}
	h := newLimiter(Limit{Burst: 3, Every: 10 * time.Second}, clock.now).wrap(okHandler())
	for i := 0; i < 3; i++ {
		if rec := hit(h, "203.0.113.7"); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status %d", i+1, rec.Code)
		}
	}
	rec := hit(h, "203.0.113.7")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "10" {
		t.Fatalf("4th request: status %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(rec.Body.String(), "error") {
		t.Fatalf("body %q", rec.Body)
	}
}

func TestRateLimitRefillsOneRequestPerInterval(t *testing.T) {
	clock := &fakeClock{time.Unix(1_800_000_000, 0)}
	h := newLimiter(Limit{Burst: 1, Every: 10 * time.Second}, clock.now).wrap(okHandler())
	hit(h, "203.0.113.7")
	clock.t = clock.t.Add(9 * time.Second)
	if rec := hit(h, "203.0.113.7"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("after 9 s: status %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	clock.t = clock.t.Add(time.Second)
	if rec := hit(h, "203.0.113.7"); rec.Code != http.StatusOK {
		t.Fatalf("after 10 s: status %d", rec.Code)
	}
}

func TestRateLimitKeepsEachClientApart(t *testing.T) {
	clock := &fakeClock{time.Unix(1_800_000_000, 0)}
	h := newLimiter(Limit{Burst: 1, Every: time.Minute}, clock.now).wrap(okHandler())
	hit(h, "203.0.113.7")
	if rec := hit(h, "198.51.100.2"); rec.Code != http.StatusOK {
		t.Fatalf("another client was limited: %d", rec.Code)
	}
	if rec := hit(h, "203.0.113.7"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the first client was not limited: %d", rec.Code)
	}
}

func TestRateLimitForgetsIdleClients(t *testing.T) {
	clock := &fakeClock{time.Unix(1_800_000_000, 0)}
	l := newLimiter(Limit{Burst: 2, Every: time.Second}, clock.now)
	h := l.wrap(okHandler())
	for i := 0; i < 50; i++ {
		hit(h, "203.0.113."+string(rune('0'+i%10))+string(rune('0'+i/10)))
	}
	clock.t = clock.t.Add(time.Hour)
	hit(h, "198.51.100.2")
	if n := l.clients(); n != 1 {
		t.Fatalf("%d clients kept after an hour idle", n)
	}
}

func TestSuggestAndReadAreRateLimitedPerClient(t *testing.T) {
	srv := New(fakeDB{}, nil, quietLog()).WithLimits(Limit{Burst: 1, Every: time.Minute}, Limit{Burst: 1, Every: time.Minute})
	h := srv.Handler()
	for _, path := range []string{"/api/draft/suggest", "/api/draft/read"} {
		first := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		first.RemoteAddr = "203.0.113.7:1000"
		h.ServeHTTP(httptest.NewRecorder(), first)
		again := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		again.RemoteAddr = "203.0.113.7:1001"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, again)
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("%s: second request status %d", path, rec.Code)
		}
	}
	health := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	health.RemoteAddr = "203.0.113.7:1002"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, health)
	if rec.Code == http.StatusTooManyRequests {
		t.Fatal("health is rate limited")
	}
}

func TestRateLimitKeysOnTheRealClientBehindATrustedProxy(t *testing.T) {
	srv := New(fakeDB{}, nil, quietLog()).WithLimits(Limit{Burst: 1, Every: time.Hour}, DefaultReadLimit).WithTrustedProxies(netip.MustParseAddr("127.0.0.1"))
	h := srv.Handler()
	post := func(remote, realIP, forwarded string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/draft/suggest", strings.NewReader("{}"))
		req.RemoteAddr = remote + ":51234"
		if realIP != "" {
			req.Header.Set("X-Real-IP", realIP)
		}
		if forwarded != "" {
			req.Header.Set("X-Forwarded-For", forwarded)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	// Two clients behind the proxy keep their own buckets.
	post("127.0.0.1", "203.0.113.7", "")
	if code := post("127.0.0.1", "198.51.100.2", ""); code == http.StatusTooManyRequests {
		t.Fatal("a second client behind the proxy shared the first one's bucket")
	}
	if code := post("127.0.0.1", "203.0.113.7", ""); code != http.StatusTooManyRequests {
		t.Fatalf("the first client again: %d, want 429", code)
	}
	// Without X-Real-IP the right-most X-Forwarded-For entry is the client.
	if code := post("127.0.0.1", "", "10.9.9.9, 203.0.113.7"); code != http.StatusTooManyRequests {
		t.Fatalf("X-Forwarded-For client: %d, want 429", code)
	}
	// A client that is not the proxy cannot pick its key with the header.
	post("192.0.2.50", "198.51.100.77", "")
	if code := post("192.0.2.50", "198.51.100.78", ""); code != http.StatusTooManyRequests {
		t.Fatalf("a spoofed X-Real-IP from a direct client: %d, want 429", code)
	}
}

func TestRateLimitCountsAnIPv6SlashSixtyFourAsOneClient(t *testing.T) {
	clock := &fakeClock{time.Unix(1_800_000_000, 0)}
	h := newLimiter(Limit{Burst: 2, Every: time.Minute}, clock.now).wrap(okHandler())
	hit := func(h http.Handler, ip string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		req.RemoteAddr = net.JoinHostPort(ip, "51234")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for i, ip := range []string{"2001:db8:1:2::1", "2001:db8:1:2::2"} {
		if rec := hit(h, ip); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status %d", i+1, rec.Code)
		}
	}
	if rec := hit(h, "2001:db8:1:2:ffff::3"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a third address of the same /64: status %d, want 429", rec.Code)
	}
	if rec := hit(h, "2001:db8:1:3::1"); rec.Code != http.StatusOK {
		t.Fatalf("another /64: status %d, want 200", rec.Code)
	}
}

// One host holds a whole IPv6 /64, as the spend meter already assumes
// (spenderOf): stepping through its addresses must not give it new buckets.
func TestALimitedClientCannotDodgeItsBucketAcrossItsIPv6Prefix(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := newLimiter(Limit{Burst: 1, Every: time.Hour}, func() time.Time { return now })
	served := 0
	h := l.wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served++ }))
	for i := 1; i <= 100; i++ {
		r := httptest.NewRequest(http.MethodPost, "/api/auth/register", nil)
		r.RemoteAddr = fmt.Sprintf("[2001:db8::%x]:40000", i)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	if served > 1 {
		t.Fatalf("%d of 100 requests from one /64 were served, want at most the burst of 1", served)
	}
	if n := l.clients(); n > 1 {
		t.Fatalf("%d buckets for one /64, want 1", n)
	}
}
