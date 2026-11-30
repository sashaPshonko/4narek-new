package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	funauthPoolInst   *funauthPool
	funauthBinderInst *funauthBinder
	funauthInitOnce   sync.Once

	// nick → last bind outcome: "pending" | "ok" | "no_accounts" | "fail:<err>"
	// Только для UI (что показать на фронте). НЕ блокирует запуск нового бинда.
	funauthNickState   = make(map[string]string)
	funauthNickStateMu sync.Mutex

	// FunTime на входе просит /vk|/tg — даже если nicks.json уже полный.
	funauthNeedBind   = make(map[string]funauthNeedBindRow)
	funauthNeedBindMu sync.Mutex
)

func initFunauth() {
	funauthInitOnce.Do(func() {
		funauthPoolInst = newFunauthPool()
		funauthBinderInst = newFunauthBinder(funauthPoolInst)
		funauthPoolInst.init()
		log.Printf("[funauth] native MTProto ready (UI /funauth/)")
	})
}

func registerFunauthHTTP(mux *http.ServeMux) {
	initFunauth()

	mux.HandleFunc("/funauth", recoverHTTP(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/funauth/", http.StatusFound)
	}))

	staticRoot, err := fs.Sub(funauthStaticFS, "funauth_static")
	if err != nil {
		log.Printf("[funauth] embed static: %v", err)
	} else {
		fileServer := http.FileServer(http.FS(staticRoot))
		mux.Handle("/funauth/", recoverHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/funauth/api/") {
				funauthAPI(w, r)
				return
			}
			r2 := *r
			u := *r.URL
			u.Path = strings.TrimPrefix(r.URL.Path, "/funauth")
			if u.Path == "" {
				u.Path = "/"
			}
			r2.URL = &u
			fileServer.ServeHTTP(w, &r2)
		})))
	}

	// SpookyTime: привязка ника к Telegram (@SpookyTimeBot); синхронный ответ с результатом (funauth_spooky.go)
	mux.HandleFunc("/api/funauth/spooky-bind", recoverHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body funauthBindReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		res := funauthSpookyBind(body.Nick, body.Password)
		log.Printf("[spooky-bind] %s ok=%v err=%s reply=%q", res.Nick, res.OK, res.Error, res.Reply)
		enqueueTelegramMessage(spookyBindResultMsg(res), "Markdown")
		funauthJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/api/funauth/bind", recoverHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body funauthBindReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		handleFunauthBindWS(body.Nick, body.Password, body.Anarchy)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true,"queued":true}`))
	}))

	mux.HandleFunc("/api/funauth/2fa", recoverHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body funauthBindReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		handleFunauthTwoFAWS(body.Nick, body.Anarchy)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true,"queued":true}`))
	}))

	mux.HandleFunc("/api/funauth/verified", recoverHTTP(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body funauthBindReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		handleFunauthVerifiedWS(body.Nick, body.Anarchy)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true,"verified":true}`))
	}))
}

func recoverHTTPHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				logPanic("http:"+r.URL.Path, recovered)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func funauthAPI(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/funauth/api")
	if path == "" {
		path = "/"
	}

	switch {
	case path == "/health" && r.Method == http.MethodGet:
		rosterBound, rosterTotal := funauthPoolInst.rosterStats()
		rosterPending := rosterTotal - rosterBound
		if rosterPending < 0 {
			rosterPending = 0
		}
		funauthJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"accounts":      len(funauthPoolInst.list()),
			"ready":         funauthPoolInst.readyCount(),
			"queue":         funauthBinderInst.queueLen(),
			"activeBinds":   funauthBinderInst.activeBindsCount(),
			"activeTG":      funauthBinderInst.activeTGCount(),
			"configured":    funauthPoolInst.configured(),
			"rosterTotal":   rosterTotal,
			"rosterBound":   rosterBound,
			"rosterPending": rosterPending,
			"needsBind":     funauthListNeedBind(),
		})
		return

	case path == "/tg-map" && r.Method == http.MethodGet:
		funauthJSON(w, http.StatusOK, map[string]any{"ok": true, "items": funauthPoolInst.tgMapView(r.URL.Query().Get("nick"))})
		return

	case path == "/settings" && r.Method == http.MethodGet:
		funauthJSON(w, http.StatusOK, map[string]any{
			"ok": true, "perAccount": funauthPoolInst.perAccountLimit(), "maxPerAccount": funauthMaxPerAccount,
		})
		return

	case path == "/settings" && r.Method == http.MethodPost:
		var body struct {
			PerAccount int `json:"perAccount"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&body); err != nil || body.PerAccount < 1 {
			funauthJSONErr(w, http.StatusBadRequest, "bad json")
			return
		}
		n := funauthPoolInst.setPerAccount(body.PerAccount)
		funauthJSON(w, http.StatusOK, map[string]any{"ok": true, "perAccount": n, "maxPerAccount": funauthMaxPerAccount})
		return

	case path == "/accounts" && r.Method == http.MethodGet:
		if !funauthPoolInst.configured() {
			funauthJSONErr(w, http.StatusServiceUnavailable, "funauth not ready")
			return
		}
		funauthJSON(w, http.StatusOK, funauthPoolInst.list())
		return

	case path == "/queue" && r.Method == http.MethodGet:
		funauthJSON(w, http.StatusOK, funauthBinderInst.status())
		return

	case path == "/login/start" && r.Method == http.MethodPost:
		funauthLoginStart(w, r)
		return

	case path == "/login/code" && r.Method == http.MethodPost:
		funauthLoginCode(w, r)
		return

	case path == "/login/password" && r.Method == http.MethodPost:
		funauthLoginPassword(w, r)
		return

	case path == "/login/authkey" && r.Method == http.MethodPost:
		funauthLoginAuthKey(w, r)
		return

	case path == "/login/authkey/batch" && r.Method == http.MethodPost:
		funauthLoginAuthKeyBatch(w, r)
		return

	case path == "/bind" && r.Method == http.MethodPost:
		var body funauthBindReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			funauthJSONErr(w, http.StatusBadRequest, "bad json")
			return
		}
		handleFunauthBindWS(body.Nick, body.Password, body.Anarchy)
		funauthJSON(w, http.StatusAccepted, map[string]any{"ok": true, "queued": true})
		return

	case path == "/2fa" && r.Method == http.MethodPost:
		var body funauthBindReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			funauthJSONErr(w, http.StatusBadRequest, "bad json")
			return
		}
		handleFunauthTwoFAWS(body.Nick, body.Anarchy)
		funauthJSON(w, http.StatusAccepted, map[string]any{"ok": true, "queued": true})
		return

	case path == "/scrub-chats" && r.Method == http.MethodPost:
		if !funauthPoolInst.configured() {
			funauthJSONErr(w, http.StatusServiceUnavailable, "funauth not ready")
			return
		}
		goSafe("funauth:scrub-http", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			n := funauthPoolInst.scrubBoundChats(ctx)
			log.Printf("[funauth] http scrub bound chats: %d", n)
		})
		funauthJSON(w, http.StatusAccepted, map[string]any{"ok": true, "queued": true})
		return

	case path == "/verified" && r.Method == http.MethodPost:
		var body funauthBindReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			funauthJSONErr(w, http.StatusBadRequest, "bad json")
			return
		}
		handleFunauthVerifiedWS(body.Nick, body.Anarchy)
		funauthJSON(w, http.StatusAccepted, map[string]any{"ok": true, "verified": true})
		return

	case strings.HasPrefix(path, "/accounts/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, "/accounts/")
		id = strings.Trim(id, "/")
		if id == "" {
			funauthJSONErr(w, http.StatusBadRequest, "id_required")
			return
		}
		if !funauthPoolInst.configured() {
			funauthJSONErr(w, http.StatusServiceUnavailable, "funauth not ready")
			return
		}
		_ = funauthPoolInst.remove(id)
		funauthJSON(w, http.StatusOK, map[string]any{"ok": true})
		return

	case path == "/bind-proxies" && r.Method == http.MethodGet:
		funauthJSON(w, http.StatusOK, funauthBindProxies.list())
		return

	case path == "/bind-proxies" && r.Method == http.MethodPost:
		var body struct {
			URL   string `json:"url"`
			Label string `json:"label"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			funauthJSONErr(w, http.StatusBadRequest, "bad json")
			return
		}
		view, err := funauthBindProxies.add(body.URL, body.Label)
		if err != nil {
			if err.Error() == "already_exists" {
				funauthJSONErr(w, http.StatusConflict, "already_exists")
				return
			}
			funauthJSONErr(w, http.StatusBadRequest, err.Error())
			return
		}
		funauthJSON(w, http.StatusOK, map[string]any{"ok": true, "proxy": view})
		return

	case path == "/bind-proxies/check" && r.Method == http.MethodPost:
		funauthJSON(w, http.StatusOK, map[string]any{"ok": true, "proxies": funauthBindProxies.checkAll()})
		return

	case strings.HasPrefix(path, "/bind-proxies/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, "/bind-proxies/")
		id = strings.Trim(id, "/")
		if id == "" {
			funauthJSONErr(w, http.StatusBadRequest, "id_required")
			return
		}
		if !funauthBindProxies.remove(id) {
			funauthJSONErr(w, http.StatusNotFound, "not_found")
			return
		}
		funauthJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	funauthJSONErr(w, http.StatusNotFound, "not_found")
}

func funauthLoginStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Phone string `json:"phone"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		funauthJSONErr(w, http.StatusBadRequest, "bad json")
		return
	}
	result, err := funauthPoolInst.loginStart(body.Phone)
	if err != nil {
		funauthWritePoolErr(w, err)
		return
	}
	out := map[string]any{"ok": true}
	for k, v := range result {
		out[k] = v
	}
	funauthJSON(w, http.StatusOK, out)
}

func funauthLoginCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Phone string `json:"phone"`
		Code  string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		funauthJSONErr(w, http.StatusBadRequest, "bad json")
		return
	}
	result, err := funauthPoolInst.loginCode(body.Phone, body.Code)
	if err != nil {
		funauthWritePoolErr(w, err)
		return
	}
	out := map[string]any{"ok": true}
	for k, v := range result {
		out[k] = v
	}
	funauthJSON(w, http.StatusOK, out)
}

func funauthLoginPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Phone    string `json:"phone"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		funauthJSONErr(w, http.StatusBadRequest, "bad json")
		return
	}
	result, err := funauthPoolInst.loginPassword(body.Phone, body.Password)
	if err != nil {
		funauthWritePoolErr(w, err)
		return
	}
	out := map[string]any{"ok": true}
	for k, v := range result {
		out[k] = v
	}
	funauthJSON(w, http.StatusOK, out)
}

func funauthLoginAuthKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AuthKey string `json:"auth_key"`
		Session string `json:"session"`
		DCID    int    `json:"dc_id"`
		Wait    bool   `json:"wait"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<18)).Decode(&body); err != nil {
		funauthJSONErr(w, http.StatusBadRequest, "bad json")
		return
	}
	raw := strings.TrimSpace(body.AuthKey)
	if raw == "" {
		raw = strings.TrimSpace(body.Session)
	}
	if body.Wait {
		view, err := funauthPoolInst.importAuthKey(raw, body.DCID)
		if err != nil {
			funauthWritePoolErr(w, err)
			return
		}
		funauthJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"queued":   false,
			"id":       view.ID,
			"phone":    view.Phone,
			"username": view.Username,
			"ready":    view.Ready,
			"full":     view.Full,
			"started":  view.Started,
		})
		return
	}
	view, err := funauthPoolInst.queueAuthKeyImport(raw, body.DCID)
	if err != nil {
		funauthWritePoolErr(w, err)
		return
	}
	funauthJSON(w, http.StatusAccepted, map[string]any{
		"ok":     true,
		"queued": true,
		"id":     view.ID,
		"phone":  view.Phone,
		"ready":  false,
	})
}

func funauthLoginAuthKeyBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Keys []string `json:"keys"`
		Text string   `json:"text"`
		DCID int      `json:"dc_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<22)).Decode(&body); err != nil {
		funauthJSONErr(w, http.StatusBadRequest, "bad json")
		return
	}
	keys := body.Keys
	if len(keys) == 0 && strings.TrimSpace(body.Text) != "" {
		keys = splitAuthKeyLines(body.Text)
	}
	if len(keys) == 0 {
		funauthJSONErr(w, http.StatusBadRequest, "keys_required")
		return
	}
	if len(keys) > 200 {
		funauthJSONErr(w, http.StatusBadRequest, "keys_limit: max 200")
		return
	}
	accepted, rejected := funauthPoolInst.queueAuthKeyImportBatch(keys, body.DCID)
	accOut := make([]map[string]any, 0, len(accepted))
	for _, v := range accepted {
		accOut = append(accOut, map[string]any{
			"id":    v.ID,
			"phone": v.Phone,
			"ready": false,
		})
	}
	funauthJSON(w, http.StatusAccepted, map[string]any{
		"ok":       true,
		"queued":   true,
		"accepted": len(accepted),
		"rejected": len(rejected),
		"accounts": accOut,
		"errors":   rejected,
	})
}

func funauthWritePoolErr(w http.ResponseWriter, err error) {
	msg := err.Error()
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, errFunauthNotConfigured):
		status = http.StatusServiceUnavailable
		msg = "funauth not ready"
	case strings.Contains(msg, "required") ||
		strings.Contains(msg, "not_started") ||
		strings.Contains(msg, "authkey_") ||
		strings.Contains(msg, "telethon_session") ||
		strings.Contains(msg, "dc_invalid"):
		status = http.StatusBadRequest
	}
	funauthJSONErr(w, status, msg)
}

type funauthBindReq struct {
	Nick     string `json:"nick"`
	Password string `json:"password"`
	Anarchy  int    `json:"anarchy"`
}

func funauthNickKey(nick string) string {
	return strings.ToLower(strings.TrimSpace(nick))
}

type funauthNeedBindRow struct {
	Nick    string `json:"nick"`
	Anarchy int    `json:"anarchy,omitempty"`
	At      string `json:"at"`
}

func funauthMarkNeedBind(nick string, anarchy int) {
	key := funauthNickKey(nick)
	if key == "" {
		return
	}
	funauthNeedBindMu.Lock()
	funauthNeedBind[key] = funauthNeedBindRow{
		Nick:    strings.TrimSpace(nick),
		Anarchy: anarchy,
		At:      time.Now().UTC().Format(time.RFC3339),
	}
	funauthNeedBindMu.Unlock()
	// FunTime уже просит /tg — ложный game-verified с прошлой сессии не должен
	// держать roster «закрытым» и прятать ник на фронте.
	if funauthPoolInst != nil {
		funauthPoolInst.forgetVerified(nick)
	}
}

func funauthClearNeedBind(nick string) {
	key := funauthNickKey(nick)
	if key == "" {
		return
	}
	funauthNeedBindMu.Lock()
	delete(funauthNeedBind, key)
	funauthNeedBindMu.Unlock()
}

func funauthListNeedBind() []funauthNeedBindRow {
	funauthNeedBindMu.Lock()
	defer funauthNeedBindMu.Unlock()
	out := make([]funauthNeedBindRow, 0, len(funauthNeedBind))
	for _, row := range funauthNeedBind {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Anarchy != out[j].Anarchy {
			return out[i].Anarchy < out[j].Anarchy
		}
		return strings.ToLower(out[i].Nick) < strings.ToLower(out[j].Nick)
	})
	return out
}

// funauthMayStartBind — проверка «этот ник уже в очереди/выполняется?».
// Больше никаких pending-флагов: смотрим реальное состояние binder'а.
// Если job зависнет или процесс упадёт — состояние не заблокируется.
func funauthMayStartBind(nick string) (ok bool, reason string) {
	initFunauth()
	if funauthBinderInst == nil {
		return false, "binder_nil"
	}
	if funauthBinderInst.isBusy(nick) {
		return false, "already_pending"
	}
	return true, ""
}

// funauthMayStartTwoFA — то же самое: один активный job на ник.
func funauthMayStartTwoFA(nick string) (ok bool, reason string) {
	return funauthMayStartBind(nick)
}

// funauthSetNickState — только для UI. НЕ влияет на возможность запуска.
func funauthSetNickState(nick, state string) {
	key := funauthNickKey(nick)
	if key == "" {
		return
	}
	funauthNickStateMu.Lock()
	funauthNickState[key] = state
	funauthNickStateMu.Unlock()
}

// handleFunauthBindWS — очередь bind; 1 MC = 1 TG.
func handleFunauthBindWS(nick, password string, anarchy int) {
	initFunauth()
	nick = strings.TrimSpace(nick)
	password = strings.TrimSpace(password)
	if nick == "" || password == "" {
		log.Printf("[funauth] skip empty nick/password")
		return
	}
	funauthMarkNeedBind(nick, anarchy)
	if ok, why := funauthMayStartBind(nick); !ok {
		log.Printf("[funauth] skip %s (%s)", nick, why)
		funauthSetNickState(nick, "busy")
		broadcastFunauthResult(map[string]interface{}{
			"action": "funauth_result",
			"ok":     false,
			"nick":   nick,
			"error":  "skipped:" + why,
		})
		return
	}
	funauthSetNickState(nick, "pending")

	goSafe("funauth:bind:"+nick, func() {
		log.Printf("[funauth] bind start %s", nick)

		if funauthPoolInst == nil || !funauthPoolInst.configured() {
			log.Printf("[funauth] not ready for %s", nick)
			funauthSetNickState(nick, "no_accounts")
			enqueueTelegramMessage(
				fmt.Sprintf("⚠️ FunAuth недоступен для `%s`", nick),
				"Markdown",
			)
			broadcastFunauthResult(map[string]interface{}{
				"action": "funauth_result",
				"ok":     false,
				"nick":   nick,
				"error":  "funauth_not_configured",
			})
			return
		}

		result := funauthBinderInst.Bind(nick, password, anarchy)

		if result.Error == "busy" || result.Error == "already_pending" {
			funauthSetNickState(nick, "busy")
			log.Printf("[funauth] bind busy %s", nick)
			broadcastFunauthResult(map[string]interface{}{
				"action": "funauth_result",
				"ok":     false,
				"nick":   nick,
				"error":  "busy",
			})
			return
		}

		if result.Error == "no_accounts" {
			funauthSetNickState(nick, "no_accounts")
			msg := fmt.Sprintf(
				"🚨 FunAuth: нет свободных TG-аккаунтов для `%s`\nДобавь акк: http://127.0.0.1:8080/funauth/",
				nick,
			)
			enqueueTelegramMessage(msg, "Markdown")
			broadcastFunauthResult(map[string]interface{}{
				"action": "funauth_no_accounts",
				"ok":     false,
				"nick":   nick,
				"error":  "no_accounts",
			})
			return
		}

		if result.Error == "all_accounts_busy" || result.Error == "all_on_other_anarchies" {
			funauthSetNickState(nick, "no_accounts")
			msg := fmt.Sprintf(
				"🚨 FunAuth: все TG уже привязаны к MC — `%s`\nНужен ещё TG: http://127.0.0.1:8080/funauth/",
				nick,
			)
			enqueueTelegramMessage(msg, "Markdown")
			broadcastFunauthResult(map[string]interface{}{
				"action": "funauth_no_accounts",
				"ok":     false,
				"nick":   nick,
				"error":  "all_accounts_busy",
			})
			return
		}

		if result.OK {
			funauthSetNickState(nick, "ok")
			funauthClearNeedBind(nick)
			log.Printf("[funauth] ok %s via %s", nick, result.TgPhone)
			enqueueTelegramMessage(
				fmt.Sprintf("✅ FunAuth: `%s` привязан (tg %s), 2FA выкл", nick, result.TgPhone),
				"Markdown",
			)
		} else {
			funauthSetNickState(nick, "fail:"+result.Error)
			log.Printf("[funauth] fail %s: %s", nick, result.Error)
			enqueueTelegramMessage(
				fmt.Sprintf("❌ FunAuth fail `%s`: %s", nick, result.Error),
				"Markdown",
			)
		}
		broadcastFunauthResult(map[string]interface{}{
			"action":  "funauth_result",
			"ok":      result.OK,
			"nick":    nick,
			"tgPhone": result.TgPhone,
			"error":   result.Error,
		})
	})
}

// handleFunauthVerifiedWS — 5с на анке без «чтобы двигаться» → в игре без запроса /tg.
func handleFunauthVerifiedWS(nick string, anarchy int) {
	initFunauth()
	nick = strings.TrimSpace(nick)
	if nick == "" {
		log.Printf("[funauth] verified skip empty nick")
		return
	}
	if funauthPoolInst == nil {
		return
	}
	// **НОВОЕ:** бот зашёл на анку и прожил 5с без /vk → привязка прямо
	// сейчас не требуется. Снимаем needBind ВСЕГДА, до проверок
	// nickBound/nickVerified. Иначе если needBind был выставлен раньше
	// (по /vk), а потом бот зашёл без /vk — фронт вечно показывает
	// «просит привязку» для работающего бота.
	funauthClearNeedBind(nick)
	if funauthPoolInst.nickBound(nick) {
		log.Printf("[funauth] verified skip %s (nicks.json)", nick)
		return
	}
	if funauthPoolInst.nickVerified(nick) {
		return
	}
	if anarchy <= 0 {
		anarchy = funauthPoolInst.rosterAnarchy(nick)
	}
	funauthPoolInst.rememberVerified(nick, anarchy)
}

// handleFunauthTwoFAWS — только `/2fa nick` с TG-акка, к которому ник уже привязан.
func handleFunauthTwoFAWS(nick string, anarchy int) {
	initFunauth()
	nick = strings.TrimSpace(nick)
	if nick == "" {
		log.Printf("[funauth] 2fa skip empty nick")
		return
	}
	// после неудачи ник ждёт паузу (1…30 мин; без TG — 6 ч): бот просит 2FA на каждом заходе, TG не дёргаем зря
	if wait, lastErr, logNow := funauthTwoFAWait(nick); wait > 0 {
		if logNow {
			log.Printf("[funauth] 2fa %s: пауза ещё %s после «%s»", nick, wait.Round(time.Second), lastErr)
		}
		return
	}
	if ok, why := funauthMayStartTwoFA(nick); !ok {
		log.Printf("[funauth] 2fa skip %s (%s)", nick, why)
		funauthSetNickState(nick, "busy")
		broadcastFunauthResult(map[string]interface{}{
			"action": "funauth_result",
			"ok":     false,
			"nick":   nick,
			"error":  "skipped:" + why,
			"mode":   "twofa",
		})
		return
	}
	funauthSetNickState(nick, "pending")

	goSafe("funauth:2fa:"+nick, func() {
		log.Printf("[funauth] 2fa start %s", nick)

		if funauthPoolInst == nil || !funauthPoolInst.configured() {
			log.Printf("[funauth] not ready for 2fa %s", nick)
			funauthSetNickState(nick, "no_accounts")
			broadcastFunauthResult(map[string]interface{}{
				"action": "funauth_result",
				"ok":     false,
				"nick":   nick,
				"error":  "funauth_not_configured",
				"mode":   "twofa",
			})
			return
		}

		result := funauthBinderInst.TwoFA(nick, anarchy)
		funauthTwoFANote(nick, result.OK, result.Error)

		if result.Error == "busy" || result.Error == "already_pending" {
			funauthSetNickState(nick, "busy")
			log.Printf("[funauth] 2fa busy %s", nick)
			broadcastFunauthResult(map[string]interface{}{
				"action": "funauth_result",
				"ok":     false,
				"nick":   nick,
				"error":  "busy",
				"mode":   "twofa",
			})
			return
		}

		if result.Error == funauthErrTGLost {
			funauthSetNickState(nick, "fail:"+funauthErrTGLost)
			enqueueTelegramMessage(
				fmt.Sprintf("🚨 FunAuth 2FA: TG ника `%s` удалён или без доступа — 2FA не выключить, нужен новый ник", nick),
				"Markdown",
			)
			broadcastFunauthResult(map[string]interface{}{
				"action": "funauth_result",
				"ok":     false,
				"nick":   nick,
				"error":  funauthErrTGLost,
				"mode":   "twofa",
			})
			return
		}

		if result.Error == "no_accounts" || result.Error == "no_bound_account" {
			funauthSetNickState(nick, "no_accounts")
			enqueueTelegramMessage(
				fmt.Sprintf("🚨 FunAuth 2FA: нет TG-акка для `%s` (нужен тот, с которого биндили)", nick),
				"Markdown",
			)
			broadcastFunauthResult(map[string]interface{}{
				"action": "funauth_no_accounts",
				"ok":     false,
				"nick":   nick,
				"error":  result.Error,
				"mode":   "twofa",
			})
			return
		}

		if result.OK {
			funauthSetNickState(nick, "ok")
			funauthClearNeedBind(nick)
			log.Printf("[funauth] 2fa ok %s via %s", nick, result.TgPhone)
			enqueueTelegramMessage(
				fmt.Sprintf("✅ FunAuth 2FA: `%s` выкл (tg %s)", nick, result.TgPhone),
				"Markdown",
			)
		} else {
			funauthSetNickState(nick, "fail:"+result.Error)
			log.Printf("[funauth] 2fa fail %s: %s", nick, result.Error)
			enqueueTelegramMessage(
				fmt.Sprintf("❌ FunAuth 2FA fail `%s`: %s", nick, result.Error),
				"Markdown",
			)
		}
		broadcastFunauthResult(map[string]interface{}{
			"action":  "funauth_result",
			"ok":      result.OK,
			"nick":    nick,
			"tgPhone": result.TgPhone,
			"error":   result.Error,
			"mode":    "twofa",
		})
	})
}

func broadcastFunauthResult(payload map[string]interface{}) {
	select {
	case broadcast <- payload:
	default:
		log.Println("[funauth] broadcast buffer full")
	}
}

func funauthJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func funauthJSONErr(w http.ResponseWriter, status int, msg string) {
	funauthJSON(w, status, map[string]any{"ok": false, "error": msg})
}

// funauthRoster — anarchy → lowercased nicks. Живые ники из bots/*.json / presence.
type funauthRoster map[int]map[string]struct{}

func (r funauthRoster) anarchyForNick(nick string) int {
	if len(r) == 0 {
		return 0
	}
	key := strings.ToLower(strings.TrimSpace(nick))
	for an, nicks := range r {
		if _, ok := nicks[key]; ok {
			return an
		}
	}
	return 0
}

// globalProgress — по всем анархиям из roster: сколько ников уже привязано (TG или game verified).
func (r funauthRoster) globalProgress(nickToAccount map[string]string, verified map[string]bool) (bound, total int) {
	if len(r) == 0 {
		return 0, 0
	}
	for _, nicks := range r {
		for nick := range nicks {
			total++
			if nickToAccount[nick] != "" {
				bound++
				continue
			}
			if verified != nil && verified[nick] {
				bound++
			}
		}
	}
	return bound, total
}
