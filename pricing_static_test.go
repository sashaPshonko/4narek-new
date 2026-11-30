package main

import (
	"testing"
	"time"
)

func TestBookPegTargetStatic(t *testing.T) {
	cfg := ItemConfig{PriceMode: "static", BasePrice: 2200045}
	if !isBookPegConfig(cfg) {
		t.Fatal("static должен идти по пути book_peg")
	}
	tgt, raw, _, n, ok := bookPegTarget(cfg, time.Now())
	if !ok || tgt != 2200045 || raw != 2200045 || n < bookPegMinSellers(cfg) {
		t.Fatalf("static target = %d raw=%d n=%d ok=%v", tgt, raw, n, ok)
	}
	if _, _, _, _, ok := bookPegTarget(ItemConfig{PriceMode: "static"}, time.Now()); ok {
		t.Fatal("static без base_price не должен давать цель")
	}
	dec := bookPegDecide(2200045, tgt, ok)
	if dec.NewPrice != 2200045 {
		t.Fatalf("цена сдвинулась: %+v", dec)
	}
}
