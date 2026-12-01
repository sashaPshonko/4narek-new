package main

import "testing"

func TestTopupTargetsFrom(t *testing.T) {
	views := []lowMoneyAnarchyView{
		{Anarchy: 503, Treasurer: "t503", NeedKK: 45, CoinsKK: 10},
		{Anarchy: 507, Treasurer: "", NeedKK: 45, CoinsKK: 0}, // казначей неизвестен/не онлайн — пропускаем
		{Anarchy: 508, Treasurer: "t508", NeedKK: 45, CoinsKK: 2},
	}
	got := topupTargetsFrom(views)
	if len(got) != 2 {
		t.Fatalf("ожидали 2 цели, получили %d: %+v", len(got), got)
	}
	// самая бедная первой
	if got[0].Anarchy != 508 || got[0].To != "t508" || got[1].Anarchy != 503 {
		t.Fatalf("порядок: %+v", got)
	}
}

func TestClampTopupKK(t *testing.T) {
	if clampTopupKK(50) != 50 || clampTopupKK(1) != topupMinKK || clampTopupKK(9999) != topupMaxKK {
		t.Fatal("clamp")
	}
}

func TestTopupTargetsFallbackToBotOnAnarchy(t *testing.T) {
	views := []lowMoneyAnarchyView{
		{Anarchy: 503, Treasurer: "", PayTo: []string{"live503"}, NeedKK: 45, CoinsKK: 10}, // казначей в хабе — платим живому на анархии
		{Anarchy: 504, Treasurer: "t504", PayTo: []string{"other"}, NeedKK: 45, CoinsKK: 20},
	}
	got := topupTargetsFrom(views)
	if len(got) != 2 || got[0].To != "live503" || got[1].To != "t504" {
		t.Fatalf("цели: %+v", got)
	}
}
