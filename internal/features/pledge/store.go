package pledge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// DefaultBase is the RSI website; Config.Endpoint overrides it in tests.
const DefaultBase = "https://robertsspaceindustries.com"

// userAgent says who is asking and how often, as a well-behaved poller should.
const userAgent = "Matrix-Bot-Go pledge (store change notices; one request every few minutes; +https://github.com/htarkx/Matrix-Bot-Go)"

// category is a store category this module reads. Products are the store's
// ids for them (its pages' "productsId"; found by asking /graphql for each
// id, 2026-12-01). Left out: upgrades (a separate store), gift cards,
// subscriptions, physical merchandise and the long-dead Voyager Direct and
// Electronic Access items.
type category struct {
	key, product, label, icon string
	// push: new, back and restocked listings of this category are pushed;
	// the others are posted without a notification.
	push  bool
	words []string // what the store query accepts for it
}

var categories = []category{
	{"ship", "72", "飞船", "🚀", true, []string{"飞船", "船", "ship", "ships"}},
	{"package", "45", "游戏包", "🎮", true, []string{"游戏包", "package", "packages"}},
	{"pack", "270", "套装", "🎁", true, []string{"套装", "pack", "packs"}},
	{"paint", "268", "涂装", "🎨", false, []string{"涂装", "paint", "paints"}},
	{"gear", "289", "装备", "🪖", false, []string{"装备", "武器", "护甲", "gear", "weapon", "weapons", "armor"}},
	{"addon", "3", "附加件", "🔧", false, []string{"附加件", "附加", "模块", "addon", "addons", "add-ons", "module"}},
}

func categoryOf(key string) category {
	for _, c := range categories {
		if c.key == key {
			return c
		}
	}
	return category{key: key, label: key, icon: "❔"}
}

// listingQuery is the query the store page itself sends to /graphql. The
// listing answers without login; the stock and price fields are TyItem's,
// the edition fields TySku's. A pack's ship carries its Ship Matrix id.
const listingQuery = `query GetBrowseListingQuery($query: SearchQuery) {
  store(browse: true) {
    listing: search(query: $query) {
      resources {
        id name url
        ... on TyItem { price { amount discounted } stock { available level unlimited } }
        ... on TySku { isWarbond gameItems { name kind ... on ShipGameItem { shipId } } }
      }
      totalCount
    }
  }
}`

const (
	pageSize = 100     // the most the store gives per page
	maxPages = 20      // per category: 2000 items, far more than it lists
	maxBatch = 20      // operations per request
	maxBody  = 8 << 20 // one page is ~30 KB uncompressed
)

// Item is one store listing: a ship edition (standard, warbond, 10 Year…),
// a game package, a paint, a piece of gear…
type Item struct {
	ID string `json:"-"` // the key of state.Ships
	// Category is a categories key; "" in state written before v0.4.0,
	// which held ships only (load fills it in).
	Category string `json:"category,omitempty"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	// Price is what a buyer pays now (the discounted price when there is
	// one), ListPrice the price before a discount; cents of the store's
	// currency. RSI picks prices by the caller's IP: from an EU server they
	// are US dollars before tax; from Switzerland they include VAT.
	Price     int64  `json:"price"`
	ListPrice int64  `json:"list_price"`
	Available bool   `json:"available"` // false: listed but sold out
	Limited   bool   `json:"limited"`   // stock is counted (limited sale), not unlimited
	Level     string `json:"level"`     // stock level: high, medium?, low, none
	Warbond   bool   `json:"warbond"`
	Insurance string `json:"insurance"` // "LTI", "10 年", "6 个月"; "" when the pack lists none
	// ShipID is the Ship Matrix id of the pack's ship; "" when the pack
	// holds no ship or several (and in state written before v0.4.0).
	ShipID string `json:"ship_id,omitempty"`
}

// client reads the store listing. RSI answers it without any token today;
// should that change, the store page hands out a guest Rsi-Token cookie that
// the endpoint takes as x-rsi-token, so a refused read is retried once with
// one, and the token is kept for later reads.
type client struct {
	base  string
	http  *http.Client
	token string // "" until a read needed one
}

// fetch returns every item listed in categories.
func (c *client) fetch(ctx context.Context, cats []category) ([]Item, error) {
	items, err := c.listing(ctx, cats)
	if err == nil {
		return items, nil
	}
	var refused *refusedError
	if !errors.As(err, &refused) {
		return nil, err
	}
	tok, terr := c.guestToken(ctx)
	if terr != nil {
		return nil, fmt.Errorf("%w (guest token: %v)", err, terr)
	}
	c.token = tok
	return c.listing(ctx, cats)
}

// refusedError is an answer that a token might fix: an HTTP 4xx or a
// GraphQL error.
type refusedError struct{ msg string }

func (e *refusedError) Error() string { return e.msg }

// op is one page of one category; a request carries several (GraphQL
// batching: the body is a list of operations, the answer a list of replies).
type op struct {
	cat  category
	page int
}

// listing reads the first page of every category in one request, then the
// remaining pages (paints: 406 listings, 5 pages) in another.
func (c *client) listing(ctx context.Context, cats []category) ([]Item, error) {
	var first []op
	for _, cat := range cats {
		first = append(first, op{cat, 1})
	}
	pages, err := c.batch(ctx, first)
	if err != nil {
		return nil, err
	}
	var more []op
	for i, p := range pages {
		n := (p.total + pageSize - 1) / pageSize
		if n > maxPages {
			return nil, fmt.Errorf("%s: more than %d pages", first[i].cat.label, maxPages)
		}
		for page := 2; page <= n && len(p.resources) > 0; page++ {
			more = append(more, op{first[i].cat, page})
		}
	}
	if len(more) > 0 {
		rest, err := c.batch(ctx, more)
		if err != nil {
			return nil, err
		}
		pages = append(pages, rest...)
		first = append(first, more...)
	}
	var items []Item
	for i, p := range pages {
		for _, r := range p.resources {
			it := r.item(c.base)
			it.Category = first[i].cat.key
			items = append(items, it)
		}
	}
	return items, nil
}

type page struct {
	resources []resource
	total     int
}

// batch sends ops in requests of at most maxBatch operations.
func (c *client) batch(ctx context.Context, ops []op) ([]page, error) {
	var out []page
	for len(ops) > 0 {
		n := min(len(ops), maxBatch)
		res, err := c.request(ctx, ops[:n])
		if err != nil {
			return nil, err
		}
		out = append(out, res...)
		ops = ops[n:]
	}
	return out, nil
}

type resource struct {
	ID    json.RawMessage `json:"id"` // a string today; accept a number too
	Name  string          `json:"name"`
	URL   string          `json:"url"`
	Price *struct {
		Amount     *int64 `json:"amount"`
		Discounted *int64 `json:"discounted"`
	} `json:"price"`
	Stock *struct {
		Available *bool  `json:"available"`
		Level     string `json:"level"`
		Unlimited *bool  `json:"unlimited"`
	} `json:"stock"`
	IsWarbond bool `json:"isWarbond"`
	GameItems []struct {
		Name   string          `json:"name"`
		Kind   string          `json:"kind"`
		ShipID json.RawMessage `json:"shipId"` // a number today
	} `json:"gameItems"`
}

func (c *client) request(ctx context.Context, ops []op) ([]page, error) {
	var batch []any
	for _, o := range ops {
		batch = append(batch, map[string]any{
			"operationName": "GetBrowseListingQuery",
			"query":         listingQuery,
			"variables": map[string]any{"query": map[string]any{
				"skus": map[string]any{"products": []string{o.cat.product}}, "limit": pageSize, "page": o.page,
			}},
		})
	}
	body, _ := json.Marshal(batch)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if c.token != "" {
		req.Header.Set("x-rsi-token", c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return nil, &refusedError{fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var replies []struct {
		Data *struct {
			Store struct {
				Listing struct {
					Resources  []resource `json:"resources"`
					TotalCount int        `json:"totalCount"`
				} `json:"listing"`
			} `json:"store"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &replies); err != nil {
		return nil, fmt.Errorf("unexpected answer: %w", err)
	}
	// An error anywhere is a refusal, also when it is the only reply to a
	// batch.
	for _, r := range replies {
		if len(r.Errors) > 0 {
			msgs := make([]string, len(r.Errors))
			for j, e := range r.Errors {
				msgs[j] = e.Message
			}
			return nil, &refusedError{"store said: " + strings.Join(msgs, "; ")}
		}
	}
	if len(replies) != len(ops) {
		return nil, fmt.Errorf("unexpected answer: %d replies to %d queries", len(replies), len(ops))
	}
	out := make([]page, len(ops))
	for i, r := range replies {
		if r.Data == nil {
			return nil, errors.New("unexpected answer: no data")
		}
		l := r.Data.Store.Listing
		out[i] = page{l.Resources, l.TotalCount}
	}
	return out, nil
}

// guestToken loads the store page for the Rsi-Token cookie it sets.
func (c *client) guestToken(ctx context.Context) (string, error) {
	jar, _ := cookiejar.New(nil)
	hc := *c.http
	hc.Jar = jar
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/en/pledge/ships", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	for _, ck := range jar.Cookies(req.URL) {
		if ck.Name == "Rsi-Token" && ck.Value != "" {
			return ck.Value, nil
		}
	}
	return "", fmt.Errorf("store page (HTTP %d) set no Rsi-Token cookie", resp.StatusCode)
}

func (r resource) item(base string) Item {
	it := Item{
		ID:        strings.Trim(string(r.ID), `"`),
		Name:      quotes.Replace(strings.Join(strings.Fields(r.Name), " ")),
		URL:       r.URL,
		Available: true,
		Warbond:   r.IsWarbond,
	}
	if strings.HasPrefix(it.URL, "/") && !strings.HasPrefix(it.URL, "//") {
		it.URL = base + "/en" + it.URL
	}
	if p := r.Price; p != nil {
		if p.Amount != nil {
			it.ListPrice = *p.Amount
			it.Price = *p.Amount
		}
		if p.Discounted != nil && *p.Discounted > 0 {
			it.Price = *p.Discounted
		}
	}
	if s := r.Stock; s != nil {
		if s.Available != nil {
			it.Available = *s.Available
		}
		it.Limited = s.Unlimited != nil && !*s.Unlimited
		it.Level = s.Level
	}
	var shipIDs []string
	for _, g := range r.GameItems {
		if g.Kind == "INSURANCE" && g.Name != "" && it.Insurance == "" {
			it.Insurance = insurance(g.Name)
		}
		if id := strings.Trim(string(g.ShipID), `"`); id != "" && id != "null" && !slices.Contains(shipIDs, id) {
			shipIDs = append(shipIDs, id)
		}
	}
	if len(shipIDs) == 1 {
		it.ShipID = shipIDs[0]
	}
	return it
}

// quotes: curly quotes ("‘Starchaser’ Armor") are drawn wide by some chat
// fonts and would shift the columns after a name.
var quotes = strings.NewReplacer("‘", "'", "’", "'", "“", `"`, "”", `"`)

var monthsRe = regexp.MustCompile(`(\d+)\s*month`)

// insurance shortens the pack's insurance item: "Lifetime Insurance" → "LTI",
// "120 Month Insurance" → "10 年", "6 Month Insurance" → "6 个月".
func insurance(name string) string {
	t := strings.ToLower(name)
	if strings.Contains(t, "lifetime") {
		return "LTI"
	}
	if m := monthsRe.FindStringSubmatch(t); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n >= 24 && n%12 == 0 {
			return strconv.Itoa(n/12) + " 年"
		}
		return strconv.Itoa(n) + " 个月"
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(name), "Insurance"))
}
