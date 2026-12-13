package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/billing"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/upstream"
)

func writeAcct(t *testing.T, dir, uid string, obj map[string]any) {
	t.Helper()
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, uid+".json"), b, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestActivityStoreRecordQueryRedactAndProject(t *testing.T) {
	usageDir := t.TempDir()
	store := NewActivityStore(usageDir)

	now := time.Now()
	_, err := store.Record(ActivityEvent{
		TS:       now.Add(-2 * time.Hour).Format(time.RFC3339),
		UID:      "u1",
		Nickname: "Nick1",
		Realm:    "cn",
		Task:     TaskCheckin,
		Trigger:  "scheduler",
		OK:       true,
		Message:  "ok bearer abcdefgh12345678 sk-secret1234567890",
	})
	if err != nil {
		t.Fatalf("Record 1: %v", err)
	}
	_, err = store.Record(ActivityEvent{
		TS:       now.Format(time.RFC3339),
		UID:      "u2",
		Nickname: "Nick2",
		Realm:    "intl",
		Task:     TaskDailyChat,
		Trigger:  "manual",
		OK:       false,
		Message:  "fail access_token=supersecret eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3OCJ9.abcd1234",
	})
	if err != nil {
		t.Fatalf("Record 2: %v", err)
	}

	// Inject a raw JSONL line containing a secret extra field and bad line to test projection + resilience.
	f, err := os.OpenFile(store.Path(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open raw jsonl: %v", err)
	}
	_, _ = f.WriteString("{broken json\n")
	_, _ = f.WriteString(`{"ts":"` + now.Add(time.Second).Format(time.RFC3339) + `","uid":"u3","nickname":"Nick3","realm":"cn","task":"checkin","trigger":"weird","ok":"false","message":"injected","accessToken":"LEAK_ME_NOT"}` + "\n")
	_ = f.Close()

	res := store.Query("7d", "", "", "", 10)
	rows, ok := res["rows"].([]ActivityEvent)
	if !ok || len(rows) != 3 {
		t.Fatalf("expected 3 rows, got %+v", res)
	}
	// Newest first: u3 -> u2 -> u1
	if rows[0].UID != "u3" || rows[0].OK != false || rows[0].Trigger != "unknown" {
		t.Fatalf("unexpected projected row[0]: %+v", rows[0])
	}
	if strings.Contains(rows[1].Message, "supersecret") || strings.Contains(rows[1].Message, "eyJhbGci") {
		t.Fatalf("secret not redacted in row[1]: %q", rows[1].Message)
	}
	if strings.Contains(rows[2].Message, "abcdefgh12345678") || strings.Contains(rows[2].Message, "sk-secret1234567890") {
		t.Fatalf("secret not redacted in row[2]: %q", rows[2].Message)
	}

	// Filter by task & result alias
	onlyFailed := store.Query("7d", TaskDailyChat, "fail", "u2", 10)
	if intAny(onlyFailed["total"]) != 1 {
		t.Fatalf("expected total=1 for filtered query, got %+v", onlyFailed)
	}

	// Invalid filter produces error
	if _, err := store.QueryChecked("bad-range", "", "", "", 10); err == nil {
		t.Fatalf("expected invalid range error")
	}

	// Compaction retains maxRecords
	kept, dropped, err := store.Compact(2, 90)
	if err != nil || kept != 2 || dropped != 1 {
		t.Fatalf("Compact expected (2,1,nil), got (%d,%d,%v)", kept, dropped, err)
	}
}

func TestCheckinCNStatesAndHeaders(t *testing.T) {
	// Unit-check CheckinState table
	if s := CheckinState(0, "签到成功"); s != "checked" {
		t.Fatalf("expected checked, got %s", s)
	}
	if s := CheckinState(0, "签到失败，天数不足"); s != "failed" {
		t.Fatalf("expected failed, got %s", s)
	}
	if s := CheckinState(10001, "今日已签到"); s != "already" {
		t.Fatalf("expected already, got %s", s)
	}
	if s := CheckinState(10001, "请求处理中，请勿重复操作"); s != "pending" {
		t.Fatalf("expected pending, got %s", s)
	}

	var mu sync.Mutex
	seenMachine := map[string]string{}
	seenSession := map[string]string{}
	seenProduct := map[string]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		mu.Lock()
		seenMachine[uid] = r.Header.Get("X-Machine-ID")
		seenSession[uid] = r.Header.Get("X-Session-ID")
		seenProduct[uid] = r.Header.Get("X-Product")
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch uid {
		case "cn-1":
			_, _ = w.Write([]byte(`{"code":0,"msg":"签到成功 +20 积分"}`))
		case "cn-2":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":10001,"msg":"今天已签到"}`))
		default:
			_, _ = w.Write([]byte(`{"code":10001,"msg":"请求处理中，请勿重复操作"}`))
		}
	}))
	defer srv.Close()

	acctDir := t.TempDir()
	usageDir := t.TempDir()
	writeAcct(t, acctDir, "cn-1", map[string]any{"uid": "cn-1", "realm": "cn", "accessToken": "t1", "enabled": true, "tasksEnabled": true})
	writeAcct(t, acctDir, "cn-2", map[string]any{"uid": "cn-2", "realm": "cn", "accessToken": "t2", "enabled": true, "tasksEnabled": true})
	writeAcct(t, acctDir, "cn-3", map[string]any{"uid": "cn-3", "realm": "cn", "accessToken": "t3", "enabled": true, "tasksEnabled": true})

	pool, _ := account.NewPool(acctDir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := billing.NewClient(cp, pool, nil, acctDir)
	bc.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "copilot.tencent.com" },
		func(string) string { return srv.URL },
	)
	act := NewActivityStore(usageDir)
	runner := NewRunner(bc, pool, cp, act)
	runner.SetStepGap(0)

	results := runner.CheckinCN(context.Background(), "")
	if len(results) != 3 {
		t.Fatalf("expected 3 checkin results, got %d", len(results))
	}
	if cp.Size() < 3 {
		t.Fatalf("expected 3 isolated transports for 3 accounts, got %d", cp.Size())
	}

	for _, uid := range []string{"cn-1", "cn-2", "cn-3"} {
		if seenMachine[uid] != identity.DeriveID(uid, "machine") {
			t.Fatalf("uid %s X-Machine-ID mismatch: %q", uid, seenMachine[uid])
		}
		if seenSession[uid] != identity.SessionID(uid) {
			t.Fatalf("uid %s X-Session-ID mismatch: %q", uid, seenSession[uid])
		}
		if seenProduct[uid] != "SaaS" {
			t.Fatalf("uid %s expected X-Product=SaaS, got %q", uid, seenProduct[uid])
		}
	}

	// cn-1 and cn-2 marked lastCheckin; cn-3 (pending) MUST remain eligible!
	if runner.CanCheckin("cn-1") {
		t.Fatalf("cn-1 should be marked checked-in today")
	}
	if runner.CanCheckin("cn-2") {
		t.Fatalf("cn-2 (HTTP 400 already) should be marked checked-in today")
	}
	if !runner.CanCheckin("cn-3") {
		t.Fatalf("cn-3 (pending) must NOT be marked checked-in")
	}

	hist := act.Query("today", TaskCheckin, "", "", 10)
	if intAny(hist["total"]) != 3 {
		t.Fatalf("expected 3 activity history entries, got %+v", hist)
	}
}

func TestGrowthTasksRunClaimTravelAndStreakBonus(t *testing.T) {
	var mu sync.Mutex
	accepted := false
	reported := false
	claimed := false
	travelState := "arrived"
	lotteryDraws := 0
	webClaimHit := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == growthTasksPath:
			if r.Header.Get("X-Client-Platform") == "miniprogram" {
				_, _ = w.Write([]byte(`{"code":0,"data":{"tasks":[]}}`))
				return
			}
			st := "not_accepted"
			cur := 0
			if claimed {
				st = "claimed"
				cur = 1
			} else if reported {
				st = "completed"
				cur = 1
			} else if accepted {
				st = "accepted"
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"tasks":[{"task_code":"skill_1","title":"体验技能","accept_status":"` + st + `","task_type":"single","progress":{"current":` + strconvItoa(cur) + `,"target":1},"reward_credit":100}]}}`))
		case r.URL.Path == growthTasksAcceptPath:
			accepted = true
			_, _ = w.Write([]byte(`{"code":0,"data":{"results":[{"task_code":"skill_1","status":"accepted"}]}}`))
		case r.URL.Path == reportEventsPath:
			reported = true
			_, _ = w.Write([]byte(`{"code":0}`))
		case r.URL.Path == "/activity/growth/tasks/skill_1/claim":
			claimed = true
			_, _ = w.Write([]byte(`{"code":0,"data":{"credit":100,"energy":10}}`))
		case r.URL.Path == "/activity/growth/tasks/web_only/claim":
			if r.Header.Get("x-client-platform") == "web" {
				webClaimHit = true
				_, _ = w.Write([]byte(`{"code":0,"data":{"credit":50,"energy":0}}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":400,"msg":"use web"}`))
		case r.URL.Path == growthEnergyPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"balance":80}}`))
		case r.URL.Path == growthStreakPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"streak":{"days":7},"makeup_cards":{"balance":1},"redemption_status":{"tiers":[{"tier":"7d"}],"tier_7d_status":"unlocked","tier_14d_status":"locked","tier_28d_status":"locked"}}}`))
		case r.URL.Path == growthHeatmapPath:
			y := time.Now().Add(-24 * time.Hour).Format("2006-01-02")
			_, _ = w.Write([]byte(`{"code":0,"data":{"cells":[{"date":"` + y + `","score":0}]}}`))
		case r.URL.Path == growthMakeupUsePath:
			_, _ = w.Write([]byte(`{"code":0}`))
		case r.URL.Path == growthRedeemPath:
			_, _ = w.Write([]byte(`{"code":0}`))
		case r.URL.Path == growthLotterySumPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"chances":2}}`))
		case r.URL.Path == growthLotteryDrawPath:
			lotteryDraws++
			_, _ = w.Write([]byte(`{"code":0,"data":{"reward":10}}`))
		case r.URL.Path == buddyTravelStatusPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"` + travelState + `"}}`))
		case r.URL.Path == buddyTravelClaimPath:
			travelState = "idle"
			_, _ = w.Write([]byte(`{"code":0,"data":{"reward_credit":40}}`))
		case r.URL.Path == buddyTravelConfigPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"locations":[{"id":7,"name":"深圳湾"}]}}`))
		case r.URL.Path == buddyTravelDepartPath:
			travelState = "traveling"
			_, _ = w.Write([]byte(`{"code":0,"data":{"location":{"name":"深圳湾"}}}`))
		case r.URL.Path == buddyQuotaPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"affordable":0,"max_open_count":1}}`))
		case r.URL.Path == billingClaimGiftPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"credit":50}}`))
		case r.URL.Path == billingClaimCompPath:
			_, _ = w.Write([]byte(`{"code":10001,"msg":"already claimed"}`))
		case r.URL.Path == billing.ResourceSummaryPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"IsPaidUser":false,"Packages":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer srv.Close()

	acctDir := t.TempDir()
	writeAcct(t, acctDir, "cn-g1", map[string]any{"uid": "cn-g1", "nickname": "Grower", "realm": "cn", "accessToken": "tok", "enabled": true, "tasksEnabled": true})
	pool, _ := account.NewPool(acctDir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := billing.NewClient(cp, pool, nil, acctDir)
	bc.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "copilot.tencent.com" },
		func(string) string { return srv.URL },
	)
	runner := NewRunner(bc, pool, cp, NewActivityStore(t.TempDir()))
	runner.SetStepGap(0)

	// Status
	st := runner.Status(context.Background(), "cn", "cn-g1")
	if len(sliceMaps(st["tasks"])) != 1 {
		t.Fatalf("unexpected Status tasks: %+v", st)
	}

	// RunGrowthTasks (accepts, reports, claims +100, claims cat travel +40, departs again)
	runRes := runner.RunGrowthTasks(context.Background(), "cn-g1", true)
	if !asBool(runRes["ok"]) || intAny(runRes["credit_added"]) != 140 {
		t.Fatalf("expected credit_added=140, got %+v", runRes)
	}

	// ClaimGrowthTask fallback to web on 400
	clRes := runner.ClaimGrowthTask(context.Background(), "cn-g1", "web_only")
	if !asBool(clRes["ok"]) || !webClaimHit || intAny(clRes["credit"]) != 50 {
		t.Fatalf("web fallback claim failed: %+v webClaimHit=%v", clRes, webClaimHit)
	}

	// CatTravel currently traveling
	trRes := runner.CatTravel(context.Background(), "cn-g1")
	if !asBool(trRes["ok"]) {
		t.Fatalf("CatTravel failed: %+v", trRes)
	}

	// StreakBonus (makeup + gift + 7d redeem + 2 lottery draws)
	sbRes := runner.StreakBonus(context.Background(), "cn-g1")
	if !asBool(sbRes["ok"]) || lotteryDraws != 2 {
		t.Fatalf("StreakBonus failed: %+v lotteryDraws=%d", sbRes, lotteryDraws)
	}
}

func TestDailyChatIntlAndWebChannel(t *testing.T) {
	var mu sync.Mutex
	chatCalls := 0
	webStopped := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == identity.ChatPath:
			chatCalls++
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))
		case r.URL.Path == billing.GetResourcePath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`))
		case r.URL.Path == webConversationsPrefix && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":"conv-1"}}`))
		case r.URL.Path == webConversationsPrefix+"conv-1/session":
			_, _ = w.Write([]byte(`{"code":0,"data":{"link":"https://sandbox","token":"tok"}}`))
		case r.URL.Path == webConversationsPrefix+"conv-1/stop":
			webStopped = true
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer srv.Close()

	acctDir := t.TempDir()
	usageDir := t.TempDir()
	writeAcct(t, acctDir, "intl-1", map[string]any{"uid": "intl-1", "nickname": "Global1", "realm": "intl", "accessToken": "tok", "enabled": true, "tasksEnabled": true})
	pool, _ := account.NewPool(acctDir, nil)
	cp := upstream.NewClientPool()
	defer cp.Close()
	bc := billing.NewClient(cp, pool, nil, acctDir)
	bc.SetEndpointOverrides(
		func(string) string { return srv.URL },
		func(string, string) (string, string) { return srv.URL, "www.workbuddy.ai" },
		func(string) string { return srv.URL },
	)
	act := NewActivityStore(usageDir)
	runner := NewRunner(bc, pool, cp, act)
	runner.SetStepGap(0)

	r1 := runner.DailyChatIntl(context.Background(), "", true)
	if len(r1) != 1 || !asBool(r1[0]["ok"]) || chatCalls != 1 {
		t.Fatalf("first DailyChatIntl failed: %+v calls=%d", r1, chatCalls)
	}
	// pendingOnly=true skips already-completed account
	r2 := runner.DailyChatIntl(context.Background(), "", true)
	if len(r2) != 0 || chatCalls != 1 {
		t.Fatalf("second DailyChatIntl pendingOnly should skip: %+v calls=%d", r2, chatCalls)
	}

	// Web channel creates session and cleanly stops conversation in defer
	rw := runner.DailyChatIntlWeb(context.Background(), "intl-1")
	if len(rw) != 1 || !asBool(rw[0]["ok"]) || !webStopped {
		t.Fatalf("DailyChatIntlWeb failed: %+v webStopped=%v", rw, webStopped)
	}
}

func strconvItoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
