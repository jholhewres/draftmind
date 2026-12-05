// Package budget caps what model calls may spend per match session and per
// client (an anonymous client's IP, or a signed-in account). Costs are the
// providers' usage reports, the figures model_call and decision_log keep.
// Past a cap, calls stop and the code ranking and templates answer
// (ADR-0003: fail open).
package budget

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

// ErrOverCap means a spender used its cap; no model call is made.
var ErrOverCap = errors.New("budget: the model spend cap is used up")

// Window is how long a spend counts; then the spender starts from zero.
const Window = 24 * time.Hour

// maxSpenders bounds the memory: past it, finished windows are swept at
// most once a minute and a new spender is refused until one frees up.
const maxSpenders = 10_000

type spend struct {
	micros int64 // USD millionths, so sums stay exact
	since  time.Time
}

// Meter keeps every spender's spend for the current window, in memory.
// ponytail: one process, lost on restart; a shared store when serve scales out.
type Meter struct {
	mu    sync.Mutex
	spent map[string]*spend
	swept time.Time // the last sweep of finished windows
	now   func() time.Time
}

// New builds an empty meter.
func New() *Meter { return &Meter{spent: map[string]*spend{}, now: time.Now} }

func micros(usd float64) int64 { return int64(math.Round(usd * 1e6)) }

type key struct{}

type tab struct {
	id        string
	capMicros int64
}

type tabs struct {
	m    *Meter
	list []tab
}

// With charges ctx's calls to spender id as well, up to capUSD; a cap of 0
// or less leaves the spender uncapped. The first spender is the one Used reports.
func (m *Meter) With(ctx context.Context, id string, capUSD float64) context.Context {
	if m == nil || id == "" || capUSD <= 0 {
		return ctx
	}
	cur, _ := ctx.Value(key{}).(tabs)
	list := append(append([]tab{}, cur.list...), tab{id, micros(capUSD)})
	return context.WithValue(ctx, key{}, tabs{m, list})
}

// sweep drops finished windows, at most once a minute, once the meter is full.
func (m *Meter) sweep(now time.Time) {
	if len(m.spent) < maxSpenders || now.Sub(m.swept) < time.Minute {
		return
	}
	m.swept = now
	for k, v := range m.spent {
		if now.Sub(v.since) >= Window {
			delete(m.spent, k)
		}
	}
}

// get is the spender's live window, opened when missing or over; nil when
// the meter is full of live windows, which counts as over the cap.
func (m *Meter) get(id string) *spend {
	now := m.now()
	s := m.spent[id]
	if s != nil && now.Sub(s.since) < Window {
		return s
	}
	if s == nil {
		m.sweep(now)
		if len(m.spent) >= maxSpenders {
			return nil // fail open to the code: no model call for a spender we cannot count
		}
	}
	s = &spend{since: now}
	m.spent[id] = s
	return s
}

// spentOf is id's spend in its live window without opening one, so a
// spender that never spends takes no room; ok is false when id has no
// window and the meter has no room left to count it.
func (m *Meter) spentOf(id string) (micros int64, ok bool) {
	now := m.now()
	if s := m.spent[id]; s != nil {
		if now.Sub(s.since) < Window {
			return s.micros, true
		}
		return 0, true // its slot is reused when it spends
	}
	m.sweep(now)
	return 0, len(m.spent) < maxSpenders
}

// Check says whether a model call may run on ctx: every spender is under its cap.
func Check(ctx context.Context) error {
	t, ok := ctx.Value(key{}).(tabs)
	if !ok {
		return nil
	}
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	for _, tb := range t.list {
		if spent, ok := t.m.spentOf(tb.id); !ok || spent >= tb.capMicros {
			return ErrOverCap
		}
	}
	return nil
}

// Add charges a call's reported cost to every spender; nil, when the
// provider reported none, charges nothing.
func Add(ctx context.Context, usd *float64) {
	t, ok := ctx.Value(key{}).(tabs)
	if !ok || usd == nil || *usd <= 0 {
		return
	}
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	for _, tb := range t.list {
		if s := t.m.get(tb.id); s != nil {
			s.micros += micros(*usd)
		}
	}
}

// Used is the first spender's spend and cap in USD; ok is false without one.
func Used(ctx context.Context) (spent, capUSD float64, ok bool) {
	t, ok := ctx.Value(key{}).(tabs)
	if !ok {
		return 0, 0, false
	}
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	tb := t.list[0]
	used, room := t.m.spentOf(tb.id)
	if !room {
		used = tb.capMicros
	}
	return float64(used) / 1e6, float64(tb.capMicros) / 1e6, true
}
