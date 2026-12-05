package httpapi

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jholhewres/draftmind/api/internal/draft"
	"github.com/jholhewres/draftmind/api/internal/match"
)

// liveTickOf posts one frame to the session's live coach.
func liveTickOf(t *testing.T, h http.Handler, id string) (int, liveResponse) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("image", "frame.jpg")
	_, _ = part.Write(jpegOf(t, 320, 180))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/match/"+id+"/live", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out liveResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestPastTheSpendCapModelCallsStopAndTheCodeAnswers(t *testing.T) {
	srv, pool := buildPatchesPool(t)
	calls := 0
	jev := jevOn(t, pool, func(w http.ResponseWriter, r *http.Request) {
		calls++
		// Silent, with a probability for each option the question offers.
		var req struct {
			Questions map[string]struct {
				Criteria map[string]any `json:"criteria"`
			} `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		probs := map[string]float64{}
		for k := range req.Questions["event"].Criteria {
			probs[k] = 0
		}
		probs["silent"] = 1
		answer, _ := json.Marshal(map[string]any{"model": "typesafe/jev-1.13.0",
			"answers": map[string]any{"event": map[string]any{"type": "choice", "choice": "silent", "confidence": 0.9, "probabilities": probs}},
			"usage":   map[string]any{"input_tokens": 500, "output_tokens": 10, "cost": 0.1}})
		_, _ = w.Write(answer)
	})
	now := srv.now()
	srv.now = func() time.Time { return now }
	// The client's $0.40 covers the match start's build question (billed
	// though this fake answers it wrong) and three ticks.
	h := srv.WithDecider(jev).WithLive(match.NewLive(jev)).WithBudget(0.25, 0.40).Handler()
	id := startTestMatch(t, h)

	// Ticks of $0.10 each until the session's $0.25 cap is passed.
	for i := range 3 {
		now = now.Add(match.LiveMinInterval)
		code, out := liveTickOf(t, h, id)
		if code != http.StatusOK || out.Budget == nil || out.Budget.Cap != 0.25 {
			t.Fatalf("tick %d: %d %+v", i, code, out)
		}
	}
	// Jev was asked three times; the fourth tick asks nobody.
	before := calls
	now = now.Add(match.LiveMinInterval)
	code, out := liveTickOf(t, h, id)
	if code != http.StatusOK || out.Reason != match.LiveReasonBudget || out.Budget.Spent < 0.25 || calls != before {
		t.Fatalf("over the cap: %d %+v after %d calls, want a budget reason and no call", code, out, calls)
	}

	// The session's draft suggestions still come, from the code ranking.
	rec := send(h, http.MethodPost, "/api/draft/suggest", `{"enemies": [2], "role": 1}`)
	var d draft.Decided
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	if rec.Code != http.StatusOK || calls != before {
		t.Fatalf("suggest after the cap: %d %s, %d calls", rec.Code, rec.Body, calls)
	}
	if !strings.Contains(rec.Body.String(), `"reason":"budget"`) || d.Source != draft.SourceRanking {
		t.Fatalf("suggest after the cap: %s, want the code ranking labelled budget", rec.Body)
	}
	// A voice clip past the cap is refused as the cap, not as a rate limit.
	if rec := send(h, http.MethodPost, "/api/match/"+id+"/voice", ""); rec.Code == http.StatusTooManyRequests && rec.Header().Get("X-Spend-Cap") != "used" {
		t.Fatalf("voice over the cap: %d without the spend-cap mark", rec.Code)
	}
	// The item build and a new match spend from the same client cap.
	for _, req := range [][2]string{{"/api/draft/build", `{"hero":1,"enemies":[2]}`}, {"/api/match", `{"hero":1,"role":2,"enemies":[2]}`}} {
		if rec := send(h, http.MethodPost, req[0], req[1]); rec.Code != http.StatusOK || calls != before {
			t.Fatalf("%s after the cap: %d %s, %d calls (want %d)", req[0], rec.Code, rec.Body, calls, before)
		}
	}
}

func TestAnIPv6ClientIsOneSpenderAcrossItsSlash64(t *testing.T) {
	for in, want := range map[string]string{
		"2001:db8:1:2::1": "2001:db8:1:2::/64", "2001:db8:1:2:ffff::9": "2001:db8:1:2::/64", "203.0.113.7": "203.0.113.7", "junk": "junk",
	} {
		if got := spenderOf(in); got != want {
			t.Errorf("spenderOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestModelSpendStopsAtTheServerWideCapAcrossManyClients(t *testing.T) {
	srv, pool := buildPatchesPool(t)
	calls := 0
	jev := jevOn(t, pool, func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct {
			Questions map[string]struct {
				Criteria map[string]any `json:"criteria"`
			} `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		probs := map[string]float64{}
		for k := range req.Questions["event"].Criteria {
			probs[k] = 0
		}
		probs["silent"] = 1
		answer, _ := json.Marshal(map[string]any{"model": "typesafe/jev-1.13.0",
			"answers": map[string]any{"event": map[string]any{"type": "choice", "choice": "silent", "confidence": 0.9, "probabilities": probs}},
			"usage":   map[string]any{"input_tokens": 500, "output_tokens": 10, "cost": 1.0}})
		_, _ = w.Write(answer)
	})
	now := srv.now()
	srv.now = func() time.Time { return now }
	// Production's per-session and per-client caps; each call costs $1.
	h := srv.WithDecider(jev).WithLive(match.NewLive(jev)).WithBudget(0.25, 1).Handler()
	const clients = 60
	for i := range clients {
		ip := "198.18." + strconv.Itoa(i/250) + "." + strconv.Itoa(i%250+1)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/match", strings.NewReader(`{"hero":1,"role":2,"enemies":[2]}`))
		req.RemoteAddr = net.JoinHostPort(ip, "40000")
		h.ServeHTTP(rec, req)
		var s match.Session
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &s) != nil {
			t.Fatalf("client %d start: %d %s", i, rec.Code, rec.Body)
		}
		code, _ := liveTickFrom(t, h, s.ID, ip)
		if code != http.StatusOK {
			t.Fatalf("client %d tick: %d", i, code)
		}
	}
	// The default server-wide cap is $20 a day; one call may cross it.
	if spent := float64(calls); spent > 21 {
		t.Fatalf("%d clients spent $%.0f in model calls, want the server-wide cap ($20) to stop them", clients, spent)
	}
}

func liveTickFrom(t *testing.T, h http.Handler, id, ip string) (int, liveResponse) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("image", "frame.jpg")
	_, _ = part.Write(jpegOf(t, 320, 180))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/match/"+id+"/live", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.RemoteAddr = net.JoinHostPort(ip, "40000")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out liveResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}
