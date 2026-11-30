package main

import (
	"encoding/json"
	"os"
	"testing"
)

func TestRewriteBasePriceOnlyTargetItem(t *testing.T) {
	orig, err := os.ReadFile("items_config.json")
	if err != nil {
		t.Skip("нет items_config.json")
	}
	dir := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	_ = os.Chdir(dir)
	_ = os.WriteFile(itemsConfigPath, orig, 0o644)
	if err := rewriteBasePrice("spooky-шлем-починка-1.21", 3500043); err != nil {
		t.Fatal(err)
	}
	var before, after map[string]map[string]any
	_ = json.Unmarshal(orig, &before)
	raw, _ := os.ReadFile(itemsConfigPath)
	if err := json.Unmarshal(raw, &after); err != nil {
		t.Fatal(err)
	}
	if after["spooky-шлем-починка-1.21"]["base_price"].(float64) != 3500043 {
		t.Fatal("цена не изменилась")
	}
	for id, v := range before {
		if id == "spooky-шлем-починка-1.21" {
			continue
		}
		if after[id]["base_price"] != v["base_price"] {
			t.Fatalf("задет %s", id)
		}
	}
}
