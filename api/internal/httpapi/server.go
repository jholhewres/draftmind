// Package httpapi exposes the HTTP API.
package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/jholhewres/draftmind/api/internal/auth"
	"github.com/jholhewres/draftmind/api/internal/budget"
	"github.com/jholhewres/draftmind/api/internal/catalog"
	"github.com/jholhewres/draftmind/api/internal/draft"
	"github.com/jholhewres/draftmind/api/internal/items"
	"github.com/jholhewres/draftmind/api/internal/match"
	"github.com/jholhewres/draftmind/api/internal/photo"
	"github.com/jholhewres/draftmind/api/internal/writer"
)

// Pinger reports whether the database answers.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Catalog reads the synced game data.
type Catalog interface {
	Heroes(ctx context.Context) (patch string, heroes []catalog.Hero, err error)
	// HeroDetail returns catalog.ErrNotFound for a hero the current patch lacks.
	HeroDetail(ctx context.Context, slug, lang string) (catalog.HeroDetail, error)
	// DraftDataset loads the current patch's ranking data for these enemies.
	DraftDataset(ctx context.Context, enemies []int) (patch string, ds draft.Dataset, err error)
	// Names are the current patch's hero and ability names, for the tip check.
	Names(ctx context.Context) (catalog.Names, error)
	// HeroHistory returns catalog.ErrNotFound for an unknown hero.
	HeroHistory(ctx context.Context, slug, lang string) (catalog.HeroHistory, error)
	Patches(ctx context.Context) ([]catalog.PatchSummary, error)
	// PatchChanges returns catalog.ErrNotFound for a patch not synced.
	PatchChanges(ctx context.Context, name, lang string) (catalog.PatchChanges, error)
	// HeroCounters returns catalog.ErrNotFound for a hero the current patch lacks.
	HeroCounters(ctx context.Context, slug string, n int) (catalog.Counters, error)
	// BuildDataset loads the current patch's item build data for these enemies.
	BuildDataset(ctx context.Context, enemies []int) (patch string, ds items.Dataset, err error)
	// HeroBuild returns catalog.ErrNotFound for a hero the current patch lacks.
	HeroBuild(ctx context.Context, slug string) (catalog.HeroBuild, error)
	SyncStatus(ctx context.Context) (catalog.SyncStatus, error)
}

// Server wires the routes to their dependencies.
type Server struct {
	db          Pinger
	catalog     Catalog
	jev         draft.Asker
	reader      photo.Reader
	tips        Tipper
	matches     Matches
	coach       Replier
	live        *match.Live
	gsi         GSIStore
	openMatches OpenMatches
	public      string
	gsiOnce     sync.Once
	gsiLive     *match.Live
	stt         match.Transcriber

	resultParser ResultParser
	endReader    photo.EndReader
	noter        Noter
	personas     Personas
	auth         *auth.Service
	log          *slog.Logger
	webDir       string       // the web build served at /, empty for the API alone
	trusted      []netip.Addr // reverse proxies whose forwarded client address is believed

	suggestLimit, readLimit Limit
	voiceLimit              Limit
	mailIPLimit, mailLimit  Limit // sign-in links per client IP and per address
	passwordIPLimit         Limit // register and password sign-in per client IP
	passwordLimit           Limit // and per address
	now                     func() time.Time
	reads                   chan struct{} // a slot per photo read running

	meter                       *budget.Meter // model spend per session, client and server; nil: uncapped
	sessionBudget, clientBudget float64
	globalBudget                float64
}

// New builds the server.
func New(db Pinger, cat Catalog, log *slog.Logger) *Server {
	return &Server{db: db, catalog: cat, log: log, suggestLimit: DefaultSuggestLimit, readLimit: DefaultReadLimit, voiceLimit: DefaultVoiceLimit,
		mailIPLimit: DefaultMailIPLimit, mailLimit: DefaultMailLimit,
		passwordIPLimit: DefaultPasswordIPLimit, passwordLimit: DefaultPasswordLimit, now: time.Now,
		reads: make(chan struct{}, maxConcurrentReads)}
}

// WithDecider lets jev choose among the draft suggestions; nil keeps the
// code ranking.
func (s *Server) WithDecider(jev draft.Asker) *Server {
	s.jev = jev
	return s
}

// Tipper writes a hero's tip; it fails open to a template.
type Tipper interface {
	Tip(ctx context.Context, b writer.Brief) writer.Tip
}

// WithWriter writes the top heroes' tips in the stream; nil sends templates.
func (s *Server) WithWriter(t Tipper) *Server {
	s.tips = t
	return s
}

// WithAuth adds sign-in, sessions and GET /api/me; without it requireUser
// answers 401 and every visitor stays one.
func (s *Server) WithAuth(a *auth.Service) *Server {
	s.auth = a
	return s
}

// requireUser answers 401 unless the request has a live session; next
// reads the user with auth.UserFrom.
func (s *Server) requireUser(next http.Handler) http.Handler {
	if s.auth == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in first"})
		})
	}
	return s.auth.Require(next)
}

// userID is the signed-in user's id, or nil for a visitor.
func (s *Server) userID(r *http.Request) *int64 {
	if s.auth == nil {
		return nil
	}
	if u, ok := s.auth.UserOf(r); ok {
		return &u.ID
	}
	return nil
}

// Handler returns the routed handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/heroes", s.listHeroes)
	mux.HandleFunc("GET /api/heroes/{slug}", s.heroDetail)
	mux.HandleFunc("GET /api/heroes/{slug}/history", s.heroHistory)
	mux.HandleFunc("GET /api/heroes/{slug}/counters", s.heroCounters)
	mux.HandleFunc("GET /api/heroes/{slug}/build", s.heroBuild)
	mux.HandleFunc("GET /api/patches", s.listPatches)
	mux.HandleFunc("GET /api/patches/{name}", s.patchChanges)
	mux.HandleFunc("GET /api/sync/status", s.syncStatus)
	// These spend money on model calls and need no login.
	suggest, read := newLimiter(s.suggestLimit, s.now), newLimiter(s.readLimit, s.now)
	mux.Handle("POST /api/draft/suggest", suggest.wrap(s.metered(http.HandlerFunc(s.suggest))))
	mux.Handle("POST /api/draft/stream", suggest.wrap(s.metered(s.stream(read))))
	mux.Handle("POST /api/draft/read", read.wrap(s.metered(http.HandlerFunc(s.readDraft))))
	mux.Handle("POST /api/draft/build", suggest.wrap(s.metered(http.HandlerFunc(s.build))))
	mux.Handle("POST /api/match", suggest.wrap(s.metered(http.HandlerFunc(s.startMatch))))
	mux.HandleFunc("GET /api/match/{id}", s.getMatch)
	mux.Handle("POST /api/match/{id}/messages", suggest.wrap(s.metered(http.HandlerFunc(s.matchMessage))))
	mux.Handle("POST /api/match/{id}/live", newLimiter(DefaultLiveLimit, s.now).wrap(s.metered(http.HandlerFunc(s.liveTick))))
	mux.Handle("POST /api/match/{id}/voice", newLimiter(s.voiceLimit, s.now).wrap(s.metered(http.HandlerFunc(s.matchVoice))))
	mux.Handle("POST /api/match/{id}/end/parse", suggest.wrap(s.metered(http.HandlerFunc(s.parseResult))))
	mux.Handle("POST /api/match/{id}/end/read", read.wrap(s.metered(http.HandlerFunc(s.readEnd))))
	mux.Handle("POST /api/match/{id}/result", suggest.wrap(s.metered(http.HandlerFunc(s.saveResult))))
	mux.Handle("GET /api/me/matches", s.requireUser(http.HandlerFunc(s.myMatches)))
	mux.Handle("GET /api/me/persona", s.requireUser(http.HandlerFunc(s.myPersona)))
	mux.Handle("PUT /api/me/persona", s.requireUser(http.HandlerFunc(s.savePersona)))
	mux.Handle("GET /api/me/language", s.requireUser(http.HandlerFunc(s.myLanguage)))
	mux.Handle("PUT /api/me/language", s.requireUser(http.HandlerFunc(s.saveLanguage)))
	mux.Handle("GET /api/me/mode", s.requireUser(http.HandlerFunc(s.myMode)))
	mux.Handle("POST /api/gsi", newLimiter(DefaultGSILimit, s.now).wrap(http.HandlerFunc(s.gsiPost)))
	mux.Handle("GET /api/me/gsi", s.requireUser(http.HandlerFunc(s.myGSI)))
	mux.Handle("POST /api/me/gsi/token", s.requireUser(http.HandlerFunc(s.issueGSI)))
	mux.Handle("DELETE /api/me/gsi/token", s.requireUser(http.HandlerFunc(s.revokeGSI)))
	if s.auth != nil {
		s.auth.Mount(mux, auth.Limits{
			LinkIP: newLimiter(s.mailIPLimit, s.now).wrap, LinkEmail: newLimiter(s.mailLimit, s.now).take,
			PasswordIP: newLimiter(s.passwordIPLimit, s.now).wrap, PasswordEmail: newLimiter(s.passwordLimit, s.now).take,
		})
	} else {
		mux.Handle("GET /api/me", s.requireUser(nil))
	}
	if s.webDir != "" {
		mux.Handle("GET /", s.web())
	}
	return securityHeaders(s.realIP(crossOriginProtection().Handler(mux)))
}

// crossOriginProtection refuses state-changing requests a browser sends from
// another origin, a sibling subdomain included, so a page elsewhere cannot
// drive the API with the visitor's cookie. The game posts GSI from outside
// any browser.
func crossOriginProtection() *http.CrossOriginProtection {
	c := http.NewCrossOriginProtection()
	c.AddInsecureBypassPattern("POST /api/gsi")
	return c
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		s.log.Warn("health: database ping failed", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "degraded", "database": "down"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "database": "up"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
