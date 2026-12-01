package pledge

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Kind is what happened to a listing.
type Kind string

const (
	KindNew     Kind = "new"      // never seen before
	KindBack    Kind = "back"     // listed again after it had left
	KindRestock Kind = "restock"  // was sold out, can be bought again
	KindLow     Kind = "low"      // limited stock fell a level
	KindSoldOut Kind = "sold_out" // still listed, cannot be bought
	KindPrice   Kind = "price"    // price changed
	KindGone    Kind = "gone"     // no longer listed
)

// Event is one change between two reads of the store.
type Event struct {
	Kind     Kind
	Item     Item
	WasPrice int64     // KindPrice
	WasLevel string    // KindLow
	LastSeen time.Time // KindBack: when it was last listed
}

const (
	// missesBeforeGone: a listing must be missing this many reads in a row
	// before it counts as gone, so one odd read is not "gone" then "back".
	missesBeforeGone = 2
	// A category with at least minGuarded listings that comes back with
	// fewer than minShare of them makes the read a bad read, not a mass
	// removal...
	minShare   = 0.5
	minGuarded = 10
	// ...unless the same shorter list comes back this many reads in a row:
	// then RSI really took listings down (a sale ending). An empty
	// category is never trusted, nor is one under minListings that had
	// twice that; nor is a first read with fewer than minListings in all.
	sameReadsToTrust = 3
	minListings      = 20
)

// levelRank orders stock levels, most first; unknown levels are not compared.
var levelRank = map[string]int{"high": 0, "medium": 1, "low": 2, "none": 3}

// Ship is a listing as the state keeps it.
type Ship struct {
	Item
	Listed    bool      `json:"listed"`
	Misses    int       `json:"misses,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	// Lowest price seen since the bot started watching (for later use).
	Lowest   int64     `json:"lowest"`
	LowestAt time.Time `json:"lowest_at"`
}

// shortRead tracks a repeated shorter list (see sameReadsToTrust).
type shortRead struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// observe folds one read of the store into st and returns what changed,
// the categories read for the first time (their listings are recorded
// without events) and every listing that is new, back or differs in
// anything but its URL (for the price log). An error means the read is not
// believable; st is then left as it was except for the short-read tally.
func (st *state) observe(items []Item, now time.Time) ([]Event, []string, []Item, error) {
	items = dedupe(items)
	got := map[string]int{}
	for _, it := range items {
		got[it.Category]++
	}
	listed := map[string]int{}
	for _, s := range st.Ships {
		if s.Listed {
			listed[s.Category]++
		}
	}
	first := len(st.Ships) == 0
	if first && len(items) < minListings {
		return nil, nil, nil, fmt.Errorf("商店只返回 %d 个商品，太少，不作为基准", len(items))
	}
	var short []string
	never := false
	for _, c := range categories {
		had, n := listed[c.key], got[c.key]
		if had < minGuarded || float64(n) >= float64(had)*minShare {
			continue
		}
		short = append(short, fmt.Sprintf("%s只返回 %d 个，平时约 %d 个", c.label, n, had))
		if n == 0 || (n < minListings && had >= 2*minListings) {
			never = true
		}
	}
	if len(short) > 0 {
		key := idsKey(items)
		if st.Short != nil && st.Short.Key == key {
			st.Short.Count++
		} else {
			st.Short = &shortRead{Key: key, Count: 1}
		}
		if never || st.Short.Count < sameReadsToTrust {
			return nil, nil, nil, errors.New("商店的" + strings.Join(short, "，"))
		}
		// Trusted, and the tally stays: until the missing listings are
		// gone (missesBeforeGone reads) the next read is short again.
	} else {
		st.Short = nil
	}

	var events []Event
	var changed []Item
	seen := map[string]bool{}
	for _, it := range items {
		seen[it.ID] = true
		old := st.Ships[it.ID]
		if old == nil || !old.Listed || differs(old.Item, it) {
			changed = append(changed, it)
		}
		_, known := st.Since[it.Category]
		switch {
		case !known:
		case old == nil:
			events = append(events, Event{Kind: KindNew, Item: it})
		case !old.Listed:
			events = append(events, Event{Kind: KindBack, Item: it, LastSeen: old.LastSeen})
		default:
			switch {
			case old.Available && !it.Available:
				events = append(events, Event{Kind: KindSoldOut, Item: it})
			case !old.Available && it.Available:
				events = append(events, Event{Kind: KindRestock, Item: it})
			case it.Limited && it.Available && lower(it.Level, old.Level):
				events = append(events, Event{Kind: KindLow, Item: it, WasLevel: old.Level})
			}
			if old.Price != 0 && it.Price != 0 && it.Price != old.Price {
				events = append(events, Event{Kind: KindPrice, Item: it, WasPrice: old.Price})
			}
		}
		s := old
		if s == nil {
			s = &Ship{FirstSeen: now}
			st.Ships[it.ID] = s
		}
		s.Item, s.Listed, s.Misses, s.LastSeen = it, true, 0, now
		if it.Price > 0 && (s.Lowest == 0 || it.Price < s.Lowest) {
			s.Lowest, s.LowestAt = it.Price, now
		}
	}
	for _, id := range slices.Sorted(maps.Keys(st.Ships)) {
		s := st.Ships[id]
		if seen[id] || !s.Listed {
			continue
		}
		s.Misses++
		if s.Misses >= missesBeforeGone {
			s.Listed = false
			it := s.Item
			it.ID = id
			events = append(events, Event{Kind: KindGone, Item: it})
		}
	}
	var fresh []string
	for _, c := range categories {
		if _, known := st.Since[c.key]; !known {
			st.Since[c.key] = now
			fresh = append(fresh, c.key)
		}
	}
	return events, fresh, changed, nil
}

// differs: something the price log keeps changed (not the URL).
func differs(a, b Item) bool {
	a.URL, b.URL, a.ID, b.ID = "", "", "", ""
	return a != b
}

func lower(now, was string) bool {
	n, ok1 := levelRank[now]
	w, ok2 := levelRank[was]
	return ok1 && ok2 && n > w
}

func dedupe(items []Item) []Item {
	seen := map[string]bool{}
	out := items[:0:0]
	for _, it := range items {
		if it.ID != "" && !seen[it.ID] {
			seen[it.ID] = true
			out = append(out, it)
		}
	}
	return out
}

// idsKey identifies a list of listings regardless of order.
func idsKey(items []Item) string {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	slices.Sort(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return hex.EncodeToString(sum[:8])
}
