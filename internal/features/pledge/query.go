package pledge

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/htarkx/Matrix-Bot-Go/internal/bot"
	"github.com/htarkx/Matrix-Bot-Go/internal/human"
	"github.com/htarkx/Matrix-Bot-Go/internal/message"
)

// The store query answers from what the last read saw: it never asks RSI.
// Every command is two letters (plain ASCII, quick to type on a phone):
//
//	s [词]           overview; with words, a search of every category
//	sh gp pk pt gr ad [词]   one category (a long one, unfiltered, only its
//	                 sales, limited and new listings)
//	cb tr mr ex in su gd rc st [词]   one role's ships
//	dc [分类] [词]    what is discounted
//	nw               what came in during the last two weeks

// Commands are the store query's.
func (m *Module) Commands() []bot.Command {
	cmds := []bot.Command{{Name: "store", Aliases: []string{"s"}, Help: "商店总览；s <名字> 搜索；下面的分类和用途后面都可加词筛选",
		Run: m.answer(func(v view, args []string) message.Message {
			if len(args) == 0 {
				return v.overview()
			}
			return v.search(strings.Join(args, " "))
		})}}
	for _, c := range categories {
		cmds = append(cmds, bot.Command{Name: c.key, Aliases: []string{c.code}, Help: c.icon + " " + c.label,
			Run: m.answer(func(v view, args []string) message.Message { return v.category(c, strings.Join(args, " ")) })})
	}
	for _, r := range roles {
		if r.code == "" {
			continue
		}
		cmds = append(cmds, bot.Command{Name: r.key, Aliases: []string{r.code}, Help: r.icon + " " + r.label,
			Run: m.answer(func(v view, args []string) message.Message { return v.role(r.key, strings.Join(args, " ")) })})
	}
	return append(cmds,
		bot.Command{Name: "discount", Aliases: []string{"dc"}, Help: "🔥 打折（dc gr：只看装备）",
			Run: m.answer(func(v view, args []string) message.Message {
				only := ""
				if len(args) > 0 {
					if c, ok := categoryCode(args[0]); ok {
						only, args = c.key, args[1:]
					}
				}
				return v.sale(only, strings.Join(args, " "))
			})},
		bot.Command{Name: "new", Aliases: []string{"nw"}, Help: "🆕 最近两周上架",
			Run: m.answer(func(v view, _ []string) message.Message { return v.recent() })},
	)
}

// answer runs a query on a snapshot of the state.
func (m *Module) answer(f func(v view, args []string) message.Message) func(context.Context, bot.Request) (message.Message, error) {
	return func(_ context.Context, req bot.Request) (message.Message, error) {
		v := m.view()
		if v.lastOK.IsZero() {
			return message.Message{Icon: "⏳", After: "还没读过商店，过一会儿再问"}, nil
		}
		return f(v, req.Args), nil
	}
}

func categoryCode(w string) (category, bool) {
	for _, c := range categories {
		if strings.EqualFold(w, c.code) {
			return c, true
		}
	}
	return category{}, false
}

const (
	longList  = 25 // a category longer than this is not listed whole unfiltered
	msgMax    = 50 // listings in one message, all its sections together
	searchMax = 8  // listings per category in a search
	recent    = 14 * 24 * time.Hour
)

// view is a copy of what the query needs, taken under the lock.
type view struct {
	now    time.Time
	lastOK time.Time
	fails  int
	ships  []Ship // every listing ever seen
	listed []Ship // the listed ones, by price then name
	since  map[string]time.Time
	cat    *catalog
}

func (m *Module) view() view {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := view{now: m.now(), lastOK: m.st.LastOK, fails: m.st.Fails, cat: m.cat, since: map[string]time.Time{}}
	for k, t := range m.st.Since {
		v.since[k] = t
	}
	for _, s := range m.st.Ships {
		v.ships = append(v.ships, *s)
		if s.Listed {
			v.listed = append(v.listed, *s)
		}
	}
	slices.SortFunc(v.listed, byPrice)
	return v
}

func byPrice(a, b Ship) int {
	return cmp.Or(cmp.Compare(a.Price, b.Price), strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
}

// filtered keeps the listings whose name, ship or maker has every word.
func (v view) filtered(ss []Ship, filter string) []Ship {
	words := strings.Fields(norm(filter))
	if len(words) == 0 {
		return ss
	}
	var out []Ship
	for _, s := range ss {
		h, _ := v.hull(s.Item)
		if matches(words, s.Name, h.Name, h.Maker, h.MakerName) {
			out = append(out, s)
		}
	}
	return out
}

// hull is the listing's Ship Matrix entry.
func (v view) hull(it Item) (Hull, bool) {
	if v.cat == nil || it.ShipID == "" {
		return Hull{}, false
	}
	h, ok := v.cat.Ships[it.ShipID]
	return h, ok
}

func (v view) roleOf(it Item) string {
	if h, ok := v.hull(it); ok {
		return h.Role
	}
	return "other"
}

func (v view) age() string { return human.Duration(v.now.Sub(v.lastOK)) + "前读过" }

func (v view) head(icon, title, after string) message.Message {
	m := message.Message{Icon: icon, Title: title, After: after}
	if v.fails > 0 {
		m.Note = fmt.Sprintf("最近 %d 次读取失败，以下是 %s的样子", v.fails, v.age())
	}
	return m
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "\n" + b
}

func (v view) in(cat string) []Ship {
	var out []Ship
	for _, s := range v.listed {
		if s.Category == cat {
			out = append(out, s)
		}
	}
	return out
}

// isNew: came in after its category's baseline, within recent.
func (v view) isNew(s Ship) bool {
	since, ok := v.since[s.Category]
	return ok && s.FirstSeen.After(since) && v.now.Sub(s.FirstSeen) < recent
}

// overview:
//
//	🛒 RSI 商店：590 个在售（3 分钟前读过）
//	🚀 飞船 70 · 🎮 游戏包 1 · 🎁 套装 3
//	🎨 涂装 406 · 🪖 装备 92 · 🔧 附加件 18
//
//	✨ 特别版 13 个
//	   $40  LTI WB  Skylark        💰 标准版 $45，省 $5
//	🔥 打折 34 个：🪖 装备 30 · 🎨 涂装 2 · …
//	🧭 飞船按用途
//	⚔️ 战斗 18 $30–$260 · 📦 运输 15 $15–$600 · 🧰 多用途 12 $30–$550
func (v view) overview() message.Message {
	m := v.head("🛒", "RSI 商店", fmt.Sprintf("：%d 个在售（%s）", len(v.listed), v.age()))
	var out, counts []string
	for i, c := range categories {
		counts = append(counts, fmt.Sprintf("%s %s %s %d", c.icon, c.code, c.label, len(v.in(c.key))))
		if i%3 == 2 || i == len(categories)-1 {
			out = append(out, strings.Join(counts, " · "))
			counts = nil
		}
	}
	var special []Ship
	for _, s := range v.listed {
		if featured(s.Item) {
			special = append(special, s)
		}
	}
	if len(special) > 0 {
		out = append(out, "", fmt.Sprintf("✨ 特别版 %d 个", len(special)))
		out = append(out, v.capped(special, msgMax, false)...)
	}
	if line := v.saleLine(); line != "" {
		out = append(out, line)
	}
	if v.cat != nil {
		out = append(out, "🧭 飞船按用途")
		out = append(out, v.roleLines()...)
	}
	m.Pre = strings.Join(out, "\n")
	m.Note = joinNote(m.Note, "💡 发前面的两字母简写看一类（如 cb、pt），dc 打折，nw 新上架，s <名字> 搜索")
	return m
}

// saleLine counts discounted listings by category: "🔥 打折 34 个：🪖 装备 30 · …".
func (v view) saleLine() string {
	total := 0
	var parts []string
	for _, c := range categories {
		n := 0
		for _, s := range v.in(c.key) {
			if s.ListPrice > s.Price {
				n++
			}
		}
		if n > 0 {
			total += n
			parts = append(parts, fmt.Sprintf("%s %s %d", c.icon, c.label, n))
		}
	}
	if total == 0 {
		return ""
	}
	return fmt.Sprintf("🔥 打折 %d 个：%s", total, strings.Join(parts, " · "))
}

// roleLines: three roles a line, each with its count and price range.
func (v view) roleLines() []string {
	var out, cur []string
	for _, r := range roles {
		group := v.ofRole(r.key)
		if len(group) == 0 {
			continue
		}
		head := r.icon + " " + r.label
		if r.code != "" {
			head = r.icon + " " + r.code + " " + r.label
		}
		cur = append(cur, fmt.Sprintf("%s %d %s", head, len(group), priceRange(group)))
		if len(cur) == 3 {
			out = append(out, strings.Join(cur, " · "))
			cur = nil
		}
	}
	if len(cur) > 0 {
		out = append(out, strings.Join(cur, " · "))
	}
	return out
}

func (v view) ofRole(key string) []Ship {
	var out []Ship
	for _, s := range v.in("ship") {
		if v.roleOf(s.Item) == key {
			out = append(out, s)
		}
	}
	return out
}

func priceRange(ss []Ship) string {
	lo, hi := ss[0].Price, ss[0].Price
	for _, s := range ss {
		lo, hi = min(lo, s.Price), max(hi, s.Price)
	}
	if lo == hi {
		return money(lo)
	}
	return money(lo) + "–" + money(hi)
}

// role lists one role's ships by price, with maker and size.
func (v view) role(key, filter string) message.Message {
	label := roleLabel(key)
	if v.cat == nil {
		return message.Message{Icon: "⏳", After: "还没有 Ship Matrix 的分类（每天读一次），先发 sh 看价格表"}
	}
	group := v.filtered(v.ofRole(key), filter)
	if filter != "" {
		label += "「" + filter + "」"
	}
	if len(group) == 0 {
		return message.Message{Icon: roleIcon(key), After: label + "：没有在售的"}
	}
	m := v.head(roleIcon(key), label, fmt.Sprintf("：%d 个在售，%s（%s）", len(group), priceRange(group), v.age()))
	m.Pre = strings.Join(v.capped(group, msgMax, true), "\n")
	return m
}

// category lists one category by price; a long one unfiltered shows its
// sales, limited and new listings and asks for a filter.
func (v view) category(c category, filter string) message.Message {
	ss := v.filtered(v.in(c.key), filter)
	title := c.label
	if filter != "" {
		title += "「" + filter + "」"
	}
	if len(ss) == 0 {
		return message.Message{Icon: c.icon, After: title + "：没有在售的"}
	}
	m := v.head(c.icon, title, fmt.Sprintf("：%d 个在售，%s（%s）", len(ss), priceRange(ss), v.age()))
	details := c.key == "ship" && v.cat != nil
	if filter != "" || len(ss) <= longList {
		m.Pre = strings.Join(v.capped(ss, msgMax, details), "\n")
		return m
	}
	if c.key == "ship" && v.cat != nil {
		m.Pre = strings.Join(append([]string{"🧭 按用途"}, v.roleLines()...), "\n")
		m.Note = joinNote(m.Note, "💡 发 cb、tr… 看一类，sh <词> 筛选")
		return m
	}
	var picks, news []Ship
	for _, s := range ss {
		if s.ListPrice > s.Price || s.Limited {
			picks = append(picks, s)
		}
		if v.isNew(s) {
			news = append(news, s)
		}
	}
	var out []string
	budget := msgMax
	if len(picks) > 0 {
		out = append(out, fmt.Sprintf("🔥 打折 / 限量 %d 个", len(picks)))
		out = append(out, v.capped(bestDeals(picks), budget, false)...)
		budget -= min(len(picks), budget)
	}
	if len(news) > 0 {
		slices.SortFunc(news, func(a, b Ship) int { return b.FirstSeen.Compare(a.FirstSeen) })
		if budget == 0 {
			out = append(out, fmt.Sprintf("🆕 最近上架 %d 个（发 nw）", len(news)))
		} else {
			out = append(out, fmt.Sprintf("🆕 最近上架 %d 个", len(news)))
			out = append(out, v.capped(news, budget, false)...)
		}
	}
	m.Pre = strings.Join(out, "\n")
	m.Note = joinNote(m.Note, fmt.Sprintf("💡 共 %d 个，不全列；发 %s <词> 筛选", len(ss), c.code))
	return m
}

// bestDeals sorts by the share taken off, largest first.
func bestDeals(ss []Ship) []Ship {
	out := slices.Clone(ss)
	off := func(s Ship) float64 {
		if s.ListPrice <= 0 {
			return 0
		}
		return float64(s.ListPrice-s.Price) / float64(s.ListPrice)
	}
	slices.SortStableFunc(out, func(a, b Ship) int { return cmp.Compare(off(b), off(a)) })
	return out
}

// sale lists discounted listings by category, biggest discounts first.
func (v view) sale(only, filter string) message.Message {
	var out []string
	total, budget := 0, msgMax
	for _, c := range categories {
		if only != "" && c.key != only {
			continue
		}
		var ss []Ship
		for _, s := range v.filtered(v.in(c.key), filter) {
			if s.ListPrice > s.Price {
				ss = append(ss, s)
			}
		}
		if len(ss) == 0 {
			continue
		}
		total += len(ss)
		if budget == 0 {
			out = append(out, fmt.Sprintf("%s %s %d 个（发 dc %s）", c.icon, c.label, len(ss), c.code))
			continue
		}
		out = append(out, fmt.Sprintf("%s %s %d 个", c.icon, c.label, len(ss)))
		rows := v.capped(bestDeals(ss), budget, false)
		if len(ss) > budget && only == "" {
			rows[len(rows)-1] = fmt.Sprintf("  …还有 %d 个，发 dc %s", len(ss)-budget+1, c.code)
		}
		budget -= min(len(ss), budget)
		out = append(out, rows...)
	}
	if total == 0 {
		return message.Message{Icon: "🔥", After: "现在没有打折的"}
	}
	m := v.head("🔥", "打折", fmt.Sprintf("：%d 个（%s）", total, v.age()))
	m.Pre = strings.Join(out, "\n")
	return m
}

// recent lists what came in during the last two weeks, newest first.
func (v view) recent() message.Message {
	var ss []Ship
	for _, s := range v.listed {
		if v.isNew(s) {
			ss = append(ss, s)
		}
	}
	if len(ss) == 0 {
		return message.Message{Icon: "🆕", After: "最近两周没有新上架（从 " + v.watchedSince() + " 开始记录）"}
	}
	slices.SortFunc(ss, func(a, b Ship) int { return b.FirstSeen.Compare(a.FirstSeen) })
	m := v.head("🆕", "最近两周上架", fmt.Sprintf("：%d 个（%s）", len(ss), v.age()))
	var out []string
	budget := msgMax
	for _, c := range categories {
		var in []Ship
		for _, s := range ss {
			if s.Category == c.key {
				in = append(in, s)
			}
		}
		if len(in) == 0 {
			continue
		}
		out = append(out, fmt.Sprintf("%s %s %d 个", c.icon, c.label, len(in)))
		if budget > 0 {
			out = append(out, v.capped(in, budget, false)...)
			budget -= min(len(in), budget)
		}
	}
	m.Pre = strings.Join(out, "\n")
	return m
}

func (v view) watchedSince() string {
	var first time.Time
	for _, t := range v.since {
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	return first.UTC().Format("2006-01-02")
}

// capped is a table of at most limit rows, the last saying how many more.
func (v view) capped(ss []Ship, limit int, details bool) []string {
	if limit <= 0 {
		return nil
	}
	if len(ss) <= limit {
		return v.table(ss, details)
	}
	rows := v.table(ss[:limit-1], details)
	return append(rows, fmt.Sprintf("  …还有 %d 个", len(ss)-limit+1))
}

// table renders listings one per line. Everything before the name is ASCII
// and the name is the last aligned column: Element draws CJK text and
// emoji at widths that do not match the monospace grid, so they only
// follow the name. With details, the maker code and size come before it.
func (v view) table(ss []Ship, details bool) []string {
	if len(ss) == 0 {
		return nil
	}
	var rows [][]string
	for _, s := range ss {
		cols := []string{money(s.Price), flags(s.Item)}
		if details {
			h, _ := v.hull(s.Item)
			cols = append(cols, h.Maker, h.Size)
		}
		cols = append(cols, s.Name, v.note(s))
		rows = append(rows, cols)
	}
	n := len(rows[0])
	width := make([]int, n)
	for _, r := range rows {
		for i, c := range r {
			width[i] = max(width[i], human.Width(c))
		}
	}
	out := make([]string, len(rows))
	for j, r := range rows {
		var b strings.Builder
		b.WriteString(" ")
		for i, c := range r {
			if width[i] == 0 || i == n-1 && c == "" {
				continue
			}
			b.WriteString(" ")
			switch i {
			case n - 1:
				b.WriteString(c)
			case 0: // prices right-aligned
				b.WriteString(strings.Repeat(" ", width[i]-human.Width(c)) + c + " ")
			default:
				b.WriteString(human.Pad(c, width[i]) + " ")
			}
		}
		out[j] = strings.TrimRight(b.String(), " ")
	}
	return out
}

// flags is the edition in ASCII: insurance beyond the standard months, WB,
// LTD (limited stock), the discount.
func flags(it Item) string {
	var f []string
	if s := insShort(it.Insurance); s != "" {
		f = append(f, s)
	}
	if it.Warbond {
		f = append(f, "WB")
	}
	if it.Limited {
		f = append(f, "LTD")
	}
	if it.ListPrice > it.Price && it.ListPrice > 0 {
		f = append(f, fmt.Sprintf("-%d%%", (it.ListPrice-it.Price)*100/it.ListPrice))
	}
	return strings.Join(f, " ")
}

// insShort: "LTI" → "LTI", "10 年" → "10y"; months (the standard) → "".
func insShort(ins string) string {
	if ins == "LTI" {
		return ins
	}
	if n, ok := strings.CutSuffix(ins, " 年"); ok {
		return n + "y"
	}
	return ""
}

// isSpecial: a listing that is there for a while only, or worth more than
// the standard edition: limited, discounted, warbond, LTI or years of
// insurance.
func isSpecial(it Item) bool {
	return it.Limited || it.ListPrice > it.Price || it.Warbond || insShort(it.Insurance) != ""
}

// featured: what the overview's special editions show: special ships,
// game packages and packs (the categories that push), and anything limited.
func featured(it Item) bool {
	return it.Limited || categoryOf(it.Category).push && isSpecial(it)
}

// note is what follows the name in a table: stock, the price before a
// discount or of the standard edition, the lowest price seen, concept.
func (v view) note(s Ship) string {
	it := s.Item
	var parts []string
	if !it.Available {
		parts = append(parts, "⛔ 售罄")
	} else if it.Limited {
		parts = append(parts, "📦 库存"+level(it.Level))
	}
	if it.ListPrice > it.Price {
		parts = append(parts, "🏷️ 原价 "+money(it.ListPrice))
	}
	if std, ok := v.standard(it); ok {
		parts = append(parts, fmt.Sprintf("💰 标准版 %s，省 %s", money(std), money(std-it.Price)))
	}
	if s.Lowest > 0 && s.Lowest < it.Price {
		parts = append(parts, "📉 最低 "+money(s.Lowest))
	}
	if h, ok := v.hull(it); ok && !h.Flies() {
		parts = append(parts, "🚧 概念中")
	}
	return strings.Join(parts, " · ")
}

var yearsRe = regexp.MustCompile(`(?i)\s+-\s+\d+\s+years?$`)

// standard is the price of the standard edition a warbond is cheaper than:
// a listed, non-warbond edition of the same ship whose name is the
// warbond's without " - 2 Year". The Galaxy Freighter - 2 Year has none
// (the plain Galaxy is another pack), so it gets no comparison.
func (v view) standard(it Item) (int64, bool) {
	if !it.Warbond || it.Category != "ship" {
		return 0, false
	}
	base := yearsRe.ReplaceAllString(it.Name, "")
	for _, s := range v.listed {
		if s.ID != it.ID && s.Category == "ship" && s.ShipID == it.ShipID && !s.Warbond && s.Name == base &&
			insShort(s.Insurance) == "" && s.Price > it.Price {
			return s.Price, true
		}
	}
	return 0, false
}

// --- search ---

// search finds listings, listed or not, whose name (or ship, or maker) has
// every word of q, a table per category.
//
//	🔎 「galaxy」：13 个在售，1 个已下架
//	🚀 飞船 6 · Galaxy（RSI · 多用途 · Modular · 大型 · 6 人 · 货舱 64 SCU）
//	   $360  2y WB  Galaxy - 2 Year   💰 标准版 $400，省 $40
//	🔧 附加件 3
//	    $70         Galaxy - Cargo Module
//	💤 已下架：Galaxy Freighter - 2 Year（3 天前，$425）
func (v view) search(q string) message.Message {
	words := strings.Fields(norm(q))
	notFound := message.Message{Icon: "🔎", After: "没找到「" + q + "」，发 s 看总览，h 看全部指令"}
	if len(words) == 0 {
		return notFound
	}
	var listed, gone []Ship
	inStore := map[string]bool{}
	for _, s := range v.ships {
		if s.ShipID != "" {
			inStore[s.ShipID] = true
		}
		h, _ := v.hull(s.Item)
		if !matches(words, s.Name, h.Name, h.Maker, h.MakerName) {
			continue
		}
		if s.Listed {
			listed = append(listed, s)
		} else {
			gone = append(gone, s)
		}
	}
	slices.SortFunc(listed, byPrice)
	slices.SortFunc(gone, func(a, b Ship) int { return b.LastSeen.Compare(a.LastSeen) })
	var never []Hull // ships the store never had
	if v.cat != nil {
		for id, h := range v.cat.Ships {
			if !inStore[id] && matches(words, h.Name, h.Maker, h.MakerName) {
				never = append(never, h)
			}
		}
		slices.SortFunc(never, func(a, b Hull) int { return strings.Compare(a.Name, b.Name) })
	}
	if len(listed) == 0 && len(gone) == 0 && len(never) == 0 {
		return notFound
	}

	after := fmt.Sprintf("：%d 个在售", len(listed))
	if len(gone) > 0 {
		after += fmt.Sprintf("，%d 个已下架", len(gone))
	}
	if len(listed) == 0 && len(gone) == 0 {
		after = "：商店里没有"
	}
	m := v.head("🔎", "「"+q+"」", after)
	var out []string
	for _, c := range categories {
		var in []Ship
		for _, s := range listed {
			if s.Category == c.key {
				in = append(in, s)
			}
		}
		if len(in) == 0 {
			continue
		}
		head := fmt.Sprintf("%s %s %d", c.icon, c.label, len(in))
		if h, ok := v.oneHull(in); ok {
			head += " · " + h.Name + "（" + describe(h) + "）"
		}
		out = append(out, head)
		rows := v.table(in[:min(len(in), searchMax)], false)
		if len(in) > searchMax {
			rows[len(rows)-1] = fmt.Sprintf("  …还有 %d 个，发 %s %s", len(in)-searchMax+1, c.code, q)
		}
		out = append(out, rows...)
	}
	if len(gone) > 0 {
		var names []string
		for _, s := range gone[:min(len(gone), 5)] {
			names = append(names, fmt.Sprintf("%s（%s前，%s）", s.Name, human.Duration(v.now.Sub(s.LastSeen)), money(s.Price)))
		}
		line := "💤 已下架：" + strings.Join(names, "、")
		if len(gone) > 5 {
			line += fmt.Sprintf(" 等 %d 个", len(gone))
		}
		out = append(out, line)
	}
	switch {
	case len(never) > 0 && len(never) <= 3 && len(listed) == 0:
		for _, h := range never {
			out = append(out, "🚫 "+h.Name+"：不在商店（"+describe(h)+"）")
		}
	case len(never) > 0:
		var names []string
		for _, h := range never[:min(len(never), 8)] {
			names = append(names, h.Name)
		}
		line := "🚫 不在商店：" + strings.Join(names, "、")
		if len(never) > 8 {
			line += fmt.Sprintf(" 等 %d 艘", len(never))
		}
		out = append(out, line)
	}
	m.Pre = strings.Join(out, "\n")
	return m
}

// oneHull is the Ship Matrix entry shared by every listing, if they share one.
func (v view) oneHull(ss []Ship) (Hull, bool) {
	id := ss[0].ShipID
	for _, s := range ss {
		if s.ShipID != id {
			return Hull{}, false
		}
	}
	return v.hull(ss[0].Item)
}

func matches(words []string, texts ...string) bool {
	hay := " " + norm(strings.Join(texts, " ")) + " "
	for _, w := range words {
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}

// describe is a ship's Ship Matrix facts in one line.
func describe(h Hull) string {
	parts := []string{cmp.Or(h.Maker, h.MakerName), roleLabel(h.Role)}
	if h.Focus != "" {
		parts = append(parts, h.Focus)
	}
	if t, ok := sizeText[h.Size]; ok {
		parts = append(parts, t)
	}
	if c := crew(h); c != "" {
		parts = append(parts, c)
	}
	if h.Cargo > 0 {
		parts = append(parts, "货舱 "+strconv.FormatFloat(h.Cargo, 'f', -1, 64)+" SCU")
	}
	if !h.Flies() {
		parts = append(parts, "🚧 概念中")
	}
	return strings.Join(parts, " · ")
}

// fold drops the accents a ship name may carry, so "hyun" finds "Hyūn".
var fold = strings.NewReplacer(
	"ā", "a", "á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a",
	"ē", "e", "é", "e", "è", "e", "ê", "e", "ë", "e",
	"ī", "i", "í", "i", "ì", "i", "î", "i", "ï", "i",
	"ō", "o", "ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o",
	"ū", "u", "ú", "u", "ù", "u", "û", "u", "ü", "u",
	"ñ", "n", "ç", "c",
)

// norm lowercases, folds accents and turns everything but letters and
// digits into single spaces: "Galaxy - 2 Year" → "galaxy 2 year".
func norm(s string) string {
	s = fold.Replace(strings.ToLower(s))
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}
