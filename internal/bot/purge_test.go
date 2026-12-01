package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/htarkx/Matrix-Bot-Go/internal/config"
)

func (b *Bot) job(name string) *Job {
	for i := range b.jobs {
		if b.jobs[i].Name == name {
			return &b.jobs[i]
		}
	}
	return nil
}

// A server-admin bot purges its query room and the rooms it is told to,
// other bots' rooms among them; a room it cannot purge is a self alert.
func TestPurgeRooms(t *testing.T) {
	hs, hsSrv := newFakeHS(t)
	_, tgSrv := newFakeTG(t)
	hs.aliases["#other-query:ex.org"] = "!o1:ex.org"
	hs.aliases["#notices:ex.org"] = "!o2:ex.org"
	purge := []config.PurgeRoom{
		{Alias: "other-query", Retention: config.Duration{Duration: 12 * time.Hour}},
		{Alias: "notices", Retention: config.Duration{Duration: 90 * 24 * time.Hour}},
		{Alias: "missing", Retention: config.Duration{Duration: time.Hour}},
	}
	b := testBot(t, hsSrv, tgSrv, func(c *config.BotConfig) {
		c.Rooms.Query.Retention.Duration = 12 * time.Hour
		c.Rooms.Query.PurgeEvery.Duration = time.Hour
		c.Rooms.Purge = purge
	}, nil)
	j := b.job("purge-rooms")
	if j == nil || !j.SideEffects || j.Every != time.Hour {
		t.Fatalf("purge job %+v", j)
	}
	ctx := context.Background()
	if err := j.Run(ctx); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing room not reported: %v", err)
	}
	now := time.Now()
	query := hs.alias("#watch:ex.org")
	want := map[string]time.Duration{query: 12 * time.Hour, "!o1:ex.org": 12 * time.Hour, "!o2:ex.org": 90 * 24 * time.Hour}
	if len(hs.purges) != 3 {
		t.Fatalf("purges %+v", hs.purges)
	}
	for _, p := range hs.purges {
		age, ok := want[p.Room]
		if d := now.Sub(p.UpTo) - age; !ok || d < -time.Minute || d > time.Minute {
			t.Errorf("purge %s up to %v (want %v ago)", p.Room, p.UpTo, age)
		}
	}
	f := b.selfCheck(ctx)
	if len(f) != 1 || f[0].Key != "self:purge" || !strings.Contains(f[0].Msg, "#missing:ex.org") {
		t.Errorf("finding %+v", f)
	}

	// The room exists now: the alert clears.
	hs.aliases["#missing:ex.org"] = "!o3:ex.org"
	if err := j.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if f := b.selfCheck(ctx); len(f) != 0 {
		t.Errorf("still failing: %+v", f)
	}
}

// Purging others' rooms alone (no query retention) still runs the job.
func TestPurgeRoomsOnly(t *testing.T) {
	hs, hsSrv := newFakeHS(t)
	_, tgSrv := newFakeTG(t)
	hs.aliases["#notices:ex.org"] = "!o2:ex.org"
	b := testBot(t, hsSrv, tgSrv, func(c *config.BotConfig) {
		c.Rooms.Query.PurgeEvery.Duration = time.Hour
		c.Rooms.Purge = []config.PurgeRoom{{Alias: "notices", Retention: config.Duration{Duration: time.Hour}}}
	}, nil)
	j := b.job("purge-rooms")
	if j == nil {
		t.Fatal("no purge job")
	}
	if err := j.Run(context.Background()); err != nil || len(hs.purges) != 1 || hs.purges[0].Room != "!o2:ex.org" {
		t.Errorf("purges %+v, %v", hs.purges, err)
	}
}
