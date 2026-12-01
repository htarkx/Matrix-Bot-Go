package pledge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"time"
)

// The price log is the store's history: an append-only file of JSON lines,
// one per listing that changed in a read, so every price a listing had and
// when is kept, while pledge.json holds only the present. Prices only
// change with sales and new editions, so it grows by some hundred KB a
// year; it is never rewritten. A crash can leave a torn last line, which
// readers skip.
//
//	{"t":…,"k":"item","why":["price"],"id":"…","category":"ship","name":"Galaxy","price":36000,"list_price":40000,…}
//	{"t":…,"k":"gone","id":"…","name":"Galaxy - 2 Year"}
//	{"t":…,"k":"gap","from":…,"to":…}
//
// "item" records carry the listing as it is after the read; why says what
// happened: an event kind (new, back, restock, low, sold_out, price), "change"
// (something else changed: the list price, the edition, the insurance),
// "baseline" (its category's first read) or "snapshot" (the log started with
// listings already known). A "gap" is a time without reads (the bot was
// down, or the store could not be read): what happened then is not known.
// Prices are what the bot's IP is shown (US dollars before tax from the EU).

const logFile = "pledge-log.jsonl"

// logRec is one line of the price log.
type logRec struct {
	T   time.Time `json:"t"`
	K   string    `json:"k"` // item, gone, gap
	Why []string  `json:"why,omitempty"`
	ID  string    `json:"id,omitempty"`
	*LogItem
	From time.Time `json:"from,omitzero"` // gap
	To   time.Time `json:"to,omitzero"`
}

// LogItem is a listing in a log record (Item without its URL). Exported
// because encoding/json cannot fill an embedded pointer to an unexported type.
type LogItem struct {
	Category  string `json:"category,omitempty"`
	Name      string `json:"name,omitempty"`
	Price     int64  `json:"price,omitempty"`
	ListPrice int64  `json:"list_price,omitempty"`
	Available *bool  `json:"available,omitempty"`
	Limited   bool   `json:"limited,omitempty"`
	Level     string `json:"level,omitempty"`
	Warbond   bool   `json:"warbond,omitempty"`
	Insurance string `json:"insurance,omitempty"`
	ShipID    string `json:"ship_id,omitempty"`
}

func asLogItem(it Item) *LogItem {
	avail := it.Available
	return &LogItem{Category: it.Category, Name: it.Name, Price: it.Price, ListPrice: it.ListPrice,
		Available: &avail, Limited: it.Limited, Level: it.Level, Warbond: it.Warbond,
		Insurance: it.Insurance, ShipID: it.ShipID}
}

// logRecords turns one read into log lines: a gap since the previous read
// if it is too long ago, then the changed listings, then the gone ones.
func logRecords(now, prevOK time.Time, maxGap time.Duration, changed []Item, events []Event, fresh []string) []logRec {
	var out []logRec
	if !prevOK.IsZero() && now.Sub(prevOK) > maxGap {
		out = append(out, logRec{T: now, K: "gap", From: prevOK, To: now})
	}
	why := map[string][]string{}
	for _, e := range events {
		if e.Kind != KindGone {
			why[e.Item.ID] = append(why[e.Item.ID], string(e.Kind))
		}
	}
	for _, it := range changed {
		w := why[it.ID]
		switch {
		case len(w) > 0:
		case slices.Contains(fresh, it.Category):
			w = []string{"baseline"}
		default:
			w = []string{"change"}
		}
		out = append(out, logRec{T: now, K: "item", Why: w, ID: it.ID, LogItem: asLogItem(it)})
	}
	for _, e := range events {
		if e.Kind == KindGone {
			out = append(out, logRec{T: now, K: "gone", ID: e.Item.ID, LogItem: &LogItem{Name: e.Item.Name, Category: e.Item.Category}})
		}
	}
	return out
}

// appendLog writes records at the end of the log in one write and syncs.
func appendLog(path string, recs []logRec) error {
	if len(recs) == 0 {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, r := range recs {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// readLog reads the whole log, skipping lines that do not parse (a torn
// last line). A missing log is empty.
func readLog(path string) ([]logRec, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []logRec
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r logRec
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.K != "" {
			out = append(out, r)
		}
	}
	return out, sc.Err()
}

// logExists: the log has been started.
func logExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
