package pool

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"trae2api/internal/auth"
)

// 关闭时：旧行为不变——未探测账号也能被选中。
func TestOnlyExpiringDisabledKeepsOldBehavior(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetCredits("u1", 100)
	p.SetCredits("u2", 500)
	p.SetCreditPolicy(false, 7*24*time.Hour, 0)
	got := p.Pick()
	if got == nil || got.UID != "u1" {
		t.Fatalf("pick=%+v want u1", got)
	}
}

// 开启后：只选窗口内临期账号；远期的账号即使积分更少也不能选。
func TestOnlyExpiringFiltersDistantAccounts(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "far"})
	p.Add(&auth.Auth{UID: "near"})
	p.SetCredits("far", 1)
	p.SetCredits("near", 9999)
	now := time.Now()
	p.SetNearestExpire("far", now.Add(30*24*time.Hour).Unix())
	p.SetNearestExpire("near", now.Add(3*24*time.Hour).Unix())
	p.SetCreditPolicy(true, 7*24*time.Hour, 0)
	got := p.Pick()
	if got == nil || got.UID != "near" {
		t.Fatalf("pick=%+v want near", got)
	}
}

// 已过期的包不算临期；全过期时宁可无账号可选。
func TestOnlyExpiringExcludesAlreadyExpired(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "past"})
	p.SetNearestExpire("past", time.Now().Add(-time.Hour).Unix())
	p.SetCreditPolicy(true, 7*24*time.Hour, 0)
	if got := p.Pick(); got != nil {
		t.Fatalf("pick=%+v want nil", got)
	}
}

// 粘性选号路径也必须遵守临期过滤，且每日额度耗尽时直接拒。
func TestOnlyExpiringOnAffinityAndDailyLimit(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "far"})
	p.Add(&auth.Auth{UID: "near"})
	now := time.Now()
	p.SetNearestExpire("far", now.Add(30*24*time.Hour).Unix())
	p.SetNearestExpire("near", now.Add(24*time.Hour).Unix())
	p.SetCreditPolicy(true, 7*24*time.Hour, 10)
	if got := p.PickAffinity("s", nil); got == nil || got.UID != "near" {
		t.Fatalf("affinity pick=%+v want near", got)
	}
	// 模拟消耗 10 积分达上限
	p.mu.Lock()
	p.dailyDate = chinaDay(time.Now())
	p.dailyUsed = 10
	p.mu.Unlock()
	if got := p.PickAffinity("s", nil); got != nil {
		t.Fatalf("over daily limit pick=%+v want nil", got)
	}
}

// 每日用量按东八区自然日归属，跨重启从 state.json 恢复。
func TestDailyUsagePersists(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCredits("u1", 100)
	p.SetCreditPolicy(false, 0, 50)
	p.ApplyUsageRemain("u1", 80) // 消耗 20
	used, limit := p.DailyUsage()
	if used != 20 || limit != 50 {
		t.Fatalf("usage=(%d,%d) want (20,50)", used, limit)
	}
	p2 := New(fp)
	p2.SetCreditPolicy(false, 0, 50)
	used, _ = p2.DailyUsage()
	if used != 20 {
		t.Fatalf("reloaded used=%d want 20", used)
	}
	raw, err := os.ReadFile(fp)
	if err != nil || len(raw) == 0 {
		t.Fatalf("state file: %v", err)
	}
}

// 跨日自动清零。
func TestDailyUsageResetsNextDay(t *testing.T) {
	p := New("")
	p.SetCreditPolicy(false, 0, 50)
	p.mu.Lock()
	p.dailyDate = chinaDay(time.Now().Add(-24 * time.Hour))
	p.dailyUsed = 50
	p.mu.Unlock()
	used, _ := p.DailyUsage()
	if used != 0 {
		t.Fatalf("usage=%d want 0 after day rollover", used)
	}
}
