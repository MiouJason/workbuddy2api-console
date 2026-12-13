package billing

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/protocol"
	"workbuddy2api-go/internal/upstream"
)

const (
	ProfilePath              = "/console/account"
	ResourceSummaryPath      = "/billing/meter/get-user-resource-summary"
	ResourceFreePackagesPath = "/billing/meter/get-user-resource-free-packages"
	ResourcePaidPackagesPath = "/billing/meter/get-user-resource-paid-packages"
	GetResourcePath          = "/v2/billing/meter/get-user-resource"
	CheckinStatusPath        = "/v2/billing/meter/checkin-activity-status"
	EnterpriseUsagePath      = "/billing/meter/get-enterprise-user-usage"
	EnterpriseUsagePathV2    = "/v2/billing/meter/get-enterprise-user-usage"
	CheckinPath              = "/v2/billing/meter/daily-checkin"

	DefaultTestModel     = "deepseek-v4.1-flash"
	ExpirySentinelDays   = 730
	TierTTLSeconds       = 24 * 3600.0
	maxBillingBodyBytes  = 4 * 1024 * 1024
	defaultHTTPTimeout   = 15 * time.Second
	fallbackHTTPTimeout  = 30 * time.Second
	probeTestHTTPTimeout = 30 * time.Second
)

var (
	ErrAccountNotFound = errors.New("account not found")
	ErrPoolUnavailable = errors.New("account pool unavailable")
)

// SettingsProvider returns the current runtime gateway settings snapshot.
type SettingsProvider func() *config.Settings

// Client handles billing, profile sync, account probing, and OAuth device logins
// with strict per-account transport isolation through upstream.ClientPool.
type Client struct {
	clients     *upstream.ClientPool
	pool        *account.Pool
	settingsFn  SettingsProvider
	accountsDir string

	billingBaseFn func(realm string) string
	chatBaseFn    func(realm, product string) (string, string)
	webOriginFn   func(realm string) string
	nowFunc       func() time.Time

	creditsMu sync.Mutex
	acctLocks map[string]*sync.Mutex

	fileLocksMu sync.Mutex
	fileLocks   map[string]*sync.Mutex
	fileMu      sync.Mutex

	loginMu       sync.Mutex
	logins        map[string]*loginSession
	reservedSlots map[string]bool
	onAccountAdd  func(ctx context.Context, uid, realm string)
}

// NewClient constructs a billing Client backed by an isolated upstream.ClientPool.
func NewClient(clients *upstream.ClientPool, pool *account.Pool, settingsFn SettingsProvider, accountsDir string) *Client {
	if clients == nil {
		clients = upstream.NewClientPool()
	}
	if settingsFn == nil {
		settingsFn = func() *config.Settings { return &config.Settings{} }
	}
	return &Client{
		clients:       clients,
		pool:          pool,
		settingsFn:    settingsFn,
		accountsDir:   accountsDir,
		acctLocks:     make(map[string]*sync.Mutex),
		fileLocks:     make(map[string]*sync.Mutex),
		logins:        make(map[string]*loginSession),
		reservedSlots: make(map[string]bool),
		nowFunc:       time.Now,
	}
}

// SetEndpointOverrides overrides upstream base URL resolvers (used in tests or custom relays).
func (c *Client) SetEndpointOverrides(
	billingBaseFn func(realm string) string,
	chatBaseFn func(realm, product string) (string, string),
	webOriginFn func(realm string) string,
) {
	c.billingBaseFn = billingBaseFn
	c.chatBaseFn = chatBaseFn
	c.webOriginFn = webOriginFn
}

// SetOnAccountAdd registers an optional callback invoked after a new OAuth account is persisted.
func (c *Client) SetOnAccountAdd(fn func(ctx context.Context, uid, realm string)) {
	c.loginMu.Lock()
	c.onAccountAdd = fn
	c.loginMu.Unlock()
}

// AccountsDir returns the configured accounts directory.
func (c *Client) AccountsDir() string {
	return c.accountsDir
}

// Settings returns the current settings snapshot (never nil).
func (c *Client) Settings() *config.Settings {
	if c.settingsFn != nil {
		if s := c.settingsFn(); s != nil {
			return s
		}
	}
	return &config.Settings{}
}

// BillingBaseURL returns the billing upstream base URL for realm.
func (c *Client) BillingBaseURL(realm string) string {
	r := normalizeRealm(realm)
	if c.billingBaseFn != nil {
		if u := strings.TrimRight(strings.TrimSpace(c.billingBaseFn(r)), "/"); u != "" {
			return u
		}
	}
	if r == "cn" {
		return BillingBaseCN
	}
	return BillingBaseIntl
}

// ChatBaseURL returns (baseURL, defaultDomain) for realm and product.
func (c *Client) ChatBaseURL(realm, product string) (string, string) {
	r := normalizeRealm(realm)
	if c.chatBaseFn != nil {
		base, dom := c.chatBaseFn(r, product)
		if base != "" {
			return strings.TrimRight(base, "/"), dom
		}
	}
	return identity.EndpointFor(r, product)
}

// WebOriginURL returns the web-console origin for realm.
func (c *Client) WebOriginURL(realm string) string {
	r := normalizeRealm(realm)
	if c.webOriginFn != nil {
		if u := strings.TrimRight(strings.TrimSpace(c.webOriginFn(r)), "/"); u != "" {
			return u
		}
	}
	if r == "cn" {
		return WebOriginCN
	}
	return WebOriginIntl
}

func (c *Client) now() time.Time {
	if c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

func (c *Client) lockForUID(uid string) *sync.Mutex {
	c.creditsMu.Lock()
	m := c.acctLocks[uid]
	if m == nil {
		m = &sync.Mutex{}
		c.acctLocks[uid] = m
	}
	c.creditsMu.Unlock()
	return m
}

// RefreshAccountToken executes pool.RefreshToken through upstream.ClientPool so
// even token refreshes never share TCP/TLS connections across accounts.
func (c *Client) RefreshAccountToken(ctx context.Context, uid string) (bool, error) {
	if c.pool == nil {
		return false, ErrPoolUnavailable
	}
	settings := c.Settings()
	accRealm := "intl"
	if acc := c.pool.Get(uid); acc != nil {
		accRealm = normalizeRealm(acc.RealmValue())
	}
	overrideUA := identity.RealmBillingUA(accRealm, settings.IdentityVersions)
	return c.pool.RefreshToken(ctx, uid, func(req *http.Request, proxyURL string) (*http.Response, error) {
		var bodyBytes []byte
		if req.Body != nil {
			var err error
			bodyBytes, err = io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
		}
		exact := make([]upstream.HeaderPair, 0, len(req.Header))
		for k, vals := range req.Header {
			if strings.EqualFold(k, "User-Agent") && overrideUA != "" {
				exact = append(exact, upstream.HeaderPair{Key: k, Value: overrideUA})
				continue
			}
			for _, v := range vals {
				exact = append(exact, upstream.HeaderPair{Key: k, Value: v})
			}
		}
		return c.clients.Do(req.Context(), uid, proxyURL, req.Method, req.URL.String(), bodyBytes, exact, fallbackHTTPTimeout)
	})
}

// DoJSON executes a JSON request through the per-account upstream.ClientPool and
// decodes the response body as a JSON object.
func (c *Client) DoJSON(
	ctx context.Context,
	accountUID string,
	proxyURL string,
	method string,
	rawURL string,
	body []byte,
	headers []upstream.HeaderPair,
	timeout time.Duration,
) (int, map[string]any, []byte, error) {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	resp, err := c.clients.Do(ctx, accountUID, proxyURL, method, rawURL, body, headers, timeout)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()

	rawBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBillingBodyBytes))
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

// FetchCredits refreshes an account's credit balance via the appropriate billing
// endpoint (CN detailed, enterprise/static API key, or intl fallback) and
// atomically persists the updated `credits` snapshot into accounts/<uid>.json.
func (c *Client) FetchCredits(ctx context.Context, uid string) (map[string]any, error) {
	if c.pool == nil {
		return nil, ErrPoolUnavailable
	}
	acc := c.pool.Get(uid)
	if acc == nil {
		return nil, ErrAccountNotFound
	}

	mu := c.lockForUID(uid)
	mu.Lock()
	defer mu.Unlock()

	snap := acc.Snapshot()
	var credits map[string]any
	var tier map[string]any
	var err error

	if snap.IsAPIKey {
		credits, err = c.fetchCreditsEnterprise(ctx, snap)
	} else if snap.Realm == "cn" {
		credits, tier, err = c.fetchCreditsCNDetailed(ctx, snap)
		if err == nil && floatFromAny(credits["size"]) == 0 && snap.EnterpriseID != "" {
			if entCredits, entErr := c.fetchCreditsEnterprise(ctx, snap); entErr == nil {
				credits = entCredits
				tier = nil
			}
		} else if err != nil {
			if !isAuthError(err) {
				if snap.EnterpriseID != "" {
					if entCredits, entErr := c.fetchCreditsEnterprise(ctx, snap); entErr == nil {
						credits, err = entCredits, nil
						tier = nil
					}
				}
				if err != nil {
					credits, err = c.fetchCreditsFallback(ctx, snap)
				}
			}
		}
	} else {
		credits, err = c.fetchCreditsFallback(ctx, snap)
		if err == nil && !snap.IsAPIKey && snap.EnterpriseID == "" {
			if fetchedTier := c.maybeRefreshTier(ctx, snap); fetchedTier != nil {
				tier = fetchedTier
				if paid, ok := fetchedTier["paid"].(bool); ok {
					credits["is_paid_user"] = paid
				}
			}
		}
	}

	if err != nil {
		return nil, err
	}

	// Update in-memory credits immediately so GET /accounts reflects it right away.
	acc.UpdateCreditsSnapshot(credits)

	if c.accountsDir != "" {
		if persistErr := c.PatchAccountFile(uid, func(raw map[string]any) {
			raw["credits"] = credits
			if tier != nil {
				raw["tier"] = tier
			}
		}); persistErr != nil {
			return credits, persistErr
		}
	}

	return credits, nil
}

func (c *Client) fetchCreditsCNDetailed(ctx context.Context, snap account.AccountSnapshot) (map[string]any, map[string]any, error) {
	settings := c.Settings()
	hdrs := SetHeader(BuildBillingHeaders(snap, settings.DeviceToken, settings.IdentityVersions), "X-Client-Platform", "web")
	baseBilling := c.BillingBaseURL(snap.Realm)
	summaryURL := baseBilling + ResourceSummaryPath

	status, sRes, rawBytes, err := c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, summaryURL, []byte("{}"), hdrs, 9*time.Second)
	if err == nil && status == http.StatusUnauthorized {
		if ok, _ := c.RefreshAccountToken(ctx, snap.UID); ok {
			if acc := c.pool.Get(snap.UID); acc != nil {
				snap = acc.Snapshot()
				hdrs = SetHeader(BuildBillingHeaders(snap, settings.DeviceToken, settings.IdentityVersions), "X-Client-Platform", "web")
				status, sRes, rawBytes, err = c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, summaryURL, []byte("{}"), hdrs, 9*time.Second)
			}
		}
	}
	if err != nil {
		return nil, nil, err
	}
	if status == http.StatusUnauthorized {
		return nil, nil, fmt.Errorf("HTTP 401 Unauthorized: 登录已过期，请重新登录")
	}
	if status < 200 || status >= 300 {
		return nil, nil, fmt.Errorf("HTTP %d: %s", status, truncateString(string(rawBytes), 200))
	}
	if intFromAny(sRes["code"]) != 0 {
		msg := strFromAny(sRes["msg"])
		if msg == "" {
			msg = fmt.Sprintf("code %v", sRes["code"])
		}
		return nil, nil, errors.New(msg)
	}

	sData, _ := sRes["data"].(map[string]any)
	var tier map[string]any
	if snap.EnterpriseID == "" {
		tier = tierFromSummary(sData, c.now())
	}
	paidFlag := boolFromAny(sData["IsPaidUser"])
	if tier != nil {
		if p, ok := tier["paid"].(bool); ok {
			paidFlag = p
		}
	}

	summaryPkgs := sliceOfMaps(sData["Packages"])
	pkgCodes := make([]string, 0, len(summaryPkgs))
	for _, p := range summaryPkgs {
		if code := strFromAny(p["PackageCode"]); code != "" {
			pkgCodes = append(pkgCodes, code)
		}
	}

	var freeAccs []map[string]any
	var paidAccs []map[string]any
	var checkinInfo map[string]any

	// Run independent detail sub-requests concurrently over the account's own
	// isolated proxy/uTLS transport — cuts per-account latency by ~60% (from 4
	// serial RTTs down to 2 RTTs), and skips paid-packages lookup on non-paid accounts.
	var subWG sync.WaitGroup
	if len(pkgCodes) > 0 {
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			body, _ := json.Marshal(map[string]any{
				"PackageCodes": pkgCodes,
				"PageNumber":   1,
				"PageSize":     200,
				"Status":       []int{0},
			})
			if st, fRes, _, fErr := c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, baseBilling+ResourceFreePackagesPath, body, hdrs, 8*time.Second); fErr == nil && st >= 200 && st < 300 {
				if data, ok := fRes["data"].(map[string]any); ok {
					freeAccs = sliceOfMaps(data["Accounts"])
				}
			}
		}()
		if paidFlag {
			subWG.Add(1)
			go func() {
				defer subWG.Done()
				body, _ := json.Marshal(map[string]any{
					"PackageCodes":  pkgCodes,
					"PageNumber":    1,
					"PageSize":      200,
					"Status":        []int{0, 3},
					"NeedRenewInfo": true,
				})
				if st, pRes, _, pErr := c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, baseBilling+ResourcePaidPackagesPath, body, hdrs, 8*time.Second); pErr == nil && st >= 200 && st < 300 {
					if data, ok := pRes["data"].(map[string]any); ok {
						paidAccs = sliceOfMaps(data["Accounts"])
					}
				}
			}()
		}
	}

	subWG.Add(1)
	go func() {
		defer subWG.Done()
		chatBase, _ := c.ChatBaseURL(snap.Realm, snap.Product)
		if st, cRes, _, cErr := c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, chatBase+CheckinStatusPath, []byte("{}"), hdrs, 6*time.Second); cErr == nil && st >= 200 && st < 300 {
			if cData, ok := cRes["data"].(map[string]any); ok && len(cData) > 0 {
				active := true
				if v, exists := cData["active"]; exists {
					active = boolFromAny(v)
				}
				checkinInfo = map[string]any{
					"today_checked_in": boolFromAny(cData["today_checked_in"]),
					"streak_days":      intFromAny(cData["streak_days"]),
					"daily_credit":     floatFromAny(cData["daily_credit"]),
					"today_credit":     floatFromAny(cData["today_credit"]),
					"active":           active,
				}
			}
		}
	}()
	subWG.Wait()

	now := c.now()
	seenIDs := make(map[string]bool)
	packages := make([]map[string]any, 0, len(freeAccs)+len(paidAccs))
	for _, rawAcc := range append(freeAccs, paidAccs...) {
		accID := strFromAny(rawAcc["AccountId"])
		if accID != "" {
			if seenIDs[accID] {
				continue
			}
			seenIDs[accID] = true
		}
		packages = append(packages, parsePackageAccount(rawAcc, now))
	}

	totRemain, totUsed, totSize := sumPackages(packages)
	if len(packages) == 0 && len(summaryPkgs) > 0 {
		for _, sp := range summaryPkgs {
			totSize += floatFromAny(sp["CycleTotalCapacity"])
			totRemain += floatFromAny(sp["CycleRemainCapacity"])
			totUsed += floatFromAny(sp["CycleUsedCapacity"])
		}
		totRemain = round2(totRemain)
		totUsed = round2(totUsed)
		totSize = round2(totSize)
	}

	sortPackages(packages)
	earliest := earliestExpiringPackage(packages)

	credits := buildCreditsObject(totRemain, totUsed, totSize, paidFlag, false, checkinInfo, earliest, packages, now)
	return credits, tier, nil
}

func (c *Client) fetchCreditsFallback(ctx context.Context, snap account.AccountSnapshot) (map[string]any, error) {
	settings := c.Settings()
	now := c.now()
	bodyMap := map[string]any{
		"PageNumber":               1,
		"PageSize":                 100,
		"ProductCode":              "p_tcaca",
		"Status":                   []int{0, 3},
		"PackageEndTimeRangeBegin": now.Format("2006-01-02 15:04:05"),
		"PackageEndTimeRangeEnd":   "2036-01-01 00:00:00",
	}
	bodyBytes, _ := json.Marshal(bodyMap)
	reqURL := c.BillingBaseURL(snap.Realm) + GetResourcePath
	hdrs := BuildBillingHeaders(snap, settings.DeviceToken, settings.IdentityVersions)

	status, res, rawBytes, err := c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, reqURL, bodyBytes, hdrs, fallbackHTTPTimeout)
	if err == nil && status == http.StatusUnauthorized {
		if ok, _ := c.RefreshAccountToken(ctx, snap.UID); ok {
			if acc := c.pool.Get(snap.UID); acc != nil {
				snap = acc.Snapshot()
				hdrs = BuildBillingHeaders(snap, settings.DeviceToken, settings.IdentityVersions)
				status, res, rawBytes, err = c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, reqURL, bodyBytes, hdrs, fallbackHTTPTimeout)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized {
		return nil, fmt.Errorf("HTTP 401 Unauthorized: 登录已过期，请重新登录")
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", status, truncateString(string(rawBytes), 200))
	}

	var accounts []map[string]any
	if data, ok := res["data"].(map[string]any); ok {
		if respObj, ok := data["Response"].(map[string]any); ok {
			if inner, ok := respObj["Data"].(map[string]any); ok {
				accounts = sliceOfMaps(inner["Accounts"])
			}
		}
	}

	packages := make([]map[string]any, 0, len(accounts))
	for _, a := range accounts {
		packages = append(packages, parsePackageAccount(a, now))
	}
	totRemain, totUsed, totSize := sumPackages(packages)
	sortPackages(packages)
	earliest := earliestExpiringPackage(packages)

	var prevCheckin any
	paid := false
	if rawDoc, _, readErr := c.ReadAccountFile(snap.UID); readErr == nil && rawDoc != nil {
		if prevCredits, ok := rawDoc["credits"].(map[string]any); ok {
			prevCheckin = prevCredits["checkin"]
		}
		if tierObj, ok := rawDoc["tier"].(map[string]any); ok {
			paid = boolFromAny(tierObj["paid"])
		}
	}

	return buildCreditsObject(totRemain, totUsed, totSize, paid, false, prevCheckin, earliest, packages, now), nil
}

func (c *Client) fetchCreditsEnterprise(ctx context.Context, snap account.AccountSnapshot) (map[string]any, error) {
	settings := c.Settings()
	path := EnterpriseUsagePath
	if snap.IsAPIKey {
		path = EnterpriseUsagePathV2
	}
	reqURL := c.BillingBaseURL(snap.Realm) + path
	hdrs := SetHeader(BuildBillingHeaders(snap, settings.DeviceToken, settings.IdentityVersions), "X-Client-Platform", "web")

	status, res, rawBytes, err := c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, reqURL, []byte("{}"), hdrs, defaultHTTPTimeout)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", status, truncateString(string(rawBytes), 200))
	}
	if codeVal, hasCode := res["code"]; hasCode && intFromAny(codeVal) != 0 {
		return nil, fmt.Errorf("code %v: %s", codeVal, strFromAny(res["msg"]))
	}

	data, _ := res["data"].(map[string]any)
	used := round2(floatFromAny(data["credit"]))
	size := round2(floatFromAny(data["limitNum"]))
	remain := 0.0
	if size > 0 {
		remain = round2(math.Max(0, size-used))
	}
	cycleStart := strFromAny(data["cycleStartTime"])
	cycleEnd := strFromAny(data["cycleEndTime"])
	if cycleEnd == "" {
		cycleEnd = strFromAny(data["cycleResetTime"])
	}

	pkgName := "企业周期额度"
	if size > 0 {
		pkgName = "企业额度"
	}
	var packages []map[string]any
	if size > 0 {
		packages = []map[string]any{{
			"name":             pkgName,
			"package_code":     "enterprise",
			"product_name":     "",
			"sub_product_name": "",
			"grant_reason":     "企业空间发放",
			"resource_id":      "",
			"deal_name":        "",
			"create_time":      cycleStart,
			"remain":           remain,
			"used":             used,
			"size":             size,
			"unit":             "credits",
			"in_usage":         used > 0,
			"auto_renew":       true,
			"cycle_start_time": cycleStart,
			"cycle_end_time":   cycleEnd,
			"expire_time":      "",
			"no_expiry":        true,
			"days_left":        nil,
			"is_expired":       false,
			"status":           0,
		}}
	} else {
		packages = []map[string]any{}
	}

	return buildCreditsObject(remain, used, size, true, true, nil, nil, packages, c.now()), nil
}

func (c *Client) maybeRefreshTier(ctx context.Context, snap account.AccountSnapshot) map[string]any {
	now := c.now()
	if rawDoc, _, err := c.ReadAccountFile(snap.UID); err == nil && rawDoc != nil {
		if tierObj, ok := rawDoc["tier"].(map[string]any); ok {
			checkedAt := floatFromAny(tierObj["checked_at"])
			if _, hasPaid := tierObj["paid"]; hasPaid && checkedAt > 0 && float64(now.Unix())-checkedAt < TierTTLSeconds {
				return nil
			}
		}
	}
	settings := c.Settings()
	hdrs := SetHeader(BuildBillingHeaders(snap, settings.DeviceToken, settings.IdentityVersions), "X-Client-Platform", "web")
	reqURL := c.BillingBaseURL(snap.Realm) + ResourceSummaryPath
	status, res, _, err := c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodPost, reqURL, []byte("{}"), hdrs, defaultHTTPTimeout)
	if err != nil || status < 200 || status >= 300 || intFromAny(res["code"]) != 0 {
		return nil
	}
	data, _ := res["data"].(map[string]any)
	return tierFromSummary(data, now)
}

// FetchCreditsDetail returns detailed credits breakdown for uid (refreshing from
// upstream if no cached packages exist yet), matching GET/POST /accounts/credits/detail.
func (c *Client) FetchCreditsDetail(ctx context.Context, uid string) (map[string]any, error) {
	return c.FetchCreditsDetailRefresh(ctx, uid, false)
}

// FetchCreditsDetailRefresh returns detailed credits for uid, forcing an upstream
// refresh when forceRefresh is true or cached packages are missing.
func (c *Client) FetchCreditsDetailRefresh(ctx context.Context, uid string, forceRefresh bool) (map[string]any, error) {
	if c.pool == nil {
		return nil, ErrPoolUnavailable
	}
	var acc *account.Account
	if strings.TrimSpace(uid) != "" {
		acc = c.pool.Get(uid)
	} else {
		all := c.pool.ListSnapshot()
		if len(all) > 0 {
			acc = all[0]
		}
	}
	if acc == nil {
		return nil, ErrAccountNotFound
	}
	snap := acc.Snapshot()
	rawDoc, _, _ := c.ReadAccountFile(snap.UID)
	nickname := strFromAny(rawDoc["nickname"])
	credits, _ := rawDoc["credits"].(map[string]any)

	needsRefresh := forceRefresh || credits == nil
	if !needsRefresh {
		if pkgs, ok := credits["packages"].([]any); !ok || len(pkgs) == 0 {
			if pkgsMaps, ok2 := credits["packages"].([]map[string]any); !ok2 || len(pkgsMaps) == 0 {
				needsRefresh = true
			}
		}
	}

	if needsRefresh {
		fetched, err := c.FetchCredits(ctx, snap.UID)
		if err != nil {
			return map[string]any{
				"ok":       false,
				"uid":      snap.UID,
				"nickname": nickname,
				"realm":    snap.Realm,
				"credits":  credits,
				"error":    err.Error(),
			}, err
		}
		credits = fetched
	}

	return map[string]any{
		"ok":       true,
		"uid":      snap.UID,
		"nickname": nickname,
		"realm":    snap.Realm,
		"credits":  credits,
	}, nil
}

// FetchCreditsGrants flattens cached credit packages across uid (or all accounts
// in the pool when uid == "") into the `/accounts/credits/grants` response shape.
// Matches wb_proxy.credit_grants() without issuing any upstream requests.
func (c *Client) FetchCreditsGrants(ctx context.Context, uid string) (map[string]any, error) {
	_ = ctx
	if c.pool == nil {
		return nil, ErrPoolUnavailable
	}
	now := c.now()
	nowEpoch := float64(now.UnixNano()) / 1e9

	var targets []*account.Account
	if strings.TrimSpace(uid) != "" {
		acc := c.pool.Get(uid)
		if acc == nil {
			return nil, ErrAccountNotFound
		}
		targets = []*account.Account{acc}
	} else {
		targets = c.pool.ListSnapshot()
	}

	rows := make([]map[string]any, 0)
	var fetched float64
	acctSet := make(map[string]bool)
	var sumSize, sumRemain, sumUsed float64

	for _, acc := range targets {
		snap := acc.Snapshot()
		rawDoc, _, err := c.ReadAccountFile(snap.UID)
		if err != nil || rawDoc == nil {
			continue
		}
		credits, _ := rawDoc["credits"].(map[string]any)
		if credits == nil {
			continue
		}
		if upd := floatFromAny(credits["updated_at"]); upd > fetched {
			fetched = upd
		}
		nickname := strFromAny(rawDoc["nickname"])
		if nickname == "" {
			nickname = shortUID(snap.UID)
		}
		for _, pkg := range sliceOfMaps(credits["packages"]) {
			size := floatFromAny(pkg["size"])
			remain := floatFromAny(pkg["remain"])
			used := floatFromAny(pkg["used"])
			expireISO := strFromAny(pkg["expire_time"])
			if expireISO == "" {
				expireISO = strFromAny(pkg["cycle_end_time"])
			}
			createISO := strFromAny(pkg["create_time"])
			createAt := parseStampEpoch(createISO)
			expireAt := parseStampEpoch(expireISO)
			name := strFromAny(pkg["name"])
			if name == "" {
				name = strFromAny(pkg["package_code"])
			}
			if name == "" {
				name = "Package"
			}
			product := strFromAny(pkg["sub_product_name"])
			if product == "" {
				product = strFromAny(pkg["product_name"])
			}
			unit := strFromAny(pkg["unit"])
			if unit == "" {
				unit = "credit"
			}
			rows = append(rows, map[string]any{
				"uid":          snap.UID,
				"nickname":     nickname,
				"realm":        snap.Realm,
				"name":         name,
				"product":      product,
				"grant_reason": strFromAny(pkg["grant_reason"]),
				"size":         size,
				"remain":       remain,
				"used":         used,
				"unit":         unit,
				"create_at":    createAt,
				"create_iso":   createISO,
				"expire_at":    expireAt,
				"expire_iso":   expireISO,
				"no_expiry":    boolFromAny(pkg["no_expiry"]),
				"days_left":    pkg["days_left"],
				"status":       grantStatus(pkg, nowEpoch),
				"action":       nil,
			})
			sumSize += size
			sumRemain += remain
			sumUsed += used
			acctSet[snap.UID] = true
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		ci := floatFromAny(rows[i]["create_at"])
		cj := floatFromAny(rows[j]["create_at"])
		if ci != cj {
			return ci > cj
		}
		ni := strFromAny(rows[i]["nickname"])
		nj := strFromAny(rows[j]["nickname"])
		if ni != nj {
			return ni < nj
		}
		return strFromAny(rows[i]["name"]) < strFromAny(rows[j]["name"])
	})

	var fetchedAt any
	var fetchedISO any
	if fetched > 0 {
		fetchedAt = fetched
		fetchedISO = time.Unix(int64(fetched), 0).Format("2006-01-02 15:04:05")
	}

	return map[string]any{
		"ok":            true,
		"generated_at":  nowEpoch,
		"generated_iso": now.Format("2006-01-02 15:04:05"),
		"fetched_at":    fetchedAt,
		"fetched_iso":   fetchedISO,
		"rows":          rows,
		"summary": map[string]any{
			"count":    len(rows),
			"size":     round2(sumSize),
			"remain":   round2(sumRemain),
			"used":     round2(sumUsed),
			"accounts": len(acctSet),
		},
	}, nil
}

// SyncProfile fetches the web-console account profile (`GET /console/account`),
// parses ONLY uid and nickname (never phoneNumber or other PII), enforces the
// wrong-account uid guard, atomically persists nickname, and reloads the pool.
func (c *Client) SyncProfile(ctx context.Context, uid string) (string, error) {
	if c.pool == nil {
		return "", ErrPoolUnavailable
	}
	acc := c.pool.Get(uid)
	if acc == nil {
		return "", ErrAccountNotFound
	}
	snap := acc.Snapshot()
	reqURL := c.WebOriginURL(snap.Realm) + ProfilePath
	hdrs := BuildProfileHeaders(snap.AccessToken)

	status, data, rawBytes, err := c.DoJSON(ctx, snap.UID, snap.Proxy, http.MethodGet, reqURL, nil, hdrs, defaultHTTPTimeout)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("profile HTTP %d: %s", status, truncateString(string(rawBytes), 200))
	}
	if data == nil {
		return "", errors.New("profile response is not an object")
	}

	respUID := strings.TrimSpace(strFromAny(data["uid"]))
	if respUID != "" && snap.UID != "" && respUID != snap.UID {
		return "", errors.New("profile uid mismatch")
	}

	nickname := strings.TrimSpace(strFromAny(data["nickname"]))
	if nickname != "" && c.accountsDir != "" {
		if err := c.PatchAccountFile(snap.UID, func(raw map[string]any) {
			raw["nickname"] = nickname
		}); err != nil {
			return nickname, err
		}
		_ = c.pool.Reload()
	}
	return nickname, nil
}

// TestAccount sends a minimal real chat probe through upstream.ClientPool using
// identity.BuildChatHeaders, clearing account penalties on success and honoring
// 403/11140 restriction governance on failure.
func (c *Client) TestAccount(ctx context.Context, uid, model string) map[string]any {
	if c.pool == nil {
		return map[string]any{"ok": false, "uid": uid, "error": ErrPoolUnavailable.Error()}
	}
	acc := c.pool.Get(uid)
	if acc == nil {
		return map[string]any{"ok": false, "uid": uid, "error": ErrAccountNotFound.Error()}
	}
	snap := acc.Snapshot()
	if strings.TrimSpace(model) == "" {
		model = DefaultTestModel
	}
	rawDoc, _, _ := c.ReadAccountFile(snap.UID)
	nickname := strFromAny(rawDoc["nickname"])
	if nickname == "" {
		nickname = shortUID(snap.UID)
	}

	row := map[string]any{
		"uid":        snap.UID,
		"nickname":   nickname,
		"realm":      snap.Realm,
		"model":      model,
		"ok":         false,
		"elapsed_ms": int64(0),
		"status":     nil,
		"reply":      "",
		"error":      "",
		"network":    false,
	}

	settings := c.Settings()
	chatBase, defaultDomain := c.ChatBaseURL(snap.Realm, snap.Product)
	chatURL := chatBase + identity.ChatPath
	domain := snap.Domain
	if domain == "" {
		domain = defaultDomain
	}

	product := identity.NormalizeProduct(snap.Product)
	cliIdentity := product == identity.ProductCLI
	vscodeIdentity := product == identity.ProductVSCode

	testPayload := map[string]any{
		"model":    model,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"stream":   false,
	}
	probeBody, resolvedModel, _ := protocol.BuildUpstreamBody(testPayload, settings.ModelAliases, settings.PromptMode, settings.CustomPrompt)
	encoded, err := protocol.EncodeCompactJSON(probeBody, cliIdentity)
	if err != nil {
		row["error"] = err.Error()
		return row
	}
	gzipped := cliIdentity || vscodeIdentity
	if gzipped {
		encoded, err = identity.GzipBody(encoded)
		if err != nil {
			row["error"] = err.Error()
			return row
		}
	}

	idHeaders := identity.BuildChatHeaders(identity.ChatHeaderOpts{
		Product:      product,
		Realm:        snap.Realm,
		UID:          snap.UID,
		Token:        snap.AccessToken,
		Domain:       domain,
		EnterpriseID: snap.EnterpriseID,
		TenantID:     snap.EnterpriseID,
		Model:        resolvedModel,
		PrivateData:  settings.IdentityPrivateData,
		DeviceToken:  settings.DeviceToken,
		Versions:     settings.IdentityVersions,
		GzipBody:     gzipped,
	})
	hdrs := ConvertIdentityHeaders(idHeaders)

	start := time.Now()
	resp, err := c.clients.Do(ctx, snap.UID, snap.Proxy, http.MethodPost, chatURL, encoded, hdrs, probeTestHTTPTimeout)
	row["elapsed_ms"] = time.Since(start).Milliseconds()
	if err != nil {
		row["error"] = err.Error()
		row["network"] = true
		return row
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detailBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		detail := strings.TrimSpace(string(detailBytes))
		row["status"] = resp.StatusCode
		row["error"] = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateString(detail, 150))
		if resp.StatusCode == http.StatusForbidden && protocol.RestrictionIsAccountLevel(detail) {
			c.pool.NoteRestricted(snap.UID, detail, settings.RestrictionHoldSec)
			row["restricted"] = true
			return row
		}
		c.pool.NoteFailure(snap.UID, truncateString(detail, 200))
		return row
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var reply string
	if strings.Contains(ct, "application/json") && !strings.Contains(ct, "text/event-stream") {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBillingBodyBytes))
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			reply = extractReplyFromChat(obj)
		}
	} else {
		chatObj, streamRes := protocol.AggregateChatNonStream(ctx, resp.Body, resolvedModel, start, probeTestHTTPTimeout)
		if streamRes.UpstreamErr != nil {
			row["error"] = streamRes.UpstreamErr.Error()
			return row
		}
		reply = extractReplyFromChat(chatObj)
	}
	row["elapsed_ms"] = time.Since(start).Milliseconds()
	if reply == "" {
		reply = "OK"
	}
	if len([]rune(reply)) > 80 {
		r := []rune(reply)
		reply = string(r[:77]) + "..."
	}

	c.pool.NoteSuccess(snap.UID, resolvedModel)
	row["reply"] = reply
	row["ok"] = true
	return row
}

// ProbeAPIKeyAccount validates a static CodeBuddy API key (`ck_` / `pt_`)
// against the enterprise usage endpoint via upstream.ClientPool before
// persisting it atomically to accounts/<uid>.json and reloading the pool.
func (c *Client) ProbeAPIKeyAccount(ctx context.Context, apiKey, realm, note, proxySlot string) (*account.Account, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return nil, errors.New("apiKey is required")
	}
	if !isAPIKeyToken(key) {
		return nil, errors.New("static API key must start with ck_ or pt_")
	}
	derived := deriveAPIKeyID(key)
	if derived == "" {
		return nil, errors.New("cannot derive uid from api key")
	}
	uid := "apikey-" + derived
	effRealm := "cn"
	if strings.TrimSpace(realm) != "" {
		effRealm = normalizeRealm(realm)
	}
	settings := c.Settings()
	proxyURL := settings.ResolveProxy(proxySlot, "")

	probeSnap := account.AccountSnapshot{
		UID:         uid,
		Realm:       effRealm,
		Product:     identity.ProductDesktop,
		Domain:      "copilot.tencent.com",
		AccessToken: key,
		ProxySlot:   strings.TrimSpace(proxySlot),
		Proxy:       proxyURL,
		IsAPIKey:    true,
	}
	hdrs := BuildBillingHeaders(probeSnap, settings.DeviceToken, settings.IdentityVersions)
	reqURL := c.BillingBaseURL(effRealm) + EnterpriseUsagePathV2

	status, res, rawBytes, err := c.DoJSON(ctx, uid, proxyURL, http.MethodPost, reqURL, []byte("{}"), hdrs, defaultHTTPTimeout)
	if err != nil {
		return nil, fmt.Errorf("api key probe failed: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("api key probe rejected (HTTP %d): %s", status, truncateString(string(rawBytes), 200))
	}
	if res == nil || intFromAny(res["code"]) != 0 {
		return nil, fmt.Errorf("api key probe rejected (code %v): %s", res["code"], strFromAny(res["msg"]))
	}

	doc := map[string]any{
		"uid":          uid,
		"nickname":     shortUID(uid),
		"realm":        effRealm,
		"platform":     "CLI",
		"product":      identity.ProductDesktop,
		"domain":       "copilot.tencent.com",
		"accessToken":  key,
		"apiKey":       true,
		"source":       "api-key",
		"enabled":        true,
		"tasksEnabled":   false,
		"maxConcurrency": account.DefaultMaxConcurrency,
		"note":           truncateString(strings.TrimSpace(note), 200),
		"proxySlot":    strings.TrimSpace(proxySlot),
	}

	if c.accountsDir != "" {
		if _, err := c.SaveNewAccountFile(uid, doc); err != nil {
			return nil, fmt.Errorf("persist api key account: %w", err)
		}
	}
	if c.pool != nil {
		if err := c.pool.Reload(); err != nil {
			return nil, fmt.Errorf("reload account pool: %w", err)
		}
		if acc := c.pool.Get(uid); acc != nil {
			return acc, nil
		}
	}
	return &account.Account{
		UID:         uid,
		Realm:       effRealm,
		Enabled:     true,
		AccessToken: key,
		APIKeyFlag:  true,
		Source:      "api-key",
		Note:        truncateString(strings.TrimSpace(note), 200),
		ProxySlot:   strings.TrimSpace(proxySlot),
		Proxy:       proxyURL,
	}, nil
}

// --- Atomic disk persistence helpers (preserve unknown fields, safe alongside Pool.Reload) ---

var atomicTmpSeq atomic.Uint64

// ReadAccountFile reads the JSON document for uid from accountsDir.
func (c *Client) ReadAccountFile(uid string) (map[string]any, string, error) {
	if c.accountsDir == "" || strings.TrimSpace(uid) == "" {
		return nil, "", os.ErrNotExist
	}
	c.fileMu.Lock()
	defer c.fileMu.Unlock()
	return readAccountFileUnlocked(c.accountsDir, uid)
}

func (c *Client) fileLockForUID(uid string) *sync.Mutex {
	c.fileLocksMu.Lock()
	defer c.fileLocksMu.Unlock()
	if c.fileLocks == nil {
		c.fileLocks = make(map[string]*sync.Mutex)
	}
	mu := c.fileLocks[uid]
	if mu == nil {
		mu = &sync.Mutex{}
		c.fileLocks[uid] = mu
	}
	return mu
}

// PatchAccountFile reads accounts/<uid>.json preserving all unknown fields,
// applies patch in-place, and writes back atomically via temp file + rename.
// Uses a per-UID mutex so concurrent batch operations across distinct accounts
// never serialize behind one global disk lock.
func (c *Client) PatchAccountFile(uid string, patch func(raw map[string]any)) error {
	if c.accountsDir == "" || strings.TrimSpace(uid) == "" {
		return nil
	}
	fmu := c.fileLockForUID(uid)
	fmu.Lock()
	defer fmu.Unlock()

	raw, path, err := readAccountFileUnlocked(c.accountsDir, uid)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		raw = make(map[string]any)
		path, err = safeAccountPath(c.accountsDir, uid)
		if err != nil {
			return err
		}
	}
	if raw == nil {
		raw = make(map[string]any)
	}
	patch(raw)
	return writeJSONAtomic(path, raw)
}

// SaveNewAccountFile merges doc onto any existing file for uid (preserving
// existing fields not overwritten by doc) and writes atomically to accounts/<uid>.json.
func (c *Client) SaveNewAccountFile(uid string, doc map[string]any) (string, error) {
	if c.accountsDir == "" {
		return "", errors.New("accounts directory not configured")
	}
	c.fileMu.Lock()
	defer c.fileMu.Unlock()

	existing, path, err := readAccountFileUnlocked(c.accountsDir, uid)
	if err != nil {
		existing = make(map[string]any)
		path, err = safeAccountPath(c.accountsDir, uid)
		if err != nil {
			return "", err
		}
	}
	for k, v := range doc {
		existing[k] = v
	}
	if err := writeJSONAtomic(path, existing); err != nil {
		return "", err
	}
	return path, nil
}

func readAccountFileUnlocked(accountsDir, uid string) (map[string]any, string, error) {
	direct, err := safeAccountPath(accountsDir, uid)
	if err == nil {
		if raw, readErr := decodeJSONFile(direct); readErr == nil {
			if fileUID := strings.TrimSpace(strFromAny(raw["uid"])); fileUID == "" || fileUID == uid {
				return raw, direct, nil
			}
		}
	}
	entries, err := os.ReadDir(accountsDir)
	if err != nil {
		return nil, "", err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.Contains(entry.Name(), ".tmp") {
			continue
		}
		p := filepath.Join(accountsDir, entry.Name())
		raw, readErr := decodeJSONFile(p)
		if readErr != nil || raw == nil {
			continue
		}
		if strings.TrimSpace(strFromAny(raw["uid"])) == uid {
			return raw, p, nil
		}
	}
	return nil, "", os.ErrNotExist
}

func safeAccountPath(accountsDir, uid string) (string, error) {
	absDir, err := filepath.Abs(accountsDir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i := 0; i < len(uid); i++ {
		ch := uid[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	safe := strings.Trim(b.String(), "_ ")
	if safe == "" {
		safe = identity.GenerateRequestID()
	}
	full := filepath.Join(absDir, safe+".json")
	if !strings.HasPrefix(full, absDir+string(os.PathSeparator)) && full != absDir {
		return "", errors.New("invalid account path")
	}
	return full, nil
}

func decodeJSONFile(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return make(map[string]any), nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func writeJSONAtomic(path string, obj map[string]any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')

	mode := os.FileMode(0o600)
	if info, statErr := os.Stat(path); statErr == nil {
		mode = info.Mode().Perm()
	}
	tmpPath := fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), atomicTmpSeq.Add(1))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// --- Parsing & formatting helpers matching wb_accounts.py ---

func parsePackageAccount(acc map[string]any, now time.Time) map[string]any {
	pkgName := strFromAny(acc["PackageName"])
	if pkgName == "" {
		pkgName = "Package"
	}
	pkgCode := strFromAny(acc["PackageCode"])

	size := firstFloat(acc, "CycleCapacitySizePrecise", "CycleCapacitySize", "CapacitySizePrecise", "CapacitySize")
	remain := firstFloat(acc, "CycleCapacityRemainPrecise", "CycleCapacityRemain", "CapacityRemainPrecise", "CapacityRemain")
	used := firstFloat(acc, "CycleCapacityUsedPrecise", "CycleCapacityUsed", "CapacityUsedPrecise", "CapacityUsed")

	if size > 0 && used <= 0 && remain <= size {
		used = math.Max(0, size-remain)
	} else if size > 0 && remain <= 0 && used < size {
		remain = math.Max(0, size-used)
	}

	grantReason := ""
	for _, attr := range sliceOfMaps(acc["AccountAttributes"]) {
		if strFromAny(attr["Key"]) == "grantReason" {
			grantReason = strFromAny(attr["Value"])
			break
		}
	}

	createTime := ""
	if rawCreate := acc["CreateTime"]; rawCreate != nil && rawCreate != "" {
		if ts := floatFromAny(rawCreate); ts > 0 {
			if ts > 1e11 {
				ts /= 1000.0
			}
			createTime = time.Unix(int64(ts), 0).Format("2006-01-02 15:04:05")
		} else {
			createTime = strFromAny(rawCreate)
		}
	}

	endTimeStr := strFromAny(acc["CycleEndTime"])
	if endTimeStr == "" {
		endTimeStr = strFromAny(acc["ExpiredTime"])
	}
	expireTimeStr := deductionEndText(acc)
	if expireTimeStr == "" {
		expireTimeStr = endTimeStr
	}

	var daysLeft any = nil
	isExpired := false
	noExpiry := false
	if expireTimeStr != "" {
		if endTS := parseStampEpoch(expireTimeStr); endTS != nil {
			diffSec := *endTS - float64(now.Unix())
			if diffSec > float64(ExpirySentinelDays)*86400.0 {
				noExpiry = true
			} else {
				d := int(math.Floor(diffSec / 86400.0))
				daysLeft = d
				if diffSec <= 0 {
					isExpired = true
				}
			}
		}
	}

	unit := strFromAny(acc["CapacityUnit"])
	if unit == "" {
		unit = "credits"
	}

	inUsage := boolFromAny(acc["InUsage"])
	if !inUsage && used > 0 && remain > 0 && !isExpired {
		inUsage = true
	}

	return map[string]any{
		"name":             pkgName,
		"package_code":     pkgCode,
		"product_name":     strFromAny(acc["ProductName"]),
		"sub_product_name": strFromAny(acc["SubProductName"]),
		"grant_reason":     grantReason,
		"resource_id":      strFromAny(acc["ResourceId"]),
		"deal_name":        strFromAny(acc["DealName"]),
		"create_time":      createTime,
		"remain":           round2(remain),
		"used":             round2(used),
		"size":             round2(size),
		"unit":             unit,
		"in_usage":         inUsage,
		"auto_renew":       boolFromAny(acc["AutoRenewFlag"]) || boolFromAny(acc["SupportAutoRenew"]),
		"cycle_start_time": strFromAny(acc["CycleStartTime"]),
		"cycle_end_time":   endTimeStr,
		"expire_time":      expireTimeStr,
		"no_expiry":        noExpiry,
		"days_left":        daysLeft,
		"is_expired":       isExpired,
		"status":           intFromAny(acc["Status"]),
	}
}

func deductionEndText(acc map[string]any) string {
	raw := acc["DeductionEndTime"]
	if raw == nil || raw == "" || raw == 0 || raw == "0" {
		return ""
	}
	stamp := floatFromAny(raw)
	if stamp <= 0 {
		return ""
	}
	if stamp > 1e11 {
		stamp /= 1000.0
	}
	return time.Unix(int64(stamp), 0).Format("2006-01-02 15:04:05")
}

func tierFromSummary(data map[string]any, now time.Time) map[string]any {
	if data == nil {
		return nil
	}
	if _, ok := data["IsPaidUser"]; !ok {
		return nil
	}
	return map[string]any{
		"paid":            boolFromAny(data["IsPaidUser"]),
		"package":         strFromAny(data["SubscriptionPackageName"]),
		"package_code":    strFromAny(data["SubscriptionPackageCode"]),
		"protected_price": boolFromAny(data["IsProtectedPriceUser"]),
		"trial":           intFromAny(data["ProTrialStatus"]),
		"checked_at":      float64(now.Unix()),
		"source":          "billing",
	}
}

func sumPackages(pkgs []map[string]any) (remain, used, size float64) {
	for _, p := range pkgs {
		remain += floatFromAny(p["remain"])
		used += floatFromAny(p["used"])
		size += floatFromAny(p["size"])
	}
	return round2(remain), round2(used), round2(size)
}

func sortPackages(pkgs []map[string]any) {
	pkgDays := func(p map[string]any) int {
		if p["days_left"] == nil {
			return 99999
		}
		d := intFromAny(p["days_left"])
		if d < 0 {
			return 99999 - d
		}
		return d
	}
	sort.SliceStable(pkgs, func(i, j int) bool {
		iuI := 1
		if boolFromAny(pkgs[i]["in_usage"]) {
			iuI = 0
		}
		iuJ := 1
		if boolFromAny(pkgs[j]["in_usage"]) {
			iuJ = 0
		}
		if iuI != iuJ {
			return iuI < iuJ
		}
		expI := 0
		if boolFromAny(pkgs[i]["is_expired"]) {
			expI = 1
		}
		expJ := 0
		if boolFromAny(pkgs[j]["is_expired"]) {
			expJ = 1
		}
		if expI != expJ {
			return expI < expJ
		}
		dI, dJ := pkgDays(pkgs[i]), pkgDays(pkgs[j])
		if dI != dJ {
			return dI < dJ
		}
		return floatFromAny(pkgs[i]["remain"]) > floatFromAny(pkgs[j]["remain"])
	})
}

func earliestExpiringPackage(pkgs []map[string]any) map[string]any {
	var best map[string]any
	bestDays := math.MaxInt
	for _, p := range pkgs {
		if floatFromAny(p["remain"]) <= 0 || boolFromAny(p["is_expired"]) || p["days_left"] == nil {
			continue
		}
		d := intFromAny(p["days_left"])
		if best == nil || d < bestDays {
			best = p
			bestDays = d
		}
	}
	if best == nil {
		return nil
	}
	return map[string]any{
		"name":           best["name"],
		"package_code":   best["package_code"],
		"remain":         best["remain"],
		"cycle_end_time": best["cycle_end_time"],
		"days_left":      best["days_left"],
	}
}

func buildCreditsObject(
	remain, used, size float64,
	isPaid, isEnterprise bool,
	checkin any,
	earliest map[string]any,
	packages []map[string]any,
	now time.Time,
) map[string]any {
	usedPct := "0.0%"
	remainPct := "100.0%"
	if size > 0 {
		usedPct = fmt.Sprintf("%.1f%%", used/size*100.0)
		remainPct = fmt.Sprintf("%.1f%%", remain/size*100.0)
	}
	out := map[string]any{
		"remain":            remain,
		"used":              used,
		"size":              size,
		"used_percent":      usedPct,
		"remain_percent":    remainPct,
		"is_paid_user":      isPaid,
		"checkin":           checkin,
		"earliest_expiring": earliest,
		"packages":          packages,
		"updated_at":        float64(now.Unix()),
		"updated_iso":       now.Format("2006-01-02 15:04:05"),
	}
	if isEnterprise {
		out["is_enterprise"] = true
	}
	return out
}

func grantStatus(pkg map[string]any, nowEpoch float64) string {
	expired := boolFromAny(pkg["is_expired"])
	if ep := parseStampEpoch(strFromAny(pkg["expire_time"])); ep != nil && *ep <= nowEpoch {
		expired = true
	}
	if expired {
		return "expired"
	}
	if floatFromAny(pkg["remain"]) <= 0 {
		return "used_up"
	}
	if boolFromAny(pkg["in_usage"]) {
		return "active"
	}
	return "available"
}

func parseStampEpoch(raw string) *float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		f := float64(t.Unix())
		return &f
	}
	clean := strings.ReplaceAll(s, "T", " ")
	if len(clean) >= 19 {
		clean = clean[:19]
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", clean, time.Local); err == nil {
		f := float64(t.Unix())
		return &f
	}
	return nil
}

func extractReplyFromChat(obj map[string]any) string {
	if obj == nil {
		return ""
	}
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return ""
	}
	first, _ := choices[0].(map[string]any)
	msg, _ := first["message"].(map[string]any)
	if msg == nil {
		return ""
	}
	if s := strings.TrimSpace(strFromAny(msg["content"])); s != "" {
		return s
	}
	return strings.TrimSpace(strFromAny(msg["reasoning_content"]))
}

func deriveAPIKeyID(token string) string {
	text := token
	for _, p := range []string{"ck_", "pt_"} {
		if strings.HasPrefix(text, p) {
			text = strings.TrimPrefix(text, p)
			break
		}
	}
	if idx := strings.IndexByte(text, '.'); idx >= 0 {
		text = text[:idx]
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var claims map[string]any
	if err := dec.Decode(&claims); err != nil {
		return nil
	}
	return claims
}

func jwtUID(token string) string {
	return strings.TrimSpace(strFromAny(jwtClaims(token)["sub"]))
}

func jwtExp(token string) int64 {
	return normalizeEpoch(jwtClaims(token)["exp"])
}

func normalizeEpoch(v any) int64 {
	f := floatFromAny(v)
	if f <= 0 {
		return 0
	}
	if f > 1e11 {
		f /= 1000.0
	}
	return int64(f)
}

func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "401") ||
		strings.Contains(msg, "Unauthorized") ||
		strings.Contains(msg, "Authorization") ||
		strings.Contains(msg, "登录")
}

func shortUID(uid string) string {
	if len(uid) <= 8 {
		return uid
	}
	return uid[:8]
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func strFromAny(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func floatFromAny(v any) float64 {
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

func intFromAny(v any) int {
	return int(floatFromAny(v))
}

func boolFromAny(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "ok", "success":
			return true
		}
	}
	return false
}

func firstFloat(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil && v != "" {
			return floatFromAny(v)
		}
	}
	return 0
}

func sliceOfMaps(v any) []map[string]any {
	if v == nil {
		return nil
	}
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
