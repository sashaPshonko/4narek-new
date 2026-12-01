package main

import (
	"testing"

	"github.com/gorilla/websocket"
)

func TestAhLotFromOtherServer(t *testing.T) {
	ws := &websocket.Conn{}
	old := clientOrchBots
	clientOrchBots = map[*websocket.Conn][]orchBotNick{ws: {
		{Username: "ftbot", GoType: "netherite-1.21"},
		{Username: "spbot", GoType: "spooky-sword-1.21"},
	}}
	defer func() { clientOrchBots = old }()
	cases := []struct {
		by, item string
		want     bool
	}{
		{"ftbot", "spooky-меч-крушитель-1.21", true},
		{"ftbot", "netherite-sword", false},
		{"spbot", "spooky-меч-крушитель-1.21", false},
		{"spbot", "netherite-sword", true},
		{"unknown", "spooky-меч-крушитель-1.21", false},
	}
	for _, c := range cases {
		got := ahLotFromOtherServerLocked(ahBookWire{SeenBy: c.by, ItemID: c.item})
		if got != c.want {
			t.Errorf("%s/%s: got %v want %v", c.by, c.item, got, c.want)
		}
	}
}
