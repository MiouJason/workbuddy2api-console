package logbus

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMaskPhonesParity(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "13812345678", "138****5678"},
		{"dash_sep", "138-1234-5678", "138****5678"},
		{"space_sep", "138 1234 5678", "138****5678"},
		{"dot_sep", "138.1234.5678", "138****5678"},
		{"middot_sep", "138·1234·5678", "138****5678"},
		{"tab_sep", "138\t1234\t5678", "138****5678"},
		{"embedded_cn", "账号 老王(13912345678) 刷新成功", "账号 老王(139****5678) 刷新成功"},
		{"two_phones", "138-1234-5678 和 19987654321", "138****5678 和 199****4321"},
		{"uuid_581", "uid=6ef20bf4-76fa-4085-b179-97517476cc1e ok", "uid=6ef20bf4-76fa-4085-b179-97517476cc1e ok"},
		{"deal_id_26digits", "deal_name=20261381234567890123456789", "deal_name=20261381234567890123456789"},
		{"unix_ts_10digits", "ts=1700000000", "ts=1700000000"},
		{"unix_ms_13digits", "ts=1700000000000", "ts=1700000000000"},
		{"ident_prefix", "user13812345678", "user13812345678"},
		{"ident_suffix", "13812345678abc", "13812345678abc"},
		{"ident_underscore", "_13812345678_", "_13812345678_"},
		{"invalid_second_digit", "12812345678", "12812345678"},
		{"no_cross_newline", "138\n1234\n5678", "138\n1234\n5678"},
		{"idempotent", "138****5678", "138****5678"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MaskPhones(tc.in)
			if got != tc.want {
				t.Fatalf("MaskPhones(%q) = %q, want %q", tc.in, got, tc.want)
			}
			// Idempotency check
			if again := MaskPhones(got); again != got {
				t.Fatalf("MaskPhones not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestMaskPhoneExact(t *testing.T) {
	if got := MaskPhone(" 13800138000 "); got != "138****8000" {
		t.Fatalf("MaskPhone exact failed: %q", got)
	}
	if got := MaskPhone("user13800138000"); got != "user13800138000" {
		t.Fatalf("MaskPhone should not mask non-exact: %q", got)
	}
}

func TestRingBufferEvictionAndMonotonicIDs(t *testing.T) {
	bus := NewBusWithCapacity(5)
	for i := 1; i <= 8; i++ {
		bus.Logf("INFO", "chat", "msg %d", i)
	}
	snap := bus.Snapshot(0, "", "", "")
	if len(snap) != 5 {
		t.Fatalf("len(snap) = %d, want 5", len(snap))
	}
	if snap[0].ID != 4 || snap[4].ID != 8 {
		t.Fatalf("unexpected IDs: first=%d last=%d", snap[0].ID, snap[4].ID)
	}
	if snap[0].Message != "msg 4" || snap[0].Msg != "msg 4" || snap[0].Tag != "chat" || snap[0].Module != "chat" {
		t.Fatalf("unexpected entry fields: %+v", snap[0])
	}

	// Clear preserves monotonic ID counter
	bus.Clear()
	if got := bus.Snapshot(0, "", "", ""); len(got) != 0 {
		t.Fatalf("expected empty after Clear, got %d", len(got))
	}
	bus.Log("WARN", "accounts", "after clear 13812345678")
	snap = bus.Snapshot(0, "", "", "")
	if len(snap) != 1 || snap[0].ID != 9 {
		t.Fatalf("expected ID 9 after clear, got %+v", snap)
	}
	if !strings.Contains(snap[0].Message, "138****5678") || strings.Contains(snap[0].Raw, "13812345678") {
		t.Fatalf("phone was not masked: %+v", snap[0])
	}
}

func TestAutoClassificationAndFiltering(t *testing.T) {
	bus := NewBus()
	bus.Log("", "", "chat: request error 11101 for 13812345678")
	bus.Log("", "", "账号 13912345678 限流重试")
	bus.Log("", "", "定价抓取失败，继续用上一版价格")
	bus.Log("", "", "plain startup line")

	snap := bus.Snapshot(0, "", "", "")
	if len(snap) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(snap))
	}
	if snap[0].Level != "ERROR" || snap[0].Module != "chat" {
		t.Fatalf("entry 0 misclassified: %+v", snap[0])
	}
	if snap[1].Level != "WARN" || snap[1].Module != "accounts" {
		t.Fatalf("entry 1 misclassified: %+v", snap[1])
	}
	if snap[2].Level != "ERROR" || snap[2].Module != "pricing" {
		t.Fatalf("entry 2 misclassified: %+v", snap[2])
	}
	if snap[3].Level != "INFO" || snap[3].Module != "system" {
		t.Fatalf("entry 3 misclassified: %+v", snap[3])
	}

	errs := bus.Snapshot(0, "error", "", "")
	if len(errs) != 2 {
		t.Fatalf("expected 2 errors, got %d", len(errs))
	}
	after2 := bus.Snapshot(2, "", "", "")
	if len(after2) != 2 || after2[0].ID != 3 {
		t.Fatalf("afterID filter failed: %+v", after2)
	}
	byQuery := bus.Snapshot(0, "", "pricing", "上一版")
	if len(byQuery) != 1 || byQuery[0].ID != 3 {
		t.Fatalf("module+query filter failed: %+v", byQuery)
	}
}

func TestHTTPHandlersJSONClearExport(t *testing.T) {
	bus := NewBus()
	bus.Log("INFO", "chat", "hello 13800138000")
	bus.Log("ERROR", "upstream", "upstream failed 502")

	// GET /logs JSON
	req := httptest.NewRequest(http.MethodGet, "/logs?limit=10", nil)
	rec := httptest.NewRecorder()
	bus.HandleLogs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /logs status = %d", rec.Code)
	}
	var resp struct {
		Logs     []Entry  `json:"logs"`
		Total    int      `json:"total"`
		LatestID int64    `json:"latest_id"`
		MaxID    int64    `json:"max_id"`
		Modules  []string `json:"modules"`
		Mode     string   `json:"mode"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal /logs: %v", err)
	}
	if resp.Total != 2 || resp.LatestID != 2 || resp.MaxID != 2 || resp.Mode != "memory" {
		t.Fatalf("unexpected /logs envelope: %+v", resp)
	}
	if len(resp.Modules) != 2 || resp.Modules[0] != "chat" || resp.Modules[1] != "upstream" {
		t.Fatalf("unexpected modules: %+v", resp.Modules)
	}
	if resp.Logs[0].Message != "hello 138****8000" || resp.Logs[0].Msg != "hello 138****8000" {
		t.Fatalf("unexpected masked message: %+v", resp.Logs[0])
	}

	// GET /logs/export
	expReq := httptest.NewRequest(http.MethodGet, "/logs/export", nil)
	expRec := httptest.NewRecorder()
	bus.HandleExport(expRec, expReq)
	if expRec.Code != http.StatusOK {
		t.Fatalf("GET /logs/export status = %d", expRec.Code)
	}
	if !strings.Contains(expRec.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("missing attachment header: %q", expRec.Header().Get("Content-Disposition"))
	}
	if strings.Contains(expRec.Body.String(), "13800138000") || !strings.Contains(expRec.Body.String(), "138****8000") {
		t.Fatalf("export text not masked: %q", expRec.Body.String())
	}

	// POST /logs/clear
	clrReq := httptest.NewRequest(http.MethodPost, "/logs/clear", nil)
	clrRec := httptest.NewRecorder()
	bus.HandleClear(clrRec, clrReq)
	if clrRec.Code != http.StatusOK {
		t.Fatalf("POST /logs/clear status = %d", clrRec.Code)
	}
	if got := bus.Snapshot(0, "", "", ""); len(got) != 0 {
		t.Fatalf("expected 0 entries after clear, got %d", len(got))
	}
}

func TestHandleLogsSSEStreaming(t *testing.T) {
	bus := NewBus()
	bus.Log("INFO", "chat", "backlog line 1")

	srv := httptest.NewServer(http.HandlerFunc(bus.HandleLogs))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/logs?stream=1&module=chat", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("sse request: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}

	go func() {
		time.Sleep(40 * time.Millisecond)
		bus.Log("INFO", "accounts", "should be filtered out")
		bus.Log("WARN", "chat", "live line 13900001111")
	}()

	scanner := bufio.NewScanner(resp.Body)
	var received []Entry
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			var e Entry
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &e); err != nil {
				t.Fatalf("unmarshal sse entry: %v", err)
			}
			received = append(received, e)
			if len(received) == 2 {
				cancel()
				break
			}
		}
	}

	if len(received) != 2 {
		t.Fatalf("expected 2 SSE entries, got %d: %+v", len(received), received)
	}
	if received[0].Message != "backlog line 1" {
		t.Fatalf("unexpected backlog entry: %+v", received[0])
	}
	if received[1].Message != "live line 139****1111" || received[1].Module != "chat" {
		t.Fatalf("unexpected live entry: %+v", received[1])
	}
}

func TestConcurrentLogAndSubscribe(t *testing.T) {
	bus := NewBus()
	ch, unsub := bus.Subscribe()
	defer unsub()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				bus.Logf("INFO", "chat", "g=%d i=%d phone=138%08d", gid, i, i)
			}
		}(g)
	}

	done := make(chan struct{})
	go func() {
		for range ch {
		}
		close(done)
	}()

	wg.Wait()
	unsub()
	unsub() // idempotent
	<-done

	snap := bus.Snapshot(0, "", "", "")
	if len(snap) != 800 {
		t.Fatalf("expected 800 entries, got %d", len(snap))
	}
	// Verify no unmasked phones slipped through
	for _, e := range snap {
		if strings.Contains(e.Message, fmt.Sprintf("138%08d", 0)) {
			t.Fatalf("unmasked phone in concurrent log: %s", e.Message)
		}
	}
}
