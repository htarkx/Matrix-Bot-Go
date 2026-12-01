// Package bot runs one bot: its modules' checks feed an alert engine, alerts
// go to Matrix with Telegram as the out-of-band channel, and commands arrive
// from the Matrix query room and from Telegram.
package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htarkx/Matrix-Bot-Go/internal/alert"
	"github.com/htarkx/Matrix-Bot-Go/internal/config"
	"github.com/htarkx/Matrix-Bot-Go/internal/human"
	"github.com/htarkx/Matrix-Bot-Go/internal/matrix"
	"github.com/htarkx/Matrix-Bot-Go/internal/message"
	"github.com/htarkx/Matrix-Bot-Go/internal/telegram"
)

// Options are a bot's dependencies; nil clients disable that channel.
type Options struct {
	Config    config.BotConfig
	Host      string
	Matrix    *matrix.Client
	MatrixCfg *config.MatrixConfig
	Telegram  *telegram.Client
	Factories map[string]Factory
	// DryRun evaluates checks and logs what would be sent; nothing is sent
	// or received and no room is touched.
	DryRun bool
	Log    *slog.Logger
	// Secret reads credential files for modules; nil means none available.
	Secret func(name string) (string, error)
	// StateDir is passed to modules as Env.StateDir (may be "").
	StateDir string
}

// Bot is one running bot.
type Bot struct {
	cfg    config.BotConfig
	host   string
	log    *slog.Logger
	dryRun bool

	me    *matrix.Identity // nil without Matrix
	rooms *rooms           // nil without Matrix
	tg    *telegram.Client // nil without Telegram

	alerts      *alert.Engine
	checks      []Check
	commands    []Command          // in help order
	byName      map[string]Command // names and aliases
	jobs        []Job
	summarizers []namedSummarizer // dashboard sections, in module order
	stoppers    []Stopper

	purgeMu  sync.Mutex
	purgeErr error

	// seenMu guards seen: the last finding per key, which carries the
	// subject and the affected thing the alert engine does not keep.
	seenMu sync.Mutex
	seen   map[string]Finding

	// tunables, shortened by tests
	retry       retrier
	errorPause  time.Duration // after a failed poll
	syncTimeout time.Duration
}

const fallbackNote = "（Matrix 未送达，改由 Telegram 发送）"

// New builds the bot and its modules.
func New(o Options) (*Bot, error) {
	c := o.Config
	log := o.Log.With("bot", c.ID)
	b := &Bot{
		cfg:         c,
		host:        o.Host,
		log:         log,
		dryRun:      o.DryRun,
		byName:      map[string]Command{},
		seen:        map[string]Finding{},
		retry:       retrier{attempts: 3, pause: 5 * time.Second, log: log},
		errorPause:  10 * time.Second,
		syncTimeout: 30 * time.Second,
	}
	sustain := int(c.Alerts.Sustain.Duration / c.Alerts.Interval.Duration)
	b.alerts = alert.New(sustain, c.Alerts.Remind.Duration)

	if c.User != "" && o.Matrix != nil {
		userID := o.MatrixCfg.UserID(c.User)
		b.me = o.Matrix.As(userID, c.User != o.MatrixCfg.SenderLocalpart)
		b.rooms = &rooms{
			me: b.me, mx: o.MatrixCfg, cfg: c.Rooms, admin: c.Admin, botID: c.ID, host: o.Host,
			log: log, retry: b.retry, invite: time.Hour,
			ids: map[role]string{}, lastInvite: map[role]time.Time{},
			cmdIDs: map[string]string{}, cmdWarn: map[string]time.Time{},
		}
	}
	if c.Telegram != nil {
		b.tg = o.Telegram
	}
	secret := o.Secret
	if secret == nil {
		secret = func(name string) (string, error) { return "", fmt.Errorf("no credential %q available", name) }
	}

	for _, m := range c.Modules {
		f, ok := o.Factories[m.Name]
		if !ok {
			return nil, fmt.Errorf("bot %s: unknown module %q (have %v)", c.ID, m.Name,
				slices.Sorted(maps.Keys(o.Factories)))
		}
		mod, err := f(Env{
			Host: o.Host, BotID: c.ID, Log: log.With("module", m.Name), Alerts: b.alerts,
			Matrix: b.me, Secret: secret, StateDir: o.StateDir, Interval: c.Alerts.Interval.Duration,
			Post: b.post, Push: b.push,
		}, m.Config)
		if err != nil {
			return nil, fmt.Errorf("bot %s: module %s: %w", c.ID, m.Name, err)
		}
		if s, ok := mod.(Summarizer); ok {
			b.summarizers = append(b.summarizers, namedSummarizer{m.Name, s})
		}
		if s, ok := mod.(Stopper); ok {
			b.stoppers = append(b.stoppers, s)
		}
		b.checks = append(b.checks, mod.Checks()...)
		for _, cmd := range mod.Commands() {
			if err := b.addCommand(cmd); err != nil {
				return nil, fmt.Errorf("bot %s: module %s: %w", c.ID, m.Name, err)
			}
		}
		b.jobs = append(b.jobs, mod.Jobs()...)
	}
	for _, cmd := range b.builtinCommands() {
		if err := b.addCommand(cmd); err != nil {
			return nil, fmt.Errorf("bot %s: %w", c.ID, err)
		}
	}
	b.checks = append(b.checks, Check{Name: "self", Run: b.selfCheck})
	if b.rooms != nil && (c.Rooms.Query.Retention.Duration > 0 || len(c.Rooms.Purge) > 0) {
		b.jobs = append(b.jobs, Job{
			Name: "purge-rooms", Every: c.Rooms.Query.PurgeEvery.Duration, Delay: time.Minute,
			Run: b.purge, SideEffects: true,
		})
	}
	return b, nil
}

func (b *Bot) addCommand(cmd Command) error {
	for _, n := range append([]string{cmd.Name}, cmd.Aliases...) {
		if other, ok := b.byName[n]; ok {
			return fmt.Errorf("command name %q of %s already used by %s", n, cmd.Name, other.Name)
		}
		b.byName[n] = cmd
	}
	b.commands = append(b.commands, cmd)
	return nil
}

// Run blocks until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) error {
	// Virtual users must exist before they can act; the sender user always does.
	if b.rooms != nil && !b.dryRun && b.cfg.User != b.rooms.mx.SenderLocalpart {
		err := b.retry.do(ctx, "matrix register", func() error { return b.me.Register(ctx) })
		if err != nil {
			b.log.Error("matrix: cannot register the bot user; Matrix will keep failing", "err", err)
		}
	}
	var wg sync.WaitGroup
	if !b.dryRun {
		if b.tg != nil && b.cfg.Telegram.Commands {
			wg.Go(func() { b.pollTelegram(ctx) })
		}
		if b.rooms != nil {
			wg.Go(func() { b.pollMatrix(ctx) })
		}
	}
	for _, j := range b.jobs {
		if b.dryRun && j.SideEffects { // a dry run neither sends nor writes
			continue
		}
		wg.Go(func() { b.runJob(ctx, j) })
	}
	b.notify(ctx, message.Message{
		Icon:  "ℹ️",
		After: b.host + " 的监控已启动" + b.commandHint(),
	}, "")
	b.watch(ctx)
	wg.Wait()
	b.stop()
	return nil
}

// stop lets modules finish (write state) after the loops ended.
func (b *Bot) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range b.stoppers {
		s.Stop(ctx)
	}
}

// post sends an informational message: Matrix alerts room as m.notice (no
// push), Telegram when Matrix did not deliver it or there is no Matrix.
func (b *Bot) post(ctx context.Context, msg message.Message) error {
	return b.deliver(ctx, msg, "m.notice")
}

// push is post as m.text, so the admin's client notifies.
func (b *Bot) push(ctx context.Context, msg message.Message) error {
	return b.deliver(ctx, msg, "m.text")
}

func (b *Bot) deliver(ctx context.Context, msg message.Message, msgtype string) error {
	if b.dryRun {
		b.log.Info("dry-run: would post", "msgtype", msgtype, "text", msg.Plain())
		return nil
	}
	if b.rooms != nil && b.rooms.send(ctx, alertsRoom, msg, msgtype) {
		return nil
	}
	if b.rooms != nil {
		msg = msg.WithNote(fallbackNote)
	}
	if b.sendTelegram(ctx, msg) {
		return nil
	}
	return errors.New("neither Matrix nor Telegram delivered the message")
}

// commandHint tells where this bot takes commands, "" when nowhere.
func (b *Bot) commandHint() string {
	var where []string
	if b.rooms != nil {
		where = append(where, "查询房间发 h 看指令")
	}
	if b.tg != nil && b.cfg.Telegram.Commands {
		where = append(where, "Telegram 发 /help")
	}
	if len(where) == 0 {
		return ""
	}
	return "（" + strings.Join(where, "，") + "）"
}

// watch evaluates the checks every interval until ctx ends.
func (b *Bot) watch(ctx context.Context) {
	t := time.NewTicker(b.cfg.Alerts.Interval.Duration)
	defer t.Stop()
	for {
		b.evaluate(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// evaluate runs all checks concurrently and reports the alert events.
func (b *Bot) evaluate(ctx context.Context) {
	var (
		mu  sync.Mutex
		bad = map[string]string{}
		wg  sync.WaitGroup
	)
	for _, c := range b.checks {
		wg.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					b.log.Error("check panicked", "check", c.Name, "panic", r)
				}
			}()
			found := c.Run(ctx)
			mu.Lock()
			defer mu.Unlock()
			b.seenMu.Lock()
			defer b.seenMu.Unlock()
			for _, f := range found {
				bad[f.Key] = f.Msg
				b.seen[f.Key] = f
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return // shutting down: results may be partial, don't "resolve" anything
	}
	for _, ev := range b.alerts.Update(bad) {
		b.notify(ctx, b.alertMessage(ev), ev.Key)
	}
	// Forget findings that are neither bad nor firing any more.
	firing := map[string]bool{}
	for _, a := range b.alerts.Active() {
		firing[a.Key] = true
	}
	b.seenMu.Lock()
	for k := range b.seen {
		if _, ok := bad[k]; !ok && !firing[k] {
			delete(b.seen, k)
		}
	}
	b.seenMu.Unlock()
}

// describe splits an alert into its headline parts: subject ("backbone-fra"),
// the affected thing and the observer note, from the last finding of key.
func (b *Bot) describe(key string) (subject, what, observer string) {
	b.seenMu.Lock()
	f := b.seen[key]
	b.seenMu.Unlock()
	subject = f.Subject
	if subject == "" {
		subject = b.host
	} else if subject != b.host {
		observer = "由 " + b.host + " 从外部发现"
	}
	return subject, f.What, observer
}

// headline is "<subject>：<what> <msg>".
func headline(subject, what, msg string) string {
	return subject + "：" + strings.TrimSpace(what+" "+msg)
}

// alertMessage renders an alert event with its subject first:
//
//	🔴 backbone-fra：服务 nginx 停了（inactive）
//	🟢 backbone-fra：服务 nginx 恢复正常 / 异常持续 2 分钟（当时：停了（inactive））
func (b *Bot) alertMessage(ev alert.Event) message.Message {
	subject, what, observer := b.describe(ev.Key)
	var m message.Message
	switch ev.Kind {
	case alert.Firing:
		m = message.Message{Icon: "🔴", Title: headline(subject, what, ev.Msg)}
	case alert.Reminder:
		m = message.Message{Icon: "🔴", Title: headline(subject, what, ev.Msg),
			Lines: []string{"仍未恢复，已持续 " + human.Duration(ev.Age)}}
	default:
		m = message.Message{Icon: "🟢", Title: headline(subject, what, "恢复正常"),
			Lines: []string{"异常持续 " + human.Duration(ev.Age) + "（当时：" + ev.Msg + "）"}}
	}
	if observer != "" {
		m.Lines = append(m.Lines, observer)
	}
	return m
}

// selfCheck raises problems of the bot itself.
func (b *Bot) selfCheck(context.Context) []Finding {
	b.purgeMu.Lock()
	defer b.purgeMu.Unlock()
	if b.purgeErr != nil {
		return []Finding{{Key: "self:purge", What: "房间清理", Msg: "失败（历史会一直累积）：" + strings.ReplaceAll(b.purgeErr.Error(), "\n", "；")}}
	}
	return nil
}

func (b *Bot) purge(ctx context.Context) error {
	err := b.rooms.purge(ctx)
	b.purgeMu.Lock()
	b.purgeErr = err
	b.purgeMu.Unlock()
	return err
}

// notify sends an alert or notice to the Matrix alerts room, and to Telegram
// as well when Matrix did not deliver it or the key is out-of-band (about
// the Matrix path itself).
func (b *Bot) notify(ctx context.Context, msg message.Message, key string) {
	if b.dryRun {
		b.log.Info("dry-run: would notify", "key", key, "text", msg.Plain())
		return
	}
	delivered := false
	if b.rooms != nil {
		delivered = b.rooms.send(ctx, alertsRoom, msg, "m.text")
	}
	if delivered && !hasAnyPrefix(key, b.cfg.OutOfBand) {
		return
	}
	if !delivered && b.rooms != nil {
		msg = msg.WithNote(fallbackNote)
	}
	if !b.sendTelegram(ctx, msg) && !delivered {
		b.log.Error("message lost: neither Matrix nor Telegram delivered it", "key", key, "text", msg.Plain())
	}
}

func (b *Bot) sendTelegram(ctx context.Context, msg message.Message) bool {
	if b.tg == nil {
		return false
	}
	err := b.retry.do(ctx, "telegram send", func() error {
		return b.tg.SendHTML(ctx, b.cfg.Telegram.ChatID, msg.TelegramHTML())
	})
	return err == nil
}

func (b *Bot) runJob(ctx context.Context, j Job) {
	next := j.Delay
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(next):
		}
		if err := j.Run(ctx); err != nil && ctx.Err() == nil {
			b.log.Warn("job failed", "job", j.Name, "err", err)
		}
		next = j.Every
	}
}

// pollMatrix answers the admin's messages in the query room and the
// command rooms.
func (b *Bot) pollMatrix(ctx context.Context) {
	since, filter := "", ""
	for ctx.Err() == nil {
		query, err := b.rooms.room(ctx, queryRoom)
		if err == nil {
			// A filter change (a command room resolved late) restarts the
			// sync: a since token belongs to the filter it was made with.
			extra := b.rooms.commandRooms(ctx)
			if f := syncFilter(append([]string{query}, extra...)); f != filter {
				filter, since = f, ""
			}
			var res *matrix.SyncResponse
			res, err = b.me.Sync(ctx, since, filter, b.syncTimeout)
			if err == nil {
				first := since == ""
				since = res.NextBatch
				if !first { // skip whatever was said before we started
					received := time.Now()
					b.handleMatrix(ctx, query, res.Rooms.Join[query].Timeline.Events, received, false)
					for _, id := range extra {
						b.handleMatrix(ctx, id, res.Rooms.Join[id].Timeline.Events, received, true)
					}
				}
				continue
			}
		}
		if ctx.Err() != nil {
			return
		}
		b.log.Warn("matrix sync failed", "err", err)
		sleep(ctx, b.errorPause)
	}
}

// handleMatrix answers the admin's commands in one room. In a command room
// (strict) only known commands are answered; everything else is someone
// else's business, e.g. "!admin …" for the homeserver.
func (b *Bot) handleMatrix(ctx context.Context, roomID string, events []matrix.Event, received time.Time, strict bool) {
	for _, ev := range events {
		if ev.Sender != b.cfg.Admin {
			continue
		}
		var content struct {
			MsgType string `json:"msgtype"`
			Body    string `json:"body"`
		}
		if json.Unmarshal(ev.Content, &content) != nil || content.MsgType != "m.text" {
			continue
		}
		req := Request{Channel: "matrix", Sender: ev.Sender, Received: received}
		if ev.OriginServerTS > 0 {
			req.Sent = time.UnixMilli(ev.OriginServerTS)
		}
		reply, ok := b.dispatch(ctx, req, content.Body, false, strict)
		if !ok {
			continue
		}
		if !b.rooms.reply(ctx, roomID, reply) {
			b.sendTelegram(ctx, reply.WithNote(fallbackNote))
		}
	}
}

// pollTelegram answers /commands from the configured chat. It is the only
// getUpdates consumer for this token: never set a webhook on it.
func (b *Bot) pollTelegram(ctx context.Context) {
	var cmds []telegram.Command
	for _, c := range b.commands {
		cmds = append(cmds, telegram.Command{Command: c.Name, Description: c.Help})
	}
	// The menu is shown only in the configured chat: anyone can open a bot,
	// and the default-scope menu would tell them what this one does.
	if err := b.tg.SetMyCommands(ctx, cmds, telegram.ChatScope(b.cfg.Telegram.ChatID)); err != nil {
		b.log.Warn("telegram setMyCommands failed", "err", err)
	}
	if err := b.tg.DeleteMyCommands(ctx, nil); err != nil {
		b.log.Warn("telegram deleteMyCommands (default scope) failed", "err", err)
	}
	started := time.Now()
	var offset int64
	for ctx.Err() == nil {
		ups, err := b.tg.GetUpdates(ctx, offset, 50*time.Second)
		received := time.Now()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.log.Warn("telegram getUpdates failed", "err", err)
			sleep(ctx, b.errorPause)
			continue
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			m := u.Message
			// ignore other chats and the backlog from before we started
			if m == nil || m.Chat.ID != b.cfg.Telegram.ChatID || m.Date < started.Unix()-60 {
				continue
			}
			req := Request{Channel: "telegram", Sender: strconv.FormatInt(m.Chat.ID, 10), Received: received}
			if reply, ok := b.dispatch(ctx, req, m.Text, true, false); ok {
				b.sendTelegram(ctx, reply)
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// Exec runs one command offline and returns its plain-text answer: the
// modules' cache-filling jobs and checks run once first so readings exist;
// jobs with side effects (writing state, sending reports, purging) are
// skipped and check findings are discarded, not alerted. Anything a module
// would post is only logged. For operators and debugging, also next to the
// running service.
func (b *Bot) Exec(ctx context.Context, text string) (string, error) {
	b.dryRun = true
	for _, j := range b.jobs {
		if j.SideEffects {
			continue
		}
		if err := j.Run(ctx); err != nil {
			b.log.Warn("job failed", "job", j.Name, "err", err)
		}
	}
	for _, c := range b.checks {
		for _, f := range c.Run(ctx) {
			b.log.Info("exec: check finding (not alerted)", "check", c.Name, "key", f.Key, "msg", f.Msg)
		}
	}
	reply, _ := b.dispatch(ctx, Request{Channel: "exec"}, text, false, false)
	return reply.Plain(), nil
}
