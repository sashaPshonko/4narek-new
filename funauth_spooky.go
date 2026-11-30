package main

// Привязка ников SpookyTime к Telegram (@SpookyTimeBot, канал @spookytimenet).
//
// Отдельный модуль, FunTime-привязку (funauth_binder.go) не трогает: у неё свои правила (по 3 ника на TG,
// удаление заполненных TG, TG привязан к анархии, 2FA). Здесь берётся любой готовый TG-аккаунт из того же пула
// (его сессии, MTProto, приём сообщений бота), под jobMu отправляется команда и ждётся ответ.
//
// Формат команды и признаки ответа можно менять без пересборки: файл spooky_bind.json рядом с бинарём
//   {"format": "/tg {nick} {password}", "ok": "привяз|успешн", "fail": "не удалось|ошиб|неверн",
//    "bot": "SpookyTimeBot", "channel": "spookytimenet", "reply_timeout_sec": 20}
// читается при каждом запросе. Если Spooky просит другое (код вместо пароля и т.п.) — подправить format/ok и повторить.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/tg"
)

const spookyBindConfigFile = "spooky_bind.json"

type spookyBindConfig struct {
	Format          string `json:"format"`
	OK              string `json:"ok"`
	Fail            string `json:"fail"`
	Bot             string `json:"bot"`
	Channel         string `json:"channel"`
	ReplyTimeoutSec int    `json:"reply_timeout_sec"`
}

func loadSpookyBindConfig() spookyBindConfig {
	c := spookyBindConfig{
		Format:          "/tg {nick} {password}",
		OK:              `привяз|успешн|получил`,
		Fail:            `не удалось|ошиб|неверн|не найден|лимит|слишком много`,
		Bot:             "SpookyTimeBot",
		Channel:         "spookytimenet",
		ReplyTimeoutSec: 20,
	}
	if raw, err := os.ReadFile(spookyBindConfigFile); err == nil {
		var f spookyBindConfig
		if json.Unmarshal(raw, &f) == nil {
			if f.Format != "" {
				c.Format = f.Format
			}
			if f.OK != "" {
				c.OK = f.OK
			}
			if f.Fail != "" {
				c.Fail = f.Fail
			}
			if f.Bot != "" {
				c.Bot = strings.TrimPrefix(f.Bot, "@")
			}
			if f.Channel != "" {
				c.Channel = strings.TrimPrefix(f.Channel, "@")
			}
			if f.ReplyTimeoutSec > 0 {
				c.ReplyTimeoutSec = f.ReplyTimeoutSec
			}
		}
	}
	return c
}

// spookyStarted — каким TG уже слали /start боту Spooky (в памяти; повторный /start безвреден).
var (
	spookyStartedMu sync.Mutex
	spookyStarted   = map[string]bool{}
)

type spookyBindResult struct {
	OK      bool   `json:"ok"`
	Nick    string `json:"nick"`
	TgPhone string `json:"tgPhone,omitempty"`
	Error   string `json:"error,omitempty"`
	Reply   string `json:"reply,omitempty"`
}

// spookyPickAccount — любой готовый, свободный TG. FunTime-учёт (привязанные ники, лимиты) не учитываем.
func (p *funauthPool) spookyPickAccount(tag string, tried map[string]struct{}) *funauthAccount {
	p.mu.Lock()
	defer p.mu.Unlock()
	var best *funauthAccount
	for _, acc := range p.accounts {
		if _, skip := tried[acc.meta.ID]; skip {
			continue
		}
		if !acc.ready || acc.api == nil || acc.stopped {
			continue
		}
		if time.Now().Before(acc.floodUntil) || acc.claimedBy != "" {
			continue
		}
		if best == nil || acc.meta.Phone < best.meta.Phone {
			best = acc
		}
	}
	if best != nil {
		best.claimedBy = tag
	}
	return best
}

// funauthSpookyBind — привязать ник к Telegram. Блокирует до результата (до ~2 минут).
func funauthSpookyBind(nick, password string) spookyBindResult {
	initFunauth()
	nick = strings.TrimSpace(nick)
	password = strings.TrimSpace(password)
	if nick == "" || password == "" {
		return spookyBindResult{Nick: nick, Error: "nick_password_required"}
	}
	if funauthPoolInst == nil || !funauthPoolInst.configured() {
		return spookyBindResult{Nick: nick, Error: "funauth_not_configured"}
	}
	cfg := loadSpookyBindConfig()
	okRe, err1 := regexp.Compile("(?i)" + cfg.OK)
	failRe, err2 := regexp.Compile("(?i)" + cfg.Fail)
	if err1 != nil || err2 != nil {
		return spookyBindResult{Nick: nick, Error: "bad_spooky_bind_regexp"}
	}
	text := strings.NewReplacer("{nick}", nick, "{password}", password).Replace(cfg.Format)

	tried := map[string]struct{}{}
	var last spookyBindResult
	for attempt := 0; attempt < 5; attempt++ {
		acc := funauthPoolInst.spookyPickAccount("spooky:"+strings.ToLower(nick), tried)
		if acc == nil {
			if last.Error != "" {
				return last
			}
			return spookyBindResult{Nick: nick, Error: "no_accounts"}
		}
		tried[acc.meta.ID] = struct{}{}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		res, retry := spookyBindOnAccount(ctx, acc, nick, text, cfg, okRe, failRe)
		cancel()
		funauthPoolInst.releaseClaim(acc)
		last = res
		if res.OK || !retry {
			return res
		}
		log.Printf("[spooky-bind] %s: TG %s не подошёл (%s), пробую следующий", nick, acc.meta.Phone, res.Error)
	}
	return last
}

func spookyBindOnAccount(
	ctx context.Context,
	acc *funauthAccount,
	nick, text string,
	cfg spookyBindConfig,
	okRe, failRe *regexp.Regexp,
) (spookyBindResult, bool) {
	res := spookyBindResult{Nick: nick, TgPhone: acc.meta.Phone}
	api := acc.api
	if api == nil {
		res.Error = "account_offline"
		return res, true
	}
	acc.jobMu.Lock()
	defer acc.jobMu.Unlock()

	// id бота: по нему handleBotMessage пропускает его сообщения в acc.botMsg
	if acc.spookyBotID == 0 {
		r, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: cfg.Bot})
		if err != nil {
			res.Error = err.Error()
			return res, funauthRetryNextAccount(res.Error)
		}
		for _, u := range r.Users {
			if user, ok := u.(*tg.User); ok && strings.EqualFold(user.Username, cfg.Bot) {
				acc.spookyBotID = user.ID
			}
		}
		if acc.spookyBotID == 0 {
			res.Error = "spooky_bot_not_resolved"
			return res, false
		}
	}

	sender := message.NewSender(api)
	if cfg.Channel != "" {
		if _, err := sender.Resolve(cfg.Channel).Join(ctx); err != nil &&
			!strings.Contains(strings.ToLower(err.Error()), "already") {
			log.Printf("[spooky-bind] join @%s: %v", cfg.Channel, err)
		}
	}
	spookyStartedMu.Lock()
	started := spookyStarted[acc.meta.ID]
	spookyStarted[acc.meta.ID] = true
	spookyStartedMu.Unlock()
	if !started {
		if _, err := sender.Resolve(cfg.Bot).Text(ctx, "/start"); err != nil {
			res.Error = err.Error()
			return res, funauthRetryNextAccount(res.Error)
		}
		time.Sleep(1200 * time.Millisecond)
	}

	reply, err := spookySendAndWait(ctx, sender, acc, cfg, text, func(m string) bool {
		return okRe.MatchString(m) || failRe.MatchString(m)
	})
	if err != nil {
		res.Error = err.Error()
		return res, funauthRetryNextAccount(res.Error)
	}
	res.Reply = truncateRunes(reply, 300)
	if okRe.MatchString(reply) && !failRe.MatchString(reply) {
		res.OK = true
		return res, false
	}
	res.Error = "bind_failed_reply"
	return res, false
}

func spookySendAndWait(
	ctx context.Context,
	sender *message.Sender,
	acc *funauthAccount,
	cfg spookyBindConfig,
	text string,
	match func(string) bool,
) (string, error) {
drain:
	for {
		select {
		case <-acc.botMsg:
		default:
			break drain
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.ReplyTimeoutSec)*time.Second)
	defer cancel()
	if _, err := sender.Resolve(cfg.Bot).Text(waitCtx, text); err != nil {
		return "", err
	}
	var seen []string
	for {
		select {
		case <-waitCtx.Done():
			if len(seen) > 0 {
				// ответ был, но ни на ok, ни на fail не похож: отдаём его, чтобы подправить spooky_bind.json
				return seen[len(seen)-1], nil
			}
			return "", errors.New("reply_timeout")
		case msg := <-acc.botMsg:
			seen = append(seen, msg)
			if match(msg) {
				return msg, nil
			}
		}
	}
}

// spookyBindResultMsg — текст для уведомления в Telegram о результате привязки.
func spookyBindResultMsg(r spookyBindResult) string {
	if r.OK {
		return fmt.Sprintf("✅ Spooky: `%s` привязан к Telegram (tg %s)", r.Nick, r.TgPhone)
	}
	return fmt.Sprintf("❌ Spooky bind `%s`: %s %s", r.Nick, r.Error, r.Reply)
}

var (
	spookyBindMu       sync.Mutex
	spookyBindInFlight = map[string]struct{}{}
)

// handleSpookyBindWS — привязка по запросу бота (funauth_bind с server=spookytime.net).
// Бот шлёт запрос на каждое предупреждение сервера, поэтому один ник держим одним запуском за раз.
func handleSpookyBindWS(nick, password string) {
	key := strings.ToLower(strings.TrimSpace(nick))
	if key == "" {
		return
	}
	spookyBindMu.Lock()
	if _, busy := spookyBindInFlight[key]; busy {
		spookyBindMu.Unlock()
		return
	}
	spookyBindInFlight[key] = struct{}{}
	spookyBindMu.Unlock()
	goSafe("spooky:bind:"+key, func() {
		defer func() {
			spookyBindMu.Lock()
			delete(spookyBindInFlight, key)
			spookyBindMu.Unlock()
		}()
		res := funauthSpookyBind(nick, password)
		log.Printf("[spooky-bind] %s ok=%v err=%s reply=%q", res.Nick, res.OK, res.Error, res.Reply)
		enqueueTelegramMessage(spookyBindResultMsg(res), "Markdown")
	})
}
