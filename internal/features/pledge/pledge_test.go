package pledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htarkx/Matrix-Bot-Go/internal/bot"
	"github.com/htarkx/Matrix-Bot-Go/internal/message"
)

// fakeStore serves /graphql from a list of resources, pageSize per page.
type fakeStore struct {
	mu        sync.Mutex
	resources []map[string]any            // ships (product 72)
	others    map[string][]map[string]any // other products
	status    int                         // non-200: answer that
	errors    string                      // GraphQL error message
	needToken bool                        // refuse requests without x-rsi-token
	matrix    string                      // the Ship Matrix answer
	requests  []string
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if r.URL.Path == "/en/pledge/ships" {
		http.SetCookie(w, &http.Cookie{Name: "Rsi-Token", Value: "guest", Path: "/"})
		io.WriteString(w, "<html></html>")
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	if r.URL.Path == "/ship-matrix/index" && r.Method == http.MethodGet {
		io.WriteString(w, f.matrix)
		return
	}
	if r.URL.Path != "/graphql" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	if f.errors != "" || (f.needToken && r.Header.Get("x-rsi-token") != "guest") {
		msg := f.errors
		if msg == "" {
			msg = "token required"
		}
		fmt.Fprintf(w, `[{"errors":[{"message":%q}]}]`, msg)
		return
	}
	var body []struct {
		Variables struct {
			Query struct {
				Skus  struct{ Products []string } `json:"skus"`
				Limit int                         `json:"limit"`
				Page  int                         `json:"page"`
			} `json:"query"`
		} `json:"variables"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	var replies []any
	for _, op := range body {
		q := op.Variables.Query
		if len(q.Skus.Products) != 1 {
			http.Error(w, "bad products", 400)
			return
		}
		res := f.others[q.Skus.Products[0]]
		if q.Skus.Products[0] == "72" {
			res = f.resources
		}
		from := min((q.Page-1)*q.Limit, len(res))
		to := min(from+q.Limit, len(res))
		replies = append(replies, map[string]any{"data": map[string]any{"store": map[string]any{
			"listing": map[string]any{"resources": res[from:to], "totalCount": len(res)}}}})
	}
	json.NewEncoder(w).Encode(replies)
}

func (f *fakeStore) set(res []map[string]any) {
	f.mu.Lock()
	f.resources = res
	f.mu.Unlock()
}

// ships builds n plain listings, ids s0..s(n-1), $100 each.
func ships(n int) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		out[i] = ship(fmt.Sprintf("s%d", i), fmt.Sprintf("Ship %d", i), 10000)
	}
	return out
}

func ship(id, name string, cents int64) map[string]any {
	return map[string]any{
		"id": id, "name": name, "url": "/pledge/Standalone-Ships/" + id,
		"price":     map[string]any{"amount": cents, "discounted": nil},
		"stock":     map[string]any{"available": true, "level": "high", "unlimited": true},
		"isWarbond": false,
		"gameItems": []any{map[string]any{"name": name, "kind": "SHIP"},
			map[string]any{"name": "6 Month Insurance", "kind": "INSURANCE"}},
	}
}

type sent struct {
	push bool
	msg  message.Message
}

type harness struct {
	t     *testing.T
	store *fakeStore
	m     *Module
	now   time.Time
	sent  []sent
	fail  bool // Post/Push return an error
}

func newHarness(t *testing.T, dir string) *harness {
	t.Helper()
	h := &harness{t: t, store: &fakeStore{}, now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(h.store)
	t.Cleanup(srv.Close)
	deliver := func(push bool) func(context.Context, message.Message) error {
		return func(_ context.Context, m message.Message) error {
			if h.fail {
				return errors.New("matrix down")
			}
			h.sent = append(h.sent, sent{push, m})
			return nil
		}
	}
	env := bot.Env{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), StateDir: dir,
		Post: deliver(false), Push: deliver(true)}
	m, err := newWithClock(env, json.RawMessage(`{"endpoint":"`+srv.URL+`"}`), func() time.Time { return h.now })
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	return h
}

// read runs one store read, 5 minutes after the last, and returns what it sent.
func (h *harness) read() []sent {
	h.t.Helper()
	h.now = h.now.Add(5 * time.Minute)
	before := len(h.sent)
	if err := h.m.run(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	return h.sent[before:]
}

func titles(ss []sent) string {
	var out []string
	for _, s := range ss {
		p := ""
		if s.push {
			p = "!"
		}
		out = append(out, p+s.msg.Icon+s.msg.Title+s.msg.After)
	}
	return strings.Join(out, " | ")
}

func TestChanges(t *testing.T) {
	h := newHarness(t, "")
	res := ships(25)
	h.store.set(res)
	if got := titles(h.read()); got != "👀开始关注 RSI 商店：🚀 飞船 25，之后有变化会发到这里" {
		t.Fatalf("baseline: %q", got)
	}
	if got := h.read(); len(got) != 0 {
		t.Fatalf("no change: %q", titles(got))
	}

	// Price drop, sold out, a new limited warbond with LTI, one missing.
	res = ships(25)
	res[0]["price"] = map[string]any{"amount": 10000, "discounted": 9000}
	res[1]["stock"] = map[string]any{"available": false, "level": "none", "unlimited": true}
	nw := ship("new1", "Idris-P Warbond Edition", 165000)
	nw["isWarbond"] = true
	nw["stock"] = map[string]any{"available": true, "level": "high", "unlimited": false}
	nw["gameItems"] = []any{map[string]any{"name": "Lifetime Insurance", "kind": "INSURANCE"}}
	res = append(res[:24], nw) // s24 missing
	h.store.set(res)
	got := h.read()
	want := "💲Ship 0 改价 | 🔴Ship 1 售罄 | !🆕Idris-P Warbond Edition 上架"
	if titles(got) != want {
		t.Fatalf("changes:\n got %q\nwant %q", titles(got), want)
	}
	if l := got[0].msg.Lines; l[0] != "$100 → $90（-10%）" || l[1] != "6 个月保险" {
		t.Errorf("price lines %q", l)
	}
	if l := got[2].msg.Lines; l[0] != "$1,650 · 限量，库存充足 · warbond · LTI" ||
		!strings.HasSuffix(l[1], "/en/pledge/Standalone-Ships/new1") {
		t.Errorf("new lines %q", l)
	}

	// s24 missing a second time: gone. Ship 1 restocked. The warbond runs low.
	res[1]["stock"] = map[string]any{"available": true, "level": "high", "unlimited": true}
	res[24]["stock"] = map[string]any{"available": true, "level": "low", "unlimited": false}
	h.store.set(res)
	got = h.read()
	if want := "!🟢Ship 1 补货 | 🟠Idris-P Warbond Edition 库存变少 | ⚫Ship 24 下架"; titles(got) != want {
		t.Fatalf("second:\n got %q\nwant %q", titles(got), want)
	}
	if got[1].msg.Lines[0] != "库存：充足 → 偏少" {
		t.Errorf("low line %q", got[1].msg.Lines[0])
	}

	// s24 comes back two hours later.
	h.now = h.now.Add(2 * time.Hour)
	h.store.set(append(res, ship("s24", "Ship 24", 10000)))
	got = h.read()
	if titles(got) != "!🔁Ship 24 重新上架" || got[0].msg.Lines[0] != "上次在售：2 小时 15 分前（2026-12-01）" {
		t.Fatalf("back: %q %q", titles(got), got[0].msg.Lines)
	}
	if s := h.m.st.Ships["s0"]; s.Lowest != 9000 {
		t.Errorf("lowest %d", s.Lowest)
	}
}

// One odd read missing a listing is not "gone"; a bad short read is a
// failure, but the same short list three times is taken as real.
func TestBadReads(t *testing.T) {
	h := newHarness(t, "")
	h.store.set(ships(60))
	h.read()

	h.store.set(ships(59))
	if got := h.read(); len(got) != 0 {
		t.Fatalf("one miss posted %q", titles(got))
	}
	h.store.set(ships(60))
	if got := h.read(); len(got) != 0 {
		t.Fatalf("back after one miss posted %q", titles(got))
	}

	// A sale ends: 60 → 25 listings.
	h.store.set(ships(25))
	for i := 1; i <= 2; i++ {
		if got := h.read(); len(got) != 0 {
			t.Fatalf("short read %d posted %q", i, titles(got))
		}
		if h.m.st.Fails != i {
			t.Fatalf("fails %d after short read %d", h.m.st.Fails, i)
		}
	}
	// The third read is trusted; the listings it lacks count one miss, so
	// they are gone with the fourth.
	if got := h.read(); len(got) != 0 || h.m.st.Fails != 0 {
		t.Fatalf("third short read: %q, fails %d", titles(got), h.m.st.Fails)
	}
	got := h.read()
	if len(got) != 1 || got[0].msg.Title != "商店大幅变动" || got[0].push {
		t.Fatalf("fourth short read: %q", titles(got))
	}
	if !strings.HasPrefix(got[0].msg.Lines[0], "下架 35：Ship 25、Ship 26") {
		t.Errorf("lineup line %q", got[0].msg.Lines[0])
	}
	if h.m.st.Fails != 0 {
		t.Errorf("fails %d after a trusted read", h.m.st.Fails)
	}

	// An empty store is never trusted.
	h.store.set(nil)
	for range 4 {
		if got := h.read(); len(got) != 0 {
			t.Fatalf("empty store posted %q", titles(got))
		}
	}
}

func TestStoreUnreadable(t *testing.T) {
	h := newHarness(t, "")
	h.store.set(ships(30))
	h.read()
	h.store.status = 502
	for i := 1; i <= 3; i++ {
		h.read()
		f := h.m.Checks()[0].Run(context.Background())
		if (len(f) > 0) != (i >= failsBeforeAlert) {
			t.Fatalf("after %d failures: findings %v", i, f)
		}
	}
	f := h.m.Checks()[0].Run(context.Background())
	if f[0].Key != "pledge:store" || f[0].Subject != "RSI" || f[0].Msg != "连续 3 次读不到（HTTP 502）" {
		t.Errorf("finding %+v", f[0])
	}
	lines, _ := h.m.Summary(context.Background())
	if len(lines) != 2 || !strings.Contains(lines[1], "最近 3 次读取失败") {
		t.Errorf("summary %q", lines)
	}
	h.store.status = 0
	h.read()
	if f := h.m.Checks()[0].Run(context.Background()); len(f) != 0 {
		t.Errorf("still failing after recovery: %v", f)
	}
}

// A refused read is retried once with a guest token, which is kept.
func TestGuestToken(t *testing.T) {
	h := newHarness(t, "")
	h.store.set(ships(30))
	h.store.needToken = true
	h.read()
	if h.m.st.Fails != 0 || h.m.store.token != "guest" {
		t.Fatalf("fails %d, token %q", h.m.st.Fails, h.m.store.token)
	}
	h.store.requests = nil
	h.read()
	if got := strings.Join(h.store.requests, ","); got != "POST /graphql" {
		t.Errorf("with a kept token: %s", got)
	}
}

func TestPaging(t *testing.T) {
	h := newHarness(t, "")
	h.store.set(ships(250))
	h.read()
	// One request for every category's first page, one for the rest.
	if n, _ := h.m.counts(); n != 250 || len(h.store.requests) != 2 {
		t.Errorf("listed %d in %d requests", n, len(h.store.requests))
	}
}

// Messages Matrix does not take wait in the state file, in order, and are
// dropped after an hour.
func TestOutboxAndState(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, dir)
	res := ships(30)
	h.store.set(res)
	h.read()
	h.fail = true
	h.store.set(append(res, ship("a", "A", 100)))
	h.read()
	if len(h.m.st.Outbox) != 1 {
		t.Fatalf("outbox %d", len(h.m.st.Outbox))
	}

	// Restart: the queue and the listings survive.
	h2 := newHarness(t, dir)
	h2.store.set(append(res, ship("a", "A", 100), ship("b", "B", 100)))
	h2.now = h.now
	got := h2.read()
	if titles(got) != "!🆕A 上架 | !🆕B 上架" {
		t.Fatalf("after restart: %q", titles(got))
	}
	if s := h2.m.st.Ships["a"]; s.ID != "a" || s.Name != "A" {
		t.Errorf("reloaded ship %+v", s)
	}

	h2.fail = true
	h2.store.set(append(res, ship("a", "A", 50), ship("b", "B", 100)))
	h2.read()
	h2.now = h2.now.Add(2 * time.Hour)
	h2.fail = false
	h2.read()
	if len(h2.m.st.Outbox) != 0 || len(h2.sent) != 2 {
		t.Errorf("stale message: outbox %d, sent %d", len(h2.m.st.Outbox), len(h2.sent))
	}
}

func TestBrokenStateSetAside(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, stateFile), []byte("{nope"), 0o600)
	h := newHarness(t, dir)
	h.store.set(ships(30))
	if got := titles(h.read()); !strings.HasPrefix(got, "👀") {
		t.Errorf("fresh start: %q", got)
	}
	m, _ := filepath.Glob(filepath.Join(dir, stateFile+".broken-*"))
	if len(m) != 1 {
		t.Errorf("set aside: %v", m)
	}
}

func TestConfig(t *testing.T) {
	env := bot.Env{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if _, err := New(env, json.RawMessage(`{"interval":"30s"}`)); err == nil {
		t.Error("30s interval accepted")
	}
	if _, err := New(env, json.RawMessage(`{"bogus":1}`)); err == nil {
		t.Error("unknown field accepted")
	}
	m, err := New(env, nil)
	if err != nil || m.(*Module).cfg.Interval.Duration != 30*time.Minute {
		t.Errorf("defaults: %v", err)
	}
}

func TestFormat(t *testing.T) {
	for in, want := range map[int64]string{6000: "$60", 6486: "$64.86", 165000: "$1,650", 123456789: "$1,234,567.89", -500: "-$5"} {
		if got := money(in); got != want {
			t.Errorf("money(%d) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"Lifetime Insurance": "LTI", "120 Month Insurance": "10 年",
		"6 Month Insurance": "6 个月", "3 Month Insurance": "3 个月", "Odd Insurance": "Odd"} {
		if got := insurance(in); got != want {
			t.Errorf("insurance(%q) = %q, want %q", in, got, want)
		}
	}
}
