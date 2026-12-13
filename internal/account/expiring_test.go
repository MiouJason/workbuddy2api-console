package account

import (
	"testing"
	"time"
)

func TestExpiringPriorityLiveTimeAndShareCap(t *testing.T) {
	t.Setenv("WB_EXPIRING_PRIORITY", "1")
	t.Setenv("WB_EXPIRING_WINDOW_DAYS", "7")
	t.Setenv("WB_EXPIRING_SHARE_CAP", "0.5")

	dir := t.TempDir()
	now := float64(time.Now().Unix())
	// exp1 expires in 10 hours (high urgency); reg1 has no expiry
	writeJSONFile(t, dir, "exp1.json", map[string]any{
		"uid": "exp1", "realm": "cn", "enabled": true, "accessToken": "t1",
		"credits": map[string]any{
			"remain": 500, "size": 500,
			"packages": []any{
				map[string]any{"remain": 500, "expire_at": now + 10*3600, "no_expiry": false},
			},
		},
	})
	writeJSONFile(t, dir, "reg1.json", map[string]any{
		"uid": "reg1", "realm": "cn", "enabled": true, "accessToken": "t2",
		"credits": map[string]any{
			"remain": 1000, "size": 1000,
			"packages": []any{
				map[string]any{"remain": 1000, "no_expiry": true},
			},
		},
	})

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := pool.Get("exp1").ExpiringBoostWeight(now); w < 6 {
		t.Fatalf("expected high boost weight for 10h-expiring account, got %d", w)
	}
	if w := pool.Get("reg1").ExpiringBoostWeight(now); w != 0 {
		t.Fatalf("expected 0 boost weight for non-expiring account, got %d", w)
	}

	// First 4 picks prioritize exp1; once >= 4 picks hit 60s share cap (50%), reg1 gets traffic so exp1 isn't 429-flooded.
	counts := map[string]int{}
	for i := 0; i < 8; i++ {
		acc := pool.PickForSession("cn", "", "deepseek-v4.1-flash", nil, nil, nil, 0)
		if acc == nil {
			t.Fatal("pick returned nil")
		}
		counts[acc.UID]++
		pool.ReleaseSlot(acc.UID)
	}
	if counts["exp1"] == 0 || counts["reg1"] == 0 {
		t.Fatalf("expected both expiring priority and share-cap spill to reg1, got %v", counts)
	}
}


func TestExpiringStringDateAndSWRRDistribution(t *testing.T) {
	t.Setenv("WB_EXPIRING_PRIORITY", "")
	t.Setenv("WB_EXPIRING_WINDOW_DAYS", "")
	t.Setenv("WB_EXPIRING_SHARE_CAP", "0.70")

	dir := t.TempDir()
	nowTime := time.Date(2026, 12, 4, 10, 0, 0, 0, shanghaiLoc)
	now := float64(nowTime.Unix())

	// 6 CN accounts expiring ~156h from now using real disk string format ("expire_time" / "cycle_end_time").
	for i := 0; i < 6; i++ {
		uid := "exp" + string(rune('1'+i))
		expStr := nowTime.Add(time.Duration(156*60+i*5) * time.Minute).Format("2006-01-02 15:04:05")
		writeJSONFile(t, dir, uid+".json", map[string]any{
			"uid": uid, "realm": "cn", "enabled": true, "accessToken": "tok-" + uid,
			"credits": map[string]any{
				"remain": 1500, "size": 1500,
				"earliest_expiring": map[string]any{
					"cycle_end_time": expStr, "remain": 1500,
				},
				"packages": []any{
					map[string]any{"remain": 100, "expire_time": "2026-12-01 00:00:00", "is_expired": true, "no_expiry": false},
					map[string]any{"remain": 1500, "expire_time": expStr, "cycle_end_time": expStr, "is_expired": false, "no_expiry": false},
				},
			},
		})
	}
	// 3 non-expiring accounts.
	for i := 0; i < 3; i++ {
		uid := "reg" + string(rune('1'+i))
		writeJSONFile(t, dir, uid+".json", map[string]any{
			"uid": uid, "realm": "cn", "enabled": true, "accessToken": "tok-" + uid,
			"credits": map[string]any{
				"remain": 2000, "size": 2000,
				"packages": []any{
					map[string]any{"remain": 2000, "no_expiry": true},
				},
			},
		})
	}

	pool, err := NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool.nowFunc = func() time.Time { return nowTime }
	pool.SetExpiringConfigFunc(func() (bool, float64) { return true, 7 })

	// Verify real string expire_time parsing in Asia/Shanghai.
	sec, ok := pool.Get("exp1").ExpiringSeconds(now)
	if !ok || sec < 155*3600 || sec > 157*3600 {
		t.Fatalf("exp1 ExpiringSeconds = (%v, %v), want ~156h", sec, ok)
	}

	// 24 picks across 6 equal-weight expiring accounts must distribute evenly (4 each),
	// never funneling 70%+30% into 2 accounts.
	counts := map[string]int{}
	for i := 0; i < 24; i++ {
		acc := pool.PickForSession("cn", "", "deepseek-v4.1-flash", nil, nil, nil, 0)
		if acc == nil {
			t.Fatal("pick returned nil")
		}
		counts[acc.UID]++
		pool.ReleaseSlot(acc.UID)
	}
	for i := 0; i < 6; i++ {
		uid := "exp" + string(rune('1'+i))
		if counts[uid] != 4 {
			t.Fatalf("expected SWRR even distribution of 4 picks per expiring account, got %v", counts)
		}
	}

	// Disabling via panel settings callback must immediately disable Tier 1.5.
	pool.SetExpiringConfigFunc(func() (bool, float64) { return false, 7 })
	gotReg := false
	for i := 0; i < 9; i++ {
		acc := pool.PickForSession("cn", "", "deepseek-v4.1-flash", nil, nil, nil, 0)
		if acc != nil {
			if acc.UID[0:3] == "reg" {
				gotReg = true
			}
			pool.ReleaseSlot(acc.UID)
		}
	}
	if !gotReg {
		t.Fatalf("expected disabling remaining_priority_enabled via settings to rotate through reg accounts")
	}
}
