package budget

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"
)

func usd(v float64) *float64 { return &v }

func TestASessionStopsSpendingAtItsCapAndAClientAcrossSessionsAtItsOwn(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	m := New()
	m.now = func() time.Time { return now }
	client := func(ctx context.Context) context.Context { return m.With(ctx, "ip:1.2.3.4", 0.30) }
	a := client(m.With(context.Background(), "match:a", 0.25))

	for range 2 {
		if err := Check(a); err != nil {
			t.Fatalf("under the cap: %v", err)
		}
		Add(a, usd(0.12))
	}
	Add(a, nil) // a call that reported no cost
	if err := Check(a); err != nil {
		t.Fatalf("0.24 of 0.25: %v", err)
	}
	Add(a, usd(0.02))
	if err := Check(a); !errors.Is(err, ErrOverCap) {
		t.Fatalf("0.26 of 0.25: %v, want ErrOverCap", err)
	}
	if spent, capUSD, ok := Used(a); !ok || spent != 0.26 || capUSD != 0.25 {
		t.Fatalf("used %v of %v (%v), want 0.26 of 0.25", spent, capUSD, ok)
	}
	// A new session of the same client starts fresh but shares the client's cap.
	b := client(m.With(context.Background(), "match:b", 0.25))
	if err := Check(b); err != nil {
		t.Fatalf("a new session: %v", err)
	}
	Add(b, usd(0.05))
	if err := Check(b); !errors.Is(err, ErrOverCap) {
		t.Fatalf("client at 0.31 of 0.30: %v, want ErrOverCap", err)
	}
	// Another client, and a context without a meter, are not capped.
	if err := Check(m.With(context.Background(), "ip:5.6.7.8", 0.30)); err != nil {
		t.Fatalf("another client: %v", err)
	}
	if err := Check(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The window ends: the spenders start again from zero.
	now = now.Add(Window + time.Second)
	if err := Check(a); err != nil {
		t.Fatalf("after the window: %v", err)
	}
	if spent, _, _ := Used(a); spent != 0 {
		t.Fatalf("spent %v after the window, want 0", spent)
	}
}

func TestAFullMeterRefusesNewSpendersInsteadOfGrowing(t *testing.T) {
	m := New()
	for i := range maxSpenders {
		Add(m.With(context.Background(), "s"+strconv.Itoa(i), 1), usd(0.01))
	}
	if err := Check(m.With(context.Background(), "one-more", 1)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("a new spender on a full meter: %v, want ErrOverCap", err)
	}
	if len(m.spent) > maxSpenders {
		t.Fatalf("%d spenders, want at most %d", len(m.spent), maxSpenders)
	}
}

func TestSpendersThatNeverSpentDoNotFillTheMeter(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	m := New()
	m.now = func() time.Time { return now }
	for i := range maxSpenders {
		if err := Check(m.With(context.Background(), "match:"+strconv.Itoa(i), 0.25)); err != nil {
			t.Fatalf("spender %d: %v", i, err)
		}
	}
	if err := Check(m.With(context.Background(), "ip:203.0.113.9", 1)); err != nil {
		t.Fatalf("a new client after %d checks that spent nothing: %v, want a model call", maxSpenders, err)
	}
}

// One client over its cap keeps opening match sessions and posting to them.
// Each refused call must not take a slot of the meter every other client shares.
func TestACappedClientCannotFillTheMeterForEveryoneElse(t *testing.T) {
	m := New()
	whole := 1.0
	attacker := func(session string) context.Context {
		// The order metered builds: the session's tab first, then the client's.
		ctx := m.With(context.Background(), "match:"+session, 0.25)
		return m.With(ctx, "ip:198.51.100.7", 1)
	}
	Add(attacker("first"), &whole) // the address spends its whole cap once
	for i := range maxSpenders {
		_ = Check(attacker(strconv.Itoa(i))) // refused: the address is over its cap
	}
	honest := m.With(m.With(context.Background(), "match:honest", 0.25), "ip:192.0.2.1", 1)
	if err := Check(honest); err != nil {
		t.Fatalf("a new client after a capped one opened %d sessions: %v (meter holds %d spenders)", maxSpenders, err, len(m.spent))
	}
}
