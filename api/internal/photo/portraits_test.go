package photo

import (
	"bytes"
	"context"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jholhewres/draftmind/api/internal/catalog"
)

func pngBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, solid(256, 144, c)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestPortraitsDownloadOnceIntoTheDataDir(t *testing.T) {
	var requests atomic.Int32
	body := pngBytes(t, color.RGBA{200, 30, 30, 255})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	dir := t.TempDir()
	p := NewPortraits(dir, srv.URL, srv.Client())
	got, err := p.byID(context.Background(), testHeroes)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(testHeroes) || int(requests.Load()) != len(testHeroes) {
		t.Fatalf("%d portraits, %d requests", len(got), requests.Load())
	}
	if _, err := os.Stat(filepath.Join(dir, "portraits", "furion.png")); err != nil {
		t.Fatalf("portrait not cached on disk: %v", err)
	}
	// A new process finds them on disk.
	again, err := NewPortraits(dir, srv.URL, srv.Client()).byID(context.Background(), testHeroes)
	if err != nil || len(again) != len(testHeroes) || int(requests.Load()) != len(testHeroes) {
		t.Fatalf("reload: %d portraits, %d requests, err %v", len(again), requests.Load(), err)
	}
}

func TestPortraitsFailOnAMissingImage(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if err := NewPortraits(t.TempDir(), srv.URL, srv.Client()).Load(context.Background(), testHeroes); err == nil {
		t.Fatal("no error for a 404 portrait")
	}
}

// A hero image path comes from the synced upstream data. Whatever it holds,
// the portrait fetch must stay on the image CDN's host.
func TestPortraitFetchStaysOnTheCDNHostWhateverTheImagePath(t *testing.T) {
	var hits atomic.Int32
	body := pngBytes(t, color.RGBA{10, 10, 10, 255})
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(body)
	}))
	defer other.Close()
	host := strings.TrimPrefix(other.URL, "http://")
	// '@' turns the CDN's host into a user name and the path's head into the host.
	for _, img := range []string{"@" + host + "/x.png", "//" + host + "/x.png", "http://" + host + "/x.png"} {
		heroes := []catalog.Hero{{ID: 1, Slug: "x", Name: "X", Img: img}}
		_ = NewPortraits(t.TempDir(), "http://cdn.test", other.Client()).Load(context.Background(), heroes)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the portrait fetch reached another host %d time(s)", n)
	}
}

func TestAnOversizedPortraitIsRefusedBeforeItIsDecoded(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, solid(maxPortraitSide+1, 8, color.RGBA{1, 2, 3, 255})); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b.Bytes()) }))
	defer srv.Close()
	err := NewPortraits(t.TempDir(), srv.URL, srv.Client()).Load(context.Background(), []catalog.Hero{{ID: 1, Slug: "x", Name: "X", Img: "/x.png"}})
	if err == nil || !strings.Contains(err.Error(), "px") {
		t.Fatalf("an oversized portrait: %v, want it refused", err)
	}
}
