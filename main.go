package main

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	// "math/rand"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	token    = "7209712528:AAF7o20ysTcpgQb8JlVH4_CLmqH_iz5GiL8"
	timezone = "Asia/Tashkent"
)

type PriceUpdate struct {
	Prices  map[string]int   `json:"prices"`
	Catalog []CatalogItemOut `json:"catalog,omitempty"`
}

type CatalogItemOut struct {
	ID               string       `json:"id"`
	Name             string       `json:"name"`
	Type             string       `json:"type"`
	Nacenka          int          `json:"nacenka"`
	Num              int          `json:"num"`
	Effects          []ItemEffect `json:"effects"`
	ForbiddenEffects []ItemEffect `json:"forbidden_effects,omitempty"`
	MaxEffects       []ItemEffect `json:"max_effects,omitempty"`
	ExactEffects     bool         `json:"exact_effects,omitempty"`
	LoreMatch        string       `json:"lore_match,omitempty"`
	// BookFloor / BookCeil — перцентили книги (sell-шкала) для фильтра FunTime min/max на боте.
	BookFloor int `json:"bookFloor,omitempty"`
	BookCeil  int `json:"bookMid,omitempty"` // имя в проводе — bookMid: его читает бот (item_parse.rs), не менять без пересборки бота
	// RatePerHour — скорость продаж товара (шт/ч, с поправкой на онлайн), Held — сколько его на руках по
	// флоту (АХ + инвентарь). Бот по ним считает прибыль лота на слот в час (время слива = (Held+1)/Rate).
	RatePerHour float64 `json:"ratePerHour,omitempty"`
	Held        int     `json:"held,omitempty"`
	// SlotValue — прибыль товара на слот в час по реальным сделкам за 48 ч (slot_value.go); SlotValueRef — средняя
	// по категории. Шаг 1: боты пока не используют.
	SlotValue    float64 `json:"slotValue,omitempty"`
	SlotValueRef float64 `json:"slotValueRef,omitempty"`
	// SlotMode — stable / opportunistic / unknown (slot_value.go). Шаг 1: боты пока не используют.
	SlotMode string `json:"slotMode,omitempty"`
	// ScoreRef — типичная оценка лота у флота сейчас (медиана свежих покупок по категории, lot_score_ref.go).
	// Бот берёт сверх лимита 8 штук только лоты с оценкой ≥ 1,5 × ScoreRef.
	ScoreRef float64 `json:"scoreRef,omitempty"`
}

type ItemEffect struct {
	Name string `json:"name"`
	Lvl  int    `json:"lvl"`
}

func tradeEnchantsJSON(enchants []ItemEffect) string {
	if len(enchants) == 0 {
		return "[]"
	}
	b, err := json.Marshal(enchants)
	if err != nil {
		return "[]"
	}
	return string(b)
}

type PriceRecord struct {
	Price int       `json:"price"`
	Time  time.Time `json:"time"`
}

type PriceHistory struct {
	Records []PriceRecord `json:"records"`
	Limit   int           `json:"limit"`
}

var priceHistory = make(map[string]*PriceHistory)

const priceHistoryLimit = 30

// priceHistoryFloorRank — N-я самая дешёвая покупка из последних Limit для sell-floor
// (1 = абсолютный минимум среди последних покупок).
const priceHistoryFloorRank = 1

var priceHistoryMaxAge = 30 * time.Minute // записи старше 30 мин не участвуют в floor

var (
	upgrader = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
)

var (
	clientItems       = make(map[*websocket.Conn]map[string]int)
	clientInventory   = make(map[*websocket.Conn]map[string]int)
	clientActiveTypes = make(map[*websocket.Conn]map[string]struct{})
	clientFleetTypes  = make(map[*websocket.Conn]map[string]struct{})
	clientBotsPerType = make(map[*websocket.Conn]map[string]int)
	// слотов АХ по go-типу от оркестратора (5 на бота, 10 у бота с арендой)
	clientSlotsPerType = make(map[*websocket.Conn]map[string]int)
)

var itemLimit = map[string]int{
	"netherite_sword":    24 * 3,
	"netherite_leggings": 28 * 3,
}

var inventoryLimit = map[string]int{
	"netherite_sword":    28 * 3 * 3,
	"netherite_leggings": 28 * 3,
}

type ItemConfig struct {
	ID           string
	Name         string
	Type         string
	BasePrice    int
	NormalSales  int
	NormalCount  int
	PriceStep    int
	AnalysisTime time.Duration
	Nacenka      int
	NacenkaMin   int
	Num          int
	// BookCeilQ — перцентиль мульти-селлеров, потолок ↑ (0 = дефолт по id).
	BookCeilQ float64
	// BookFloorQ — перцентиль порога empty catchup «мы слишком дёшевы» (0 = дефолт).
	BookFloorQ float64
	// BookMinLots — продавцы с ≥N лотами в перцентилях потолка (0 = 2; 1 = все продавцы, для редких).
	BookMinLots int
	// BookFloorMinLots — то же для пола (0 = 1: все продавцы).
	BookFloorMinLots int
	// FloorJump — прыжок вверх к полу, если цена ниже пола 2 цикла подряд (только ходовые, см. floorJumpTarget).
	FloorJump bool
	// NoBuy — боты не закупают предмет (в каталог уходит наценка больше цены → buy_price<0), но уже купленный
	// запас продают по обычной цене.
	NoBuy bool
	// BookCeilQNight — ночной режим (онлайн ниже порога): q потолка и прыжок к потолку как в «хорошую ночь» 03→04.11
	// (любой разрыв, без подтверждения). 0 = ночного режима у предмета нет.
	BookCeilQNight float64
	// RiskCut — минус к цене (book_peg: от перцентиля; иначе от пол/потолка рельс), ₽.
	RiskCut int
	// PriceMode — "" = коридор; "book_peg" = sell = book_peg_q − risk_cut.
	PriceMode string
	// BookPegQ — перцентиль книги для book_peg (0 → 0.10).
	BookPegQ float64
	// BookPegMinSellers — минимум продавцов, иначе hold (0 → 3).
	BookPegMinSellers int
	// BuyStopQ — перцентиль минимальных цен продавцов в книге: если наша цена выше, закупка выключается (0 = нет защиты).
	// BuyStopMinSellers — минимум продавцов для достоверного потолка (0 → 5), иначе защита не работает.
	BuyStopQ          float64
	BuyStopMinSellers int
	// BuyStopWindowH — окно книги для потолка/поводка в часах (0 → 3). На разреженных рынках (Spooky) нужно шире.
	BuyStopWindowH int
	// BuyStopHeld — закупка выключается, пока на АХ и в инвентарях флота лежит столько штук (0 = нет такого стопа).
	BuyStopHeld int
	// HotPriceCapQ — ходовые: повышение цены блокируется, когда наша цена ≥ этого перцентиля рынка (минимумы по
	// продавцам, книга). HotTetherQ — если цена выше этого перцентиля, она плавно возвращается вниз (шаг за цикл),
	// даже без затоварки. 0 = выключено. Без привязки к рынку ходовая цена дрейфует вверх и ночью продажи падают на 60–80%.
	HotPriceCapQ float64
	HotTetherQ   float64
	Effects           []ItemEffect
	ForbiddenEffects  []ItemEffect
	MaxEffects        []ItemEffect
	ExactEffects      bool
	LoreMatch         string
	Hot bool `json:"hot,omitempty"`
	// Пороги hot-логики. 0 → дефолт от NormalSales (N/2 и N).
	HotDownSalesMax int `json:"hot_down_sales_max,omitempty"`
	HotDownStockMin int `json:"hot_down_stock_min,omitempty"`
	HotUpSalesMax   int `json:"hot_up_sales_max,omitempty"`
	HotUpStockMax   int `json:"hot_up_stock_max,omitempty"`
}

type DailyData struct {
	Date         string                     `json:"date"`
	Prices       map[string]int             `json:"prices"`
	Nacenkas     map[string]int             `json:"nacenkas"`
	AdjustState  map[string]ItemAdjustState `json:"adjust_state"`
	BuyStats     map[string]int             `json:"buy_stats"`
	SellStats    map[string]int             `json:"sell_stats"`
	TrySellStats map[string]int             `json:"try_sell_stats"`
	MessageID    int                        `json:"message_id"`
	BuySum       map[string]int             `json:"buy_sum"`
	SellSum      map[string]int             `json:"sell_sum"`
}

// runtime_state.json — якорь циклов / сделки окна / ручные правки (переживают рестарт).
const runtimeStatePath = "runtime_state.json"

type RuntimePersist struct {
	SavedAt          time.Time                  `json:"saved_at"`
	LastCycleAt      map[string]time.Time       `json:"last_cycle_at"`
	LastManualUpdate map[string]time.Time       `json:"last_manual_update"`
	LastManualKind   map[string]string          `json:"last_manual_kind"` // "min" | "max" | "set"
	TradeHistory     map[string][]TradeLog      `json:"trade_history"`
	PriceHistory     map[string][]PriceRecord   `json:"price_history"`
	AdjustState      map[string]ItemAdjustState `json:"adjust_state"`
	BuySurgeCount    map[string]int             `json:"buy_surge_count"` // отдельный счётчик всплеска; не трогает цикл
	// Prices — живой каталог. После loadDailyData(+seed) runtime перекрывает daily:
	// иначе «вчерашние призраки» / sum-heuristic при рестарте откатывают ручные правки.
	Prices map[string]int `json:"prices,omitempty"`
}

var itemsConfig map[string]ItemConfig

// itemsNacenkaBase — nac из JSON при load; runtime setRuntimeNacenka его не трогает (для book2 adapt).
var itemsNacenkaBase map[string]int

type TradeLog struct {
	Time    time.Time
	Type    string // "buy", "sell" или "try-sell"
	Price   int
	Nacenka int // наценка на момент sell (для экспериментов)
}

type Data struct {
	Prices           map[string]int
	Nacenkas         map[string]int
	AdjustState      map[string]ItemAdjustState
	BuyStats         map[string]int
	SellStats        map[string]int
	TrySellStats     map[string]int
	LastTrade        map[string]time.Time
	TradeHistory     map[string][]TradeLog
	BuySum           map[string]int
	SellSum          map[string]int
	LastManualUpdate map[string]time.Time
	LastManualKind   map[string]string    // "min" | "max" — направление ручного clamp на AnalysisTime
	LastCycleAt      map[string]time.Time // конец последнего adjust (= старт текущего окна)
	BuySurgeCount    map[string]int       // отдельный счётчик buy-surge (не влияет на цикл)
}

var (
	data = &Data{}
	// mutex: Lock — запись (data, clients, adjustPrice). RLock — только чтение (publishPriceUpdate).
	// Нельзя: Lock и в той же горутине RLock/publishPrices — дедлок RWMutex.
	mutex   = sync.RWMutex{}
	clients = make(map[*websocket.Conn]bool)
	// Gorilla WebSocket: не более одной Write* на соединение одновременно.
	clientWriteMu = make(map[*websocket.Conn]*sync.Mutex)

	currentDay string
	dailyData  DailyData

	swordTimes = make(map[string]time.Time)

	lastPriceUpdate = make(map[string]time.Time)

	// Когда go-тип впервые появился в active_types; сбрасывается, если ботов типа нет.
	typeActiveSince   = make(map[string]time.Time)
	typeInactiveSince = make(map[string]time.Time)
	lastTypePresence  = make(map[string]time.Time)

	// Новый: канал рассылки
	broadcast = make(chan interface{}, 1000)

	// Кэш для json_data
	jsonCache    = make(map[string]time.Time)
	jsonCacheMu  sync.RWMutex
	jsonCacheTTL = 5 * time.Second
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-list-tg-chats" {
		runListTelegramChats()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "-vacuum-db" {
		runVacuumDBCLI()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "-compact-db" {
		runCompactDBCLI()
		return
	}
	for {
		runSafe("server", runServer)
		log.Println("[RESTART] сервер перезапускается через 2s...")
		time.Sleep(2 * time.Second)
	}
}

func runServer() {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		log.Printf("timezone %q: %v — используем UTC", timezone, err)
		loc = time.UTC
	}

	for {
		if err := loadItemsConfig(); err != nil {
			log.Printf("loadItemsConfig: %v — повтор через 5s", err)
			time.Sleep(5 * time.Second)
			continue
		}
		break
	}
	initFleetRelistFlags()

	// Инициализация данных
	data.Prices = make(map[string]int)
	data.Nacenkas = make(map[string]int)
	data.AdjustState = make(map[string]ItemAdjustState)
	data.BuyStats = make(map[string]int)
	data.SellStats = make(map[string]int)
	data.TrySellStats = make(map[string]int)
	data.LastTrade = make(map[string]time.Time)
	data.TradeHistory = make(map[string][]TradeLog)
	data.BuySum = make(map[string]int)
	data.SellSum = make(map[string]int)
	data.LastManualUpdate = make(map[string]time.Time)
	data.LastManualKind = make(map[string]string)
	data.LastCycleAt = make(map[string]time.Time)
	data.BuySurgeCount = make(map[string]int)

	loadDailyData(loc)
	loadRuntimeState()
	loadFleetBanPersist()
	loadStaffDeskPersist()
	loadFleetNickRoster()

	// HTTP сразу: /funauth и /ws не ждут SQLite (quick_check на 480МБ вешал старт).
	goImmortal("broadcastBroker", broadcastBroker)
	goImmortal("cacheCleanup", startCacheCleanup)
	goImmortal("catalogStatsRefresh", startCatalogStatsRefresh)
	goImmortal("httpServer", startHTTPServer)
	goImmortal("clanSetupDispatch", startClanSetupDispatcher)

	// book2: цены из книги — таймеры до funauth (он может висеть минуты).
	startItemTimers()

	initMLLog()
	setupMLShutdown()

	// ОТКЛЮЧАЕМ ТОЛЬКО ТЕЛЕГРАМ
	// initTelegramBot()
	// Funauth ОСТАВЛЯЕМ (если HTTP ещё не вызвал — Once)
	initFunauth()

	goImmortal("dayChange", func() { checkDayChange(loc) })

	select {}
}

func filterPrices() PriceUpdate {
	filteredPrices := make(map[string]int)
	for k, v := range data.Prices {
		if _, ok := itemsConfig[k]; ok {
			filteredPrices[k] = v
		}
	}
	return PriceUpdate{Prices: filteredPrices}
}

// noBuyNacenka — «бесконечная» наценка для no_buy: бот считает buy_price = sell − nacenka < 0 и не покупает.
const noBuyNacenka = 900_000_000

func catalogNacenka(id string, cfg ItemConfig) int {
	// no_buy и стоп-закуп (цена выше рынка, см. buy_stop.go) выключают закупку одинаково
	if cfg.NoBuy || buyStopActive[id] || buyStopStock[id] {
		return noBuyNacenka
	}
	return getNacenka(id)
}

func buildCatalogOut() []CatalogItemOut {
	out := make([]CatalogItemOut, 0, len(itemsConfig))
	for id, cfg := range itemsConfig {
		out = append(out, CatalogItemOut{
			ID:               id,
			Name:             cfg.Name,
			Type:             cfg.Type,
			Nacenka:          catalogNacenka(id, cfg),
			Num:              cfg.Num,
			Effects:          cfg.Effects,
			ForbiddenEffects: cfg.ForbiddenEffects,
			MaxEffects:       cfg.MaxEffects,
			ExactEffects:     cfg.ExactEffects,
			LoreMatch:        cfg.LoreMatch,
		})
	}
	return out
}

// enrichCatalogBookBounds — пол/потолок книги в каталог (вне data-mutex: ah_book на mlDB).
func enrichCatalogBookBounds(p *PriceUpdate) {
	if p == nil || len(p.Catalog) == 0 {
		return
	}
	now := time.Now()
	ceilSince := now.Add(-ahBook2Window) // book-peg режим: прежнее окно

	mutex.RLock()
	cfgs := make(map[string]ItemConfig, len(p.Catalog))
	for _, it := range p.Catalog {
		if cfg, ok := itemsConfig[it.ID]; ok {
			cfgs[it.ID] = cfg
		}
	}
	mutex.RUnlock()

	mutex.RLock()
	for i := range p.Catalog {
		id := p.Catalog[i].ID
		if inf, ok := stockTargetLocked(id, now); ok {
			p.Catalog[i].RatePerHour = inf.RatePerHour * inf.OnlineFactor
		}
		p.Catalog[i].Held = getItemCount(id) + getInventoryCount(id)
		sv, ref, ok := slotValueLocked(id, now)
		if ok {
			p.Catalog[i].SlotValue = sv.Value
			p.Catalog[i].SlotValueRef = ref
		}
		p.Catalog[i].SlotMode = slotMode(sv, ref)
		if cfg, ok := itemsConfig[id]; ok {
			p.Catalog[i].ScoreRef = lotScoreRef(cfg.Type, now)
		}
	}
	mutex.RUnlock()

	for i := range p.Catalog {
		cfg, ok := cfgs[p.Catalog[i].ID]
		if !ok {
			continue
		}
		if isBookPegConfig(cfg) {
			if tgt, _, _, _, ok := bookPegTarget(cfg, ceilSince); ok && tgt > 0 {
				p.Catalog[i].BookCeil = tgt
				p.Catalog[i].BookFloor = tgt
			}
			continue
		}
		if floor, _, fok := stockNormBookCatchupFloorNow(cfg, now); fok && floor > 0 {
			p.Catalog[i].BookFloor = floor
		}
		if ceil, _, cok := stockNormBookCeilNow(cfg, now); cok && ceil > 0 {
			p.Catalog[i].BookCeil = ceil
		}
	}
}

func initialPricePayload() PriceUpdate {
	mutex.RLock()
	p := priceUpdatePayloadLocked()
	mutex.RUnlock()
	enrichCatalogBookBounds(&p)
	return p
}

func typesMapFromSlice(list []string) map[string]struct{} {
	types := make(map[string]struct{}, len(list))
	for _, t := range list {
		if t != "" {
			types[t] = struct{}{}
		}
	}
	return types
}

func typesMapKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for t := range m {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func aggregateActiveTypesLocked() map[string]int {
	counts := make(map[string]int)
	for _, types := range clientActiveTypes {
		for t := range types {
			counts[t]++
		}
	}
	return counts
}

func setClientSlotsPerType(ws *websocket.Conn, counts map[string]int) {
	if len(counts) == 0 {
		clientSlotsPerType[ws] = make(map[string]int)
		return
	}
	clientSlotsPerType[ws] = copyMap(counts)
}

// aggregateSlotsPerTypeLocked — сумма слотов АХ по go-типу со всех оркестраторов.
func aggregateSlotsPerTypeLocked() map[string]int {
	totals := make(map[string]int)
	for _, m := range clientSlotsPerType {
		for t, n := range m {
			if n > 0 {
				totals[t] += n
			}
		}
	}
	return totals
}

func setClientBotsPerType(ws *websocket.Conn, counts map[string]int) {
	if len(counts) == 0 {
		clientBotsPerType[ws] = make(map[string]int)
		return
	}
	clientBotsPerType[ws] = copyMap(counts)
}

// aggregateBotsPerTypeLocked — сумма живых ботов по go-типу со всех оркестраторов.
func aggregateBotsPerTypeLocked() map[string]int {
	totals := make(map[string]int)
	for _, m := range clientBotsPerType {
		for t, n := range m {
			if n > 0 {
				totals[t] += n
			}
		}
	}
	return totals
}

func logGlobalFleetState(prefix string) {
	active := aggregateActiveTypesLocked()
	if len(active) == 0 {
		log.Printf("%s активных типов нет — adjustPrice для всех типов на паузе", prefix)
		return
	}
	parts := make([]string, 0, len(active))
	for t, n := range active {
		parts = append(parts, fmt.Sprintf("%s×%d", t, n))
	}
	sort.Strings(parts)
	log.Printf("%s активные типы: %s", prefix, strings.Join(parts, ", "))
}

func setClientActiveTypes(ws *websocket.Conn, activeTypes []string) {
	clientActiveTypes[ws] = typesMapFromSlice(activeTypes)
}

// updateTypeFleetActivityLocked — после presence: с какого момента тип в флоте.
// Короткий 0 (вылет / хаб / рестарт / «пошёл кормить мавру») НЕ сбрасывает since —
// иначе окно анализа ломается на каждом единичном реконекте.
func updateTypeFleetActivityLocked() {
	now := time.Now()
	active := make(map[string]struct{})
	for _, types := range clientActiveTypes {
		for t := range types {
			active[t] = struct{}{}
		}
	}
	for t := range active {
		lastTypePresence[t] = now
		if typeActiveSince[t].IsZero() {
			typeActiveSince[t] = now
		}
		delete(typeInactiveSince, t)
	}
	for t := range typeActiveSince {
		if _, ok := active[t]; ok {
			continue
		}
		if typeInactiveSince[t].IsZero() {
			typeInactiveSince[t] = now
		}
		if now.Sub(typeInactiveSince[t]) >= fleetPresenceGrace {
			delete(typeActiveSince, t)
			delete(lastTypePresence, t)
			delete(typeInactiveSince, t)
		}
	}
}

func setClientFleetTypes(ws *websocket.Conn, fleetTypes []string) {
	clientFleetTypes[ws] = typesMapFromSlice(fleetTypes)
}

func logClientFleetDisconnect(ws *websocket.Conn) {
	fleet := typesMapKeys(clientFleetTypes[ws])
	active := typesMapKeys(clientActiveTypes[ws])
	log.Printf("[FLEET] оркестратор отключился | заявлено: %v | было активно: %v", fleet, active)
	delete(clientFleetTypes, ws)
	logGlobalFleetState("[FLEET] после отключения")
}

// publishPrices — только без удержанного mutex.Lock (внутри RLock).
func publishPrices() {
	publishPriceUpdate()
}

func wsWriteJSON(ws *websocket.Conn, v interface{}) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logPanic("ws:write", recovered)
			err = fmt.Errorf("websocket write panic: %v", recovered)
		}
	}()
	mutex.RLock()
	mu := clientWriteMu[ws]
	mutex.RUnlock()
	if mu == nil {
		return fmt.Errorf("websocket write lock missing")
	}
	mu.Lock()
	defer mu.Unlock()
	return ws.WriteJSON(v)
}

func removeClient(ws *websocket.Conn) {
	delete(clients, ws)
	delete(clientWriteMu, ws)
	delete(clientItems, ws)
	delete(clientInventory, ws)
	delete(clientActiveTypes, ws)
	delete(clientFleetTypes, ws)
	delete(clientBotsPerType, ws)
	delete(clientSlotsPerType, ws)
	delete(clientBannedBots, ws)
	delete(clientAuthFaults, ws)
	delete(clientClanOwners, ws)
	delete(clientTreasurer, ws)
	sellStateDisconnect(ws)
	refreshLiveOwnersLocked()
	setClientProxies(ws, nil)
	deleteClientOrchBots(ws)
	deleteClientConfigBots(ws)
	deleteClientOrchestratorAnarchy(ws)
}

func broadcastBroker() {
	for msg := range broadcast {
		runSafe("broadcast:tick", func() {
			mutex.Lock()
			clientsCopy := make([]*websocket.Conn, 0, len(clients))
			for client := range clients {
				clientsCopy = append(clientsCopy, client)
			}
			mutex.Unlock()

			for _, client := range clientsCopy {
				if err := wsWriteJSON(client, msg); err != nil {
					log.Printf("Ошибка при отправке через брокер: %v", err)
					mutex.Lock()
					removeClient(client)
					mutex.Unlock()
				}
			}
		})
	}
}

func startCacheCleanup() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for range ticker.C {
		jsonCacheMu.Lock()
		now := time.Now()
		for key, expiry := range jsonCache {
			if now.After(expiry) {
				delete(jsonCache, key)
			}
		}
		jsonCacheMu.Unlock()
	}
}

// startCatalogStatsRefresh — боты выбирают лот по прибыли на слот в час, а скорость продаж и запас на руках
// (ratePerHour / held в каталоге) они получают только вместе с рассылкой цен. Без этого тикера цифры
// обновлялись бы лишь раз в цикл (10 мин) или при заморозке, и оценка лота опиралась бы на устаревший запас.
func startCatalogStatsRefresh() {
	ticker := time.NewTicker(catalogStatsRefreshEvery)
	defer ticker.Stop()
	for range ticker.C {
		publishPriceUpdate()
	}
}

const catalogStatsRefreshEvery = 60 * time.Second

func getCurrentJsonList() []string {
	jsonCacheMu.RLock()
	defer jsonCacheMu.RUnlock()

	list := make([]string, 0, len(jsonCache))
	for k := range jsonCache {
		list = append(list, k)
	}
	return list
}

// pruneStaleDataKeys удаляет из data_* id, которых нет в items_config (старые *-шипы и т.п.).
func pruneStaleDataKeys() {
	stale := make(map[string]struct{})
	for item := range data.Prices {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.Nacenkas {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.AdjustState {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.BuyStats {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.SellStats {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.TrySellStats {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.LastCycleAt {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.TradeHistory {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.BuySum {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	for item := range data.SellSum {
		if _, ok := itemsConfig[item]; !ok {
			stale[item] = struct{}{}
		}
	}
	if len(stale) == 0 {
		return
	}
	ids := make([]string, 0, len(stale))
	for id := range stale {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		delete(data.Prices, id)
		delete(dailyData.Prices, id)
		delete(data.Nacenkas, id)
		delete(dailyData.Nacenkas, id)
		delete(data.AdjustState, id)
		delete(dailyData.AdjustState, id)
		delete(data.BuyStats, id)
		delete(dailyData.BuyStats, id)
		delete(data.SellStats, id)
		delete(dailyData.SellStats, id)
		delete(data.TrySellStats, id)
		delete(dailyData.TrySellStats, id)
		delete(data.BuySum, id)
		delete(dailyData.BuySum, id)
		delete(data.SellSum, id)
		delete(dailyData.SellSum, id)
		delete(data.LastCycleAt, id)
		delete(data.TradeHistory, id)
		delete(data.LastManualUpdate, id)
		delete(data.LastManualKind, id)
		delete(data.BuySurgeCount, id)
		delete(swordTimes, id)
		delete(priceHistory, id)
	}
	log.Printf("[DATA] убраны устаревшие id (%d): %s", len(ids), strings.Join(ids, ", "))
}

// syncPriceMarkersFromConfig выравнивает price % 100 с base_price % 100 из каталога.
func syncPriceMarkersFromConfig() {
	for item, cfg := range itemsConfig {
		p, ok := data.Prices[item]
		if !ok || p <= 0 {
			continue
		}
		want := cfg.BasePrice % 100
		got := p % 100
		if got == want {
			continue
		}
		fixed := (p/100)*100 + want
		log.Printf("[DATA] %s: маркер %d→%d (цена %d→%d)", item, got, want, p, fixed)
		data.Prices[item] = fixed
		dailyData.Prices[item] = fixed
	}
}

// loadDailySnapshotFile читает data_YYYY-MM-DD.json (без смены currentDay).
func loadDailySnapshotFile(filename string) (DailyData, bool) {
	var out DailyData
	raw, err := os.ReadFile(filename)
	if err != nil || len(raw) == 0 {
		return out, false
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, false
	}
	if out.Prices == nil {
		out.Prices = make(map[string]int)
	}
	if out.Nacenkas == nil {
		out.Nacenkas = make(map[string]int)
	}
	if out.AdjustState == nil {
		out.AdjustState = make(map[string]ItemAdjustState)
	}
	return out, true
}

// findPreviousDailyFile — ближайший data_*.json строго раньше today (YYYY-MM-DD).
func findPreviousDailyFile(today string) (filename, date string, ok bool) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return "", "", false
	}
	best := ""
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "data_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		d := strings.TrimSuffix(strings.TrimPrefix(name, "data_"), ".json")
		if len(d) != 10 || d >= today {
			continue
		}
		if d > best {
			best = d
		}
	}
	if best == "" {
		return "", "", false
	}
	return fmt.Sprintf("data_%s.json", best), best, true
}

// pricesLookLikeFreshBaseSeed — все известные sku ровно на BasePrice (типичный след
// холодного старта в новый день без вчерашнего файла).
func pricesLookLikeFreshBaseSeed(prices map[string]int) bool {
	if len(itemsConfig) == 0 {
		return false
	}
	matched := 0
	for item, cfg := range itemsConfig {
		p, ok := prices[item]
		if !ok || p <= 0 {
			return false
		}
		if p != cfg.BasePrice {
			return false
		}
		matched++
	}
	return matched > 0
}

// shouldReplaceCatalogFromPreviousDay — только чистый base-seed сегодня и
// не-base вчера. Никаких сравнений сумм: вчерашние завышенные «призраки»
// иначе при каждом рестарте затирают нормальные сегодняшние цены.
func shouldReplaceCatalogFromPreviousDay(todayPrices, prevPrices map[string]int) bool {
	if !pricesLookLikeFreshBaseSeed(todayPrices) {
		return false
	}
	if pricesLookLikeFreshBaseSeed(prevPrices) {
		return false
	}
	return true
}

// seedCatalogFromPreviousDay — цены/наценки/adjust со вчера, если сегодня дырка
// или сегодняшний снимок — чистый base-seed после рестарта.
func seedCatalogFromPreviousDay(today string) (fromDate string, seeded int) {
	prevFile, prevDate, ok := findPreviousDailyFile(today)
	if !ok {
		return "", 0
	}
	prev, ok := loadDailySnapshotFile(prevFile)
	if !ok || len(prev.Prices) == 0 {
		return "", 0
	}

	replaceAll := shouldReplaceCatalogFromPreviousDay(data.Prices, prev.Prices)
	if replaceAll {
		log.Printf("[DATA] %s выглядит как base-seed → цены со вчера %s", today, prevDate)
	}

	for item := range itemsConfig {
		prevPrice, hasPrev := prev.Prices[item]
		if !hasPrev || prevPrice <= 0 {
			continue
		}
		cur, hasCur := data.Prices[item]
		if replaceAll || !hasCur || cur <= 0 {
			data.Prices[item] = prevPrice
			dailyData.Prices[item] = prevPrice
			seeded++
		}
		if n, ok := prev.Nacenkas[item]; ok && n > 0 {
			if _, have := data.Nacenkas[item]; replaceAll || !have {
				data.Nacenkas[item] = n
				dailyData.Nacenkas[item] = n
			}
		}
		if st, ok := prev.AdjustState[item]; ok {
			if _, have := data.AdjustState[item]; replaceAll || !have {
				data.AdjustState[item] = st
				dailyData.AdjustState[item] = st
			}
		}
	}
	if seeded > 0 {
		log.Printf("[DATA] перенесено %d цен с %s → %s", seeded, prevDate, today)
	}
	return prevDate, seeded
}

func loadDailyData(loc *time.Location) {
	mutex.Lock()

	today := time.Now().In(loc).Format("2006-01-02")
	currentDay = today
	filename := fmt.Sprintf("data_%s.json", today)

	// Счётчики суточные: без сброса они переползали в новый день и копились неделями.
	clear(data.BuyStats)
	clear(data.SellStats)
	clear(data.TrySellStats)
	clear(data.BuySum)
	clear(data.SellSum)

	dailyData = DailyData{
		Date:         today,
		Prices:       make(map[string]int),
		Nacenkas:     make(map[string]int),
		AdjustState:  make(map[string]ItemAdjustState),
		BuyStats:     make(map[string]int),
		SellStats:    make(map[string]int),
		TrySellStats: make(map[string]int),
		BuySum:       make(map[string]int),
		SellSum:      make(map[string]int),
	}

	if snap, ok := loadDailySnapshotFile(filename); ok && snap.Date == today {
		dailyData = snap
		if dailyData.BuySum == nil {
			dailyData.BuySum = make(map[string]int)
		}
		if dailyData.SellSum == nil {
			dailyData.SellSum = make(map[string]int)
		}
		if dailyData.Nacenkas == nil {
			dailyData.Nacenkas = make(map[string]int)
		}
		if dailyData.AdjustState == nil {
			dailyData.AdjustState = make(map[string]ItemAdjustState)
		}
		if dailyData.Prices == nil {
			dailyData.Prices = make(map[string]int)
		}
		for item, sum := range dailyData.BuySum {
			data.BuySum[item] = sum
		}
		for item, sum := range dailyData.SellSum {
			data.SellSum[item] = sum
		}
		for item, price := range dailyData.Prices {
			data.Prices[item] = price
		}
		for item, n := range dailyData.Nacenkas {
			data.Nacenkas[item] = n
		}
		for item, st := range dailyData.AdjustState {
			data.AdjustState[item] = st
		}
		for item, count := range dailyData.BuyStats {
			data.BuyStats[item] = count
		}
		for item, count := range dailyData.SellStats {
			data.SellStats[item] = count
		}
		for item, count := range dailyData.TrySellStats {
			data.TrySellStats[item] = count
		}
		log.Println("Данные успешно загружены из файла")
	}

	// Рестарт после полуночи: сегодняшний файл пустой/base → подтянуть вчерашние цены.
	// Не BasePrice. Цены живут между сутками.
	seedCatalogFromPreviousDay(today)

	pruneStaleDataKeys()
	syncPriceMarkersFromConfig()

	for item, cfg := range itemsConfig {
		if _, exists := data.Prices[item]; !exists {
			data.Prices[item] = cfg.BasePrice
			dailyData.Prices[item] = cfg.BasePrice
			if data.AdjustState == nil {
				data.AdjustState = make(map[string]ItemAdjustState)
			}
			if dailyData.AdjustState == nil {
				dailyData.AdjustState = make(map[string]ItemAdjustState)
			}
			st := data.AdjustState[item]
			if !st.PriceExplored && st.PriceOriginKind == "" {
				resetPriceExplorationLocked(&st, "base_seed", cfg.BasePrice)
				data.AdjustState[item] = st
				dailyData.AdjustState[item] = st
			}
		}
	}

	ensureNacenkasInitialized()

	// якоря циклов подтянет loadRuntimeState(); тут не сбрасываем «как будто цикл уже прошёл»
	for item := range itemsConfig {
		if t, ok := data.LastCycleAt[item]; ok && !t.IsZero() {
			swordTimes[item] = t
		}
	}

	snap := cloneDailySnapshotLocked()
	mutex.Unlock()
	persistDailySnapshot(&snap)
}

// rollDailyDay — смена суток у живого процесса: счётчики в ноль, цены/наценки/adjust как были.
func rollDailyDay(loc *time.Location) {
	mutex.Lock()
	today := time.Now().In(loc).Format("2006-01-02")
	if today == currentDay {
		mutex.Unlock()
		return
	}
	prev := currentDay
	currentDay = today

	clear(data.BuyStats)
	clear(data.SellStats)
	clear(data.TrySellStats)
	clear(data.BuySum)
	clear(data.SellSum)

	dailyData.Date = today
	dailyData.BuyStats = make(map[string]int)
	dailyData.SellStats = make(map[string]int)
	dailyData.TrySellStats = make(map[string]int)
	dailyData.BuySum = make(map[string]int)
	dailyData.SellSum = make(map[string]int)
	// Prices / Nacenkas / AdjustState не трогаем — cloneDailySnapshotLocked заберёт из data.*

	log.Printf("[DATA] новый день %s (был %s): цены сохранены, суточные счётчики сброшены", today, prev)
	snap := cloneDailySnapshotLocked()
	mutex.Unlock()
	persistDailySnapshot(&snap)
	publishPrices()
}

func maxAnalysisRetain() time.Duration {
	max := 30 * time.Minute
	for _, cfg := range itemsConfig {
		w := cfg.AnalysisTime * 3
		if w > max {
			max = w
		}
	}
	// 3 часа: по ним считается скорость слива для динамической цели запаса (stock_target.go)
	if max < stockRateWindow {
		max = stockRateWindow
	}
	if max > 6*time.Hour {
		max = 6 * time.Hour
	}
	return max
}

func pruneTradeHistoryLocked(cutoff time.Time) map[string][]TradeLog {
	out := make(map[string][]TradeLog, len(data.TradeHistory))
	for item, logs := range data.TradeHistory {
		var keep []TradeLog
		for _, t := range logs {
			if t.Time.After(cutoff) {
				keep = append(keep, t)
			}
		}
		if len(keep) > 0 {
			out[item] = keep
			data.TradeHistory[item] = keep
		} else {
			delete(data.TradeHistory, item)
		}
	}
	return out
}

func clonePriceHistoryLocked() map[string][]PriceRecord {
	out := make(map[string][]PriceRecord, len(priceHistory))
	for item, hist := range priceHistory {
		if hist == nil || len(hist.Records) == 0 {
			continue
		}
		out[item] = append([]PriceRecord(nil), hist.Records...)
	}
	return out
}

func buildRuntimePersistLocked() RuntimePersist {
	cutoff := time.Now().Add(-maxAnalysisRetain())
	trades := pruneTradeHistoryLocked(cutoff)
	return RuntimePersist{
		SavedAt:          time.Now(),
		LastCycleAt:      maps.Clone(data.LastCycleAt),
		LastManualUpdate: maps.Clone(data.LastManualUpdate),
		LastManualKind:   maps.Clone(data.LastManualKind),
		TradeHistory:     trades,
		PriceHistory:     clonePriceHistoryLocked(),
		AdjustState:      maps.Clone(data.AdjustState),
		BuySurgeCount:    maps.Clone(data.BuySurgeCount),
		Prices:           maps.Clone(data.Prices),
	}
}

func persistRuntimeState(snap *RuntimePersist) {
	if snap == nil {
		return
	}
	file, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		log.Printf("[RUNTIME] marshal: %v", err)
		return
	}
	tmp := runtimeStatePath + ".tmp"
	if err := os.WriteFile(tmp, file, 0644); err != nil {
		log.Printf("[RUNTIME] write tmp: %v", err)
		return
	}
	if err := os.Rename(tmp, runtimeStatePath); err != nil {
		_ = os.WriteFile(runtimeStatePath, file, 0644)
	}
}

func loadRuntimeState() {
	raw, err := os.ReadFile(runtimeStatePath)
	if err != nil {
		log.Printf("[RUNTIME] нет %s — циклы с холодного старта", runtimeStatePath)
		return
	}
	var snap RuntimePersist
	if err := json.Unmarshal(raw, &snap); err != nil {
		log.Printf("[RUNTIME] parse %s: %v", runtimeStatePath, err)
		return
	}

	mutex.Lock()
	defer mutex.Unlock()

	if data.LastCycleAt == nil {
		data.LastCycleAt = make(map[string]time.Time)
	}
	if data.BuySurgeCount == nil {
		data.BuySurgeCount = make(map[string]int)
	}
	if data.LastManualUpdate == nil {
		data.LastManualUpdate = make(map[string]time.Time)
	}
	if data.LastManualKind == nil {
		data.LastManualKind = make(map[string]string)
	}
	if data.TradeHistory == nil {
		data.TradeHistory = make(map[string][]TradeLog)
	}
	if data.AdjustState == nil {
		data.AdjustState = make(map[string]ItemAdjustState)
	}

	nCycle, nTrades, nAdj := 0, 0, 0
	for item, t := range snap.LastCycleAt {
		if _, ok := itemsConfig[item]; !ok || t.IsZero() {
			continue
		}
		data.LastCycleAt[item] = t
		swordTimes[item] = t
		nCycle++
	}
	for item, t := range snap.LastManualUpdate {
		if _, ok := itemsConfig[item]; !ok || t.IsZero() {
			continue
		}
		data.LastManualUpdate[item] = t
	}
	for item, kind := range snap.LastManualKind {
		if _, ok := itemsConfig[item]; !ok {
			continue
		}
		if kind != "min" && kind != "max" && kind != "set" {
			continue
		}
		data.LastManualKind[item] = kind
	}
	cutoff := time.Now().Add(-maxAnalysisRetain())
	for item, logs := range snap.TradeHistory {
		if _, ok := itemsConfig[item]; !ok {
			continue
		}
		var keep []TradeLog
		for _, tr := range logs {
			if tr.Time.After(cutoff) {
				keep = append(keep, tr)
			}
		}
		if len(keep) == 0 {
			continue
		}
		data.TradeHistory[item] = keep
		nTrades += len(keep)
	}
	for item, recs := range snap.PriceHistory {
		if _, ok := itemsConfig[item]; !ok || len(recs) == 0 {
			continue
		}
		priceHistory[item] = &PriceHistory{
			Records: append([]PriceRecord(nil), recs...),
			Limit:   priceHistoryLimit,
		}
	}
	for item, st := range snap.AdjustState {
		if _, ok := itemsConfig[item]; !ok {
			continue
		}
		// runtime свежее дневного файла по streak/experiment/cooldown
		data.AdjustState[item] = st
		dailyData.AdjustState[item] = st
		nAdj++
	}
	for item, n := range snap.BuySurgeCount {
		if _, ok := itemsConfig[item]; !ok || n <= 0 {
			continue
		}
		data.BuySurgeCount[item] = n
	}

	nPrices := 0
	if data.Prices == nil {
		data.Prices = make(map[string]int)
	}
	if dailyData.Prices == nil {
		dailyData.Prices = make(map[string]int)
	}
	for item, p := range snap.Prices {
		if _, ok := itemsConfig[item]; !ok || p <= 0 {
			continue
		}
		data.Prices[item] = p
		dailyData.Prices[item] = p
		nPrices++
	}

	log.Printf("[RUNTIME] загружено: якорей циклов=%d, сделок=%d, adjust_state=%d, цен=%d (saved_at=%v)",
		nCycle, nTrades, nAdj, nPrices, snap.SavedAt.Format(time.RFC3339))
}

// firstCycleDelay — сколько ждать до первого adjust после рестарта.
// Цикл ещё идёт → остаток. Просрочка ≤1 мин → почти сразу добить.
// Просрочка >1 мин → новый цикл с нуля (без продолжения старого окна).
func firstCycleDelay(item string, cfg ItemConfig) time.Duration {
	mutex.Lock()
	defer mutex.Unlock()
	last := data.LastCycleAt[item]
	if last.IsZero() {
		// book2: без якоря сразу сесть к живой книге (не ждать AnalysisTime)
		return 500 * time.Millisecond
	}
	elapsed := time.Since(last)
	left := cfg.AnalysisTime - elapsed
	if left > 0 {
		return left
	}
	overdue := elapsed - cfg.AnalysisTime
	if overdue > time.Minute {
		log.Printf("[TIMER] %s: цикл просрочен на %v (>1м) — новый цикл, якорь сброшен (trade_history сохранён)",
			item, overdue.Round(time.Second))
		delete(data.LastCycleAt, item)
		delete(swordTimes, item)
		// TradeHistory НЕ трогаем: после рестарта UI/окна 1h иначе пустые.
		delete(data.BuySurgeCount, item)
		rt := buildRuntimePersistLocked()
		mutex.Unlock()
		persistRuntimeState(&rt)
		mutex.Lock()
		// book2: цены из живой книги — не ждать ещё AnalysisTime после рестарта
		return 500 * time.Millisecond
	}
	return 500 * time.Millisecond
}

func startItemTimers() {
	log.Printf("[TIMER] старт: %d SKU, первый цикл ASAP если нет якоря", len(itemsConfig))
	i := 0
	for item, cfg := range itemsConfig {
		item, cfg, idx := item, cfg, i
		i++
		name := "timer:" + item
		goImmortal(name, func() {
			wait := firstCycleDelay(item, cfg)
			stagger := time.Duration(idx%20) * 100 * time.Millisecond
			log.Printf("[TIMER] %s: первый adjust через %v (stagger +%v, интервал %v)",
				item, wait.Round(time.Second), stagger, cfg.AnalysisTime)
			time.Sleep(wait + stagger)

			runSafe(name+":first", func() {
				adjustAndReport(item, cfg)
			})

			ticker := time.NewTicker(cfg.AnalysisTime)
			defer ticker.Stop()
			for range ticker.C {
				runSafe(name+":tick", func() {
					adjustAndReport(item, cfg)
				})
			}
		})
	}
}

func adjustAndReport(item string, cfg ItemConfig) {
	if !itemConfigActiveLocked(cfg) {
		log.Printf("[SKIP] %s: тип %s — нет активных ботов на оркестраторах", item, cfg.Type)
		return
	}

	now := time.Now()
	mutex.RLock()
	prevCycle := data.LastCycleAt[item]
	mutex.RUnlock()
	start := now.Add(-cfg.AnalysisTime)
	if !prevCycle.IsZero() {
		elapsed := now.Sub(prevCycle)
		if elapsed > 0 && elapsed <= cfg.AnalysisTime+time.Minute {
			start = prevCycle
		}
	}

	log.Printf("[ANALYSIS] %s: анализ с %s по %s",
		item, start.Format("15:04:05"), now.Format("15:04:05"))

	rep := adjustPrice(item)
	if rep.NormalSales == 0 {
		rep.NormalSales = cfg.NormalSales
	}

	// ОТКЛЮЧАЕМ ТЕЛЕГРАМ СТАТИСТИКУ
	// onlineCount := getOnlineCount()
	// sendIntervalStatsToTelegram(item, start, now, onlineCount, rep)
}

// cloneDailySnapshotLocked — снимок dailyData; вызывать только под mutex.Lock.
func cloneDailySnapshotLocked() DailyData {
	dailyData.Prices = data.Prices
	dailyData.Nacenkas = data.Nacenkas
	dailyData.AdjustState = data.AdjustState
	dailyData.BuyStats = data.BuyStats
	dailyData.SellStats = data.SellStats
	dailyData.TrySellStats = data.TrySellStats
	dailyData.BuySum = data.BuySum
	dailyData.SellSum = data.SellSum

	return DailyData{
		Date:         currentDay,
		MessageID:    dailyData.MessageID,
		Prices:       maps.Clone(dailyData.Prices),
		Nacenkas:     maps.Clone(dailyData.Nacenkas),
		AdjustState:  maps.Clone(dailyData.AdjustState),
		BuyStats:     maps.Clone(dailyData.BuyStats),
		SellStats:    maps.Clone(dailyData.SellStats),
		TrySellStats: maps.Clone(dailyData.TrySellStats),
		BuySum:       maps.Clone(dailyData.BuySum),
		SellSum:      maps.Clone(dailyData.SellSum),
	}
}

func persistDailySnapshot(snap *DailyData) {
	if snap == nil || snap.Date == "" {
		return
	}
	filename := fmt.Sprintf("data_%s.json", snap.Date)
	file, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		log.Printf("Ошибка сохранения данных: %v", err)
		return
	}
	tmp := filename + ".tmp"
	if err := os.WriteFile(tmp, file, 0644); err != nil {
		log.Printf("Ошибка записи tmp %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, filename); err != nil {
		_ = os.WriteFile(filename, file, 0644)
	}
}

func saveDailyDataNoMessageUpdate() {
	mutex.Lock()
	snap := cloneDailySnapshotLocked()
	rt := buildRuntimePersistLocked()
	mutex.Unlock()
	persistDailySnapshot(&snap)
	persistRuntimeState(&rt)
}

func checkDayChange(loc *time.Location) {
	for {
		runSafe("dayChange:tick", func() {
			now := time.Now().In(loc)
			nextDay := now.Add(24 * time.Hour)
			nextDay = time.Date(nextDay.Year(), nextDay.Month(), nextDay.Day(), 0, 0, 0, 0, loc)
			time.Sleep(time.Until(nextDay))

			saveDailyDataNoMessageUpdate()
			// Не loadDailyData: холодный load после рестарта ок, а на ролле суток
			// он раньше мог увести в BasePrice. Цены переносим as-is.
			rollDailyDay(loc)
		})
	}
}

func handleConnections(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logPanic("ws:connection", recovered)
		}
	}()

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Print(err, " upgrade error")
		return
	}
	defer ws.Close()

	mutex.Lock()
	clients[ws] = true
	clientWriteMu[ws] = &sync.Mutex{}
	clientItems[ws] = make(map[string]int)
	clientInventory[ws] = make(map[string]int)
	clientActiveTypes[ws] = make(map[string]struct{})
	clientFleetTypes[ws] = make(map[string]struct{})
	clientBotsPerType[ws] = make(map[string]int)
	mutex.Unlock()

	defer func() {
		mutex.Lock()
		logClientFleetDisconnect(ws)
		removeClient(ws)
		mutex.Unlock()
	}()

	// Отправляем начальные данные
	jsonList := getCurrentJsonList()

	if err := wsWriteJSON(ws, initialPricePayload()); err != nil {
		log.Printf("ошибка отправки каталога: %v", err)
	}

	select {
	case broadcast <- map[string]interface{}{
		"action": "json_update",
		"data":   jsonList,
	}:
	default:
	}

	for {
		_, rawMsg, err := ws.ReadMessage()
		if err != nil {
			log.Printf("read error: %v", err)
			break
		}

		var msg struct {
			Action        string          `json:"action"`
			Type          string          `json:"type"`
			Items         map[string]int  `json:"items"`
			Inventory     map[string]int  `json:"inventory"`
			Types         []string        `json:"types"`
			ActiveTypes   []string        `json:"active_types"`
			BotsPerType   map[string]int  `json:"bots_per_type"`
			SlotsPerType  map[string]int  `json:"slots_per_type"`
			Banned        []bannedBotView `json:"banned"`
			AuthFaults    []authFaultView `json:"auth_faults"`
			ClanOwners    []clanOwnerView `json:"clan_owners"`
			Proxies       []orchProxyRow  `json:"proxies"`
			Bots          []orchBotNick   `json:"bots"`
			ConfigBots    *[]orchBotNick  `json:"config_bots"`
			ConfigAnarchy int             `json:"config_anarchy"`
			FleetStats    map[string]int  `json:"fleet_stats"`
			Price         int             `json:"price"`
			Enchants      []ItemEffect    `json:"enchants"`
			Durability    *float64        `json:"durability"`
			Floors        map[string]int  `json:"floors"`
			WindowStartMs int64           `json:"window_start_ms"`
			WindowEndMs   int64           `json:"window_end_ms"`
			WindowMs      int64           `json:"window_ms"`
			Uuid          string          `json:"uuid"`
			GoType        string          `json:"go_type"`
			ItemID        string          `json:"item_id"`
			Seller        string          `json:"seller"`
			Anarchy       any             `json:"anarchy"`
			SeenBy        string          `json:"seen_by"`
			Lots          []ahBookWire    `json:"lots"`
		}
		if err := json.Unmarshal(rawMsg, &msg); err != nil {
			log.Printf("json unmarshal error: %v", err)
			continue
		}
		if msg.Action == "presence" {
			log.Printf("[WS incoming] presence items=%d inv=%d banned=%d faults=%d owners=%d bots=%d active=%v",
				len(msg.Items), len(msg.Inventory), len(msg.Banned), len(msg.AuthFaults), len(msg.ClanOwners), len(msg.Bots), msg.ActiveTypes)
		} else if msg.Action != "add" && msg.Action != "claim" && msg.Action != "unclaim" && msg.Action != "ah_lot" && msg.Action != "ah_lots" && msg.Action != "desk_chat" && msg.Action != "clan_needed" {
			log.Printf("[WS incoming] %s", string(rawMsg))
		}

		runSafe("ws:message", func() {
			handleWSMessage(ws, rawMsg, msg)
		})
	}
}

func handleWSMessage(ws *websocket.Conn, rawMsg []byte, msg struct {
	Action        string          `json:"action"`
	Type          string          `json:"type"`
	Items         map[string]int  `json:"items"`
	Inventory     map[string]int  `json:"inventory"`
	Types         []string        `json:"types"`
	ActiveTypes   []string        `json:"active_types"`
	BotsPerType   map[string]int  `json:"bots_per_type"`
	SlotsPerType  map[string]int  `json:"slots_per_type"`
	Banned        []bannedBotView `json:"banned"`
	AuthFaults    []authFaultView `json:"auth_faults"`
	ClanOwners    []clanOwnerView `json:"clan_owners"`
	Proxies       []orchProxyRow  `json:"proxies"`
	Bots          []orchBotNick   `json:"bots"`
	ConfigBots    *[]orchBotNick  `json:"config_bots"`
	ConfigAnarchy int             `json:"config_anarchy"`
	FleetStats    map[string]int  `json:"fleet_stats"`
	Price         int             `json:"price"`
	Enchants      []ItemEffect    `json:"enchants"`
	Durability    *float64        `json:"durability"`
	Floors        map[string]int  `json:"floors"`
	WindowStartMs int64           `json:"window_start_ms"`
	WindowEndMs   int64           `json:"window_end_ms"`
	WindowMs      int64           `json:"window_ms"`
	Uuid          string          `json:"uuid"`
	GoType        string          `json:"go_type"`
	ItemID        string          `json:"item_id"`
	Seller        string          `json:"seller"`
	Anarchy       any             `json:"anarchy"`
	SeenBy        string          `json:"seen_by"`
	Lots          []ahBookWire    `json:"lots"`
}) {
	mutex.Lock()
	enchJSON := tradeEnchantsJSON(msg.Enchants)
	switch msg.Action {
	case "clan_needed":
		mutex.Unlock()
		handleClanNeededFromWS(rawMsg)
		return

	case "clan_setup_result":
		mutex.Unlock()
		handleClanSetupResultFromWS(rawMsg)
		return

	case "buy":
		if strings.TrimSpace(msg.Type) == "" {
			log.Printf("[WS] buy skip: пустой type price=%d enchants=%d", msg.Price, len(msg.Enchants))
			mutex.Unlock()
			break
		}
		data.BuyStats[msg.Type]++
		data.LastTrade[msg.Type] = time.Now()
		recordLotScoreLocked(msg.Type, msg.Price, time.Now())
		data.TradeHistory[msg.Type] = append(data.TradeHistory[msg.Type], TradeLog{Time: time.Now(), Type: "buy", Price: msg.Price})
		data.BuySum[msg.Type] += msg.Price
		addPriceToHistory(msg.Type, msg.Price)
		surge := maybeBuySurgePriceDownLocked(msg.Type)
		mutex.Unlock()
		logTradeEventML(msg.Type, "buy", msg.Price, enchJSON, msg.Durability)
		tryAdvanceCapitalForwards(time.Now())
		saveDailyDataNoMessageUpdate()
		if surge.Dropped {
			publishPriceUpdate()
			// enqueueBuySurgeTelegram(surge)
		}

	case "sell":
		data.SellStats[msg.Type]++
		data.LastTrade[msg.Type] = time.Now()
		data.TradeHistory[msg.Type] = append(data.TradeHistory[msg.Type], TradeLog{
			Time:    time.Now(),
			Type:    "sell",
			Price:   msg.Price,
			Nacenka: getNacenka(msg.Type),
		})
		data.SellSum[msg.Type] += msg.Price
		mutex.Unlock()
		logTradeEventML(msg.Type, "sell", msg.Price, enchJSON, msg.Durability)
		tryAdvanceCapitalForwards(time.Now())
		saveDailyDataNoMessageUpdate()

	case "try-sell":
		data.TrySellStats[msg.Type]++
		data.LastTrade[msg.Type] = time.Now()
		data.TradeHistory[msg.Type] = append(data.TradeHistory[msg.Type], TradeLog{
			Time: time.Now(), Type: "try-sell", Price: msg.Price,
		})
		mutex.Unlock()
		logTradeEventML(msg.Type, "try-sell", msg.Price, "", nil)
		saveDailyDataNoMessageUpdate()

	case "ah_lot":
		mutex.Unlock()
		insertAhBookBatch([]ahBookWire{{
			Uuid: msg.Uuid, GoType: msg.GoType, ItemID: msg.ItemID, Price: msg.Price,
			Durability: msg.Durability, Seller: msg.Seller, Enchants: msg.Enchants,
			Anarchy: msg.Anarchy, SeenBy: msg.SeenBy,
		}})

	case "ah_lots":
		rows := msg.Lots
		mutex.Unlock()
		insertAhBookBatch(rows)

	case "info":
		mutex.Unlock()
		if err := wsWriteJSON(ws, initialPricePayload()); err != nil {
			log.Printf("ошибка info payload: %v", err)
		}

	case "fleet":
		fleetTypes := msg.Types
		if len(fleetTypes) == 0 {
			fleetTypes = msg.ActiveTypes
		}
		setClientFleetTypes(ws, fleetTypes)
		if len(msg.Bots) > 0 {
			setClientOrchBots(ws, msg.Bots)
		}
		if len(msg.Proxies) > 0 { // селл-оркестратор шлёт прокси выдачи в fleet (оркестраторы фермы — в presence)
			setClientProxies(ws, msg.Proxies)
		}
		log.Printf("[FLEET] оркестратор подключился | заявленные типы: %v", typesMapKeys(clientFleetTypes[ws]))
		mutex.Unlock()
		logGlobalFleetState("[FLEET]")

	case "presence":
		var presenceExtra struct {
			Treasurer string `json:"treasurer"`
		}
		_ = json.Unmarshal(rawMsg, &presenceExtra)
		setClientTreasurer(ws, presenceExtra.Treasurer)
		clientItems[ws] = copyMap(msg.Items)
		clientInventory[ws] = copyMap(msg.Inventory)
		setClientActiveTypes(ws, msg.ActiveTypes)
		setClientBotsPerType(ws, msg.BotsPerType)
		setClientSlotsPerType(ws, msg.SlotsPerType)
		if len(msg.Bots) > 0 {
			setClientOrchBots(ws, msg.Bots)
		}
		setClientConfigBots(ws, msg.ConfigBots, msg.ConfigAnarchy)
		setClientBannedBots(ws, msg.Banned)
		setClientAuthFaults(ws, msg.AuthFaults)
		setClientClanOwners(ws, msg.ClanOwners)
		setClientProxies(ws, msg.Proxies)
		if a := inferOrchestratorAnarchy(msg.Banned, msg.ClanOwners); a > 0 {
			setClientOrchestratorAnarchy(ws, a)
		} else if len(msg.Bots) > 0 {
			if a := anarchyInt(msg.Bots[0].Anarchy); a > 0 {
				setClientOrchestratorAnarchy(ws, a)
			}
		}
		updateTypeFleetActivityLocked()
		applyPresenceFleetStats(ws, msg.BotsPerType, msg.FleetStats)
		// стоп-закуп по запасу (buy_stop_held): запас обновился → пересчитать и при смене переслать ботам каталог
		stockStopChanged := evalStockBuyStopsLocked()
		mutex.Unlock()
		if stockStopChanged {
			publishPriceUpdate()
		}

	case "add":
		jsonData, exists := rawJSONField(rawMsg, "json_data")
		if !exists || jsonData == "" {
			mutex.Unlock()
			return
		}

		jsonCacheMu.Lock()
		jsonCache[jsonData] = time.Now().Add(jsonCacheTTL)
		jsonCacheMu.Unlock()

		updatedList := getCurrentJsonList()
		mutex.Unlock()

		select {
		case broadcast <- map[string]interface{}{
			"action": "json_update",
			"data":   updatedList,
		}:
		default:
			log.Println("Буфер broadcast переполнен при отправке json_update")
		}

		saveDailyDataNoMessageUpdate()

	case "claim":
		// Заявка бота на лот АХ: решает Go, первый заявивший владеет лотом (lot_claims.go).
		uuid, okU := rawJSONField(rawMsg, "json_data")
		owner, okO := rawJSONField(rawMsg, "username")
		mutex.Unlock()
		if !okU || !okO || uuid == "" || owner == "" {
			return
		}
		var extra struct {
			Held      *int   `json:"held"`
			AHFull    bool   `json:"ah_full"`
			ClickInMs *int64 `json:"click_in_ms"`
		}
		_ = json.Unmarshal(rawMsg, &extra)
		held := heldUnknown
		if extra.Held != nil {
			held = *extra.Held
		}
		clickIn := clickUnknown
		if extra.ClickInMs != nil && *extra.ClickInMs >= 0 {
			clickIn = time.Duration(*extra.ClickInMs) * time.Millisecond
		}
		granted, current := tryClaimLotRanked(uuid, owner, held, extra.AHFull, clickIn, time.Now())
		_ = wsWriteJSON(ws, map[string]interface{}{
			"action":   "claim_result",
			"uuid":     uuid,
			"username": owner,
			"granted":  granted,
			"owner":    current,
		})
		if granted {
			select {
			case broadcast <- map[string]interface{}{"action": "json_update", "data": lotClaimsSnapshot(time.Now())}:
			default:
				log.Println("Буфер broadcast переполнен при отправке json_update (claim)")
			}
		}

	case "unclaim":
		uuid, okU := rawJSONField(rawMsg, "json_data")
		owner, okO := rawJSONField(rawMsg, "username")
		mutex.Unlock()
		if !okU || !okO || uuid == "" || owner == "" {
			return
		}
		if releaseLot(uuid, owner, time.Now()) {
			select {
			case broadcast <- map[string]interface{}{"action": "json_update", "data": lotClaimsSnapshot(time.Now())}:
			default:
				log.Println("Буфер broadcast переполнен при отправке json_update (unclaim)")
			}
		}

	case "set_min_price":
		if msg.Type == "" || msg.Price == 0 {
			mutex.Unlock()
			return
		}
		cfg, exists := itemsConfig[msg.Type]
		if !exists {
			mutex.Unlock()
			return
		}
		if data.Prices[msg.Type] == msg.Price {
			mutex.Unlock()
			return
		}
		oldPrice := data.Prices[msg.Type]
		now := time.Now()
		cycle := cfg.AnalysisTime
		mutex.Unlock()
		if serverFunTimeRaiseAnomalous(oldPrice, msg.Price, msg.Type, cycle, now) {
			log.Printf("[CONFIG] %s: min АХ %d vs наша %d — живой закуп или выше p10 книги+наценка, каталог не поднимаем", msg.Type, msg.Price, oldPrice)
			return
		}
		mutex.Lock()
		if data.Prices[msg.Type] != oldPrice {
			// уже сдвинули пока проверяли книгу
			mutex.Unlock()
			return
		}
		data.Prices[msg.Type] = msg.Price
		data.LastManualUpdate[msg.Type] = now
		data.LastManualKind[msg.Type] = "min"
		recordExternalPriceChangeLocked(msg.Type, "server_min", oldPrice, msg.Price)
		log.Printf("[CONFIG] %s: min -> цена %d -> %d (clamp: только ↑ на цикл)", msg.Type, oldPrice, msg.Price)
		mutex.Unlock()
		logServerPriceEvent(msg.Type, "server_min", oldPrice, msg.Price)
		publishPrices()
		saveDailyDataNoMessageUpdate()

	case "set_max_price":
		if msg.Type == "" || msg.Price == 0 {
			mutex.Unlock()
			return
		}
		if _, exists := itemsConfig[msg.Type]; !exists {
			mutex.Unlock()
			return
		}
		oldPrice := data.Prices[msg.Type]
		if msg.Price == oldPrice {
			mutex.Unlock()
			return
		}
		// FunTime «Максимальная цена» часто мусор (890k при каталоге 2–4M).
		// Бот уже фильтрует; дубль на Go — не ронять весь SKU.
		if oldPrice > 0 && msg.Price*100 < oldPrice*90 {
			log.Printf("[CONFIG] %s: max %d << каталог %d (<90%%) — ignore (funtime noise)", msg.Type, msg.Price, oldPrice)
			mutex.Unlock()
			return
		}
		now := time.Now()
		itemType := msg.Type
		proposed := msg.Price
		mutex.Unlock()
		if serverMaxBookAnomalous(oldPrice, proposed, itemType, now) {
			log.Printf("[CONFIG] %s: max %d vs каталог %d — далеко от книги, ignore", itemType, proposed, oldPrice)
			return
		}
		mutex.Lock()
		if data.Prices[itemType] != oldPrice {
			mutex.Unlock()
			return
		}
		data.Prices[itemType] = proposed
		data.LastManualUpdate[itemType] = now
		data.LastManualKind[itemType] = "max"
		recordExternalPriceChangeLocked(itemType, "server_max", oldPrice, proposed)
		if proposed < oldPrice {
			log.Printf("[CONFIG] %s: max -> цена %d -> %d (clamp: только ↓ на цикл)", itemType, oldPrice, proposed)
		} else {
			log.Printf("[CONFIG] %s: max -> цена %d -> %d (оборот слабый, каталог могли занизить)", itemType, oldPrice, proposed)
		}
		mutex.Unlock()
		logServerPriceEvent(itemType, "server_max", oldPrice, proposed)
		publishPrices()
		saveDailyDataNoMessageUpdate()

	case "funauth_bind":
		mutex.Unlock()
		nick, _ := rawJSONField(rawMsg, "nick")
		if nick == "" {
			nick, _ = rawJSONField(rawMsg, "username")
		}
		password, _ := rawJSONField(rawMsg, "password")
		anarchy := rawJSONIntField(rawMsg, "anarchy")
		if server, _ := rawJSONField(rawMsg, "server"); strings.Contains(strings.ToLower(server), "spooky") {
			handleSpookyBindWS(nick, password)
			break
		}
		handleFunauthBindWS(nick, password, anarchy)

	case "funauth_2fa":
		mutex.Unlock()
		nick, _ := rawJSONField(rawMsg, "nick")
		if nick == "" {
			nick, _ = rawJSONField(rawMsg, "username")
		}
		anarchy := rawJSONIntField(rawMsg, "anarchy")
		handleFunauthTwoFAWS(nick, anarchy)

	case "funauth_verified":
		mutex.Unlock()
		nick, _ := rawJSONField(rawMsg, "nick")
		if nick == "" {
			nick, _ = rawJSONField(rawMsg, "username")
		}
		anarchy := rawJSONIntField(rawMsg, "anarchy")
		handleFunauthVerifiedWS(nick, anarchy)

	case "sell_state":
		// баны и сбои прокси ботов выдачи — на общую страницу банов (как у ботов фермы)
		var st struct {
			Banned     []bannedBotView `json:"banned"`
			AuthFaults []authFaultView `json:"auth_faults"`
		}
		_ = json.Unmarshal(rawMsg, &st)
		setClientBannedBots(ws, st.Banned)
		setClientAuthFaults(ws, st.AuthFaults)
		mutex.Unlock()
		ingestSellState(ws, rawMsg)

	case "staff_check":
		mutex.Unlock()
		nick, _ := rawJSONField(rawMsg, "username")
		reason, _ := rawJSONField(rawMsg, "reason")
		ingestStaffCheck(nick, msg.Anarchy, reason)

	case "staff_check_end":
		mutex.Unlock()
		nick, _ := rawJSONField(rawMsg, "username")
		endStaffCheck(nick)

	case "desk_chat":
		mutex.Unlock()
		nick, _ := rawJSONField(rawMsg, "username")
		from, _ := rawJSONField(rawMsg, "from")
		text, _ := rawJSONField(rawMsg, "text")
		ingestDeskChat(nick, from, text, msg.Anarchy)

	default:
		mutex.Unlock()
	}
}

func rawJSONField(data []byte, field string) (string, bool) {
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return "", false
	}
	if val, ok := m[field]; ok {
		if s, ok := val.(string); ok {
			return s, true
		}
	}
	return "", false
}

func rawJSONIntField(data []byte, field string) int {
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return 0
	}
	val, ok := m[field]
	if !ok || val == nil {
		return 0
	}
	switch t := val.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(t))
		return n
	default:
		return 0
	}
}

func copyMap(m map[string]int) map[string]int {
	cp := make(map[string]int)
	for k, v := range m {
		if v > 0 {
			cp[k] = v
		}
	}
	return cp
}

func countRecentSales(item string, since time.Time) int {
	count := 0
	for _, trade := range data.TradeHistory[item] {
		if trade.Type == "sell" && trade.Time.After(since) {
			count++
		}
	}
	return count
}

func getItemCount(item string) int {
	count := 0
	for _, items := range clientItems {
		count += items[item]
	}
	return count
}

func getInventoryCount(item string) int {
	count := 0
	for _, items := range clientInventory {
		count += items[item]
	}
	return count
}

func countRecentBuys(item string, since time.Time) int {
	count := 0
	for _, trade := range data.TradeHistory[item] {
		if trade.Type == "buy" && trade.Time.After(since) {
			count++
		}
	}
	return count
}

func countRecentTrySells(item string, since time.Time) int {
	count := 0
	for _, trade := range data.TradeHistory[item] {
		if trade.Type == "try-sell" && trade.Time.After(since) {
			count++
		}
	}
	return count
}

// Добавление цены покупки в историю
func addPriceToHistory(item string, price int) {
	if price <= 0 {
		return
	}

	hist := priceHistory[item]
	if hist == nil {
		hist = &PriceHistory{
			Records: []PriceRecord{},
			Limit:   priceHistoryLimit,
		}
		priceHistory[item] = hist
	}

	hist.Records = append(hist.Records, PriceRecord{Price: price, Time: time.Now()})
	if len(hist.Records) > hist.Limit {
		hist.Records = hist.Records[1:]
	}

	log.Printf("[HISTORY] %s: добавлена цена %d (всего записей: %d)",
		item, price, len(hist.Records))
}

// getMinPriceFromHistory — дешёвая покупка из истории (метрика/логи).
// С 27.09.2026 больше не участвует в sell-floor (sellPriceFloor → 0, якорь = книга).
func getMinPriceFromHistory(item string) int {
	hist := priceHistory[item]
	if hist == nil || len(hist.Records) == 0 {
		return 0
	}

	cutoff := time.Now().Add(-priceHistoryMaxAge)
	var prices []int
	for _, r := range hist.Records {
		if r.Time.After(cutoff) {
			prices = append(prices, r.Price)
		}
	}
	if len(prices) == 0 {
		return 0
	}
	sort.Ints(prices)

	rank := priceHistoryFloorRank
	if rank < 1 {
		rank = 1
	}
	idx := rank - 1
	if idx >= len(prices) {
		idx = len(prices) - 1
	}
	return prices[idx]
}
