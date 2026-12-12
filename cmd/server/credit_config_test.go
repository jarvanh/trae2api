package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCreditConfigDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Credit.OnlyExpiring || c.Credit.DailyLimit != 0 {
		t.Fatalf("credit defaults should be off: %+v", c.Credit)
	}
	if c.ExpiringWindowDur != 168*time.Hour {
		t.Errorf("window=%v want 168h", c.ExpiringWindowDur)
	}
}

func TestCreditConfigFromFileAndEnv(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"credit":{"only_expiring":true,"expiring_window":"48h","daily_limit":123}}`), 0o600)
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Credit.OnlyExpiring || c.Credit.DailyLimit != 123 || c.ExpiringWindowDur != 48*time.Hour {
		t.Fatalf("credit=%+v window=%v", c.Credit, c.ExpiringWindowDur)
	}
	t.Setenv("TW2A_ONLY_EXPIRING", "false")
	t.Setenv("TW2A_DAILY_LIMIT", "7")
	c, err = Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.Credit.OnlyExpiring || c.Credit.DailyLimit != 7 {
		t.Fatalf("env override failed: %+v", c.Credit)
	}
}

func TestBadExpiringWindowFallsBack(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"credit":{"expiring_window":"oops"}}`), 0o600)
	c, err := Load(fp)
	if err != nil {
		t.Fatalf("bad window should not break startup: %v", err)
	}
	if c.ExpiringWindowDur != 168*time.Hour {
		t.Errorf("window=%v want default 168h", c.ExpiringWindowDur)
	}
}
