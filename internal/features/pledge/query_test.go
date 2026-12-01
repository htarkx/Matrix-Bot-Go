package pledge

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htarkx/Matrix-Bot-Go/internal/bot"
	"github.com/htarkx/Matrix-Bot-Go/internal/human"
	"github.com/htarkx/Matrix-Bot-Go/internal/message"
)

// listing is a store resource with a ship id, an insurance and an edition.
func listing(id, name string, shipID int, cents int64, warbond bool, ins string) map[string]any {
	r := ship(id, name, cents)
	r["isWarbond"] = warbond
	r["gameItems"] = []any{map[string]any{"name": name, "kind": "SHIP", "shipId": shipID},
		map[string]any{"name": ins, "kind": "INSURANCE"}}
	return r
}

// storeFixture is a small store shaped like the real one on 2026-12-01.
func storeFixture() []map[string]any {
	res := []map[string]any{
		listing("sky", "Skylark", 326, 4500, false, "6 Month Insurance"),
		listing("skywb", "Skylark", 326, 4000, true, "Lifetime Insurance"),
		listing("gal", "Galaxy", 244, 40000, false, "6 Month Insurance"),
		listing("gal2", "Galaxy - 2 Year", 244, 36000, true, "24 Month Insurance"),
		listing("galf", "Galaxy Freighter - 2 Year", 244, 42500, true, "24 Month Insurance"),
		listing("met", "Meteor - 10 Year", 300, 26000, false, "120 Month Insurance"),
		listing("pulse", "Pulse", 400, 3000, false, "6 Month Insurance"),
		listing("ptv", "PTV Buggy", 500, 1500, false, "6 Month Insurance"),
		listing("mule", "Mule", 600, 4500, false, "6 Month Insurance"),
	}
	sale := listing("salep", "Pulse LX", 400, 4000, false, "6 Month Insurance")
	sale["price"] = map[string]any{"amount": 4000, "discounted": 3500}
	res = append(res, sale)
	for i := range 15 { // fillers without a ship id, to pass minListings
		res = append(res, ship(fmt.Sprintf("f%d", i), fmt.Sprintf("Filler %c", 'A'+i), int64(10000+i*100)))
	}
	return res
}

// queryHarness has read the fixture store twice and, with cat, the Ship Matrix.
func queryHarness(t *testing.T, cat bool, others ...map[string][]map[string]any) *harness {
	t.Helper()
	h := newHarness(t, "")
	h.store.set(storeFixture())
	if len(others) > 0 {
		h.store.others = others[0]
	}
	h.read()
	if cat {
		h.store.matrix = matrixFixture()
		if err := h.m.Jobs()[1].Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	h.now = h.now.Add(3 * time.Minute)
	return h
}

// ask runs a store command as the bot would ("pt", "avenger") and returns
// the plain answer.
func (h *harness) ask(cmd string, args ...string) string {
	h.t.Helper()
	msg, err := command(h.m, append([]string{cmd}, args...)...)
	if err != nil {
		h.t.Fatal(err)
	}
	return msg.Plain()
}

// command finds a command by name or alias, case-insensitive like the bot.
func command(m *Module, words ...string) (message.Message, error) {
	name := strings.ToLower(words[0])
	for _, c := range m.Commands() {
		if c.Name == name || slices.Contains(c.Aliases, name) {
			return c.Run(context.Background(), bot.Request{Args: words[1:]})
		}
	}
	return message.Message{}, fmt.Errorf("no command %q", name)
}

func mustContain(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

func TestStoreOverview(t *testing.T) {
	h := queryHarness(t, true)
	got := h.ask("s")
	mustContain(t, got,
		"RSI 商店：25 个在售（3 分钟前读过）",
		"🚀 sh 飞船 25 · 🎮 gp 游戏包 0 · 🎁 pk 套装 0",
		"✨ 特别版 5 个",
		"Skylark", "标准版 $45，省 $5",
		"Galaxy - 2 Year", "标准版 $400，省 $40",
		"Meteor - 10 Year",
		"-12%", "🏷️ 原价 $40", // the discounted Pulse LX
		"🔥 打折 1 个：🚀 飞船 1",
		"⚔️ cb 战斗 5 $30–$260",
		"🧰 mr 多用途 3 $360–$425",
		"❔ 其他 15",
		"cb、pt",
	)
	// A warbond with no standard edition of the same name says nothing.
	for _, l := range strings.Split(got, "\n") {
		if strings.Contains(l, "Galaxy Freighter") && strings.Contains(l, "标准版") {
			t.Errorf("freighter compared: %q", l)
		}
	}
	// Special editions come first, by price.
	if i, j := strings.Index(got, "Skylark"), strings.Index(got, "Galaxy - 2 Year"); i < 0 || i > j {
		t.Error("special editions not by price")
	}
	// Columns before the name are ASCII (Element's CJK widths are unreliable).
	checkASCIIBeforeName(t, got, "Galaxy - 2 Year")
}

func checkASCIIBeforeName(t *testing.T, text, name string) {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if i := strings.Index(l, name); i > 0 {
			if pre := l[:i]; human.Width(pre) != len(pre) {
				t.Errorf("non-ASCII before the name: %q", l)
			}
			return
		}
	}
	t.Errorf("%q not found", name)
}

func TestStoreRole(t *testing.T) {
	h := queryHarness(t, true)
	for _, q := range []string{"cb", "CB", "combat"} {
		got := h.ask(q)
		mustContain(t, got, "战斗：5 个在售", "Pulse", "Skylark", "Pulse LX", "Meteor - 10 Year")
		if strings.Index(got, "Pulse") > strings.Index(got, "Meteor") {
			t.Errorf("%s: not by price:\n%s", q, got)
		}
	}
	got := h.ask("mr")
	mustContain(t, got, "Galaxy", "概念中")
	checkASCIIBeforeName(t, got, "Galaxy Freighter")
	if got := h.ask("sh"); strings.Count(got, "\n") < 25 {
		t.Errorf("飞船 lists %d lines", strings.Count(got, "\n"))
	}
}

func TestStoreSearch(t *testing.T) {
	h := queryHarness(t, true)
	// The Freighter leaves the store; a cheaper read is remembered.
	res := storeFixture()
	res = append(res[:4], res[5:]...)
	h.store.set(res)
	h.read()
	h.read()
	h.now = h.now.Add(2 * time.Hour)

	got := h.ask("s", "galaxy")
	mustContain(t, got,
		"🚀 飞船 2 · Galaxy（RSI · 多用途", "大型", "概念中",
		"$360  2y WB  Galaxy - 2 Year", "省 $40",
		"💤 已下架：Galaxy Freighter - 2 Year（2 小时",
	)
	if got := h.ask("s", "GAL", "2", "year"); !strings.Contains(got, "Galaxy - 2 Year") {
		t.Errorf("multi-word: %s", got)
	}
	if got := h.ask("s", "hyun"); !strings.Contains(got, "没找到") {
		t.Errorf("no match: %s", got)
	}
	// A ship the store never had comes from the Ship Matrix.
	mustContain(t, h.ask("s", "idris"), "Idris-P", "不在商店")
	// Diacritics fold: Hyūn is found as hyun.
	res = append(res, listing("hyun", "Hyūn", 700, 22000, false, "6 Month Insurance"))
	h.store.set(res)
	h.read()
	mustContain(t, h.ask("s", "hyun"), "Hyūn", "$220")
}

func TestStoreLowest(t *testing.T) {
	h := queryHarness(t, true)
	res := storeFixture()
	res[2]["price"] = map[string]any{"amount": 40000, "discounted": 35000}
	h.store.set(res)
	h.read()
	res[2]["price"] = map[string]any{"amount": 40000, "discounted": nil}
	h.store.set(res)
	h.read()
	mustContain(t, h.ask("s", "galaxy"), "📉 最低 $350")
}

// Without the Ship Matrix the overview is one price list, not an error.
func TestStoreWithoutCatalog(t *testing.T) {
	h := queryHarness(t, false)
	got := h.ask("s")
	mustContain(t, got, "特别版 5 个")
	if strings.Contains(got, "按用途") {
		t.Errorf("grouped without a catalog:\n%s", got)
	}
	mustContain(t, h.ask("cb"), "分类")
	mustContain(t, h.ask("sh"), "PTV Buggy", "Filler O")
	mustContain(t, h.ask("s", "galaxy"), "Galaxy - 2 Year")
}

func TestStoreNotReadYet(t *testing.T) {
	h := newHarness(t, "")
	mustContain(t, h.ask("s"), "还没读过")
}

func TestSummaryCounts(t *testing.T) {
	h := queryHarness(t, true)
	lines, _ := h.m.Summary(context.Background())
	if want := "商店  25 个在售 · 特别版 5 · 打折 1 · 限量 0 · 3 分钟前读过"; lines[0] != want {
		t.Errorf("summary\n got %q\nwant %q", lines[0], want)
	}
}

// Every query command is two ASCII letters (s excepted), all distinct,
// none a built-in's (d, a, h).
func TestCommandNames(t *testing.T) {
	h := newHarness(t, "")
	seen := map[string]bool{"d": true, "a": true, "h": true, "?": true, "dashboard": true, "alerts": true, "help": true}
	for _, c := range h.m.Commands() {
		for _, n := range append([]string{c.Name}, c.Aliases...) {
			if seen[n] {
				t.Errorf("%q used twice", n)
			}
			seen[n] = true
		}
		a := c.Aliases[0]
		if c.Name != "store" && (len(a) != 2 || strings.Trim(a, "abcdefghijklmnopqrstuvwxyz") != "") {
			t.Errorf("%s: alias %q is not two letters", c.Name, a)
		}
	}
}
