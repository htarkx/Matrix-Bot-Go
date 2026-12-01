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
	"strconv"
	"strings"
)

// DefaultBase is the RSI website; Config.Endpoint overrides it in tests.
const DefaultBase = "https://robertsspaceindustries.com"

// userAgent says who is asking and how often, as a well-behaved poller should.
const userAgent = "Matrix-Bot-Go pledge (store change notices; one request every few minutes; +https://github.com/htarkx/Matrix-Bot-Go)"

// product 72 is the store's "Standalone Ships" category.
const product = "72"

// listingQuery is the query the store page itself sends to /graphql. The
// listing answers without login; the stock and price fields are TyItem's,
// the edition fields TySku's.
const listingQuery = `query GetBrowseListingQuery($query: SearchQuery) {
  store(browse: true) {
    listing: search(query: $query) {
      resources {
        id name url
        ... on TyItem { price { amount discounted } stock { available level unlimited } }
        ... on TySku { isWarbond gameItems { name kind } }
      }
      totalCount
    }
  }
}`

const (
	pageSize = 100
	maxPages = 20      // 2000 items: far more than the store ever lists
	maxBody  = 8 << 20 // one page is ~30 KB uncompressed
)

// Item is one store listing: a ship edition (standard, warbond, 10 Year…).
type Item struct {
	ID   string `json:"-"` // the key of state.Ships
	Name string `json:"name"`
	URL  string `json:"url"`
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

// fetch returns every item listed in the Standalone Ships category.
func (c *client) fetch(ctx context.Context) ([]Item, error) {
	items, err := c.listing(ctx)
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
	return c.listing(ctx)
}

// refusedError is an answer that a token might fix: an HTTP 4xx or a
// GraphQL error.
type refusedError struct{ msg string }

func (e *refusedError) Error() string { return e.msg }

func (c *client) listing(ctx context.Context) ([]Item, error) {
	var items []Item
	for page := 1; page <= maxPages; page++ {
		res, total, err := c.page(ctx, page)
		if err != nil {
			return nil, err
		}
		for _, r := range res {
			items = append(items, r.item(c.base))
		}
		if len(items) >= total || len(res) == 0 {
			return items, nil
		}
	}
	return nil, fmt.Errorf("listing has more than %d pages", maxPages)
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
		Name string `json:"name"`
		Kind string `json:"kind"`
	} `json:"gameItems"`
}

func (c *client) page(ctx context.Context, page int) ([]resource, int, error) {
	body, _ := json.Marshal([]any{map[string]any{
		"operationName": "GetBrowseListingQuery",
		"query":         listingQuery,
		"variables": map[string]any{"query": map[string]any{
			"skus": map[string]any{"products": []string{product}}, "limit": pageSize, "page": page,
		}},
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if c.token != "" {
		req.Header.Set("x-rsi-token", c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return nil, 0, &refusedError{fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("HTTP %d", resp.StatusCode)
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
		return nil, 0, fmt.Errorf("unexpected answer: %w", err)
	}
	if len(replies) != 1 {
		return nil, 0, fmt.Errorf("unexpected answer: %d replies", len(replies))
	}
	r := replies[0]
	if len(r.Errors) > 0 {
		msgs := make([]string, len(r.Errors))
		for i, e := range r.Errors {
			msgs[i] = e.Message
		}
		return nil, 0, &refusedError{"store said: " + strings.Join(msgs, "; ")}
	}
	if r.Data == nil {
		return nil, 0, errors.New("unexpected answer: no data")
	}
	l := r.Data.Store.Listing
	return l.Resources, l.TotalCount, nil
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
		Name:      strings.Join(strings.Fields(r.Name), " "),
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
	for _, g := range r.GameItems {
		if g.Kind == "INSURANCE" && g.Name != "" {
			it.Insurance = insurance(g.Name)
			break
		}
	}
	return it
}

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
