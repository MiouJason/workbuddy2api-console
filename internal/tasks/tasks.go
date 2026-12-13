package tasks

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/billing"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/protocol"
	"workbuddy2api-go/internal/upstream"
)

const (
	growthTasksPath        = "/v2/activity/growth/tasks"
	growthTasksAcceptPath  = "/v2/activity/growth/tasks/accept"
	growthEnergyPath       = "/v2/activity/growth/energy"
	growthStreakPath       = "/activity/growth/streak"
	growthHeatmapPath      = "/activity/growth/heatmap"
	growthMakeupUsePath    = "/activity/growth/makeup-cards/use"
	growthRedeemPath       = "/activity/growth/redeem"
	growthLotterySumPath   = "/activity/growth/lottery/summary"
	growthLotteryDrawPath  = "/activity/growth/lottery/draw"
	buddyTravelStatusPath  = "/activity/growth/buddy/travel/status"
	buddyTravelConfigPath  = "/activity/growth/buddy/travel/config"
	buddyTravelDepartPath  = "/activity/growth/buddy/travel/depart"
	buddyTravelClaimPath   = "/activity/growth/buddy/travel/claim"
	buddyQuotaPath         = "/v2/activity/growth/buddy/quota"
	buddyOpenPath          = "/v2/activity/growth/buddy/open"
	reportEventsPath       = "/v2/report"
	billingClaimGiftPath   = "/billing/meter/claim-gift"
	billingClaimCompPath   = "/billing/meter/claim-compensation"
	webConversationsPrefix = "/console/as/conversations/"

	libDocURL        = "https://www.workbuddy.cn/space/d/o0KWYeynteVv06UnAZqIFm"
	defaultChatModel = "deepseek-v4.1-flash"
	defaultWebPrompt = "Hi"
	maxTaskBodyBytes = 4 * 1024 * 1024
)

type taskSpec struct {
	Kind        string
	Target      int
	Reward      int
	Name        string
	ExpertID    string
	ExpertName  string
	Unforgeable bool
	Reason      string
}

type expertPair struct {
	ID   string
	Name string
}

var (
	expertIDRe = regexp.MustCompile(`^ex_[A-Za-z0-9]{6,64}$`)

	checkinPendingHints = []string{"处理中", "请勿重复操作", "系统繁忙", "稍后再试"}
	checkinAlreadyHints = []string{"已签到"}
	checkinFailureHints = []string{"失败"}

	desktopOnlyTasks = map[string]string{
		"Buddy_App":    "在桌面端左上角「发现应用」进入任意一个 Buddy 应用",
		"Buddy_App_QQ": "在桌面端「发现应用」进入「企鹅教师助手」",
	}

	nightTaskCodes = map[string]bool{
		"black_cat": true,
	}

	mpHeaders = []upstream.HeaderPair{
		{Key: "X-Client-Platform", Value: "miniprogram"},
		{Key: "User-Agent", Value: "Mozilla/5.0 (Linux; Android 14; MicroMessenger/8.0.49 WeChat/0.8.0 MiniProgramEnv/android; wkbrowser xweb)"},
	}

	mpReportHeaders = []upstream.HeaderPair{
		{Key: "Content-Type", Value: "application/json"},
		{Key: "Accept", Value: "application/json"},
		{Key: "X-Client-Product", Value: "workbuddy-mp"},
		{Key: "X-Client-Version", Value: "2.4.0"},
		{Key: "X-Client-Platform", Value: "mp-weixin"},
		{Key: "X-Platform", Value: "wechatmp"},
	}

	mpTaskSpecs = map[string]taskSpec{
		"Sequential_Tasks_1": {Name: "小程序对话", Target: 1, Reward: 100},
		"Sequential_Tasks_2": {Name: "小程序专家对话", Target: 1, Reward: 200},
		"Sequential_Tasks_3": {Name: "小程序对话5次", Target: 5, Reward: 300},
		"Sequential_Tasks_4": {Name: "小程序定时任务", Target: 1, Reward: 100},
		"Sequential_Tasks_5": {Name: "小程序GLM5.2", Target: 1, Reward: 100},
		"Sequential_Tasks_6": {Name: "小程序对话10次", Target: 10, Reward: 400},
		"school_season":      {Name: "校园日活动", Target: 1, Reward: 100},
	}

	taskSpecs = map[string]taskSpec{
		"create_canvas":                 {Kind: "canvas", Target: 1, Reward: 300, Name: "创建设计任务"},
		"template_5":                    {Kind: "template", Target: 5, Reward: 200, Name: "模板创建任务"},
		"expert_5":                      {Kind: "expert", Target: 5, Reward: 200, Name: "使用专家助手"},
		"Expert_team_use_3":             {Kind: "team", Target: 3, Reward: 150, Name: "使用专家团队"},
		"skill_1":                       {Kind: "skill", Target: 1, Reward: 100, Name: "体验技能"},
		"automation_1":                  {Kind: "automation", Target: 1, Reward: 100, Name: "创建自动化任务"},
		"playbook_prompt":               {Kind: "playbook", Target: 1, Reward: 100, Name: "灵感案例使用"},
		"Expert_lighthouse":             {Kind: "lighthouse", Target: 1, Reward: 100, Name: "轻量云专家使用"},
		"Buddy_App":                     {Kind: "buddy5", Target: 1, Reward: 100, Name: "进入 Buddy 应用"},
		"Buddy_App_QQ":                  {Kind: "buddy5", Target: 1, Reward: 100, Name: "企鹅教师助手"},
		"Hp_Appearance":                 {Kind: "skin", Target: 1, Reward: 100, Name: "应用主题外观"},
		"chat_5":                        {Kind: "chat", Target: 5, Reward: 100, Name: "发起 5 次对话"},
		"Model_chat_GLM5.2":             {Kind: "glmchat", Target: 1, Reward: 100, Name: "体验 GLM-5.2"},
		"black_cat":                     {Kind: "cat", Target: 3, Reward: 100, Name: "夜猫子任务 (23:00-08:00)"},
		"RichMeow_Chat":                 {Kind: "richmeow", Target: 1, Reward: 100, Name: "桌面对话事件链"},
		"Library_read":                  {Kind: "library", Target: 1, Reward: 100, Name: "浏览资料库"},
		"first_buddy":                   {Kind: "chat", Target: 1, Reward: 300, Name: "领取一只 Buddy"},
		"WorkBuddy_Valorant":            {Kind: "expert", Target: 1, Reward: 100, ExpertID: "ex_xQHHD1u5Jkua", ExpertName: "无畏契约拼豆专家", Name: "体验「无畏契约拼豆专家」"},
		"workstation_expert":            {Kind: "expert", Target: 1, Reward: 100, ExpertID: "WorkspaceBuilder", ExpertName: "工作台搭建师", Name: "工作台搭建师"},
		"expert_use_maidehao":           {Kind: "expert", Target: 1, Reward: 100, ExpertID: "ex_GDl31WahyIH0", ExpertName: "中国电商运营专家", Name: "中国电商运营专家"},
		"expert_use_douyinyin":          {Kind: "expert", Target: 1, Reward: 100, ExpertID: "ex_FbY5nlWTqDod", ExpertName: "抖音策略师", Name: "抖音策略师"},
		"expert_use_shangjia_xuanchuan": {Kind: "expert", Target: 1, Reward: 100, ExpertID: "ex_Weo3x2EZuSDm", ExpertName: "商家宣传页与海报设计师", Name: "商家宣传页与海报设计师"},
		"expert_use_bowangwang":         {Kind: "expert", Target: 1, Reward: 100, ExpertID: "ex_WZY136wV5aMt", ExpertName: "直播电商教练", Name: "直播电商教练"},
		"Sequential_Tasks_7":            {Kind: "playbook", Target: 1, Reward: 100, Name: "PC灵感功能"},
		"wb_wechat_oa_subscribe_task":   {Unforgeable: true, Reward: 100, Reason: "需在微信关注「腾讯 WorkBuddy」公众号满 24 小时", Name: "关注官方公众号"},
		"Expert_Philanthropy":           {Unforgeable: true, Reward: 0, Reason: "真实捐款动作", Name: "公益爱心捐赠"},
	}

	expertIDPool = []expertPair{
		{"ex_PZw8Gu81HfN4", "运维工程师"}, {"ex_ROsDtJbzADFV", "产品经理"},
		{"ex_SMUnl0nJbPix", "UI设计师"}, {"ex_ZTR062oVBOCW", "数据分析师"},
		{"ex_a3sSSFBy8qaC", "后端架构师"}, {"ex_aG1kvKbq8lPx", "文案策划"},
		{"ex_al1vxtUOYQ10", "测试专家"}, {"ex_cZfiyuET9UQP", "安全顾问"},
		{"ex_eggOvQuVP0hq", "算法工程师"}, {"ex_hSwsQjkSKnkX", "前端工程师"},
		{"ex_mMbwwmFA9n9P", "项目管理专家"}, {"ex_uAQE5POfk7Zh", "增长运营专家"},
		{"ex_uZzSAScSy7FZ", "行业研究员"}, {"ex_LHywGrZOtG7G", "数据分析师"},
		{"ex_NX5C8GBciVed", "测试架构师"}, {"ex_DdCsaoq4AtcO", "云端运维专家"},
		{"ex_KzqKQguubrNQ", "内容创作专家"}, {"ex_2cvvUZQhDyeJ", "腾讯轻量云专家"},
	}

	teamIDPool = []expertPair{
		{"CloudOpsTeam", "运维专家团队"}, {"CloudContentTeam", "内容专家团队"},
		{"CloudDevTeam", "研发专家团队"}, {"ProductStrategyTeam", "产品战略团队"},
		{"MarketingCampaignTeam", "营销活动团队"}, {"SalesBattleTeam", "销售作战团队"},
		{"DesignEngineTeam", "设计引擎团队"}, {"HrOperationsTeam", "人力运营团队"},
	}
)

type statusCacheEntry struct {
	expiresAt time.Time
	tasks     []map[string]any
	summary   map[string]any
}

// Runner executes CN growth tasks, Buddy gas-station check-in, cat travel,
// streak bonus/lottery, activity reporting, and intl daily chat.
// Every outbound request executes through upstream.ClientPool keyed by (uid, proxyURL).
type Runner struct {
	billing  *billing.Client
	pool     *account.Pool
	clients  *upstream.ClientPool
	activity *ActivityStore

	cacheTTL time.Duration
	cacheMu  sync.Mutex
	cache    map[string]statusCacheEntry

	stepGap time.Duration
	nowFunc func() time.Time
	logFn   func(string)

	checkinDelayOverride bool
	checkinDelayMin      time.Duration
	checkinDelayMax      time.Duration
	checkinRetryMin      time.Duration
	checkinRetryMax      time.Duration
}

// NewRunner constructs a task Runner.
func NewRunner(bc *billing.Client, pool *account.Pool, clients *upstream.ClientPool, activity *ActivityStore) *Runner {
	if clients == nil {
		clients = upstream.NewClientPool()
	}
	ttl := 20 * time.Second
	if raw := strings.TrimSpace(os.Getenv("WB_TASKS_CACHE_TTL")); raw != "" {
		if sec, err := strconv.ParseFloat(raw, 64); err == nil {
			if sec <= 0 {
				ttl = 0
			} else {
				ttl = time.Duration(sec * float64(time.Second))
			}
		}
	}
	return &Runner{
		billing:  bc,
		pool:     pool,
		clients:  clients,
		activity: activity,
		cacheTTL: ttl,
		cache:    make(map[string]statusCacheEntry),
		stepGap:  1 * time.Second,
		nowFunc:  time.Now,
	}
}

// SetStepGap configures the anti-risk delay between sequential task steps (default 1s).
func (r *Runner) SetStepGap(d time.Duration) {
	if d < 0 {
		d = 0
	}
	r.stepGap = d
}

// SetLogger installs an optional log sink for task diagnostics.
func (r *Runner) SetLogger(fn func(string)) {
	r.logFn = fn
}

// InvalidateCache clears the read-only /tasks status cache.
func (r *Runner) InvalidateCache() {
	r.cacheMu.Lock()
	r.cache = make(map[string]statusCacheEntry)
	r.cacheMu.Unlock()
}

func (r *Runner) log(msg string) {
	if r.logFn != nil {
		r.logFn(msg)
	}
}

func (r *Runner) now() time.Time {
	if r.nowFunc != nil {
		return r.nowFunc()
	}
	return time.Now()
}

func (r *Runner) sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (r *Runner) chatBase(realm, product string) (string, string) {
	if r.billing != nil {
		return r.billing.ChatBaseURL(realm, product)
	}
	return identity.EndpointFor(realm, product)
}

func (r *Runner) billingBase(realm string) string {
	if r.billing != nil {
		return r.billing.BillingBaseURL(realm)
	}
	if realm == "cn" {
		return billing.BillingBaseCN
	}
	return billing.BillingBaseIntl
}

func (r *Runner) webOrigin(realm string) string {
	if r.billing != nil {
		return r.billing.WebOriginURL(realm)
	}
	if realm == "cn" {
		return billing.WebOriginCN
	}
	return billing.WebOriginIntl
}

func (r *Runner) chatHeaders(snap account.AccountSnapshot, model string) []upstream.HeaderPair {
	var deviceToken string
	var versions map[string]string
	privateData := "auto"
	if r.billing != nil {
		s := r.billing.Settings()
		deviceToken = s.DeviceToken
		versions = s.IdentityVersions
		privateData = s.IdentityPrivateData
	}
	_, defaultDomain := r.chatBase(snap.Realm, snap.Product)
	idHdrs := identity.BuildChatHeaders(identity.ChatHeaderOpts{
		Product:      snap.Product,
		Realm:        snap.Realm,
		UID:          snap.UID,
		Token:        snap.AccessToken,
		Domain:       defaultDomain,
		EnterpriseID: snap.EnterpriseID,
		TenantID:     snap.EnterpriseID,
		Model:        model,
		PrivateData:  privateData,
		DeviceToken:  deviceToken,
		Versions:     versions,
	})
	return billing.ConvertIdentityHeaders(idHdrs)
}

func (r *Runner) billingHeaders(snap account.AccountSnapshot) []upstream.HeaderPair {
	var deviceToken string
	var versions map[string]string
	if r.billing != nil {
		s := r.billing.Settings()
		deviceToken = s.DeviceToken
		versions = s.IdentityVersions
	}
	return billing.BuildBillingHeaders(snap, deviceToken, versions)
}

func (r *Runner) doJSON(
	ctx context.Context,
	snap account.AccountSnapshot,
	method string,
	rawURL string,
	body []byte,
	headers []upstream.HeaderPair,
	timeout time.Duration,
) (int, map[string]any, []byte, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	resp, err := r.clients.Do(ctx, snap.UID, snap.Proxy, method, rawURL, body, headers, timeout)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()

	rawBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTaskBodyBytes))
	if readErr != nil {
		return resp.StatusCode, nil, nil, readErr
	}
	var obj map[string]any
	if len(bytes.TrimSpace(rawBytes)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(rawBytes))
		dec.UseNumber()
		_ = dec.Decode(&obj)
	}
	return resp.StatusCode, obj, rawBytes, nil
}

func (r *Runner) accountMeta(uid string) (nickname string, tasksEnabled bool, lastCheckin, lastDailyChat, lastActivityReport string, restrictedUntil float64) {
	tasksEnabled = true
	if r.pool != nil {
		if acc := r.pool.Get(uid); acc != nil {
			vs := acc.ViewSnapshot()
			nickname = strings.TrimSpace(vs.Nickname)
			tasksEnabled = vs.TasksEnabled
			lastCheckin = strings.TrimSpace(strAny(vs.LastCheckin))
			lastDailyChat = strings.TrimSpace(strAny(vs.LastDailyChat))
			lastActivityReport = strings.TrimSpace(strAny(vs.LastActivityReport))
			restrictedUntil = vs.RestrictedUntil
			if nickname == "" {
				nickname = shortUID(uid)
			}
			return
		}
	}
	if r.billing != nil {
		if raw, _, err := r.billing.ReadAccountFile(uid); err == nil && raw != nil {
			nickname = strings.TrimSpace(strAny(raw["nickname"]))
			if v, ok := raw["tasksEnabled"]; ok && v != nil {
				tasksEnabled = asBool(v)
			} else if v, ok := raw["enabled"]; ok && v != nil {
				tasksEnabled = asBool(v)
			}
			lastCheckin = strings.TrimSpace(strAny(raw["lastCheckin"]))
			lastDailyChat = strings.TrimSpace(strAny(raw["lastDailyChat"]))
			lastActivityReport = strings.TrimSpace(strAny(raw["lastActivityReport"]))
			restrictedUntil = floatAny(raw["restrictedUntil"])
		}
	}
	if nickname == "" {
		nickname = shortUID(uid)
	}
	return
}

// TaskEnabled reports whether the account participates in scheduled/batch tasks.
func (r *Runner) TaskEnabled(uid string) bool {
	_, enabled, _, _, _, _ := r.accountMeta(uid)
	return enabled
}

// IsRestricted reports whether the account is currently within a persisted 403/11140 restriction window.
func (r *Runner) IsRestricted(uid string) bool {
	_, _, _, _, _, restrictedUntil := r.accountMeta(uid)
	return restrictedUntil > float64(r.now().Unix())
}

// CanCheckin reports whether a CN personal account has not yet checked in today.
func (r *Runner) CanCheckin(uid string) bool {
	if r.pool == nil {
		return false
	}
	acc := r.pool.Get(uid)
	if acc == nil {
		return false
	}
	snap := acc.Snapshot()
	if snap.Realm != "cn" || snap.IsAPIKey || snap.EnterpriseID != "" {
		return false
	}
	_, _, lastCheckin, _, _, _ := r.accountMeta(uid)
	if lastCheckin == "" {
		return true
	}
	return !strings.HasPrefix(lastCheckin, r.now().Format("2006-01-02"))
}

// CanReportActivity reports whether an account has not yet reported daily activity today.
func (r *Runner) CanReportActivity(uid string) bool {
	if r.pool == nil {
		return false
	}
	acc := r.pool.Get(uid)
	if acc == nil {
		return false
	}
	snap := acc.Snapshot()
	if (snap.Realm != "cn" && snap.Realm != "intl") || snap.IsAPIKey || snap.EnterpriseID != "" {
		return false
	}
	_, _, _, _, lastReport, _ := r.accountMeta(uid)
	if lastReport == "" {
		return true
	}
	return !strings.HasPrefix(lastReport, r.now().Format("2006-01-02"))
}

// CanDailyChat reports whether an intl account is eligible for daily chat today.
func (r *Runner) CanDailyChat(uid string) bool {
	if r.pool == nil {
		return false
	}
	acc := r.pool.Get(uid)
	if acc == nil {
		return false
	}
	snap := acc.Snapshot()
	if snap.Realm != "intl" {
		return false
	}
	_, _, _, lastDailyChat, _, restrictedUntil := r.accountMeta(uid)
	if restrictedUntil > float64(r.now().Unix()) {
		return false
	}
	if lastDailyChat == "" {
		return true
	}
	return !strings.HasPrefix(lastDailyChat, r.now().Format("2006-01-02"))
}

func (r *Runner) taskAccounts(realm string) []*account.Account {
	if r.pool == nil {
		return nil
	}
	var out []*account.Account
	for _, acc := range r.pool.ListSnapshot() {
		snap := acc.Snapshot()
		if realm != "" && snap.Realm != realm {
			continue
		}
		if !r.TaskEnabled(snap.UID) {
			continue
		}
		if r.IsRestricted(snap.UID) {
			continue
		}
		out = append(out, acc)
	}
	return out
}

func (r *Runner) recordActivity(snap account.AccountSnapshot, nickname, taskName, trigger string, ok bool, message string) {
	if r.activity == nil || trigger == "" {
		return
	}
	if message == "" {
		if ok {
			message = "成功"
		} else {
			message = "失败"
		}
	}
	_, _ = r.activity.Record(ActivityEvent{
		TS:       r.now().Format(time.RFC3339),
		UID:      snap.UID,
		Nickname: nickname,
		Realm:    snap.Realm,
		Task:     taskName,
		Trigger:  trigger,
		OK:       ok,
		Message:  message,
	})
}

// Status returns the growth tasks list and summary for GET /tasks (cached with short TTL).
func (r *Runner) Status(ctx context.Context, realm, uid string) map[string]any {
	if r.pool == nil {
		return map[string]any{"tasks": []map[string]any{}, "summary": map[string]any{}, "accounts": []map[string]any{}, "msg": "账号池不可用"}
	}
	effRealm := strings.ToLower(strings.TrimSpace(realm))
	if effRealm == "" {
		effRealm = "cn"
	}
	accts := r.taskAccounts(effRealm)
	if len(accts) == 0 {
		return map[string]any{"tasks": []map[string]any{}, "summary": map[string]any{}, "accounts": []map[string]any{}, "msg": "未找到参与任务的国内版账号"}
	}

	var target *account.Account
	if uid != "" && uid != "all" {
		if cand := r.pool.Get(uid); cand != nil && cand.Snapshot().Realm == effRealm {
			target = cand
		}
	}
	if target == nil {
		target = accts[0]
	}
	snap := target.Snapshot()
	nick, _, _, _, _, _ := r.accountMeta(snap.UID)

	taskList, summary := r.growthSnapshot(ctx, snap)

	acctList := make([]map[string]any, 0, len(accts))
	for _, a := range accts {
		s := a.Snapshot()
		n, _, _, _, _, _ := r.accountMeta(s.UID)
		acctList = append(acctList, map[string]any{"uid": s.UID, "nickname": n})
	}

	return map[string]any{
		"tasks":   taskList,
		"summary": summary,
		"account": map[string]any{
			"uid":      snap.UID,
			"nickname": nick,
			"realm":    snap.Realm,
		},
		"accounts": acctList,
	}
}

func (r *Runner) growthSnapshot(ctx context.Context, snap account.AccountSnapshot) ([]map[string]any, map[string]any) {
	if r.cacheTTL > 0 {
		r.cacheMu.Lock()
		if hit, ok := r.cache[snap.UID]; ok && hit.expiresAt.After(r.now()) {
			r.cacheMu.Unlock()
			return hit.tasks, hit.summary
		}
		r.cacheMu.Unlock()
	}

	var (
		wg       sync.WaitGroup
		taskList []map[string]any
		summary  map[string]any
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		taskList = r.fetchGrowthTasks(ctx, snap, false)
	}()
	go func() {
		defer wg.Done()
		summary = r.fetchGrowthSummary(ctx, snap)
	}()
	wg.Wait()

	if r.cacheTTL > 0 {
		r.cacheMu.Lock()
		r.cache[snap.UID] = statusCacheEntry{
			expiresAt: r.now().Add(r.cacheTTL),
			tasks:     taskList,
			summary:   summary,
		}
		r.cacheMu.Unlock()
	}
	return taskList, summary
}

func (r *Runner) fetchGrowthTasks(ctx context.Context, snap account.AccountSnapshot, mp bool) []map[string]any {
	if snap.EnterpriseID != "" || snap.IsAPIKey {
		return []map[string]any{}
	}
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	hdrs := r.chatHeaders(snap, "")
	if mp {
		for _, h := range mpHeaders {
			hdrs = billing.SetHeader(hdrs, h.Key, h.Value)
		}
	}
	status, data, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthTasksPath, nil, hdrs, 15*time.Second)
	if err != nil || status < 200 || status >= 300 || data == nil {
		return []map[string]any{}
	}
	dObj, _ := data["data"].(map[string]any)
	rawTasks := sliceMaps(dObj["tasks"])
	specs := taskSpecs
	if mp {
		specs = mpTaskSpecs
	}
	out := make([]map[string]any, 0, len(rawTasks))
	for _, t := range rawTasks {
		code := strAny(t["task_code"])
		spec := specs[code]
		prog, _ := t["progress"].(map[string]any)
		name := strAny(t["title"])
		if name == "" {
			name = spec.Name
		}
		if name == "" {
			name = code
		}
		desc := strAny(t["description"])
		if desc == "" {
			desc = strAny(t["task_desc"])
		}
		st := strAny(t["accept_status"])
		if st == "" {
			st = "not_accepted"
		}
		tgt := intAny(prog["target"])
		if tgt <= 0 {
			tgt = spec.Target
			if tgt <= 0 {
				tgt = 1
			}
		}
		rewardCredit := intAny(t["reward_credit"])
		if rewardCredit == 0 {
			rewardCredit = spec.Reward
		}
		out = append(out, map[string]any{
			"task_code":     code,
			"name":          name,
			"description":   desc,
			"jump_url":      strAny(t["jump_url"]),
			"status":        st,
			"task_type":     strAny(t["task_type"]),
			"current":       intAny(prog["current"]),
			"target":        tgt,
			"reward_credit": rewardCredit,
			"reward_energy": intAny(t["reward_energy"]),
			"unforgeable":   spec.Unforgeable,
			"reason":        spec.Reason,
		})
	}
	return out
}

func (r *Runner) fetchGrowthSummary(ctx context.Context, snap account.AccountSnapshot) map[string]any {
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	hdrs := r.chatHeaders(snap, "")
	out := map[string]any{
		"energy":      0,
		"streak_days": 0,
		"travel":      map[string]any{"state": "unknown"},
	}

	if st, d, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthEnergyPath, nil, hdrs, 10*time.Second); err == nil && st >= 200 && st < 300 {
		if data, ok := d["data"].(map[string]any); ok {
			out["energy"] = intAny(data["balance"])
		}
	}

	if st, d, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthStreakPath, nil, hdrs, 10*time.Second); err == nil && st >= 200 && st < 300 {
		if data, ok := d["data"].(map[string]any); ok {
			if stObj, ok := data["streak"].(map[string]any); ok {
				out["streak_days"] = intAny(stObj["days"])
			}
			if mc, ok := data["makeup_cards"].(map[string]any); ok {
				out["makeup_cards"] = intAny(mc["balance"])
			}
			if redemp, ok := data["redemption_status"].(map[string]any); ok {
				out["tiers"] = sliceMaps(redemp["tiers"])
				out["tier_statuses"] = map[string]any{
					"7d":  defaultStr(strAny(redemp["tier_7d_status"]), "locked"),
					"14d": defaultStr(strAny(redemp["tier_14d_status"]), "locked"),
					"28d": defaultStr(strAny(redemp["tier_28d_status"]), "locked"),
				}
			}
		}
	}

	if st, d, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthLotterySumPath, nil, hdrs, 10*time.Second); err == nil && st >= 200 && st < 300 {
		if data, ok := d["data"].(map[string]any); ok {
			out["lottery_chances"] = intAny(data["chances"])
		}
	}

	if st, d, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+buddyTravelStatusPath, nil, hdrs, 10*time.Second); err == nil && st >= 200 && st < 300 {
		if data, ok := d["data"].(map[string]any); ok {
			out["travel"] = data
		}
	}
	return out
}

// CheckinCN executes the CN Buddy gas-station daily check-in for uid (or all
// eligible CN task-enabled personal accounts when uid == "") with trigger "manual".
func (r *Runner) CheckinCN(ctx context.Context, uid string) []map[string]any {
	return r.CheckinCNWithTrigger(ctx, uid, "manual")
}

// CheckinCNWithTrigger executes CN daily check-in and records attempts into ActivityStore.
// In batch mode (uid == "" or "all"), accounts that already checked in today are
// skipped immediately (no redundant upstream calls), and remaining pending accounts
// run with bounded concurrency (16 workers) so manual check-in finishes in seconds
// even on 200+ account pools while keeping per-account proxy/TLS isolation intact.
func (r *Runner) CheckinCNWithTrigger(ctx context.Context, uid, trigger string) []map[string]any {
	return r.CheckinCNWithProgress(ctx, uid, trigger, nil)
}

// CheckinCNWithProgress executes CN daily check-in and invokes onItem(res) after
// each account finishes so async batch job trackers can stream live progress.
func (r *Runner) CheckinCNWithProgress(ctx context.Context, uid, trigger string, onItem func(res map[string]any, skipped bool)) []map[string]any {
	r.InvalidateCache()
	if r.pool == nil {
		return nil
	}
	today := r.now().Format("2006-01-02")
	singleTarget := strings.TrimSpace(uid) != "" && uid != "all"

	var pending []*account.Account
	var results []map[string]any
	if singleTarget {
		if acc := r.pool.Get(uid); acc != nil {
			pending = []*account.Account{acc}
		}
	} else {
		for _, acc := range r.taskAccounts("cn") {
			snap := acc.Snapshot()
			if snap.IsAPIKey || snap.EnterpriseID != "" {
				continue
			}
			nick, _, lastCheckin, _, _, _ := r.accountMeta(snap.UID)
			if strings.HasPrefix(lastCheckin, today) {
				item := map[string]any{
					"uid":      snap.UID,
					"nickname": nick,
					"ok":       true,
					"state":    "already",
					"skipped":  true,
					"msg":      "今日已签到",
				}
				results = append(results, item)
				if onItem != nil {
					onItem(item, true)
				}
				continue
			}
			pending = append(pending, acc)
		}
	}

	if len(pending) == 0 {
		return results
	}

	if len(pending) == 1 {
		snap := pending[0].Snapshot()
		nick, _, _, _, _, _ := r.accountMeta(snap.UID)
		res := r.checkinOne(ctx, snap, nick, trigger)
		res["uid"] = snap.UID
		res["nickname"] = nick
		if onItem != nil {
			onItem(res, false)
		}
		return append(results, res)
	}

	// v2.5.1: shuffle pending accounts and apply configurable inter-account random delay
	// (checkin_delay_min..checkin_delay_max, default 3..8s) to avoid burst risk-control.
	shuffleAccounts(pending)
	dMin, dMax := r.checkinDelayRange()
	if dMax > 0 {
		out := make([]map[string]any, 0, len(pending))
		for i, acc := range pending {
			if i > 0 {
				wait := randDurationBetween(dMin, dMax)
				if wait > 0 {
					select {
					case <-time.After(wait):
					case <-ctx.Done():
						return append(results, out...)
					}
				}
			}
			snap := acc.Snapshot()
			nick, _, _, _, _, _ := r.accountMeta(snap.UID)
			res := r.checkinOne(ctx, snap, nick, trigger)
			res["uid"] = snap.UID
			res["nickname"] = nick
			out = append(out, res)
			if onItem != nil {
				onItem(res, false)
			}
		}
		return append(results, out...)
	}

	out := make([]map[string]any, len(pending))
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i, acc := range pending {
		wg.Add(1)
		go func(idx int, a *account.Account) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			snap := a.Snapshot()
			nick, _, _, _, _, _ := r.accountMeta(snap.UID)
			res := r.checkinOne(ctx, snap, nick, trigger)
			res["uid"] = snap.UID
			res["nickname"] = nick
			out[idx] = res
			if onItem != nil {
				onItem(res, false)
			}
		}(i, acc)
	}
	wg.Wait()
	return append(results, out...)
}

func (r *Runner) checkinOne(ctx context.Context, snap account.AccountSnapshot, nickname, trigger string) map[string]any {
	if snap.Realm != "cn" {
		return map[string]any{"ok": false, "error": "checkin is only available for CN realm accounts"}
	}
	if snap.IsAPIKey {
		return map[string]any{"ok": false, "error": "API key accounts have no checkin programme"}
	}
	if snap.EnterpriseID != "" {
		return map[string]any{"ok": false, "error": "enterprise accounts do not support checkin"}
	}

	reqURL := r.billingBase("cn") + billing.CheckinPath
	var status int
	var payload map[string]any
	var rawBytes []byte
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		hdrs := r.billingHeaders(snap)
		status, payload, rawBytes, err = r.doJSON(ctx, snap, http.MethodPost, reqURL, []byte("{}"), hdrs, 9*time.Second)
		if attempt == 0 && isTransientCheckinFailure(status, payload, rawBytes, err) {
			rMin, rMax := r.checkinRetryRange()
			wait := randDurationBetween(rMin, rMax)
			if wait > 0 {
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					err = ctx.Err()
					break
				}
			}
			continue
		}
		break
	}
	var res map[string]any
	if err != nil {
		res = map[string]any{"ok": false, "error": err.Error()}
	} else if status >= 200 && status < 300 {
		code := -1
		if payload != nil {
			if _, ok := payload["code"]; ok {
				code = intAny(payload["code"])
			}
		}
		msg := defaultStr(strAny(payload["msg"]), "ok")
		state := CheckinState(code, msg)
		if state == "checked" || state == "already" {
			r.markAccountTimestamp(snap.UID, "lastCheckin")
			res = map[string]any{"ok": true, "state": state, "code": code, "msg": msg, "data": payload["data"]}
		} else {
			res = map[string]any{"ok": false, "state": state, "code": code, "msg": msg, "error": msg}
		}
	} else {
		code := -1
		msg := fmt.Sprintf("HTTP %d", status)
		if payload != nil {
			if _, ok := payload["code"]; ok {
				code = intAny(payload["code"])
			}
			if m := strAny(payload["msg"]); m != "" {
				msg = m
			}
		} else if len(rawBytes) > 0 {
			msg = fmt.Sprintf("HTTP %d: %s", status, truncateRunes(string(rawBytes), 120))
		}
		state := CheckinState(code, msg)
		if state == "already" {
			r.markAccountTimestamp(snap.UID, "lastCheckin")
			res = map[string]any{"ok": true, "state": state, "code": code, "msg": msg, "data": payload["data"]}
		} else {
			res = map[string]any{"ok": false, "state": state, "code": code, "msg": msg, "error": msg}
		}
	}

	msg := strAny(res["msg"])
	if msg == "" {
		msg = strAny(res["error"])
	}
	r.recordActivity(snap, nickname, TaskCheckin, trigger, asBool(res["ok"]), msg)
	return res
}

// CheckinState classifies upstream daily-checkin responses into checked / already / pending / failed,
// matching wb_accounts.checkin_state verbatim.
func CheckinState(code int, msg string) string {
	for _, hint := range checkinPendingHints {
		if strings.Contains(msg, hint) {
			return "pending"
		}
	}
	if code == 0 {
		for _, hint := range checkinFailureHints {
			if strings.Contains(msg, hint) {
				return "failed"
			}
		}
		return "checked"
	}
	if code == 10001 {
		for _, hint := range checkinAlreadyHints {
			if strings.Contains(msg, hint) {
				return "already"
			}
		}
		return "failed"
	}
	// HTTP 400 with "已签到" in msg also classifies as already.
	for _, hint := range checkinAlreadyHints {
		if strings.Contains(msg, hint) {
			return "already"
		}
	}
	return "failed"
}

// ReportActivity sends one lightweight chat_request_send event to /v2/report to
// light up the growth streak heatmap, persists lastActivityReport, and queries streak days.
func (r *Runner) ReportActivity(ctx context.Context, uid string) map[string]any {
	if r.pool == nil {
		return map[string]any{"ok": false, "error": "account pool unavailable"}
	}
	acc := r.pool.Get(uid)
	if acc == nil {
		return map[string]any{"ok": false, "error": "account not found"}
	}
	snap := acc.Snapshot()
	if snap.Realm != "cn" && snap.Realm != "intl" {
		return map[string]any{"ok": false, "error": "activity report is only for CN/Intl realm accounts"}
	}
	if snap.IsAPIKey {
		return map[string]any{"ok": false, "error": "API key accounts have no activity programme"}
	}
	if snap.EnterpriseID != "" {
		return map[string]any{"ok": false, "error": "enterprise accounts do not support activity report"}
	}

	events := buildGrowthEvents(snap.UID, "chat", 0, nil, r.now())
	if !r.reportEvents(ctx, snap, events) {
		return map[string]any{"ok": false, "error": "活跃上报被上游拒绝（未返回 code=0）"}
	}
	r.markAccountTimestamp(snap.UID, "lastActivityReport")

	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	if st, d, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthStreakPath, nil, r.chatHeaders(snap, ""), 10*time.Second); err == nil && st >= 200 && st < 300 {
		if data, ok := d["data"].(map[string]any); ok {
			if stObj, ok := data["streak"].(map[string]any); ok {
				days := intAny(stObj["days"])
				if days <= 0 {
					return map[string]any{"ok": true, "streak_days": 0, "msg": "对话活跃上报成功，但连登仍是 0 天（可能被上游静默丢弃）"}
				}
				return map[string]any{"ok": true, "streak_days": days, "msg": fmt.Sprintf("对话活跃上报成功（连续打卡 %d 天）", days)}
			}
		}
	}
	return map[string]any{"ok": true, "msg": "对话活跃上报成功（连登天数未知）"}
}

// RunGrowthTasks runs the CN growth tasks pipeline (auto tasks -> accept -> report -> claim -> miniprogram -> travel -> refresh credits)
// matching POST /tasks/run.
func (r *Runner) RunGrowthTasks(ctx context.Context, uid string, autoClaim bool) map[string]any {
	return r.RunGrowthTasksWithProgress(ctx, uid, autoClaim, nil)
}

func (r *Runner) RunGrowthTasksWithProgress(ctx context.Context, uid string, autoClaim bool, onItem func(ok bool, earned int, errMsg string)) map[string]any {
	r.InvalidateCache()
	if r.pool == nil {
		return map[string]any{"ok": false, "msg": "账号池不可用"}
	}
	targets, errMsg := r.resolveCNTargets(uid)
	if errMsg != "" {
		return map[string]any{"ok": false, "msg": errMsg}
	}

	type growthRes struct {
		nick   string
		uid    string
		earned int
		ok     bool
		logs   []string
	}
	out := make([]growthRes, len(targets))
	if len(targets) == 1 {
		snap := targets[0].Snapshot()
		nick, _, _, _, _, _ := r.accountMeta(snap.UID)
		res := r.runGrowthTasksOne(ctx, snap, nick, autoClaim)
		earned := intAny(res["earned_credit"])
		okv := asBool(res["ok"])
		out[0] = growthRes{nick: nick, uid: snap.UID, earned: earned, ok: okv, logs: sliceStrings(res["logs"])}
		if onItem != nil {
			onItem(okv, earned, strAny(res["msg"]))
		}
	} else {
		sem := make(chan struct{}, 10)
		var wg sync.WaitGroup
		for i, acc := range targets {
			wg.Add(1)
			go func(idx int, a *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				snap := a.Snapshot()
				nick, _, _, _, _, _ := r.accountMeta(snap.UID)
				res := r.runGrowthTasksOne(ctx, snap, nick, autoClaim)
				earned := intAny(res["earned_credit"])
				okv := asBool(res["ok"])
				out[idx] = growthRes{nick: nick, uid: snap.UID, earned: earned, ok: okv, logs: sliceStrings(res["logs"])}
				if onItem != nil {
					onItem(okv, earned, strAny(res["msg"]))
				}
			}(i, acc)
		}
		wg.Wait()
	}

	combinedLogs := make([]string, 0, len(targets)*3)
	totalCredit := 0
	for i, item := range out {
		totalCredit += item.earned
		combinedLogs = append(combinedLogs, fmt.Sprintf("====== [%s (%s)] 成长任务 (%d/%d) ======", item.nick, item.uid, i+1, len(targets)))
		for _, line := range item.logs {
			combinedLogs = append(combinedLogs, "  "+line)
		}
	}
	combinedLogs = append(combinedLogs, fmt.Sprintf("====== 全部 %d 个账号任务执行完毕，累计新增积分: +%d ======", len(targets), totalCredit))
	return map[string]any{
		"ok":             true,
		"credit_added":   totalCredit,
		"logs":           combinedLogs,
		"accounts_count": len(targets),
		"msg":            fmt.Sprintf("已处理 %d 个账号，累计新增积分 +%d", len(targets), totalCredit),
	}
}

func (r *Runner) runGrowthTasksOne(ctx context.Context, snap account.AccountSnapshot, nick string, autoClaim bool) map[string]any {
	if snap.Realm != "cn" {
		return map[string]any{"ok": false, "msg": "国际版不适用国内成长任务中心", "logs": []string{}, "earned_credit": 0}
	}
	if snap.EnterpriseID != "" || snap.IsAPIKey {
		return map[string]any{"ok": true, "msg": "企业版账号无成长体系，跳过", "logs": []string{}, "earned_credit": 0}
	}
	logs := []string{fmt.Sprintf("开始为账号 %s 运行成长任务自动化...", nick)}
	taskList := r.fetchGrowthTasks(ctx, snap, false)
	if len(taskList) == 0 {
		logs = append(logs, "未能获取到任务清单，请检查网络或账号状态")
		return map[string]any{"ok": false, "logs": logs, "earned_credit": 0}
	}

	totalEarned := 0

	// Step 0: auto tasks (e.g. first_buddy)
	for _, t := range taskList {
		if strAny(t["task_type"]) == "auto" {
			totalEarned += r.progressOneTask(ctx, snap, nick, t, &logs, autoClaim)
		}
	}

	// Step 1: accept unaccepted non-auto tasks with retry
	needsAccept := func(t map[string]any) bool {
		return strAny(t["status"]) == "not_accepted" && !asBool(t["unforgeable"]) && strAny(t["task_type"]) != "auto"
	}
	var unaccepted []string
	for _, t := range taskList {
		if needsAccept(t) {
			unaccepted = append(unaccepted, strAny(t["task_code"]))
		}
	}
	if len(unaccepted) > 0 {
		logs = append(logs, fmt.Sprintf("发现 %d 个待接取任务，正在批量接取...", len(unaccepted)))
		accepted, failed, msg := r.acceptTasks(ctx, snap, unaccepted, false)
		if len(failed) > 0 {
			logs = append(logs, fmt.Sprintf("! 接取未成功 %d 个 (%s)", len(failed), msg))
		}
		if len(accepted) > 0 {
			logs = append(logs, fmt.Sprintf("✓ 已接取 %d 个任务", len(accepted)))
		}
		r.sleepCtx(ctx, r.stepGap)
		taskList = r.fetchGrowthTasks(ctx, snap, false)
	}

	// Step 2: progress non-auto tasks
	for _, t := range taskList {
		if strAny(t["task_type"]) == "auto" {
			continue
		}
		totalEarned += r.progressOneTask(ctx, snap, nick, t, &logs, autoClaim)
	}

	// Step 2b: miniprogram tasks
	mpEarned, mpLogs := r.runMiniprogramTasks(ctx, snap, nick, autoClaim)
	totalEarned += mpEarned
	logs = append(logs, mpLogs...)

	// Step 3: cat travel + buddy blind box
	tr := r.doCatTravelOne(ctx, snap)
	if msg := strAny(tr["msg"]); msg != "" {
		logs = append(logs, "猫猫日常: "+msg)
		totalEarned += intAny(tr["credit"])
	}
	if strAny(tr["action"]) == "claim" {
		r.sleepCtx(ctx, r.stepGap)
		bo := r.doBuddyOpenOne(ctx, snap)
		if strAny(bo["action"]) == "open" {
			logs = append(logs, "Buddy 盲盒: "+strAny(bo["msg"]))
		}
		r.sleepCtx(ctx, r.stepGap)
		tr2 := r.doCatTravelOne(ctx, snap)
		if strAny(tr2["action"]) == "depart" {
			logs = append(logs, "猫猫日常: "+strAny(tr2["msg"]))
		}
	} else {
		bo := r.doBuddyOpenOne(ctx, snap)
		if strAny(bo["action"]) == "open" {
			logs = append(logs, "Buddy 盲盒: "+strAny(bo["msg"]))
		}
	}

	// Step 4: refresh credits
	var credits map[string]any
	if r.billing != nil {
		credits, _ = r.billing.FetchCredits(ctx, snap.UID)
	}
	logs = append(logs, fmt.Sprintf("🎉 全部完成！本次累计新增到账: +%d 积分，当前总剩余: %v 积分", totalEarned, floatAny(credits["remain"])))
	return map[string]any{"ok": true, "logs": logs, "earned_credit": totalEarned, "credits": credits}
}

func (r *Runner) progressOneTask(ctx context.Context, snap account.AccountSnapshot, nick string, t map[string]any, logs *[]string, autoClaim bool) int {
	code := strAny(t["task_code"])
	spec, ok := taskSpecs[code]
	if !ok {
		if ex := extractExpertFromTask(t); ex != nil {
			spec = taskSpec{
				Kind:       "expert",
				Target:     maxInt(1, intAny(t["target"])),
				Reward:     100,
				ExpertID:   ex.ID,
				ExpertName: ex.Name,
				Name:       defaultStr(strAny(t["name"]), code),
			}
			ok = true
		}
	}
	if !ok || spec.Unforgeable {
		if ok && spec.Reason != "" {
			*logs = append(*logs, fmt.Sprintf("⏭ 任务 [%s] 需真实操作完成: %s, 跳过", defaultStr(spec.Name, code), spec.Reason))
		}
		return 0
	}

	status := strAny(t["status"])
	cur := intAny(t["current"])
	tgt := maxInt(1, intAny(t["target"]))
	if status == "claimed" {
		return 0
	}

	if status == "completed" || cur >= tgt {
		if !autoClaim {
			*logs = append(*logs, fmt.Sprintf("⏸ 任务 [%s] 已达成，等待手动领取", spec.Name))
			return 0
		}
		res := r.claimTaskOne(ctx, snap, code, false)
		r.sleepCtx(ctx, r.stepGap)
		if asBool(res["ok"]) {
			cr := intAny(res["credit"])
			*logs = append(*logs, fmt.Sprintf("✓ 任务 [%s] 领奖成功: +%d 积分", spec.Name, cr))
			return cr
		}
		*logs = append(*logs, fmt.Sprintf("! 任务 [%s] 领奖失败: %s", spec.Name, defaultStr(strAny(res["msg"]), "未知原因")))
		return 0
	}

	if reason, desktopOnly := desktopOnlyTasks[code]; desktopOnly {
		jump := defaultStr(strAny(t["jump_url"]), "workbuddy://chat")
		*logs = append(*logs, fmt.Sprintf("⏭ 任务 [%s] 需真实操作完成: %s (深链 %s), 跳过事件伪造", spec.Name, reason, jump))
		return 0
	}
	if nightTaskCodes[code] && !r.inNightWindow() {
		*logs = append(*logs, fmt.Sprintf("🌙 任务 [%s] 仅 23:00-08:00 上报计数, 当前不在窗口, 跳过", spec.Name))
		return 0
	}
	if status == "not_accepted" && strAny(t["task_type"]) != "auto" {
		*logs = append(*logs, fmt.Sprintf("⏭ 任务 [%s] 仍未接取, 跳过", spec.Name))
		return 0
	}

	need := maxInt(1, tgt-cur)
	*logs = append(*logs, fmt.Sprintf("正在点亮任务 [%s] (需上报 %d 次)...", spec.Name, need))
	var pool []expertPair
	if spec.Kind == "team" {
		pool = teamIDPool
	} else if spec.Kind == "expert" {
		pool = expertIDPool
	}

	reportOK := true
	for i := 0; i < need; i++ {
		var ex *expertPair
		if spec.ExpertID != "" {
			ex = &expertPair{ID: spec.ExpertID, Name: spec.ExpertName}
		} else if len(pool) > 0 {
			p := pool[(cur+i)%len(pool)]
			ex = &p
		}
		var evs []map[string]any
		if spec.Kind == "richmeow" {
			evs = buildDesktopChatEvents(snap.UID, nick, i, r.now())
		} else {
			evs = buildGrowthEvents(snap.UID, spec.Kind, i, ex, r.now())
		}
		if !r.reportEvents(ctx, snap, evs) {
			reportOK = false
		}
		if i < need-1 {
			r.sleepCtx(ctx, r.stepGap)
		}
	}
	if !reportOK {
		*logs = append(*logs, fmt.Sprintf("! 任务 [%s] 部分事件上报失败, 继续尝试领奖", spec.Name))
	}
	r.sleepCtx(ctx, r.stepGap)

	prog := cur
	for attempt := 0; attempt < 3; attempt++ {
		freshList := r.fetchGrowthTasks(ctx, snap, false)
		for _, fx := range freshList {
			if strAny(fx["task_code"]) == code {
				prog = intAny(fx["current"])
				st := strAny(fx["status"])
				if prog >= tgt || st == "completed" || st == "claimed" {
					attempt = 99
				}
				break
			}
		}
		if attempt < 2 {
			r.sleepCtx(ctx, r.stepGap)
		}
	}
	if prog < tgt {
		*logs = append(*logs, fmt.Sprintf("? 任务 [%s] 已上报但进度 %d/%d 未达成, 领奖顺延到下次运行", spec.Name, prog, tgt))
		return 0
	}
	if !autoClaim {
		*logs = append(*logs, fmt.Sprintf("⏸ 任务 [%s] 已点亮，等待手动领取", spec.Name))
		return 0
	}
	res := r.claimTaskOne(ctx, snap, code, false)
	r.sleepCtx(ctx, r.stepGap)
	if asBool(res["ok"]) {
		cr := intAny(res["credit"])
		*logs = append(*logs, fmt.Sprintf("✓ 任务 [%s] 点亮并领奖成功: +%d 积分", spec.Name, cr))
		return cr
	}
	*logs = append(*logs, fmt.Sprintf("! 任务 [%s] 进度已达 %d/%d 但领奖失败: %s", spec.Name, prog, tgt, defaultStr(strAny(res["msg"]), "未知原因")))
	return 0
}

func (r *Runner) runMiniprogramTasks(ctx context.Context, snap account.AccountSnapshot, nick string, autoClaim bool) (int, []string) {
	var logs []string
	mpTasks := r.fetchGrowthTasks(ctx, snap, true)
	if len(mpTasks) == 0 {
		return 0, logs
	}
	var supported []map[string]any
	for _, t := range mpTasks {
		code := strAny(t["task_code"])
		if _, ok := mpTaskSpecs[code]; ok || strings.HasPrefix(code, "Sequential_Tasks_") {
			supported = append(supported, t)
		}
	}
	if len(supported) == 0 {
		return 0, logs
	}

	var unaccepted []string
	for _, t := range supported {
		if strAny(t["status"]) == "not_accepted" {
			unaccepted = append(unaccepted, strAny(t["task_code"]))
		}
	}
	if len(unaccepted) > 0 {
		accepted, _, _ := r.acceptTasks(ctx, snap, unaccepted, true)
		if len(accepted) > 0 {
			logs = append(logs, fmt.Sprintf("✓ 已接取小程序任务: %s", strings.Join(accepted, ", ")))
		}
		r.sleepCtx(ctx, r.stepGap)
		mpTasks = r.fetchGrowthTasks(ctx, snap, true)
	}

	earned := 0
	nowMs := r.now().UnixMilli()
	for _, t := range mpTasks {
		code := strAny(t["task_code"])
		if _, ok := mpTaskSpecs[code]; !ok && !strings.HasPrefix(code, "Sequential_Tasks_") {
			continue
		}
		st := strAny(t["status"])
		cur := intAny(t["current"])
		tgt := maxInt(1, intAny(t["target"]))
		name := defaultStr(strAny(t["name"]), code)
		if st == "claimed" {
			continue
		}
		if st == "completed" || cur >= tgt {
			if autoClaim {
				res := r.claimTaskOne(ctx, snap, code, true)
				if asBool(res["ok"]) {
					cr := intAny(res["credit"])
					earned += cr
					logs = append(logs, fmt.Sprintf("✓ 小程序任务 [%s] 领奖成功: +%d 积分", name, cr))
				}
			}
			continue
		}
		if st == "not_accepted" {
			continue
		}
		need := maxInt(1, tgt-cur)
		events := buildMPTaskEvents(code, need, nowMs)
		if len(events) > 0 {
			r.reportMPEvents(ctx, snap, nick, events)
			r.sleepCtx(ctx, r.stepGap)
			if autoClaim {
				res := r.claimTaskOne(ctx, snap, code, true)
				if asBool(res["ok"]) {
					cr := intAny(res["credit"])
					earned += cr
					logs = append(logs, fmt.Sprintf("✓ 小程序任务 [%s] 点亮并领奖成功: +%d 积分", name, cr))
				}
			}
		}
	}
	return earned, logs
}

// RunNightGrowth runs the black_cat night growth task during 23:00-08:00 local time.
func (r *Runner) RunNightGrowth(ctx context.Context, uid string) map[string]any {
	if r.pool == nil {
		return map[string]any{"ok": false, "earned_credit": 0, "logs": []string{"账号池不可用"}}
	}
	acc := r.pool.Get(uid)
	if acc == nil {
		return map[string]any{"ok": false, "earned_credit": 0, "logs": []string{"未找到账号"}}
	}
	snap := acc.Snapshot()
	nick, _, _, _, _, _ := r.accountMeta(snap.UID)
	if snap.Realm != "cn" || snap.EnterpriseID != "" || snap.IsAPIKey {
		return map[string]any{"ok": true, "earned_credit": 0, "logs": []string{}}
	}
	if !r.inNightWindow() {
		return map[string]any{"ok": true, "earned_credit": 0, "logs": []string{
			fmt.Sprintf("[%s] 当前不在 23:00-08:00 夜间窗口, 夜猫子任务跳过", nick),
		}}
	}
	tasks := r.fetchGrowthTasks(ctx, snap, false)
	var target map[string]any
	for _, t := range tasks {
		if strAny(t["task_code"]) == "black_cat" {
			target = t
			break
		}
	}
	if target == nil {
		return map[string]any{"ok": false, "earned_credit": 0, "logs": []string{fmt.Sprintf("[%s] 未获取到夜猫子任务清单", nick)}}
	}
	if strAny(target["status"]) == "claimed" {
		return map[string]any{"ok": true, "earned_credit": 0, "logs": []string{fmt.Sprintf("[%s] 夜猫子任务已领奖", nick)}}
	}
	var logs []string
	if strAny(target["status"]) == "not_accepted" {
		accOK, _, msg := r.acceptTasks(ctx, snap, []string{"black_cat"}, false)
		if len(accOK) == 0 {
			return map[string]any{"ok": false, "earned_credit": 0, "logs": []string{fmt.Sprintf("[%s] 夜猫子任务接取失败: %s", nick, msg)}}
		}
		logs = append(logs, fmt.Sprintf("[%s] 夜猫子任务已接取", nick))
	}
	evs := buildGrowthEvents(snap.UID, "cat", 0, nil, r.now())
	ok := r.reportEvents(ctx, snap, evs)
	logs = append(logs, fmt.Sprintf("[%s] 上报夜间 GLM-5.2 对话事件: %v", nick, ok))
	r.sleepCtx(ctx, r.stepGap)
	earned := 0
	if intAny(target["current"])+1 >= maxInt(1, intAny(target["target"])) {
		res := r.claimTaskOne(ctx, snap, "black_cat", false)
		if asBool(res["ok"]) {
			earned = intAny(res["credit"])
			logs = append(logs, fmt.Sprintf("[%s] 夜猫子任务领奖 +%d 积分", nick, earned))
		}
	}
	return map[string]any{"ok": true, "earned_credit": earned, "logs": logs}
}

// ClaimGrowthTask claims reward for taskID on CN account uid (`POST /tasks/claim`).
func (r *Runner) ClaimGrowthTask(ctx context.Context, uid, taskID string) map[string]any {
	r.InvalidateCache()
	if r.pool == nil {
		return map[string]any{"ok": false, "msg": "账号池不可用"}
	}
	code := strings.TrimSpace(taskID)
	if strings.TrimSpace(uid) == "" || uid == "all" {
		return map[string]any{"ok": false, "msg": "请先选择一个国内版账号"}
	}
	if code == "" {
		return map[string]any{"ok": false, "msg": "缺少任务代码"}
	}
	acc := r.pool.Get(uid)
	if acc == nil || acc.Snapshot().Realm != "cn" {
		return map[string]any{"ok": false, "msg": "未找到指定的国内版账号"}
	}
	res := r.claimTaskOne(ctx, acc.Snapshot(), code, false)
	ok := asBool(res["ok"])
	msg := strAny(res["msg"])
	if msg == "" {
		if ok {
			msg = "领取成功"
		} else {
			msg = "领取失败"
		}
	}
	return map[string]any{
		"ok":     ok,
		"msg":    msg,
		"credit": intAny(res["credit"]),
	}
}

func (r *Runner) claimTaskOne(ctx context.Context, snap account.AccountSnapshot, code string, mp bool) map[string]any {
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	claimURL := fmt.Sprintf("%s/activity/growth/tasks/%s/claim", chatBase, url.PathEscape(code))
	hdrs := r.chatHeaders(snap, "")
	if mp {
		for _, h := range mpHeaders {
			hdrs = billing.SetHeader(hdrs, h.Key, h.Value)
		}
	}
	status, d, _, err := r.doJSON(ctx, snap, http.MethodPost, claimURL, []byte("{}"), hdrs, 15*time.Second)
	if err == nil && status >= 200 && status < 300 && d != nil {
		if intAny(d["code"]) == 0 {
			data, _ := d["data"].(map[string]any)
			return map[string]any{"ok": true, "credit": intAny(data["credit"]), "energy": intAny(data["energy"])}
		}
		return map[string]any{"ok": false, "credit": 0, "energy": 0, "msg": defaultStr(strAny(d["msg"]), fmt.Sprintf("code=%v", d["code"]))}
	}
	// HTTP 400 fallback to web origin claim endpoint matching wb_tasks.claim_task.
	if err == nil && status == http.StatusBadRequest {
		webBase := r.webOrigin("cn")
		webURL := fmt.Sprintf("%s/activity/growth/tasks/%s/claim", webBase, url.PathEscape(code))
		webHdrs := []upstream.HeaderPair{
			{Key: "Authorization", Value: "Bearer " + snap.AccessToken},
			{Key: "Accept", Value: "application/json, text/plain, */*"},
			{Key: "Content-Type", Value: "application/json"},
			{Key: "Origin", Value: webBase},
			{Key: "Referer", Value: webBase + "/profile/growth-center"},
			{Key: "x-client-platform", Value: "web"},
			{Key: "User-Agent", Value: billing.WebUserAgent},
			{Key: "X-User-Id", Value: snap.UID},
			{Key: "X-Domain", Value: webBase},
		}
		wSt, wData, _, wErr := r.doJSON(ctx, snap, http.MethodPost, webURL, []byte("{}"), webHdrs, 15*time.Second)
		if wErr == nil && wSt >= 200 && wSt < 300 && wData != nil && intAny(wData["code"]) == 0 {
			data, _ := wData["data"].(map[string]any)
			return map[string]any{"ok": true, "credit": intAny(data["credit"]), "energy": intAny(data["energy"])}
		}
	}
	errMsg := fmt.Sprintf("HTTP %d", status)
	if err != nil {
		errMsg = err.Error()
	} else if d != nil && strAny(d["msg"]) != "" {
		errMsg = strAny(d["msg"])
	}
	return map[string]any{"ok": false, "credit": 0, "energy": 0, "msg": errMsg}
}

// CatTravel runs buddy cat travel claim/depart for uid (or all CN task-enabled accounts) (`POST /tasks/travel`).
func (r *Runner) CatTravel(ctx context.Context, uid string) map[string]any {
	return r.CatTravelWithProgress(ctx, uid, nil)
}

func (r *Runner) CatTravelWithProgress(ctx context.Context, uid string, onItem func(res map[string]any)) map[string]any {
	r.InvalidateCache()
	if r.pool == nil {
		return map[string]any{"ok": false, "msg": "账号池不可用"}
	}
	targets, errMsg := r.resolveCNTargets(uid)
	if errMsg != "" {
		return map[string]any{"ok": false, "msg": errMsg}
	}

	results := make([]map[string]any, len(targets))
	msgs := make([]string, len(targets))
	runOne := func(idx int, acc *account.Account) {
		snap := acc.Snapshot()
		nick, _, _, _, _, _ := r.accountMeta(snap.UID)
		res := r.doCatTravelOne(ctx, snap)
		msg := strAny(res["msg"])
		item := map[string]any{
			"uid":           snap.UID,
			"nickname":      nick,
			"ok":            asBool(res["ok"]),
			"action":        res["action"],
			"msg":           msg,
			"reward_credit": intAny(res["credit"]),
		}
		results[idx] = item
		msgs[idx] = fmt.Sprintf("%s: %s", nick, msg)
		if onItem != nil {
			onItem(item)
		}
	}

	if len(targets) == 1 {
		runOne(0, targets[0])
	} else {
		sem := make(chan struct{}, 16)
		var wg sync.WaitGroup
		for i, acc := range targets {
			wg.Add(1)
			go func(idx int, a *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				runOne(idx, a)
			}(i, acc)
		}
		wg.Wait()
	}

	var departed, claimed, traveling, idle, failed, totalCredit int
	for _, it := range results {
		if !asBool(it["ok"]) {
			failed++
			continue
		}
		switch strAny(it["action"]) {
		case "depart":
			departed++
		case "claim":
			claimed++
			totalCredit += intAny(it["reward_credit"])
		case "traveling":
			traveling++
		default:
			idle++
		}
	}

	msgText := strings.Join(msgs, "\n")
	if len(targets) > 1 {
		msgText = fmt.Sprintf("猫猫日常完成（%d 号）：出发 %d · 领奖 %d (+%d积分) · 旅行中 %d · 今日已完/跳过 %d · 失败 %d",
			len(targets), departed, claimed, totalCredit, traveling, idle, failed)
	}
	return map[string]any{
		"ok":             true,
		"results":        results,
		"msg":            msgText,
		"accounts_count": len(targets),
		"summary": map[string]any{
			"departed":     departed,
			"claimed":      claimed,
			"traveling":    traveling,
			"idle":         idle,
			"failed":       failed,
			"credit_added": totalCredit,
		},
	}
}

func (r *Runner) doCatTravelOne(ctx context.Context, snap account.AccountSnapshot) map[string]any {
	if snap.EnterpriseID != "" || snap.IsAPIKey {
		return map[string]any{"ok": true, "action": "skip", "msg": "企业版账号无成长体系，跳过"}
	}
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	hdrs := r.chatHeaders(snap, "")

	status, stRes, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+buddyTravelStatusPath, nil, hdrs, 10*time.Second)
	if err != nil || status < 200 || status >= 300 || stRes == nil {
		return map[string]any{"ok": false, "msg": fmt.Sprintf("查询旅行状态失败: %v", err)}
	}
	stData, _ := stRes["data"].(map[string]any)
	state := strAny(stData["state"])

	switch state {
	case "arrived":
		clSt, clRes, _, clErr := r.doJSON(ctx, snap, http.MethodPost, chatBase+buddyTravelClaimPath, []byte("{}"), hdrs, 10*time.Second)
		if clErr != nil || clSt < 200 || clSt >= 300 {
			return map[string]any{"ok": false, "msg": fmt.Sprintf("领奖失败: %v", clErr)}
		}
		clData, _ := clRes["data"].(map[string]any)
		credit := intAny(clData["reward_credit"])
		if r.billing != nil {
			_, _ = r.billing.FetchCredits(ctx, snap.UID)
		}
		return map[string]any{"ok": true, "action": "claim", "credit": credit, "msg": fmt.Sprintf("旅行归来领奖成功！获得 %d 积分", credit)}

	case "idle":
		if asBool(stData["daily_limit_reached"]) {
			return map[string]any{"ok": true, "action": "idle", "msg": "猫猫今日已完成旅行，明日 00:00 刷新"}
		}
		locID := 1
		if cSt, cfgRes, _, cErr := r.doJSON(ctx, snap, http.MethodGet, chatBase+buddyTravelConfigPath, nil, hdrs, 10*time.Second); cErr == nil && cSt >= 200 && cSt < 300 {
			if cfgData, ok := cfgRes["data"].(map[string]any); ok {
				locs := sliceMaps(cfgData["locations"])
				if len(locs) > 0 {
					if id := intAny(locs[0]["id"]); id > 0 {
						locID = id
					}
				}
			}
		}
		data, dErr := r.travelDepart(ctx, snap, locID)
		if data == nil && strings.Contains(strings.ToLower(dErr), "no active buddy") {
			if r.ensureBuddy(ctx, snap) {
				data, dErr = r.travelDepart(ctx, snap, locID)
			} else {
				return map[string]any{"ok": false, "msg": "还没有 Buddy：需先完成并领取「领取一只 Buddy」任务"}
			}
		}
		if data != nil {
			locObj, _ := data["location"].(map[string]any)
			return map[string]any{"ok": true, "action": "depart", "msg": fmt.Sprintf("猫猫已出发前往「%s」，预计数小时后归来！", strAny(locObj["name"]))}
		}
		return map[string]any{"ok": false, "msg": "派出旅行失败: " + dErr}

	case "traveling":
		return map[string]any{"ok": true, "action": "traveling", "msg": "猫猫正在旅行途中，请稍后再来查看！"}

	default:
		return map[string]any{"ok": true, "action": state, "msg": "当前状态: " + state}
	}
}

func (r *Runner) travelDepart(ctx context.Context, snap account.AccountSnapshot, locID int) (map[string]any, string) {
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	body, _ := json.Marshal(map[string]any{"location_id": locID})
	status, res, rawBytes, err := r.doJSON(ctx, snap, http.MethodPost, chatBase+buddyTravelDepartPath, body, r.chatHeaders(snap, ""), 10*time.Second)
	if err != nil {
		return nil, err.Error()
	}
	if status >= 200 && status < 300 && res != nil && intAny(res["code"]) == 0 {
		d, _ := res["data"].(map[string]any)
		if d == nil {
			d = map[string]any{}
		}
		return d, ""
	}
	if res != nil && strAny(res["msg"]) != "" {
		return nil, strAny(res["msg"])
	}
	return nil, fmt.Sprintf("HTTP %d: %s", status, truncateRunes(string(rawBytes), 120))
}

func (r *Runner) ensureBuddy(ctx context.Context, snap account.AccountSnapshot) bool {
	tasks := r.fetchGrowthTasks(ctx, snap, false)
	var fb map[string]any
	for _, t := range tasks {
		if strAny(t["task_code"]) == "first_buddy" {
			fb = t
			break
		}
	}
	if fb == nil {
		return false
	}
	if strAny(fb["status"]) == "claimed" {
		return true
	}
	var logs []string
	r.progressOneTask(ctx, snap, shortUID(snap.UID), fb, &logs, true)
	tasks = r.fetchGrowthTasks(ctx, snap, false)
	for _, t := range tasks {
		if strAny(t["task_code"]) == "first_buddy" && strAny(t["status"]) == "claimed" {
			return true
		}
	}
	return false
}

// DoBuddyOpen checks growth energy quota and opens Buddy blind boxes when affordable.
func (r *Runner) DoBuddyOpen(ctx context.Context, uid string) map[string]any {
	if r.pool == nil {
		return map[string]any{"ok": false, "action": "error", "msg": "账号池不可用"}
	}
	acc := r.pool.Get(uid)
	if acc == nil {
		return map[string]any{"ok": false, "action": "error", "msg": "未找到账号"}
	}
	return r.doBuddyOpenOne(ctx, acc.Snapshot())
}

func (r *Runner) doBuddyOpenOne(ctx context.Context, snap account.AccountSnapshot) map[string]any {
	if snap.EnterpriseID != "" || snap.IsAPIKey {
		return map[string]any{"ok": true, "action": "skip", "msg": "企业版账号无成长体系，跳过"}
	}
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	hdrs := r.chatHeaders(snap, "")
	st, qRes, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+buddyQuotaPath, nil, hdrs, 10*time.Second)
	if err != nil || st < 200 || st >= 300 || qRes == nil || intAny(qRes["code"]) != 0 {
		return map[string]any{"ok": true, "action": "idle", "opened": 0, "msg": "无法查询 Buddy 盲盒额度"}
	}
	qData, _ := qRes["data"].(map[string]any)
	affordable := intAny(qData["affordable"])
	maxOpen := maxInt(1, intAny(qData["max_open_count"]))
	if affordable <= 0 {
		return map[string]any{"ok": true, "action": "idle", "opened": 0, "msg": "成长能量不足以开启 Buddy 盲盒"}
	}
	count := affordable
	if count > maxOpen {
		count = maxOpen
	}
	body, _ := json.Marshal(map[string]any{"count": count, "client_token": identity.UUID7()})
	oSt, oRes, _, oErr := r.doJSON(ctx, snap, http.MethodPost, chatBase+buddyOpenPath, body, hdrs, 15*time.Second)
	if oErr != nil || oSt < 200 || oSt >= 300 || oRes == nil || intAny(oRes["code"]) != 0 {
		return map[string]any{"ok": false, "action": "error", "opened": 0, "msg": fmt.Sprintf("开盲盒失败: %v", oErr)}
	}
	data, _ := oRes["data"].(map[string]any)
	name := defaultStr(strAny(data["buddy"]), defaultStr(strAny(data["name"]), "新 Buddy"))
	return map[string]any{"ok": true, "action": "open", "opened": count, "name": name, "msg": fmt.Sprintf("开启 Buddy 盲盒 ×%d 成功 (%s)", count, name)}
}

// StreakBonus runs makeup-card check, gift/compensation claim, streak tier redemption
// (7d/14d/28d), and lottery draws (`POST /tasks/streak-bonus`).
func (r *Runner) StreakBonus(ctx context.Context, uid string) map[string]any {
	return r.StreakBonusWithProgress(ctx, uid, nil)
}

func (r *Runner) StreakBonusWithProgress(ctx context.Context, uid string, onItem func(ok bool, acted bool, msg string)) map[string]any {
	r.InvalidateCache()
	if r.pool == nil {
		return map[string]any{"ok": false, "msg": "账号池不可用"}
	}
	targets, errMsg := r.resolveCNTargets(uid)
	if errMsg != "" {
		return map[string]any{"ok": false, "msg": errMsg}
	}

	type streakItem struct {
		line string
		logs []string
		ok   bool
	}
	out := make([]streakItem, len(targets))
	runOne := func(idx int, acc *account.Account) {
		snap := acc.Snapshot()
		nick, _, _, _, _, _ := r.accountMeta(snap.UID)
		res := r.runStreakBonusOne(ctx, snap)
		logs := sliceStrings(res["logs"])
		okv := asBool(res["ok"])
		msg := strAny(res["msg"])
		out[idx] = streakItem{
			line: fmt.Sprintf("%s: %s", nick, msg),
			logs: logs,
			ok:   okv,
		}
		if onItem != nil {
			onItem(okv, len(logs) > 0, msg)
		}
	}

	if len(targets) == 1 {
		runOne(0, targets[0])
	} else {
		sem := make(chan struct{}, 12)
		var wg sync.WaitGroup
		for i, acc := range targets {
			wg.Add(1)
			go func(idx int, a *account.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				runOne(idx, a)
			}(i, acc)
		}
		wg.Wait()
	}

	lines := make([]string, 0, len(targets))
	allLogs := make([]string, 0)
	actedCnt := 0
	for _, it := range out {
		lines = append(lines, it.line)
		allLogs = append(allLogs, it.logs...)
		if len(it.logs) > 0 {
			actedCnt++
		}
	}
	msgText := strings.Join(lines, "\n")
	if len(targets) > 1 {
		msgText = fmt.Sprintf("连登检查完成（%d 号）：%d 个账号完成兑换/抽奖/补签", len(targets), actedCnt)
	}
	return map[string]any{
		"ok":             true,
		"msg":            msgText,
		"logs":           allLogs,
		"acted":          actedCnt,
		"accounts_count": len(targets),
	}
}

func (r *Runner) runStreakBonusOne(ctx context.Context, snap account.AccountSnapshot) map[string]any {
	if snap.Realm != "cn" {
		return map[string]any{"ok": false, "msg": "连登管家仅限国内版账号"}
	}
	if snap.EnterpriseID != "" || snap.IsAPIKey {
		return map[string]any{"ok": true, "msg": "企业版账号无成长体系，跳过"}
	}
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	billBase := r.billingBase("cn")
	hdrs := r.chatHeaders(snap, "")
	bHdrs := r.billingHeaders(snap)
	var logs []string

	// 0. Yesterday makeup card check
	if st, hmRes, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthHeatmapPath, nil, hdrs, 10*time.Second); err == nil && st >= 200 && st < 300 {
		hmData, _ := hmRes["data"].(map[string]any)
		yesterday := r.now().Add(-24 * time.Hour).Format("2006-01-02")
		for _, cell := range sliceMaps(hmData["cells"]) {
			if strAny(cell["date"]) == yesterday && intAny(cell["score"]) == 0 {
				if sSt, sRes, _, sErr := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthStreakPath, nil, hdrs, 10*time.Second); sErr == nil && sSt >= 200 && sSt < 300 {
					sData, _ := sRes["data"].(map[string]any)
					mc, _ := sData["makeup_cards"].(map[string]any)
					if intAny(mc["balance"]) > 0 {
						body, _ := json.Marshal(map[string]any{"target_date": yesterday})
						if uSt, _, _, uErr := r.doJSON(ctx, snap, http.MethodPost, chatBase+growthMakeupUsePath, body, hdrs, 10*time.Second); uErr == nil && uSt >= 200 && uSt < 300 {
							logs = append(logs, fmt.Sprintf("已消耗 1 张补签卡补签昨日 (%s)", yesterday))
						}
					}
				}
				break
			}
		}
	}

	// 1. Gift and compensation claims (idempotent)
	for _, g := range []struct{ path, name string }{
		{billingClaimGiftPath, "新手礼包"},
		{billingClaimCompPath, "活动补偿"},
	} {
		if st, d, _, err := r.doJSON(ctx, snap, http.MethodPost, billBase+g.path, []byte("{}"), bHdrs, 10*time.Second); err == nil && st >= 200 && st < 300 && intAny(d["code"]) == 0 {
			data, _ := d["data"].(map[string]any)
			logs = append(logs, fmt.Sprintf("领取%s +%d积分", g.name, intAny(data["credit"])))
		}
	}

	// 2. Redeem unlocked 7d/14d/28d streak tiers
	if st, sRes, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthStreakPath, nil, hdrs, 10*time.Second); err == nil && st >= 200 && st < 300 {
		sData, _ := sRes["data"].(map[string]any)
		redemp, _ := sData["redemption_status"].(map[string]any)
		statuses := map[string]string{
			"7d":  strAny(redemp["tier_7d_status"]),
			"14d": strAny(redemp["tier_14d_status"]),
			"28d": strAny(redemp["tier_28d_status"]),
		}
		for _, tier := range sliceMaps(redemp["tiers"]) {
			tName := strAny(tier["tier"])
			tStat := statuses[tName]
			if tName == "" || tStat == "locked" || tStat == "claimed" {
				continue
			}
			body, _ := json.Marshal(map[string]any{"tier": tName, "client_token": identity.UUID7()})
			if rSt, rRes, _, rErr := r.doJSON(ctx, snap, http.MethodPost, chatBase+growthRedeemPath, body, hdrs, 10*time.Second); rErr == nil && rSt >= 200 && rSt < 300 && intAny(rRes["code"]) == 0 {
				logs = append(logs, fmt.Sprintf("成功兑换连登 %s 档位", tName))
			}
		}
	}

	// 3. Draw all available lottery chances
	if st, lRes, _, err := r.doJSON(ctx, snap, http.MethodGet, chatBase+growthLotterySumPath, nil, hdrs, 10*time.Second); err == nil && st >= 200 && st < 300 {
		lData, _ := lRes["data"].(map[string]any)
		chances := intAny(lData["chances"])
		drawn := 0
		for i := 0; i < chances; i++ {
			body, _ := json.Marshal(map[string]any{"client_token": identity.UUID7()})
			dSt, dRes, _, dErr := r.doJSON(ctx, snap, http.MethodPost, chatBase+growthLotteryDrawPath, body, hdrs, 10*time.Second)
			if dErr != nil || dSt < 200 || dSt >= 300 || intAny(dRes["code"]) != 0 {
				break
			}
			drawn++
			r.sleepCtx(ctx, r.stepGap)
		}
		if drawn > 0 {
			logs = append(logs, fmt.Sprintf("完成成长抽奖 %d 次", drawn))
		}
	}

	msg := "连登状态正常（无需兑换/无抽奖次数）"
	if len(logs) > 0 {
		msg = strings.Join(logs, "; ")
	}
	return map[string]any{"ok": true, "logs": logs, "msg": msg}
}

// DailyChatIntl runs the intl daily activity chat (`POST /accounts/daily-chat`).
// When pendingOnly is true, accounts that already completed today are skipped.
func (r *Runner) DailyChatIntl(ctx context.Context, uid string, pendingOnly bool) []map[string]any {
	return r.DailyChatIntlWithTrigger(ctx, uid, pendingOnly, false, "manual")
}

// DailyChatIntlWeb runs only the web-channel daily activity session (`POST /accounts/daily-chat-web`).
func (r *Runner) DailyChatIntlWeb(ctx context.Context, uid string) []map[string]any {
	return r.DailyChatIntlWithTrigger(ctx, uid, false, true, "manual")
}

// DailyChatIntlWithTrigger executes intl daily chat (desktop leg and/or web leg)
// and records structured activity attempts into ActivityStore.
func (r *Runner) DailyChatIntlWithTrigger(ctx context.Context, uid string, pendingOnly, webOnly bool, trigger string) []map[string]any {
	if r.pool == nil {
		return nil
	}
	var targets []*account.Account
	if strings.TrimSpace(uid) != "" && uid != "all" {
		if acc := r.pool.Get(uid); acc != nil {
			targets = []*account.Account{acc}
		}
	} else {
		targets = r.taskAccounts("intl")
	}

	results := make([]map[string]any, 0, len(targets))
	for _, acc := range targets {
		snap := acc.Snapshot()
		nick, _, _, _, _, _ := r.accountMeta(snap.UID)
		if pendingOnly && !r.CanDailyChat(snap.UID) {
			continue
		}
		var res map[string]any
		if webOnly {
			res = r.dailyChatWebOne(ctx, snap, nick, trigger)
		} else {
			res = r.dailyChatOne(ctx, snap, nick, trigger)
		}
		res["uid"] = snap.UID
		res["nickname"] = nick
		results = append(results, res)
	}
	return results
}

func (r *Runner) dailyChatOne(ctx context.Context, snap account.AccountSnapshot, nickname, trigger string) map[string]any {
	if snap.Realm != "intl" {
		return map[string]any{"ok": false, "error": "daily chat is only for international accounts"}
	}
	if r.IsRestricted(snap.UID) {
		return map[string]any{"ok": false, "skipped": true, "restricted": true, "error": "账号处于上游风控限制窗口，跳过每日活跃"}
	}
	if !r.CanDailyChat(snap.UID) {
		return map[string]any{"ok": true, "skipped": true, "msg": "今日活跃已完成，跳过本轮"}
	}

	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	chatURL := chatBase + identity.ChatPath
	model := defaultChatModel

	product := identity.NormalizeProduct(snap.Product)
	cliIdentity := product == identity.ProductCLI

	payload := map[string]any{
		"model":            model,
		"messages":         []any{map[string]any{"role": "user", "content": "Hi"}},
		"stream":           true,
		"max_tokens":       10,
		"reasoning_effort": "none",
	}
	reqBody, resolvedModel, _ := protocol.BuildUpstreamBody(payload, nil, "passthrough", "")
	encoded, err := protocol.EncodeCompactJSON(reqBody, cliIdentity)
	if err != nil {
		res := map[string]any{"ok": false, "error": err.Error()}
		r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, err.Error())
		return res
	}
	if cliIdentity {
		encoded, err = identity.GzipBody(encoded)
		if err != nil {
			res := map[string]any{"ok": false, "error": err.Error()}
			r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, err.Error())
			return res
		}
	}

	hdrs := r.chatHeaders(snap, resolvedModel)
	if cliIdentity {
		hdrs = billing.SetHeader(hdrs, "Content-Encoding", "gzip")
	}

	resp, err := r.clients.Do(ctx, snap.UID, snap.Proxy, http.MethodPost, chatURL, encoded, hdrs, 20*time.Second)
	if err != nil {
		res := map[string]any{"ok": false, "error": err.Error()}
		r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, err.Error())
		return res
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxTaskBodyBytes))
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(bodyBytes))
		if resp.StatusCode == http.StatusForbidden && protocol.RestrictionIsAccountLevel(detail) {
			holdSec := 1800
			if r.billing != nil {
				holdSec = r.billing.Settings().RestrictionHoldSec
			}
			r.pool.NoteRestricted(snap.UID, detail, holdSec)
			errMsg := fmt.Sprintf("HTTP 403 / 11140: %s", truncateRunes(detail, 100))
			res := map[string]any{"ok": false, "restricted": true, "error": errMsg}
			r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, errMsg)
			return res
		}
		errMsg := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateRunes(detail, 100))
		res := map[string]any{"ok": false, "error": errMsg}
		r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, errMsg)
		return res
	}

	if r.billing != nil {
		_, _ = r.billing.FetchCredits(ctx, snap.UID)
	}

	r.markAccountTimestamp(snap.UID, "lastDailyChat")
	res := map[string]any{"ok": true, "msg": "每日活跃对话成功完成"}
	r.recordActivity(snap, nickname, TaskDailyChat, trigger, true, strAny(res["msg"]))
	return res
}

func (r *Runner) dailyChatWebOne(ctx context.Context, snap account.AccountSnapshot, nickname, trigger string) map[string]any {
	if snap.Realm != "intl" {
		return map[string]any{"ok": false, "error": "web daily chat is only for international accounts"}
	}
	webBase := r.webOrigin("intl")
	convURL := webBase + webConversationsPrefix
	hdrs := []upstream.HeaderPair{
		{Key: "Authorization", Value: "Bearer " + snap.AccessToken},
		{Key: "X-User-Id", Value: snap.UID},
		{Key: "Content-Type", Value: "application/json"},
		{Key: "Accept", Value: "application/json, text/plain, */*"},
		{Key: "Origin", Value: webBase},
		{Key: "Referer", Value: webBase + "/app"},
		{Key: "User-Agent", Value: billing.WebUserAgent},
	}

	body, _ := json.Marshal(map[string]any{
		"prompt":             defaultWebPrompt,
		"model":              defaultChatModel,
		"conversationOrigin": "workbuddy-app",
		"plugins":            []map[string]string{{"name": "weixinpay", "marketplace": "codebuddy-builtin"}},
	})

	start := time.Now()
	st, createRes, rawBytes, err := r.doJSON(ctx, snap, http.MethodPost, convURL, body, hdrs, 30*time.Second)
	if err != nil {
		res := map[string]any{"ok": false, "phase": "create", "error": err.Error()}
		r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, err.Error())
		return res
	}
	if st < 200 || st >= 300 || createRes == nil || intAny(createRes["code"]) != 0 {
		errMsg := fmt.Sprintf("HTTP %d: %s", st, truncateRunes(string(rawBytes), 120))
		res := map[string]any{"ok": false, "phase": "create", "error": errMsg}
		r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, errMsg)
		return res
	}

	data, _ := createRes["data"].(map[string]any)
	convID := strings.TrimSpace(strAny(data["id"]))
	if convID == "" {
		res := map[string]any{"ok": false, "phase": "create", "error": "missing conversation id"}
		r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, "missing conversation id")
		return res
	}

	// Always stop the conversation so active slots (limit 10) never leak.
	defer func() {
		stopURL := convURL + url.PathEscape(convID) + "/stop"
		_, _, _, _ = r.doJSON(context.Background(), snap, http.MethodPost, stopURL, []byte("{}"), hdrs, 15*time.Second)
	}()

	// Query session readiness.
	sessURL := convURL + url.PathEscape(convID) + "/session"
	sSt, sessRes, _, sErr := r.doJSON(ctx, snap, http.MethodGet, sessURL, nil, hdrs, 20*time.Second)
	if sErr != nil || sSt < 200 || sSt >= 300 || sessRes == nil {
		errMsg := fmt.Sprintf("session query failed: %v", sErr)
		res := map[string]any{"ok": false, "conversation": convID, "phase": "session", "error": errMsg}
		r.recordActivity(snap, nickname, TaskDailyChat, trigger, false, errMsg)
		return res
	}

	elapsed := time.Since(start).Milliseconds()
	res := map[string]any{
		"ok":           true,
		"conversation": convID,
		"status":       "completed",
		"elapsed_ms":   elapsed,
		"msg":          fmt.Sprintf("网页通道会话已就绪 (%s, %d ms)", convID, elapsed),
	}
	r.recordActivity(snap, nickname, TaskDailyChat, trigger, true, strAny(res["msg"]))
	return res
}

// --- Internal task helpers ---

func (r *Runner) acceptTasks(ctx context.Context, snap account.AccountSnapshot, codes []string, mp bool) (accepted, failed []string, errMsg string) {
	if len(codes) == 0 {
		return nil, nil, ""
	}
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	hdrs := r.chatHeaders(snap, "")
	if mp {
		for _, h := range mpHeaders {
			hdrs = billing.SetHeader(hdrs, h.Key, h.Value)
		}
	}
	const chunk = 20
	for i := 0; i < len(codes); i += chunk {
		end := i + chunk
		if end > len(codes) {
			end = len(codes)
		}
		part := codes[i:end]
		body, _ := json.Marshal(map[string]any{"task_codes": part})
		st, d, rawBytes, err := r.doJSON(ctx, snap, http.MethodPost, chatBase+growthTasksAcceptPath, body, hdrs, 15*time.Second)
		if err != nil {
			errMsg = err.Error()
			failed = append(failed, part...)
			continue
		}
		if st < 200 || st >= 300 || d == nil || intAny(d["code"]) != 0 {
			errMsg = defaultStr(strAny(d["msg"]), fmt.Sprintf("HTTP %d: %s", st, truncateRunes(string(rawBytes), 120)))
			failed = append(failed, part...)
			continue
		}
		data, _ := d["data"].(map[string]any)
		seen := make(map[string]bool)
		for _, item := range sliceMaps(data["results"]) {
			c := strAny(item["task_code"])
			s := strAny(item["status"])
			seen[c] = true
			if s == "accepted" || s == "already_accepted" {
				accepted = append(accepted, c)
			} else {
				failed = append(failed, c)
			}
		}
		for _, c := range part {
			if !seen[c] {
				failed = append(failed, c)
			}
		}
	}
	return accepted, failed, errMsg
}

func (r *Runner) reportEvents(ctx context.Context, snap account.AccountSnapshot, events []map[string]any) bool {
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	body, err := json.Marshal(events)
	if err != nil {
		return false
	}
	st, d, _, err := r.doJSON(ctx, snap, http.MethodPost, chatBase+reportEventsPath, body, r.chatHeaders(snap, ""), 15*time.Second)
	return err == nil && st >= 200 && st < 300 && d != nil && intAny(d["code"]) == 0
}

func (r *Runner) reportMPEvents(ctx context.Context, snap account.AccountSnapshot, nick string, events []map[string]any) bool {
	chatBase, _ := r.chatBase(snap.Realm, snap.Product)
	baseEv := map[string]any{
		"timestamp":    r.now().UnixMilli(),
		"ideType":      "WorkBuddy_MP",
		"ideVersion":   "2.4.0",
		"extName":      "workbuddy-mp",
		"extVersion":   "2.4.0",
		"product":      "SaaS",
		"ideName":      "wx_app_cloud",
		"platform":     "mini_program",
		"source":       "mini_program",
		"os":           "android",
		"osVersion":    "14",
		"arch":         "arm64",
		"machineId":    "mp-" + short16(snap.UID),
		"timezone":     "Asia/Shanghai",
		"userId":       snap.UID,
		"userNickname": nick,
	}
	arr := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		m := make(map[string]any, len(baseEv)+len(ev))
		for k, v := range baseEv {
			m[k] = v
		}
		for k, v := range ev {
			m[k] = v
		}
		arr = append(arr, m)
	}
	body, err := json.Marshal(arr)
	if err != nil {
		return false
	}
	hdrs := r.chatHeaders(snap, "")
	for _, h := range mpReportHeaders {
		hdrs = billing.SetHeader(hdrs, h.Key, h.Value)
	}
	st, d, _, err := r.doJSON(ctx, snap, http.MethodPost, chatBase+reportEventsPath, body, hdrs, 15*time.Second)
	return err == nil && st >= 200 && st < 300 && d != nil && intAny(d["code"]) == 0
}

func (r *Runner) markAccountTimestamp(uid, field string) {
	stamp := r.now().Format("2006-01-02 15:04:05")
	if r.pool != nil {
		if acc := r.pool.Get(uid); acc != nil {
			acc.UpdateTimestampField(field, stamp)
		}
	}
	if r.billing == nil {
		return
	}
	_ = r.billing.PatchAccountFile(uid, func(raw map[string]any) {
		raw[field] = stamp
		if field == "lastCheckin" {
			if cred, ok := raw["credits"].(map[string]any); ok {
				if ci, ok := cred["checkin"].(map[string]any); ok {
					ci["today_checked_in"] = true
				}
			}
		}
	})
}

func (r *Runner) resolveCNTargets(uid string) ([]*account.Account, string) {
	if strings.TrimSpace(uid) != "" && uid != "all" {
		target := r.pool.Get(uid)
		if target == nil || target.Snapshot().Realm != "cn" {
			return nil, "未找到指定的国内版账号"
		}
		return []*account.Account{target}, ""
	}
	targets := r.taskAccounts("cn")
	if len(targets) == 0 {
		return nil, "未找到参与任务的国内版账号"
	}
	return targets, ""
}

func (r *Runner) inNightWindow() bool {
	h := r.now().Hour()
	return h >= 23 || h < 8
}

func extractExpertFromTask(t map[string]any) *expertPair {
	jumpURL := strAny(t["jump_url"])
	if jumpURL != "" {
		if parsed, err := url.Parse(jumpURL); err == nil {
			q := parsed.Query()
			if dl := q.Get("deeplink"); dl != "" {
				if inner, err := url.Parse(dl); err == nil {
					if eid := strings.TrimSpace(inner.Query().Get("expertId")); expertIDRe.MatchString(eid) {
						return &expertPair{ID: eid, Name: defaultStr(strAny(t["name"]), "专家")}
					}
				}
			}
			if eid := strings.TrimSpace(q.Get("expertId")); expertIDRe.MatchString(eid) {
				return &expertPair{ID: eid, Name: defaultStr(strAny(t["name"]), "专家")}
			}
		}
	}
	code := strAny(t["task_code"])
	if strings.HasPrefix(code, "expert_use_") {
		slug := strings.TrimPrefix(code, "expert_use_")
		return &expertPair{ID: "ex_" + slug, Name: defaultStr(strAny(t["name"]), slug)}
	}
	return nil
}

func buildDesktopChatEvents(uid, nick string, idx int, now time.Time) []map[string]any {
	ms := now.UnixMilli()
	cid := fmt.Sprintf("wb-richmeow-%d-%d", ms, idx)
	rid := cid + "-req"
	mid := fmt.Sprintf("msg-%d-%d", ms, idx)
	return []map[string]any{
		{
			"eventCode": "agent_task_created", "timestamp": ms, "userId": uid, "userNickname": nick,
			"source": "LOCAL", "name": "working", "task_target": "local", "mode": "craft",
			"requestModelId": "fast-model", "requestModelName": "fast-model",
			"has_repo": false, "repo_type": "none", "workspace_type": "empty",
			"has_connector": false, "connector_types": []any{}, "has_mention": false, "mention_types": []any{},
			"has_template": false, "action": "", "template_name": "", "has_expert": false,
			"expert_id": "", "expert_name": "", "expert_industry_id": "", "has_skill": false,
			"skill_names": []any{}, "conversationId": cid, "messageId": mid, "buddyId": "", "buddyName": "",
		},
		{
			"eventCode": "chat_message_send", "timestamp": ms + 20, "userId": uid, "userNickname": nick,
			"messageId": mid + "-ast", "historyCount": 0, "isContextTruncated": false,
			"currentStepCount": 1, "traceId": rid, "rootRequestId": rid, "parentConversationId": cid,
			"agentName": "cli", "agentType": "main",
		},
		{
			"eventCode": "chat_request_send", "timestamp": ms + 40, "userId": uid, "userNickname": nick,
			"inputLength": 24, "isPlan": false, "isAutoExecuteTerminal": false, "isAutoModify": false,
			"codebaseEnable": false, "maxToken": 0, "maxSteps": 500, "temperature": 0,
			"maxRetries": 0, "mentionContexts": []any{}, "knowledgeId": []any{}, "knowledgeName": []any{},
			"codebaseId": "", "mentionContextCount": 0, "command": "", "recommendId": "",
			"skillId": "", "skillCount": 0, "totalCount": 0, "traceId": rid, "rootRequestId": rid,
			"parentConversationId": cid, "conversationId": cid, "messageId": mid,
			"agentName": "cli", "agentType": "main",
		},
		{
			"eventCode": "chat_message_response", "timestamp": ms + 60, "userId": uid, "userNickname": nick,
			"messageId": mid + "-resp", "conversationId": cid, "requestId": rid, "agentName": "cli",
		},
		{
			"eventCode": "chat_request_response", "timestamp": ms + 80, "userId": uid, "userNickname": nick,
			"conversationId": cid, "requestId": rid, "requestModelId": "fast-model",
			"requestModelName": "fast-model", "toolCallCount": 0, "inputToken": 6, "outputToken": 12,
			"duration": 50, "agentName": "cli",
		},
		{
			"eventCode": "agent_task_completed", "timestamp": ms + 100, "userId": uid, "userNickname": nick,
			"conversationId": cid, "messageId": mid, "status": "success",
		},
	}
}

func buildGrowthEvents(uid, kind string, idx int, expert *expertPair, now time.Time) []map[string]any {
	ms := now.UnixMilli()
	cid := fmt.Sprintf("wb-task-%d-%d", ms, idx)
	rid := cid + "-req"

	switch kind {
	case "canvas":
		return []map[string]any{{
			"eventCode": "wbx_design_canvas_task_create", "timestamp": ms,
			"reportDelay": 0, "conversationId": cid, "requestId": rid,
			"source": "summon_keyword", "isCustomModel": false, "name": "",
			"inputLength": 12, "id": fmt.Sprintf("wbx-canvas-%d", ms), "cost": 0,
			"isSuccessful": true, "userId": uid,
		}}
	case "template":
		return []map[string]any{{
			"eventCode": "agent_task_created_with_template", "timestamp": ms,
			"reportDelay": 0, "isCustomModel": true, "id": strconv.Itoa(idx),
			"name": "幻灯片", "requestId": rid, "conversationId": cid, "userId": uid,
		}}
	case "expert", "team", "lighthouse":
		etype := "agent"
		if kind == "team" {
			etype = "team"
		}
		exID, name := "ContentCreator", "内容创作专家"
		if expert != nil {
			exID, name = expert.ID, expert.Name
		} else if kind == "lighthouse" {
			exID, name = "ex_2cvvUZQhDyeJ", "腾讯轻量云专家"
		} else if kind == "team" {
			exID, name = "CloudOpsTeam", "运维专家团队"
		}
		return []map[string]any{{
			"eventCode": "expert_actual_use", "timestamp": ms, "reportDelay": 0,
			"mode": "CLOUD", "id": exID, "name": name, "expertTitle": name,
			"type": "02-Engineering", "expertType": etype, "source": "builtin",
			"version": "1.0.2", "cost": 0, "characterCount": 12, "conversationId": cid,
			"requestId": rid, "messageId": rid, "requestModelId": "deepseek-v4-flash",
			"requestModelName": "DeepSeek V4 Flash", "userId": uid,
		}}
	case "skill":
		return []map[string]any{{
			"eventCode": "skill_info", "timestamp": ms, "reportDelay": 0,
			"skillId": "skill_2096525080079265792", "name": "pptx", "userId": uid,
		}}
	case "automation":
		return []map[string]any{{
			"eventCode": "automated_task_create_suc", "timestamp": ms, "reportDelay": 0,
			"name": "每周工作整理", "type": "cron", "source": "manually",
			"modelId": "deepseek-v4-flash", "modelIsThinking": false,
			"conversationId": cid, "requestId": rid,
			"schedule": map[string]any{"type": "recurring", "rrule": "FREQ=WEEKLY;BYDAY=FR;BYHOUR=9;BYMINUTE=0"},
			"prompt":   "每周五自动整理本周工作", "userId": uid,
		}}
	case "library":
		return []map[string]any{{
			"eventCode": "web_element_click", "timestamp": ms, "reportDelay": 0,
			"pageURL": libDocURL, "elementId": "library_doc_intro_click",
			"elementName": "WorkBuddy资料库介绍", "os": "Win32", "arch": "",
			"osVersion": "10.0", "userAgent": "Mozilla/5.0", "userId": uid,
		}}
	case "playbook":
		return []map[string]any{
			{
				"eventCode": "playbook_cta_click", "timestamp": ms, "reportDelay": 0,
				"id": "worker-ledger-freedom-dashboard", "name": "打工人小账本",
				"type": "document", "categoryId": "", "categoryName": "",
				"source": "discover", "position": 0, "conversationId": cid,
				"requestId": rid, "messageId": rid, "userId": uid,
			},
			{
				"eventCode": "playbook_prompt_send", "timestamp": ms + 50, "reportDelay": 0,
				"id": "worker-ledger-freedom-dashboard", "name": "打工人小账本",
				"type": "document", "categoryId": "", "categoryName": "",
				"promptLength": 30, "isOfficial": 1, "source": "discover",
				"conversationId": cid, "requestId": rid, "messageId": rid,
				"skills": "", "skillNames": "", "userId": uid,
			},
		}
	case "skin":
		return []map[string]any{{
			"eventCode": "appearance_skin_apply", "timestamp": ms, "reportDelay": 0,
			"action": "apply", "source": "settings_close", "id": "theme-tkmw7j",
			"vipLevel": "free", "series": "craft", "type": "unknown",
			"name": "和平精英激战金秋", "userId": uid,
		}}
	case "chat", "glmchat", "cat":
		mID, mName := "deepseek-v4-flash", "DeepSeek V4 Flash"
		if kind == "glmchat" || kind == "cat" {
			mID, mName = "glm-5.2", "GLM-5.2"
		}
		mode := "craft"
		if kind == "cat" {
			mode = "night"
		}
		return []map[string]any{{
			"eventCode": "chat_request_send", "timestamp": ms, "reportDelay": 0,
			"mode": mode, "conversationId": cid, "requestId": rid,
			"inputLength": 12, "requestModelId": mID, "requestModelName": mName,
			"isPlan": false, "agentName": "default", "agentType": "conversation",
			"userId": uid,
		}}
	default:
		return []map[string]any{{"eventCode": "heartbeat", "timestamp": ms, "userId": uid}}
	}
}

func buildMPTaskEvents(code string, need int, nowMs int64) []map[string]any {
	out := make([]map[string]any, 0, need)
	for i := 0; i < need; i++ {
		cid := fmt.Sprintf("wb-mp-%d-%s-%d", nowMs, code, i)
		rid := fmt.Sprintf("req-%d-%s-%d", nowMs, code, i)
		switch code {
		case "Sequential_Tasks_1", "Sequential_Tasks_3", "Sequential_Tasks_6", "school_season":
			out = append(out, map[string]any{
				"eventCode": "chat_request_send", "mode": "chat", "inputLength": 12,
				"isPlan": false, "isAutoExecuteTerminal": false, "isAutoModify": false,
				"codebaseEnable": false, "maxToken": 0, "maxSteps": 500, "temperature": 0,
				"maxRetries": 0, "mentionContexts": []any{}, "knowledgeId": []any{}, "knowledgeName": []any{},
				"codebaseId": "", "mentionContextCount": 0, "command": "",
				"requestId": rid, "traceId": rid, "rootRequestId": rid,
				"parentConversationId": cid, "conversationId": cid,
				"messageId": fmt.Sprintf("msg-%d-%d", nowMs, i), "agentName": "mp", "agentType": "main",
				"codebuddy.session_id": cid, "codebuddy.conversation_request_id": rid,
			})
		case "Sequential_Tasks_2":
			out = append(out, map[string]any{
				"eventCode": "expert_actual_use", "id": "WorkspaceBuilder", "name": "WorkspaceBuilder",
				"expertTitle": "工作台搭建师", "type": "send_message", "characterCount": 12,
				"expertType": "agent", "extVersion": "2.2.8",
			})
		case "Sequential_Tasks_4":
			out = append(out, map[string]any{
				"eventCode": "automated_task_create_suc", "mode": "CLOUD",
				"name": "每日任务提醒", "source": "manually", "skills": "",
				"skillCount": 0, "scheduleType": "daily",
			})
		case "Sequential_Tasks_5":
			out = append(out, map[string]any{
				"eventCode": "chat_request_send", "mode": "chat", "inputLength": 12,
				"isPlan": false, "isAutoExecuteTerminal": false, "isAutoModify": false,
				"codebaseEnable": false, "maxToken": 0, "maxSteps": 500, "temperature": 0,
				"maxRetries": 0, "mentionContexts": []any{}, "knowledgeId": []any{}, "knowledgeName": []any{},
				"codebaseId": "", "mentionContextCount": 0, "command": "",
				"requestId": rid, "traceId": rid, "rootRequestId": rid,
				"parentConversationId": cid, "conversationId": cid,
				"messageId": fmt.Sprintf("msg-%d-%d", nowMs, i), "agentName": "mp", "agentType": "main",
				"codebuddy.session_id": cid, "codebuddy.conversation_request_id": rid,
				"requestModelId": "glm-5.2", "requestModelName": "GLM-5.2",
			})
		}
	}
	return out
}

func shortUID(uid string) string {
	if len(uid) <= 8 {
		return uid
	}
	return uid[:8]
}

func short16(uid string) string {
	if uid == "" {
		return "guest"
	}
	if len(uid) <= 16 {
		return uid
	}
	return uid[:16]
}

func defaultStr(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func floatAny(v any) float64 {
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	}
	return 0
}

func intAny(v any) int {
	return int(floatAny(v))
}

func sliceMaps(v any) []map[string]any {
	switch s := v.(type) {
	case []map[string]any:
		return s
	case []any:
		out := make([]map[string]any, 0, len(s))
		for _, item := range s {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func sliceStrings(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			out = append(out, strAny(item))
		}
		return out
	}
	return nil
}


// SetCheckinDelays overrides inter-account stagger and transient retry delays (for tests).
func (r *Runner) SetCheckinDelays(interMin, interMax, retryMin, retryMax time.Duration) {
	r.checkinDelayOverride = true
	r.checkinDelayMin = interMin
	r.checkinDelayMax = interMax
	r.checkinRetryMin = retryMin
	r.checkinRetryMax = retryMax
}

func (r *Runner) checkinDelayRange() (time.Duration, time.Duration) {
	if r.checkinDelayOverride {
		return r.checkinDelayMin, r.checkinDelayMax
	}
	dMin, dMax := 3.0, 8.0
	if r.billing != nil {
		st := r.billing.Settings()
		if st != nil {
			dMin = st.CheckinDelayMinSec
			dMax = st.CheckinDelayMaxSec
		}
	}
	if dMax < dMin {
		dMax = dMin
	}
	return time.Duration(dMin * float64(time.Second)), time.Duration(dMax * float64(time.Second))
}

func (r *Runner) checkinRetryRange() (time.Duration, time.Duration) {
	if r.checkinDelayOverride {
		return r.checkinRetryMin, r.checkinRetryMax
	}
	return 5 * time.Second, 10 * time.Second
}

func cryptoRandUint64() uint64 {
	var b [8]byte
	_, _ = crand.Read(b[:])
	return binary.LittleEndian.Uint64(b[:])
}

func shuffleAccounts(list []*account.Account) {
	for i := len(list) - 1; i > 0; i-- {
		j := int(cryptoRandUint64() % uint64(i+1))
		list[i], list[j] = list[j], list[i]
	}
}

func randDurationBetween(minD, maxD time.Duration) time.Duration {
	if maxD <= 0 {
		return 0
	}
	if minD < 0 {
		minD = 0
	}
	if maxD <= minD {
		return minD
	}
	span := uint64(maxD - minD)
	return minD + time.Duration(cryptoRandUint64()%(span+1))
}

func isTransientCheckinFailure(status int, payload map[string]any, rawBytes []byte, err error) bool {
	if status == http.StatusTooManyRequests || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout {
		return true
	}
	var text string
	if err != nil {
		text = err.Error()
	} else if payload != nil {
		text = strAny(payload["msg"])
	} else if len(rawBytes) > 0 {
		text = string(rawBytes)
	}
	low := strings.ToLower(text)
	for _, hint := range []string{"请求处理中", "处理中", "稍后重试", "稍后再试", "系统繁忙", "temporary failure", "http 429", "timeout", "超时", "deadline exceeded"} {
		if strings.Contains(low, hint) {
			return true
		}
	}
	return false
}
