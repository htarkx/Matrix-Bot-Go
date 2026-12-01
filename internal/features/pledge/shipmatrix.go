package pledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// The Ship Matrix (robertsspaceindustries.com/ship-matrix) lists every ship
// that exists, sold or not, with its maker, role, size and whether it flies
// yet. The store's packs carry its ids (Item.ShipID), so the store query can
// group listings by role. It changes rarely: one read a day, kept in its
// own file so a restart does not read it again. ~300 KB gzipped, 5 MB of
// JSON, most of it descriptions and pictures we skip while decoding.

const (
	matrixPath = "/ship-matrix/index"
	matrixFile = "shipmatrix.json"
	// matrixMaxAge: a catalog older than this is read again; the job looks
	// every matrixCheck, so a failed read is retried within the hour.
	matrixMaxAge = 24 * time.Hour
	matrixCheck  = time.Hour
	matrixMax    = 32 << 20
	// minHulls: an answer with fewer ships is not the Ship Matrix (258 on
	// 2026-12-01).
	minHulls = 50
)

// Hull is what the store query uses of a Ship Matrix ship.
type Hull struct {
	Name      string  `json:"name"`
	Maker     string  `json:"maker"`      // manufacturer code: "RSI", "DRAK"
	MakerName string  `json:"maker_name"` // "Roberts Space Industries"
	Role      string  `json:"role"`       // a roles key, see role()
	Focus     string  `json:"focus"`      // free text: "Light Fighter"
	Size      string  `json:"size"`       // lowercase; "" when unknown
	Status    string  `json:"status"`     // "flight-ready", "in-concept"
	MinCrew   int     `json:"min_crew"`
	MaxCrew   int     `json:"max_crew"`
	Cargo     float64 `json:"cargo"` // SCU
}

// Flies is false for ships that are sold but not in the game yet.
func (h Hull) Flies() bool { return h.Status == "" || h.Status == "flight-ready" }

// catalog is the cached Ship Matrix.
type catalog struct {
	Fetched time.Time       `json:"fetched"`
	Ships   map[string]Hull `json:"ships"` // by Ship Matrix id
}

// roles are the store query's groups, in display order. The Ship Matrix
// spells its types inconsistently ("Transporter", "transport", "Multi-Role",
// "multi"); every spelling maps to one key. Code is the store query's
// two-letter command for the role.
var roles = []struct {
	key, label, icon, code string
	types                  []string // Ship Matrix types, lowercase
}{
	{"combat", "战斗", "⚔️", "cb", []string{"combat", "destroyer"}},
	{"transport", "运输", "📦", "tr", []string{"transport", "transporter"}},
	{"multi", "多用途", "🧰", "mr", []string{"multi", "multi-role"}},
	{"exploration", "探索", "🔭", "ex", []string{"exploration"}},
	{"industrial", "工业", "⛏️", "in", []string{"industrial"}},
	{"support", "支援", "🛟", "su", []string{"support"}},
	{"ground", "地面", "🚙", "gd", []string{"ground"}},
	{"competition", "竞速", "🏁", "rc", []string{"competition"}},
	{"starter", "新手", "🌱", "st", []string{"starter"}},
	{"other", "其他", "❔", "", nil},
}

// role maps a Ship Matrix type to a roles key.
func role(typ string) string {
	t := strings.ToLower(strings.TrimSpace(typ))
	for _, r := range roles {
		for _, w := range r.types {
			if t == w {
				return r.key
			}
		}
	}
	return "other"
}

func roleIcon(key string) string {
	for _, r := range roles {
		if r.key == key {
			return r.icon
		}
	}
	return "🚀"
}

func roleLabel(key string) string {
	for _, r := range roles {
		if r.key == key {
			return r.label
		}
	}
	return key
}

var sizeText = map[string]string{"snub": "舰载艇", "small": "小型", "medium": "中型", "large": "大型",
	"capital": "主力舰", "vehicle": "载具"}

// readMatrix reads the Ship Matrix, decoding one ship at a time.
func (c *client) readMatrix(ctx context.Context) (map[string]Hull, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+matrixPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, matrixMax))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("unexpected answer (%v)", err)
	}
	hulls := map[string]Hull{}
	success := false
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t {
		case "success":
			var v any
			if err := dec.Decode(&v); err != nil {
				return nil, err
			}
			success = v == 1.0 || v == true
		case "data":
			if t, err := dec.Token(); err != nil || t != json.Delim('[') {
				return nil, fmt.Errorf("unexpected data (%v)", err)
			}
			for dec.More() {
				var s struct {
					ID           json.Number `json:"id"`
					Name         string      `json:"name"`
					Manufacturer struct {
						Name string `json:"name"`
						Code string `json:"code"`
					} `json:"manufacturer"`
					Type    string   `json:"type"`
					Focus   string   `json:"focus"`
					Size    *string  `json:"size"`
					Status  string   `json:"production_status"`
					MinCrew *int     `json:"min_crew"`
					MaxCrew *int     `json:"max_crew"`
					Cargo   *float64 `json:"cargocapacity"`
				}
				if err := dec.Decode(&s); err != nil {
					return nil, err
				}
				if s.ID == "" || s.Name == "" {
					continue
				}
				h := Hull{Name: strings.Join(strings.Fields(s.Name), " "), Maker: s.Manufacturer.Code,
					MakerName: s.Manufacturer.Name, Role: role(s.Type), Focus: s.Focus,
					Status: strings.ToLower(s.Status)}
				if s.Size != nil {
					h.Size = strings.ToLower(*s.Size)
				}
				if s.MinCrew != nil {
					h.MinCrew = *s.MinCrew
				}
				if s.MaxCrew != nil {
					h.MaxCrew = *s.MaxCrew
				}
				if s.Cargo != nil {
					h.Cargo = *s.Cargo
				}
				hulls[s.ID.String()] = h
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, err
			}
		}
	}
	if !success {
		return nil, errors.New("answered without success")
	}
	if len(hulls) < minHulls {
		return nil, fmt.Errorf("lists only %d ships", len(hulls))
	}
	return hulls, nil
}

// refreshCatalog is the daily job: read the Ship Matrix when the cached one
// is a day old. It writes only its own cache file, so -exec runs it.
func (m *Module) refreshCatalog(ctx context.Context) error {
	m.mu.Lock()
	fresh := m.cat != nil && m.now().Sub(m.cat.Fetched) < matrixMaxAge
	m.mu.Unlock()
	if fresh {
		return nil
	}
	hulls, err := m.store.readMatrix(ctx)
	if err != nil {
		return fmt.Errorf("ship matrix: %w", err)
	}
	cat := &catalog{Fetched: m.now(), Ships: hulls}
	m.mu.Lock()
	m.cat = cat
	m.mu.Unlock()
	if m.matrixPath == "" {
		return nil
	}
	raw, err := json.Marshal(cat)
	if err != nil {
		return err
	}
	return writeFile(m.matrixPath, raw)
}

// loadCatalog reads the cached Ship Matrix; a missing or broken cache is
// nil (the job reads it again).
func loadCatalog(path string) (*catalog, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c catalog
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if len(c.Ships) < minHulls {
		return nil, fmt.Errorf("cache lists only %d ships", len(c.Ships))
	}
	return &c, nil
}

// crew formats "1 人", "2–4 人"; "" when unknown.
func crew(h Hull) string {
	switch {
	case h.MaxCrew <= 0 && h.MinCrew <= 0:
		return ""
	case h.MaxCrew <= h.MinCrew:
		return strconv.Itoa(max(h.MinCrew, h.MaxCrew)) + " 人"
	default:
		return fmt.Sprintf("%d–%d 人", h.MinCrew, h.MaxCrew)
	}
}
