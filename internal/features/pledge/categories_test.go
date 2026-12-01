package pledge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func paints(n int) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		r := ship(fmt.Sprintf("p%d", i), fmt.Sprintf("Avenger - Paint %d", i), 500)
		r["gameItems"] = []any{map[string]any{"name": "skin", "kind": "SKIN"}}
		out[i] = r
	}
	return out
}

// A category read for the first time is a quiet baseline with one welcome;
// afterwards its news is posted, and pushed only for ships, packages, packs.
func TestCategoryBaseline(t *testing.T) {
	h := newHarness(t, "")
	h.store.set(ships(25))
	h.read()
	// As if paints and gear were added to the bot later (v0.3.0 read
	// ships only); a fresh bot baselines every category on its first read.
	delete(h.m.st.Since, "paint")
	delete(h.m.st.Since, "gear")

	h.store.others = map[string][]map[string]any{"268": paints(30), "289": {ship("g1", "Rifle", 500)}}
	if got := titles(h.read()); got != "👀开始关注 RSI 商店：🎨 涂装 30 · 🪖 装备 1，之后有变化会发到这里" {
		t.Fatalf("first read of new categories: %q", got)
	}
	h.store.others["268"] = append(paints(30), ship("pnew", "Galaxy - Paint", 900))
	h.store.set(append(ships(25), ship("snew", "Idris", 100000)))
	got := h.read()
	if titles(got) != "!🆕Idris 上架 | 🆕Galaxy - Paint 上架 · 🎨 涂装" {
		t.Fatalf("news: %q", titles(got))
	}
}

// State from v0.3.0: ships without a category, no baselines, the read
// tally at the top level. It loads; its ships count as a baselined
// category, so upgrading posts no "new" ship.
func TestUpgradeFromShipsOnly(t *testing.T) {
	dir := t.TempDir()
	var ships0 []string
	for i := range 25 {
		ships0 = append(ships0, fmt.Sprintf(`"s%d":{"name":"Ship %d","url":"","price":10000,"list_price":10000,"available":true,`+
			`"limited":false,"level":"high","warbond":false,"insurance":"6 个月","listed":true,`+
			`"first_seen":"2026-12-01T04:12:00Z","last_seen":"2026-12-01T04:22:00Z","lowest":10000,"lowest_at":"2026-12-01T04:12:00Z"}`, i, i))
	}
	old := `{"version":1,"ships":{` + strings.Join(ships0, ",") + `},"short_read":null,"fails":0,"last_ok":"2026-12-01T04:22:00Z"}`
	os.WriteFile(filepath.Join(dir, stateFile), []byte(old), 0o600)
	h := newHarness(t, dir)
	if s := h.m.st.Ships["s0"]; s.Category != "ship" || !h.m.st.Since["ship"].Equal(s.FirstSeen) {
		t.Fatalf("migrated %+v since %v", s, h.m.st.Since)
	}
	h.store.set(ships(25))
	h.store.others = map[string][]map[string]any{"45": {ship("pk", "Starter Pack", 4500)}}
	if got := titles(h.read()); got != "👀开始关注 RSI 商店：🎮 游戏包 1，之后有变化会发到这里" {
		t.Fatalf("upgrade read: %q", got)
	}
}

// A category that empties makes the whole read bad, whatever the others say.
func TestCategoryShortRead(t *testing.T) {
	h := newHarness(t, "")
	h.store.set(ships(30))
	h.store.others = map[string][]map[string]any{"268": paints(40)}
	h.read()
	h.store.others["268"] = nil
	for range 4 {
		if got := h.read(); len(got) != 0 {
			t.Fatalf("empty paints posted %q", titles(got))
		}
	}
	if h.m.st.Fails != 4 || !strings.Contains(h.m.st.LastErr, "涂装只返回 0 个，平时约 40 个") {
		t.Errorf("fails %d: %s", h.m.st.Fails, h.m.st.LastErr)
	}
	if n, _ := h.m.counts(); n != 70 {
		t.Errorf("listed %d after bad reads", n)
	}
}

// Reads fall on the hour and the half hour, once per slot, with one retry.
func TestSlots(t *testing.T) {
	h := newHarness(t, "")
	h.store.set(ships(30))
	at := func(hm string) time.Time {
		tm, _ := time.Parse("15:04:05", hm)
		return time.Date(2026, 12, 1, tm.Hour(), tm.Minute(), tm.Second(), 0, time.UTC)
	}
	ticks := func(from, to string) []string {
		var read []string
		for now := at(from); !now.After(at(to)); now = now.Add(time.Minute) {
			h.now = now
			before := len(h.store.requests)
			if err := h.m.tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(h.store.requests) > before {
				read = append(read, now.Format("15:04"))
			}
		}
		return read
	}
	// Never read: at once. Then on :00 and :30 only.
	if got := strings.Join(ticks("10:12:20", "11:05:20"), " "); got != "10:12 10:30 11:00" {
		t.Fatalf("reads %s", got)
	}
	// A failure is retried once, five minutes later.
	h.store.status = 502
	if got := strings.Join(ticks("11:29:20", "11:59:20"), " "); got != "11:30 11:35" {
		t.Fatalf("with failures: %s", got)
	}
	h.store.status = 0
	// Down from 11:59 to 12:41: the 12:30 slot is too old, wait for 13:00.
	if got := strings.Join(ticks("12:41:20", "13:01:20"), " "); got != "13:00" {
		t.Fatalf("after downtime: %s", got)
	}
	// Restarted a minute into a slot already read: nothing.
	h2 := newHarness(t, "")
	h2.m.st = h.m.st
	h2.now = at("13:02:00")
	if h2.m.due(h2.now) {
		t.Error("slot read twice")
	}
}

func TestCategoryQueries(t *testing.T) {
	ps := paints(30)
	ps[3]["price"] = map[string]any{"amount": 1000, "discounted": 500}
	h := queryHarness(t, true, map[string][]map[string]any{"268": ps,
		"289": {ship("g1", "Behring Rifle", 500), ship("g2", "Gemini Armor", 1200)}})
	h.now = h.now.Add(24 * time.Hour)
	h.store.others["268"] = append(ps, ship("pnew", "Galaxy - Nebula Paint", 900))
	h.read()

	got := h.ask("pt")
	mustContain(t, got, "涂装：31 个在售", "🔥 打折 / 限量 1 个", "-50%  Avenger - Paint 3", "🏷️ 原价 $10",
		"🆕 最近上架 1 个", "Galaxy - Nebula Paint", "pt <词>")
	if strings.Contains(got, "Avenger - Paint 7") {
		t.Errorf("long category listed whole:\n%s", got)
	}
	mustContain(t, h.ask("pt", "nebula"), "涂装「nebula」：1 个在售", "Galaxy - Nebula Paint")
	mustContain(t, h.ask("gr"), "装备：2 个在售", "Behring Rifle", "Gemini Armor")
	mustContain(t, h.ask("dc"), "打折：2 个", "🚀 飞船 1 个", "🎨 涂装 1 个", "Pulse LX")
	if got := h.ask("dc", "pt"); strings.Contains(got, "Pulse LX") {
		t.Errorf("打折 涂装 has ships:\n%s", got)
	}
	mustContain(t, h.ask("nw"), "最近两周上架：1 个", "🎨 涂装 1 个", "Galaxy - Nebula Paint")
	// Search covers every category, a table each.
	mustContain(t, h.ask("s", "galaxy"), "🚀 飞船 3 · Galaxy（", "🎨 涂装 1", "Galaxy - Nebula Paint")
	mustContain(t, h.ask("s"), "🎨 pt 涂装 31 · 🪖 gr 装备 2", "🔥 打折 2 个：🚀 飞船 1 · 🎨 涂装 1")
}
