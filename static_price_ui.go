package main

// Ручная правка статических цен с панели (/pricing/): меняет base_price у предметов с price_mode=static
// в памяти (цель sell и текущая цена) и в items_config.json, без перезапуска Go.

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type staticPriceRow struct {
	Item  string `json:"item"`
	Price int    `json:"price"`
	Type  string `json:"type"`
}

func staticPriceList() []staticPriceRow {
	mutex.RLock()
	defer mutex.RUnlock()
	out := []staticPriceRow{}
	for id, cfg := range itemsConfig {
		if !isStaticConfig(cfg) || cfg.NoBuy {
			continue
		}
		out = append(out, staticPriceRow{Item: id, Price: cfg.BasePrice, Type: cfg.Type})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Item < out[j].Item })
	return out
}

// setStaticPrice — новая цена (округляется до сотен, два последних знака — маркер из base_price сохраняются).
func setStaticPrice(item string, price int) (int, error) {
	if price < 1000 || price > 100_000_000 {
		return 0, fmt.Errorf("цена вне диапазона")
	}
	mutex.Lock()
	cfg, ok := itemsConfig[item]
	if !ok || !isStaticConfig(cfg) {
		mutex.Unlock()
		return 0, fmt.Errorf("предмет не найден или не static")
	}
	nw := (price/100)*100 + cfg.BasePrice%100
	if err := rewriteBasePrice(item, nw); err != nil {
		mutex.Unlock()
		return 0, err
	}
	cfg.BasePrice = nw
	itemsConfig[item] = cfg
	data.Prices[item] = nw
	dailyData.Prices[item] = nw
	mutex.Unlock()
	saveDailyDataNoMessageUpdate()
	publishPrices()
	return nw, nil
}

// rewriteBasePrice точечно правит "base_price" нужного предмета в items_config.json (остальной файл не трогаем).
func rewriteBasePrice(item string, price int) error {
	raw, err := os.ReadFile(itemsConfigPath)
	if err != nil {
		return err
	}
	s := string(raw)
	key := strconv.Quote(item)
	start := strings.Index(s, "\n  "+key+":")
	if start < 0 {
		return fmt.Errorf("%s нет в %s", item, itemsConfigPath)
	}
	rest := s[start+1:]
	end := len(rest)
	if i := strings.Index(rest[len(key)+4:], "\n  \""); i >= 0 {
		end = len(key) + 4 + i
	}
	block := rest[:end]
	re := regexp.MustCompile(`("base_price"\s*:\s*)\d+`)
	if !re.MatchString(block) {
		return fmt.Errorf("base_price не найден у %s", item)
	}
	block = re.ReplaceAllString(block, "${1}"+strconv.Itoa(price))
	out := s[:start+1] + block + rest[end:]
	tmp := itemsConfigPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(out), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, itemsConfigPath)
}
