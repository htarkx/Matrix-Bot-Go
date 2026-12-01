package pledge

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestLive reads the real store: PLEDGE_LIVE=1 go test -run Live -v ./internal/features/pledge
func TestLive(t *testing.T) {
	if os.Getenv("PLEDGE_LIVE") == "" {
		t.Skip("set PLEDGE_LIVE=1 to read the real RSI store")
	}
	c := &client{base: DefaultBase, http: &http.Client{Timeout: 30 * time.Second}}
	items, err := c.fetch(context.Background())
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
}
