package pledge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hull is one Ship Matrix entry in RSI's own shape.
func hull(id int, name, maker, typ, size, status string) map[string]any {
	var sz any = size
	if size == "" {
		sz = nil
	}
	return map[string]any{
		"id": id, "name": name, "manufacturer": map[string]any{"name": maker + " Corp", "code": maker},
		"type": typ, "focus": "Testing", "size": sz, "production_status": status,
		"min_crew": 1, "max_crew": 2, "cargocapacity": 12, "description": strings.Repeat("x", 200),
		"media": []any{map[string]any{"images": map[string]any{"a": "b"}}},
	}
}

// matrixFixture is a Ship Matrix answer: the hulls the store fixture uses
// plus fillers, so it passes the size check.
func matrixFixture() string {
	data := []any{
		hull(326, "Skylark", "MISC", "Combat", "Small", "flight-ready"),
		hull(244, "Galaxy", "RSI", "Multi-Role", "large", "in-concept"),
		hull(300, "Meteor", "RSI", "combat", "Medium", "flight-ready"),
		hull(400, "Pulse", "MRAI", "Combat", "snub", "flight-ready"),
		hull(500, "PTV", "GRIN", "Ground", "", "flight-ready"),
		hull(600, "Mule", "DRAK", "transport", "vehicle", "flight-ready"),
		hull(999, "Idris-P", "AEGS", "Combat", "capital", "flight-ready"),
	}
	for i := range minHulls {
		data = append(data, hull(2000+i, fmt.Sprintf("Filler %d", i), "TEST", "Exploration", "small", "flight-ready"))
	}
	raw, _ := json.Marshal(map[string]any{"success": 1, "code": "OK", "msg": "OK", "data": data})
	return string(raw)
}

func TestShipMatrix(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, dir)
	h.store.matrix = matrixFixture()
	job := h.m.Jobs()[1]
	if job.Name != "shipmatrix" || job.SideEffects {
		t.Fatalf("job %+v: must fill a cache only, so -exec runs it", job)
	}
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := h.m.cat
	if c == nil || len(c.Ships) != 7+minHulls {
		t.Fatalf("catalog %+v", c)
	}
	g := c.Ships["244"]
	if g.Name != "Galaxy" || g.Maker != "RSI" || g.Role != "multi" || g.Size != "large" ||
		g.Status != "in-concept" || g.MaxCrew != 2 || g.Cargo != 12 {
		t.Errorf("galaxy %+v", g)
	}
	if c.Ships["300"].Role != "combat" || c.Ships["600"].Role != "transport" || c.Ships["500"].Size != "" {
		t.Errorf("normalizing: %+v %+v %+v", c.Ships["300"], c.Ships["600"], c.Ships["500"])
	}

	// Fresh cache: no second request within a day, also after a restart.
	h.store.requests = nil
	h.now = h.now.Add(23 * time.Hour)
	h2 := newHarness(t, dir)
	h2.now = h.now
	if err := h2.m.Jobs()[1].Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h2.store.requests) != 0 || h2.m.cat == nil || len(h2.m.cat.Ships) != 7+minHulls {
		t.Fatalf("restart refetched (%v) or lost the cache", h2.store.requests)
	}

	// A day old: read again. A failed read keeps the old catalog.
	h2.now = h2.now.Add(2 * time.Hour)
	h2.store.status = 502
	if err := h2.m.Jobs()[1].Run(context.Background()); err == nil {
		t.Error("failed read not reported")
	}
	if h2.m.cat == nil || len(h2.m.cat.Ships) != 7+minHulls {
		t.Error("failed read dropped the catalog")
	}
}

func TestShipMatrixBad(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, matrixFile), []byte("{nope"), 0o600)
	h := newHarness(t, dir) // a broken cache is only a missing cache
	if h.m.cat != nil {
		t.Fatal("broken cache loaded")
	}
	for name, body := range map[string]string{
		"few":    `{"success":1,"data":[{"id":1,"name":"A","type":"combat"}]}`,
		"failed": `{"success":0,"msg":"nope","data":[]}`,
		"junk":   `<html>`,
	} {
		h.store.matrix = body
		if err := h.m.Jobs()[1].Run(context.Background()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if h.m.cat != nil {
		t.Error("bad answers made a catalog")
	}
}

func TestShipIDFromStore(t *testing.T) {
	h := newHarness(t, "")
	res := ships(25)
	res[0]["gameItems"] = []any{map[string]any{"name": "Galaxy", "kind": "SHIP", "shipId": 244},
		map[string]any{"name": "Galaxy Cargo Module", "kind": "SHIPMOD"}}
	res[1]["gameItems"] = []any{map[string]any{"name": "A", "kind": "SHIP", "shipId": 1},
		map[string]any{"name": "B", "kind": "SHIP", "shipId": 2}}
	h.store.set(res)
	h.read()
	if got := h.m.st.Ships["s0"].ShipID; got != "244" {
		t.Errorf("one ship: %q", got)
	}
	if got := h.m.st.Ships["s1"].ShipID; got != "" {
		t.Errorf("two ships: %q", got)
	}
}

// pledge.json written by v0.3.0 has no ship_id: it must load as it is, not
// be set aside (that would make a new baseline).
func TestOldStateLoads(t *testing.T) {
	dir := t.TempDir()
	old := `{"version":1,"ships":{"a":{"name":"A","url":"","price":100,"list_price":100,"available":true,` +
		`"limited":false,"level":"high","warbond":false,"insurance":"6 个月","listed":true,` +
		`"first_seen":"2026-12-01T00:00:00Z","last_seen":"2026-12-01T00:00:00Z","lowest":100,"lowest_at":"2026-12-01T00:00:00Z"}},` +
		`"fails":0,"last_ok":"2026-12-01T00:00:00Z"}`
	os.WriteFile(filepath.Join(dir, stateFile), []byte(old), 0o600)
	h := newHarness(t, dir)
	if s := h.m.st.Ships["a"]; s == nil || s.Name != "A" || s.ShipID != "" {
		t.Fatalf("old state: %+v", h.m.st.Ships)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, stateFile+".broken-*")); len(m) != 0 {
		t.Errorf("old state set aside: %v", m)
	}
}
