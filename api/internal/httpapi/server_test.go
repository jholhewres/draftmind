package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeDB struct{ err error }

func (f fakeDB) Ping(context.Context) error { return f.err }

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestHealth(t *testing.T) {
	cases := []struct {
		name string
		db   fakeDB
		want int
	}{
		{"up", fakeDB{}, http.StatusOK},
		{"down", fakeDB{err: errors.New("refused")}, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(tc.db, nil, quietLog())
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestStateChangingAPIRoutesRefuseCrossSiteRequests(t *testing.T) {
	srv, _ := buildPatchesPool(t)
	h := srv.Handler()
	for _, site := range []string{"cross-site", "same-site"} {
		req := httptest.NewRequest(http.MethodPost, "/api/match", strings.NewReader(`{"hero":1,"role":2,"enemies":[2]}`))
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set("Sec-Fetch-Site", site)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST /api/match from %s: %d %s, want 403", site, rec.Code, rec.Body)
		}
	}
	// The app itself, a client without the header and the game's GSI posts still work.
	for _, site := range []string{"same-origin", "none", ""} {
		req := httptest.NewRequest(http.MethodPost, "/api/match", strings.NewReader(`{"hero":1,"role":2,"enemies":[2]}`))
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/match with Sec-Fetch-Site %q: %d %s", site, rec.Code, rec.Body)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/gsi", strings.NewReader(`{}`))
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("POST /api/gsi refused as cross-site; the game client must reach it")
	}
	// Reads stay open.
	req = httptest.NewRequest(http.MethodGet, "/api/heroes", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("GET /api/heroes refused as cross-site")
	}
}
