package pledge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recs summarizes the log: "why:id" per item record, "gone:id", "gap".
func recs(t *testing.T, dir string) []string {
	t.Helper()
	rs, err := readLog(filepath.Join(dir, logFile))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rs {
		switch r.K {
		case "item":
			out = append(out, strings.Join(r.Why, "+")+":"+r.ID)
		case "gone":
			out = append(out, "gone:"+r.ID)
		case "gap":
			out = append(out, "gap")
		}
	}
	return out
}

func TestPriceLog(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, dir)
	res := ships(25)
	h.store.set(res)
	h.read()
	if got := recs(t, dir); len(got) != 25 || got[0] != "baseline:s0" {
		t.Fatalf("baseline: %v", got)
	}
	h.read()
	if got := recs(t, dir); len(got) != 25 {
		t.Fatalf("an unchanged read logged: %v", got[25:])
	}

	// A discount, a sale ending elsewhere, a sold-out, a new listing; a
	// list price changing alone is logged as a change.
	res = ships(25)
	res[0]["price"] = map[string]any{"amount": 10000, "discounted": 8000}
	res[1]["price"] = map[string]any{"amount": 12000, "discounted": 10000}
	res[2]["stock"] = map[string]any{"available": false, "level": "none", "unlimited": true}
	res = append(res, ship("n1", "New", 5000))
	h.store.set(res)
	h.read()
	got := strings.Join(recs(t, dir)[25:], " ")
	if got != "price:s0 change:s1 sold_out:s2 new:n1" {
		t.Fatalf("changes: %s", got)
	}
	rs, _ := readLog(filepath.Join(dir, logFile))
	if r := rs[25]; r.Price != 8000 || r.ListPrice != 10000 || r.Category != "ship" || r.Name != "Ship 0" {
		t.Errorf("price record %+v", r)
	}

	// Gone after two misses; two hours without a read is a gap.
	h.store.set(res[1:])
	h.read()
	h.now = h.now.Add(2 * time.Hour)
	h.read()
	got = strings.Join(recs(t, dir)[29:], " ")
	if got != "gap gone:s0" {
		t.Fatalf("gone and gap: %s", got)
	}
	rs, _ = readLog(filepath.Join(dir, logFile))
	if r := rs[29]; r.K != "gap" || r.From.IsZero() || !r.To.After(r.From) {
		t.Errorf("gap %+v", r)
	}

	// A torn last line (a crash mid-write) is skipped.
	f, _ := os.OpenFile(filepath.Join(dir, logFile), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"t":"2026-`)
	f.Close()
	if rs, err := readLog(filepath.Join(dir, logFile)); err != nil || len(rs) != 31 {
		t.Errorf("torn line: %d records, %v", len(rs), err)
	}
}

// A state without a log (v0.4.0's first run after v0.3.0, or a lost log)
// starts the log with a snapshot of every listing it holds.
func TestPriceLogStartsWithSnapshot(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, dir)
	h.store.set(ships(25))
	h.read()
	os.Remove(filepath.Join(dir, logFile))
	h2 := newHarness(t, dir)
	h2.now = h.now
	h2.store.set(ships(25))
	h2.read()
	got := recs(t, dir)
	if len(got) != 25 || got[0] != "snapshot:s0" {
		t.Fatalf("snapshot: %v", got)
	}
}

// One message lists at most msgMax listings, its sections together.
func TestMessageCap(t *testing.T) {
	gear := make([]map[string]any, 70)
	for i := range gear {
		gear[i] = ship("g"+string(rune('A'+i%26))+string(rune('a'+i/26)), "Gear "+string(rune('A'+i%26))+string(rune('a'+i/26)), 1000)
		gear[i]["price"] = map[string]any{"amount": 1000, "discounted": 900}
	}
	h := queryHarness(t, true, map[string][]map[string]any{"289": gear})
	for _, q := range [][]string{{"gr"}, {"dc"}, {"dc", "gr"}, {"gr", "gear"}} {
		got := h.ask(q[0], q[1:]...)
		if n := strings.Count(got, "Gear "); n > msgMax {
			t.Errorf("%v lists %d", q, n)
		}
		if !strings.Contains(got, "…还有") {
			t.Errorf("%v does not say what was left out:\n%s", q, got)
		}
	}
}
