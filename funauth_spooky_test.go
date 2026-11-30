package main

import (
	"os"
	"regexp"
	"testing"
)

func TestSpookyBindConfigDefaultsAndOverride(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	_ = os.Chdir(dir)

	c := loadSpookyBindConfig()
	if c.Bot != "SpookyTimeBot" || c.Channel != "spookytimenet" || c.Format != "/tg {nick} {password}" {
		t.Fatalf("дефолты: %+v", c)
	}
	_ = os.WriteFile(spookyBindConfigFile, []byte(`{"format":"/tg {nick}","bot":"@OtherBot","reply_timeout_sec":7}`), 0o644)
	c = loadSpookyBindConfig()
	if c.Bot != "OtherBot" || c.Format != "/tg {nick}" || c.ReplyTimeoutSec != 7 || c.OK == "" {
		t.Fatalf("переопределение: %+v", c)
	}
}

func TestSpookyBindReplyMatching(t *testing.T) {
	c := loadSpookyBindConfig()
	ok := regexp.MustCompile("(?i)" + c.OK)
	fail := regexp.MustCompile("(?i)" + c.Fail)
	if !ok.MatchString("Аккаунt успешно привязан!") && !ok.MatchString("Аккаунт успешно привязан!") {
		t.Fatal("успех не распознан")
	}
	if !fail.MatchString("Ошибка: неверный пароль") {
		t.Fatal("отказ не распознан")
	}
	if fail.MatchString("Аккаунт успешно привязан") {
		t.Fatal("успех принят за отказ")
	}
}
