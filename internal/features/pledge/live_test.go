package pledge

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htarkx/Matrix-Bot-Go/internal/bot"
	"github.com/htarkx/Matrix-Bot-Go/internal/message"
)

// TestLive reads the real store: PLEDGE_LIVE=1 go test -run Live -v ./internal/features/pledge
func TestLive(t *testing.T) {
	if os.Getenv("PLEDGE_LIVE") == "" {
		t.Skip("set PLEDGE_LIVE=1 to read the real RSI store")
	}
	c := &client{base: DefaultBase, http: &http.Client{Timeout: 30 * time.Second}}
	items, err := c.fetch(context.Background(), categories)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) < minListings {
		t.Fatalf("only %d items", len(items))
	}
	for _, it := range items[:3] {
		t.Logf("%s %s %s · %s", it.ID, it.Name, facts(it, KindNew), it.URL)
	}
	t.Logf("%d items, token used: %v", len(items), c.token != "")
	n := map[string]int{}
	for _, it := range items {
		n[it.Category]++
	}
	t.Logf("by category: %v", n)

	hulls, err := c.readMatrix(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	unmatched := 0
	for _, it := range items {
		if _, ok := hulls[it.ShipID]; !ok && it.Category == "ship" {
			unmatched++
			t.Logf("no Ship Matrix entry: %s (ship id %q)", it.Name, it.ShipID)
		}
	}
	t.Logf("Ship Matrix: %d ships; %d of %d listings without one", len(hulls), unmatched, len(items))
}

// TestLiveQuery reads the real store and Ship Matrix once and prints the
// store query's answers, to see a layout with real data:
//
//	PLEDGE_LIVE=1 PLEDGE_ASK='s;s 涂装;s galaxy' go test -run LiveQuery -v ./internal/features/pledge
//
// Prices follow the caller's IP: run it where the bot runs.
func TestLiveQuery(t *testing.T) {
	if os.Getenv("PLEDGE_LIVE") == "" {
		t.Skip("set PLEDGE_LIVE=1 to read the real RSI store")
	}
	env := bot.Env{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), StateDir: t.TempDir(),
		Post: func(context.Context, message.Message) error { return nil },
		Push: func(context.Context, message.Message) error { return nil }}
	m, err := New(env, nil)
	if err != nil {
		t.Fatal(err)
	}
	mod := m.(*Module)
	if err := mod.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mod.st.Fails > 0 {
		t.Fatal(mod.st.LastErr)
	}
	if err := mod.refreshCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{stateFile, matrixFile, logFile} {
		if fi, err := os.Stat(filepath.Join(env.StateDir, f)); err == nil {
			t.Logf("%s: %d bytes", f, fi.Size())
		}
	}
	asks := cmp.Or(os.Getenv("PLEDGE_ASK"), "s")
	for _, q := range strings.Split(asks, ";") {
		words := strings.Fields(q)
		if len(words) == 0 || words[0] != "s" {
			continue
		}
		msg, err := mod.cmdStore(context.Background(), bot.Request{Args: words[1:]})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("===== %s\n%s\n", q, msg.Plain())
	}
}
