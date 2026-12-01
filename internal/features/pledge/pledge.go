// Package pledge watches the public RSI pledge store (Star Citizen) and posts
// when something comes in, comes back, is restocked, runs low, sells out,
// changes price or leaves: ships, game packages and packs, and paints, gear
// and add-ons. It reads the same listing the store pages load, as a
// logged-out visitor, every half hour on the hour and the half hour.
//
// Ships, game packages and packs coming in, coming back and being
// restocked are pushed (m.text): they are what one waits for. Everything
// else is posted without a push. A read that changes many listings at once
// (a sale starting or ending) is one summary instead of a message per
// listing. A store that cannot be read is an alert (it recovers and reminds
// like any other).
//
// The rules that keep a bad read from looking like news come from Pledge
// Watch (github.com/DieLaughing/pledgewatch), whose store bot this module
// reimplements for Matrix: a listing must be missing two reads in a row
// before it is gone, and a read with far fewer listings than usual is a bad
// read unless it repeats.
package pledge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/htarkx/Matrix-Bot-Go/internal/bot"
	"github.com/htarkx/Matrix-Bot-Go/internal/config"
	"github.com/htarkx/Matrix-Bot-Go/internal/human"
	"github.com/htarkx/Matrix-Bot-Go/internal/message"
)

// Config is the module's JSON configuration.
type Config struct {
	// Interval between reads of the store (default 30m, at least 5m).
	// Reads fall on multiples of it from midnight UTC: 30m reads at :00
	// and :30.
	Interval config.Duration `json:"interval"`
	// Timeout per request (default 30s).
	Timeout config.Duration `json:"timeout"`
	// Endpoint overrides DefaultBase (tests).
	Endpoint string `json:"endpoint"`
}

const (
	// failsBeforeAlert: reads that must fail in a row before the store
	// counts as unreadable (about an hour at the default interval).
	failsBeforeAlert = 3
	// A slot's read is retried once, retryAfter after a failure; a slot
	// missed while the bot was down is read late only within lateRead.
	retryAfter = 5 * time.Minute
	lateRead   = 5 * time.Minute
	// tick is how often the job looks whether a slot is due.
	tick = time.Minute
	// bulk: a read with more changes than this is one summary message.
	bulk = 12
	// outboxMaxAge: a message Matrix could not take is retried with every
	// read until it is this old, then dropped as stale.
	outboxMaxAge = time.Hour
	outboxMax    = 100
	stateFile    = "pledge.json"
	stateVersion = 1
)

// state is what survives restarts.
type state struct {
	Version int              `json:"version"`
	Ships   map[string]*Ship `json:"ships"`
	// Since is when each category's first read became its baseline; a
	// category without one is read quietly once (no 400 "new" paints).
	Since   map[string]time.Time `json:"since,omitempty"`
	Short   *shortRead           `json:"short_read,omitempty"`
	Fails   int                  `json:"fails"`
	LastErr string               `json:"last_err,omitempty"`
	LastOK  time.Time            `json:"last_ok"`
	// Slot is the start of the last slot whose read succeeded; Tried is the
	// last attempt, Tries the attempts in the slot after Slot.
	Slot   time.Time `json:"slot,omitzero"`
	Tried  time.Time `json:"tried,omitzero"`
	Tries  int       `json:"tries,omitempty"`
	Outbox []queued  `json:"outbox,omitempty"`
}

// queued is a message waiting for Matrix to take it.
type queued struct {
	At   time.Time       `json:"at"`
	Push bool            `json:"push"`
	Msg  message.Message `json:"msg"`
}

func newState() *state {
	return &state{Version: stateVersion, Ships: map[string]*Ship{}, Since: map[string]time.Time{}}
}

// Module is the pledge module.
type Module struct {
	cfg        Config
	env        bot.Env
	store      *client
	path       string // state file, "" = memory only
	matrixPath string // Ship Matrix cache, "" = memory only
	logPath    string // price log, "" = none
	now        func() time.Time

	sending sync.Mutex // one flush at a time
	mu      sync.Mutex
	st      *state
	cat     *catalog // nil until the Ship Matrix was read
}

// New is the module factory.
func New(env bot.Env, raw json.RawMessage) (bot.Module, error) {
	return newWithClock(env, raw, time.Now)
}

func newWithClock(env bot.Env, raw json.RawMessage, now func() time.Time) (*Module, error) {
	var c Config
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return nil, err
		}
	}
	if c.Interval.Duration == 0 {
		c.Interval.Duration = 30 * time.Minute
	}
	if c.Interval.Duration < 5*time.Minute {
		return nil, fmt.Errorf("interval %v is under 5m: be gentle with RSI", c.Interval.Duration)
	}
	if c.Timeout.Duration == 0 {
		c.Timeout.Duration = 30 * time.Second
	}
	if c.Endpoint == "" {
		c.Endpoint = DefaultBase
	}
	m := &Module{
		cfg:   c,
		env:   env,
		store: &client{base: strings.TrimRight(c.Endpoint, "/"), http: &http.Client{Timeout: c.Timeout.Duration}},
		now:   now,
		st:    newState(),
	}
	if env.StateDir != "" {
		m.path = filepath.Join(env.StateDir, stateFile)
		st, err := load(m.path)
		if err != nil {
			// A broken file must not stop the watch: set it aside and start
			// over. The next read is a fresh baseline, so nothing is posted.
			aside := m.path + ".broken-" + now().UTC().Format("20060102T150405")
			env.Log.Error("pledge state unreadable; starting fresh", "err", err, "kept_as", aside)
			os.Rename(m.path, aside)
		} else {
			m.st = st
		}
		m.matrixPath = filepath.Join(env.StateDir, matrixFile)
		m.logPath = filepath.Join(env.StateDir, logFile)
		cat, err := loadCatalog(m.matrixPath)
		if err != nil {
			env.Log.Warn("pledge: Ship Matrix cache unreadable; reading it again", "err", err)
		}
		m.cat = cat
	}
	return m, nil
}

// Jobs reads the store every slot and the Ship Matrix once a day.
func (m *Module) Jobs() []bot.Job {
	return []bot.Job{
		{Name: "pledge", Every: tick, Delay: 5 * time.Second, Run: m.tick, SideEffects: true},
		{Name: "shipmatrix", Every: matrixCheck, Delay: 15 * time.Second, Run: m.refreshCatalog},
	}
}

// Checks raises the unreadable store.
func (m *Module) Checks() []bot.Check {
	return []bot.Check{{Name: "pledge", Run: func(context.Context) []bot.Finding {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.st.Fails < failsBeforeAlert {
			return nil
		}
		return []bot.Finding{{Key: "pledge:store", Subject: "RSI", What: "商店",
			Msg: fmt.Sprintf("连续 %d 次读不到（%s）", m.st.Fails, m.st.LastErr)}}
	}}}
}

// due says whether a read is due now: once per slot (on the hour and the
// half hour by default), retried once after a failure, and a slot missed
// while the bot was down only if it began within lateRead. A store never
// read is read at once.
func (m *Module) due(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.st
	if st.LastOK.IsZero() && st.Tried.IsZero() {
		return true
	}
	slot := now.Truncate(m.cfg.Interval.Duration)
	if !st.Slot.Before(slot) {
		return false // read this slot already
	}
	if st.Tried.Before(slot) { // first try in this slot
		return now.Sub(slot) < lateRead
	}
	return st.Tries < 2 && now.Sub(st.Tried) >= retryAfter
}

// tick runs every minute and reads the store when a slot is due.
func (m *Module) tick(ctx context.Context) error {
	if !m.due(m.now()) {
		return nil
	}
	return m.run(ctx)
}

// run is one read: fetch, compare, save, send.
func (m *Module) run(ctx context.Context) error {
	items, err := m.store.fetch(ctx, categories)
	if ctx.Err() != nil {
		return nil // shutting down
	}
	now := m.now()
	slot := now.Truncate(m.cfg.Interval.Duration)
	m.mu.Lock()
	if m.st.Tried.Before(slot) {
		m.st.Tries = 0
	}
	m.st.Tried = now
	m.st.Tries++
	var recs []logRec
	if m.logPath != "" && !logExists(m.logPath) {
		recs = m.snapshot(now) // the log starts with what the state knows
	}
	prevOK := m.st.LastOK
	var events []Event
	var fresh []string
	var changed []Item
	if err == nil {
		events, fresh, changed, err = m.st.observe(items, now)
	}
	if err != nil {
		m.st.Fails++
		m.st.LastErr = err.Error()
	} else {
		maxGap := m.cfg.Interval.Duration + m.cfg.Interval.Duration/2
		recs = append(recs, logRecords(now, prevOK, maxGap, changed, events, fresh)...)
		m.st.Fails, m.st.LastErr, m.st.LastOK, m.st.Slot = 0, "", now, slot
		m.st.Outbox = append(m.st.Outbox, m.messages(events, now)...)
		if msg, ok := m.welcome(fresh); ok {
			m.st.Outbox = append(m.st.Outbox, queued{At: now, Msg: msg})
		}
	}
	m.mu.Unlock()
	if err != nil {
		m.env.Log.Warn("pledge: store read failed", "err", err)
	}
	if m.logPath != "" {
		if lerr := appendLog(m.logPath, recs); lerr != nil {
			m.env.Log.Error("pledge: price log not written", "err", lerr)
		}
	}
	m.flush(ctx, now)
	if serr := m.save(); serr != nil {
		return serr
	}
	return nil
}

// snapshot is a log record for every listing the state holds as listed.
// Call with mu held.
func (m *Module) snapshot(now time.Time) []logRec {
	var out []logRec
	for _, id := range slices.Sorted(maps.Keys(m.st.Ships)) {
		if s := m.st.Ships[id]; s.Listed {
			it := s.Item
			it.ID = id
			out = append(out, logRec{T: now, K: "item", Why: []string{"snapshot"}, ID: id, LogItem: asLogItem(it)})
		}
	}
	return out
}

// welcome announces categories read for the first time, if any of them
// lists something. Call with mu held.
func (m *Module) welcome(cats []string) (message.Message, bool) {
	var parts []string
	for _, key := range cats {
		n := 0
		for _, s := range m.st.Ships {
			if s.Listed && s.Category == key {
				n++
			}
		}
		if c := categoryOf(key); n > 0 {
			parts = append(parts, fmt.Sprintf("%s %s %d", c.icon, c.label, n))
		}
	}
	if len(parts) == 0 {
		return message.Message{}, false
	}
	return message.Message{Icon: "👀", Title: "开始关注 RSI 商店",
		After: "：" + strings.Join(parts, " · ") + "，之后有变化会发到这里"}, true
}

// flush sends queued messages in order and keeps what Matrix did not take.
func (m *Module) flush(ctx context.Context, now time.Time) {
	m.sending.Lock()
	defer m.sending.Unlock()
	m.mu.Lock()
	out := m.st.Outbox
	m.mu.Unlock()
	var keep []queued
	for i, q := range out {
		if now.Sub(q.At) > outboxMaxAge {
			m.env.Log.Warn("pledge: dropping stale message", "text", q.Msg.Plain())
			continue
		}
		send := m.env.Post
		if q.Push {
			send = m.env.Push
		}
		if err := send(ctx, q.Msg); err != nil {
			m.env.Log.Warn("pledge: send failed, will retry", "err", err)
			keep = append(keep, out[i:]...) // keep order: stop at the first failure
			break
		}
	}
	if len(keep) > outboxMax {
		keep = keep[len(keep)-outboxMax:]
	}
	m.mu.Lock()
	// Messages added while sending (none today: one job) would follow.
	m.st.Outbox = append(keep, m.st.Outbox[len(out):]...)
	m.mu.Unlock()
}

func (m *Module) save() error {
	if m.path == "" {
		return nil
	}
	m.mu.Lock()
	raw, err := json.Marshal(m.st)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	return writeFile(m.path, raw)
}

// counts returns listed items and how many of them are limited. Call with mu held.
func (m *Module) counts() (listed, limited int) {
	for _, s := range m.st.Ships {
		if s.Listed {
			listed++
			if s.Limited {
				limited++
			}
		}
	}
	return listed, limited
}

// Summary is the dashboard line.
func (m *Module) Summary(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.st.LastOK.IsZero() && m.st.Fails == 0 {
		return []string{"商店  还没读过"}, nil
	}
	listed, limited := m.counts()
	special, sale := 0, 0
	for _, s := range m.st.Ships {
		if !s.Listed {
			continue
		}
		if s.ListPrice > s.Price {
			sale++
		}
		if featured(s.Item) {
			special++
		}
	}
	line := fmt.Sprintf("商店  %d 个在售 · 特别版 %d · 打折 %d · 限量 %d", listed, special, sale, limited)
	if !m.st.LastOK.IsZero() {
		line += " · " + human.Duration(m.now().Sub(m.st.LastOK)) + "前读过"
	}
	lines := []string{line}
	if m.st.Fails > 0 {
		lines = append(lines, fmt.Sprintf("      最近 %d 次读取失败：%s", m.st.Fails, m.st.LastErr))
	}
	return lines, nil
}

func load(path string) (*state, error) {
	s := newState()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, err
	}
	if s.Version != stateVersion {
		return nil, fmt.Errorf("state version %d, want %d", s.Version, stateVersion)
	}
	if s.Ships == nil {
		s.Ships = map[string]*Ship{}
	}
	if s.Since == nil {
		s.Since = map[string]time.Time{}
	}
	for id, sh := range s.Ships {
		if sh == nil {
			return nil, errors.New("null ship " + id)
		}
		sh.ID = id
		// v0.3.0 read ships only and had no categories: its listings are
		// ships, and its first read was their baseline.
		if sh.Category == "" {
			sh.Category = "ship"
			if t := s.Since["ship"]; t.IsZero() || sh.FirstSeen.Before(t) {
				s.Since["ship"] = sh.FirstSeen
			}
		}
	}
	return s, nil
}

// writeFile writes atomically: a crash leaves the old file or the new one.
func writeFile(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pledge-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// --- messages ---

var kindText = map[Kind]struct {
	icon, label string
	push        bool
}{
	KindNew:     {"🆕", "上架", true},
	KindBack:    {"🔁", "重新上架", true},
	KindRestock: {"🟢", "补货", true},
	KindLow:     {"🟠", "库存变少", false},
	KindSoldOut: {"🔴", "售罄", false},
	KindPrice:   {"💲", "改价", false},
	KindGone:    {"⚫", "下架", false},
}

var kindOrder = []Kind{KindNew, KindBack, KindRestock, KindPrice, KindLow, KindSoldOut, KindGone}

var levelText = map[string]string{"high": "充足", "medium": "中等", "low": "偏少", "none": "无"}

// pushed: the event is news to be notified of (new, back or restocked, in
// a category that pushes).
func pushed(e Event) bool { return kindText[e.Kind].push && categoryOf(e.Item.Category).push }

// messages turns a read's events into queued messages.
func (m *Module) messages(events []Event, now time.Time) []queued {
	if len(events) == 0 {
		return nil
	}
	if len(events) > bulk {
		msg, push := lineup(events)
		return []queued{{At: now, Push: push, Msg: msg}}
	}
	out := make([]queued, 0, len(events))
	for _, e := range events {
		out = append(out, queued{At: now, Push: pushed(e), Msg: eventMessage(e, now)})
	}
	return out
}

// eventMessage renders one change:
//
//	🆕 Idris-P Warbond Edition 上架
//	$1,650（原价 $1,750）· 限量，库存充足 · warbond · LTI
//	https://robertsspaceindustries.com/en/pledge/…
func eventMessage(e Event, now time.Time) message.Message {
	k := kindText[e.Kind]
	it := e.Item
	m := message.Message{Icon: k.icon, Title: it.Name, After: " " + k.label}
	if c := categoryOf(it.Category); c.key != "ship" {
		m.After += " · " + c.icon + " " + c.label
	}
	var lines []string
	switch e.Kind {
	case KindPrice:
		pct := float64(it.Price-e.WasPrice) / float64(e.WasPrice) * 100
		lines = append(lines, fmt.Sprintf("%s → %s（%+.0f%%）", money(e.WasPrice), money(it.Price), pct))
	case KindLow:
		lines = append(lines, "库存："+level(e.WasLevel)+" → "+level(it.Level))
	case KindBack:
		if !e.LastSeen.IsZero() {
			lines = append(lines, "上次在售："+human.Duration(now.Sub(e.LastSeen))+"前（"+e.LastSeen.UTC().Format("2006-01-02")+"）")
		}
	}
	lines = append(lines, facts(it, e.Kind))
	if it.URL != "" {
		lines = append(lines, it.URL)
	}
	m.Lines = lines
	return m
}

// facts is the listing's price, stock, edition and insurance on one line.
func facts(it Item, k Kind) string {
	var parts []string
	if k != KindPrice {
		p := money(it.Price)
		if it.ListPrice > it.Price {
			p += "（原价 " + money(it.ListPrice) + "）"
		}
		parts = append(parts, p)
	}
	if it.Limited {
		if k == KindSoldOut || k == KindGone {
			parts = append(parts, "限量")
		} else {
			parts = append(parts, "限量，库存"+level(it.Level))
		}
	}
	if it.Warbond {
		parts = append(parts, "warbond")
	}
	if it.Insurance != "" {
		ins := it.Insurance
		if ins != "LTI" {
			ins += "保险"
		}
		parts = append(parts, ins)
	}
	return strings.Join(parts, " · ")
}

// lineup is one message for many changes, names grouped by kind. It pushes
// when anything it would push alone is among them.
func lineup(events []Event) (message.Message, bool) {
	groups := map[Kind][]string{}
	push := false
	for _, e := range events {
		if !slices.Contains(groups[e.Kind], e.Item.Name) {
			groups[e.Kind] = append(groups[e.Kind], e.Item.Name)
		}
		push = push || pushed(e)
	}
	m := message.Message{Icon: "📋", Title: "商店大幅变动", After: fmt.Sprintf("（%d 项）", len(events))}
	for _, k := range kindOrder {
		names := groups[k]
		if len(names) == 0 {
			continue
		}
		const show = 40
		line := fmt.Sprintf("%s %d：%s", kindText[k].label, len(names), strings.Join(names[:min(show, len(names))], "、"))
		if len(names) > show {
			line += fmt.Sprintf(" 等 %d 个", len(names))
		}
		m.Lines = append(m.Lines, line)
	}
	m.Note = "一次变动太多，合并成一条"
	return m, push
}

func level(l string) string {
	if t, ok := levelText[l]; ok {
		return t
	}
	if l == "" {
		return "未知"
	}
	return l
}

// money formats cents: $60, $64.86, $1,500.
func money(cents int64) string {
	neg := cents < 0
	if neg {
		cents = -cents
	}
	whole := fmt.Sprint(cents / 100)
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	s := "$" + whole
	if c := cents % 100; c != 0 {
		s += fmt.Sprintf(".%02d", c)
	}
	if neg {
		s = "-" + s
	}
	return s
}
