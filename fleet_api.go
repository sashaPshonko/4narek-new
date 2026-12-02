package main

import (
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

type bannedBotView struct {
	Username string `json:"username"`
	Anarchy  any    `json:"anarchy"`
	GoType   string `json:"go_type,omitempty"`
	BannedAt string `json:"banned_at,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Kind     string `json:"kind,omitempty"` // staff_check → «проверка» в UI
	Source   string `json:"source,omitempty"` // оркестратор / анархия-группа
	IP       string `json:"ip,omitempty"`
}

// authFaultView — неверный пароль / мёртвая прокси (не бан FunTime).
type authFaultView struct {
	Username string `json:"username"`
	Anarchy  any    `json:"anarchy"`
	GoType   string `json:"go_type,omitempty"`
	Kind     string `json:"kind"` // bad_password | proxy_error
	At       string `json:"at,omitempty"`
	Reason   string `json:"reason,omitempty"`
	IP       string `json:"ip,omitempty"`
}

// proxyFaultView — один неисправный прокси и боты, которые на нём сидят.
type proxyFaultView struct {
	IP     string   `json:"ip"`
	Bots   []string `json:"bots"`
	Reason string   `json:"reason,omitempty"`
	At     string   `json:"at,omitempty"`
}

// aggregateProxyFaults — из auth_faults берёт proxy_error и группирует по ip прокси.
func aggregateProxyFaults(faults []authFaultView) []proxyFaultView {
	byIP := make(map[string]*proxyFaultView)
	var order []string
	for _, f := range faults {
		if f.Kind != "proxy_error" || strings.TrimSpace(f.IP) == "" {
			continue
		}
		pf, ok := byIP[f.IP]
		if !ok {
			pf = &proxyFaultView{IP: f.IP}
			byIP[f.IP] = pf
			order = append(order, f.IP)
		}
		pf.Bots = append(pf.Bots, f.Username)
		if f.At != "" && f.At > pf.At {
			pf.At = f.At
			pf.Reason = f.Reason
		}
		if pf.Reason == "" {
			pf.Reason = f.Reason
		}
	}
	out := make([]proxyFaultView, 0, len(order))
	for _, ip := range order {
		out = append(out, *byIP[ip])
	}
	return out
}

type clanOwnerView struct {
	Username  string `json:"username"`
	Anarchy   any    `json:"anarchy"`
	Status    string `json:"status"` // pending|ok|banned|error
	Banned    bool   `json:"banned"`
	BannedAt  string `json:"banned_at,omitempty"`
	Reason    string `json:"reason,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
	IP        string `json:"ip,omitempty"`
}

type fleetAnarchyView struct {
	Anarchy int             `json:"anarchy"`
	Banned  []bannedBotView `json:"banned"`
	Count   int             `json:"count"`
}

type fleetOverview struct {
	OK              bool                `json:"ok"`
	UpdatedAt       time.Time           `json:"updated_at"`
	Total           int                 `json:"total_banned"`
	PersistedBanned int                 `json:"persisted_banned"`
	Anarchies       []fleetAnarchyView  `json:"anarchies"`
	Banned          []bannedBotView     `json:"banned"`
	AuthFaults      []authFaultView     `json:"auth_faults"`
	AuthFaultCount  int                 `json:"auth_fault_count"`
	// ProxyFaults — прокси с неисправностью (kind=proxy_error), сгруппированы по ip: что заменять.
	ProxyFaults     []proxyFaultView    `json:"proxy_faults"`
	ProxyFaultCount int                 `json:"proxy_fault_count"`
	ClanOwners      []clanOwnerView     `json:"clan_owners"`
	BannedIPs       []bannedIPView      `json:"banned_ips"`
	AssignedProxies []assignedProxyView `json:"assigned_proxies"`
	BannedIPCount   int                 `json:"banned_ip_count"`
	StaffChecks     []staffCheckView    `json:"staff_checks"`
	StaffCheckCount int                 `json:"staff_check_count"`
	StaffCheckLive  int                 `json:"staff_check_live"`
	// LowMoney — анархии, куда надо зайти и закинуть денег (см. fleet_low_money.go).
	LowMoney []lowMoneyAnarchyView `json:"low_money"`
}

// clientBannedBots — снимок забаненных с каждого WS-оркестратора.
var clientBannedBots = make(map[*websocket.Conn][]bannedBotView)

// clientAuthFaults — неверный пароль / прокси с каждого оркестратора.
var clientAuthFaults = make(map[*websocket.Conn][]authFaultView)

// clientClanOwners — статусы владельцев кланов с каждого WS-оркестратора.
var clientClanOwners = make(map[*websocket.Conn][]clanOwnerView)

func registerFleetHTTP(mux *http.ServeMux) {
	mux.HandleFunc("/fleet", recoverHTTP(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/fleet/", http.StatusFound)
	}))
	mux.HandleFunc("/api/clan-owner", recoverHTTP(handleClanOwnerHTTP))
	mux.HandleFunc("/api/banned-ip", recoverHTTP(handleBannedIPHTTP))
	mux.HandleFunc("/api/fleet/launch", recoverHTTP(handleFleetLaunchHTTP))
	mux.HandleFunc("/api/fleet/clan-needed", recoverHTTP(handleClanNeededHTTP))
	mux.HandleFunc("/api/fleet/clan-setup-result", recoverHTTP(handleClanSetupResultHTTP))
	mux.HandleFunc("/fleet/api/staff-check", recoverHTTP(handleStaffCheckHTTP))
	mux.HandleFunc("/fleet/api/desk-chat", recoverHTTP(handleDeskChatHTTP))

	staticRoot, err := fs.Sub(fleetStaticFS, "fleet_static")
	if err != nil {
		log.Printf("[fleet] embed static: %v", err)
		return
	}
	fileServer := http.FileServer(http.FS(staticRoot))

	mux.Handle("/fleet/", recoverHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/fleet/api/") {
			fleetAPI(w, r)
			return
		}
		r2 := *r
		u := *r.URL
		u.Path = strings.TrimPrefix(r.URL.Path, "/fleet")
		if u.Path == "" {
			u.Path = "/"
		}
		r2.URL = &u
		fileServer.ServeHTTP(w, &r2)
	})))
	// «Мало денег» должно отсчитывать 20 минут и когда панель никто не смотрит
	go func() {
		for range time.Tick(time.Minute) {
			mutex.RLock()
			_ = collectLowMoneyLocked(time.Now())
			mutex.RUnlock()
		}
	}()
	log.Printf("[fleet] dashboard ready at /fleet/")
}

func handleClanOwnerHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var body clanOwnerView
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Username) == "" {
		http.Error(w, "username required", http.StatusBadRequest)
		return
	}
	if body.Banned || body.Status == "banned" {
		body.Banned = true
		body.Status = "banned"
	} else if body.Status == "" {
		body.Status = "ok"
	}
	if body.CheckedAt == "" {
		body.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	}
	ingestClanOwnersFromPresence([]clanOwnerView{body})
	if body.Banned && normalizeProxyHost(body.IP) != "" {
		setBannedIP(body.IP, true, body.Reason, body.Username, "clan-owner")
	}
	log.Printf("[fleet] clan-owner http %s an=%v status=%s banned=%v ip=%s", body.Username, body.Anarchy, body.Status, body.Banned, body.IP)
	fleetJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func fleetAPI(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/fleet/api")
	if path == "/overview" && r.Method == http.MethodGet {
		fleetJSON(w, http.StatusOK, buildFleetOverview())
		return
	}
	if path == "/ip" {
		handleBannedIPHTTP(w, r)
		return
	}
	if path == "/ips/mark-used" {
		handleMarkUsedIPsHTTP(w, r)
		return
	}
	if path == "/staff-check" {
		handleStaffCheckHTTP(w, r)
		return
	}
	if path == "/desk-chat" {
		handleDeskChatHTTP(w, r)
		return
	}
	fleetJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"})
}

func fleetJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func setClientBannedBots(ws *websocket.Conn, raw []bannedBotView) {
	out := dedupeBannedBots(raw)
	clientBannedBots[ws] = out
	ingestBannedBotsFromPresence(out)
}

func setClientAuthFaults(ws *websocket.Conn, raw []authFaultView) {
	clientAuthFaults[ws] = dedupeAuthFaults(raw)
}

func dedupeAuthFaults(raw []authFaultView) []authFaultView {
	if len(raw) == 0 {
		return nil
	}
	out := make([]authFaultView, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, b := range raw {
		u := strings.TrimSpace(b.Username)
		if u == "" {
			continue
		}
		key := strings.ToLower(u)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		b.Username = u
		kind := strings.TrimSpace(b.Kind)
		if kind == "" {
			kind = "bad_password"
		}
		b.Kind = kind
		out = append(out, b)
	}
	return out
}

func collectAuthFaultsLocked() []authFaultView {
	byUser := make(map[string]authFaultView)
	for _, list := range clientAuthFaults {
		for _, b := range list {
			key := strings.ToLower(b.Username)
			if prev, ok := byUser[key]; ok {
				if b.At != "" && (prev.At == "" || b.At > prev.At) {
					byUser[key] = b
				}
				continue
			}
			byUser[key] = b
		}
	}
	out := make([]authFaultView, 0, len(byUser))
	for _, b := range byUser {
		out = append(out, b)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := anarchyInt(out[i].Anarchy), anarchyInt(out[j].Anarchy)
		if ai != aj {
			return ai < aj
		}
		return out[i].Username < out[j].Username
	})
	return out
}

func dedupeBannedBots(raw []bannedBotView) []bannedBotView {
	if len(raw) == 0 {
		return nil
	}
	out := make([]bannedBotView, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, b := range raw {
		u := strings.TrimSpace(b.Username)
		if u == "" {
			continue
		}
		key := strings.ToLower(u)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		b.Username = u
		out = append(out, b)
	}
	return out
}

func setClientClanOwners(ws *websocket.Conn, raw []clanOwnerView) {
	if len(raw) == 0 {
		clientClanOwners[ws] = nil
		refreshLiveOwnersLocked()
		return
	}
	out := make([]clanOwnerView, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, b := range raw {
		u := strings.TrimSpace(b.Username)
		if u == "" {
			continue
		}
		key := strings.ToLower(u)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		b.Username = u
		if b.Status == "" {
			if b.Banned {
				b.Status = "banned"
			} else {
				b.Status = "pending"
			}
		}
		out = append(out, b)
	}
	clientClanOwners[ws] = out
	refreshLiveOwnersLocked()
	ingestClanOwnersFromPresence(out)
}

func anarchyInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

func buildFleetOverview() fleetOverview {
	now := time.Now()
	roster := banConfigRoster()
	prunePersistedBansNotInRoster(roster)
	pruneFalseGlobalBansFromPersist()
	prunePersistedOwnerBansNotInConfig(currentClanOwnerRoster())

	mutex.RLock()
	defer mutex.RUnlock()

	byUser := mergeLiveAndPersistedBanned()
	persistedOnly := 0
	for key, b := range byUser {
		live := false
		for _, list := range clientBannedBots {
			for _, x := range list {
				if banUserKey(x.Username) == key {
					live = true
					break
				}
			}
			if live {
				break
			}
		}
		if !live {
			b.Source = "persisted"
			byUser[key] = b
			persistedOnly++
		}
	}
	_ = persistedOnly

	all := make([]bannedBotView, 0, len(byUser))
	for _, b := range byUser {
		all = append(all, b)
	}
	sort.SliceStable(all, func(i, j int) bool {
		ai, aj := anarchyInt(all[i].Anarchy), anarchyInt(all[j].Anarchy)
		if ai != aj {
			return ai < aj
		}
		return all[i].Username < all[j].Username
	})

	running := collectRunningAnarchiesLocked()
	visible := filterBannedForFleet(all, running, roster)
	tagBansFromStaffChecks(visible)
	anarchies := groupBannedByAnarchy(visible)

	persistedCount := 0
	fleetPersistMu.RLock()
	persistedCount = len(persistedBannedBots)
	fleetPersistMu.RUnlock()

	owners := filterClanOwnersForFleet(
		applyPersistedClanOwnerBans(collectClanOwnersLocked()),
		running,
		currentClanOwnerRoster(),
	)

	bannedIPs := listBannedIPs()
	faults := collectAuthFaultsLocked()
	proxyFaults := aggregateProxyFaults(faults)
	checks := listStaffChecksForAPI()
	live := 0
	totalChecks := 0
	for _, c := range checks {
		if c.ID == "loose" {
			continue
		}
		totalChecks++
		if c.Status == "live" {
			live++
		}
	}
	return fleetOverview{
		OK:              true,
		UpdatedAt:       now,
		Total:           len(visible),
		PersistedBanned: persistedCount,
		Anarchies:       anarchies,
		Banned:          visible,
		AuthFaults:      faults,
		AuthFaultCount:  len(faults),
		ProxyFaults:     proxyFaults,
		ProxyFaultCount: len(proxyFaults),
		ClanOwners:      owners,
		BannedIPs:       bannedIPs,
		AssignedProxies: loadAssignedProxies(),
		BannedIPCount:   len(bannedIPs),
		StaffChecks:     checks,
		StaffCheckCount: totalChecks,
		StaffCheckLive:  live,
		LowMoney:        collectLowMoneyLocked(now),
	}
}

func collectClanOwnersLocked() []clanOwnerView {
	byUser := make(map[string]clanOwnerView)
	for _, list := range clientClanOwners {
		for _, b := range list {
			key := strings.ToLower(b.Username)
			if prev, ok := byUser[key]; ok {
				// свежая проверка побеждает
				if b.CheckedAt != "" && (prev.CheckedAt == "" || b.CheckedAt > prev.CheckedAt) {
					byUser[key] = b
				} else if prev.CheckedAt == "" && b.Status != "" && b.Status != "pending" {
					byUser[key] = b
				}
				continue
			}
			byUser[key] = b
		}
	}
	out := make([]clanOwnerView, 0, len(byUser))
	for _, b := range byUser {
		out = append(out, b)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := anarchyInt(out[i].Anarchy), anarchyInt(out[j].Anarchy)
		if ai != aj {
			return ai < aj
		}
		return out[i].Username < out[j].Username
	})
	return out
}
