package proxyintel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/config"
	"workbuddy2api-go/internal/upstream"
)

const (
	DefaultDiscoverHost      = "cli-proxy-mihomo"
	DefaultDiscoverPortStart = 17901
	DefaultDiscoverPortEnd   = 17910
	DefaultDiscoverWorkers   = 5
	DefaultDiscoverTimeout   = 3 * time.Second
	DefaultProbeTimeout      = 12 * time.Second
	DefaultGeoTimeout        = 8 * time.Second

	DefaultPrimaryExitURL  = "https://api.ipify.org?format=json"
	DefaultFallbackExitURL = "https://ifconfig.me/ip"
	DefaultGeoEndpointFmt  = "http://ip-api.com/json/%s?lang=zh-CN&fields=status,message,country,countryCode,isp,org,as,hosting,proxy,mobile"

	IPTypeResidential = "residential"
	IPTypeDatacenter  = "datacenter"
)

var (
	slotIDRe     = regexp.MustCompile(`^slot-(\d+)$`)
	atomicTmpSeq atomic.Uint64
)

// GeoInfo holds geographic and network classification fields for an exit IP.
type GeoInfo struct {
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	IPType      string `json:"ip_type"`
	ISP         string `json:"isp"`
	ASN         string `json:"asn"`
}

// HasData reports whether at least one geo classification field is populated.
func (g GeoInfo) HasData() bool {
	return strings.TrimSpace(g.Country) != "" ||
		strings.TrimSpace(g.CountryCode) != "" ||
		strings.TrimSpace(g.IPType) != "" ||
		strings.TrimSpace(g.ISP) != "" ||
		strings.TrimSpace(g.ASN) != ""
}

// TypeLabel returns the Chinese UI label for ipType ("住宅" / "机房" / "").
func TypeLabel(ipType string) string {
	switch strings.ToLower(strings.TrimSpace(ipType)) {
	case IPTypeResidential:
		return "住宅"
	case IPTypeDatacenter:
		return "机房"
	default:
		return ""
	}
}

// SlotName derives the default display name for a slot from its country and ip_type
// (e.g. "美国 住宅"), matching wb_ipintel.slot_name.
func SlotName(country, ipType string) string {
	where := strings.TrimSpace(country)
	if where == "" {
		return ""
	}
	if kind := TypeLabel(ipType); kind != "" {
		return where + " " + kind
	}
	return where
}

// ClassifyGeo parses an ip-api.com JSON reply into a GeoInfo struct, matching
// wb_ipintel.classify. Unusable/failed replies return an empty GeoInfo.
func ClassifyGeo(payload map[string]any) GeoInfo {
	if payload == nil {
		return GeoInfo{}
	}
	status, _ := payload["status"].(string)
	if status != "success" {
		return GeoInfo{}
	}
	ipType := ""
	if hosting, ok := payload["hosting"].(bool); ok {
		if hosting {
			ipType = IPTypeDatacenter
		} else {
			ipType = IPTypeResidential
		}
	}
	isp := strVal(payload["isp"])
	if isp == "" {
		isp = strVal(payload["org"])
	}
	return GeoInfo{
		Country:     strVal(payload["country"]),
		CountryCode: strings.ToUpper(strVal(payload["countryCode"])),
		IPType:      ipType,
		ISP:         isp,
		ASN:         strVal(payload["as"]),
	}
}

// ProbeResult represents the combined proxy connectivity + exit geo intel outcome.
type ProbeResult struct {
	OK          bool   `json:"ok"`
	IP          string `json:"ip"`
	ExitIP      string `json:"exit_ip"`
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	IPType      string `json:"ip_type"`
	ISP         string `json:"isp"`
	ASN         string `json:"asn"`
	LatencyMS   int64  `json:"latency_ms"`
	IntelOK     bool   `json:"intel_ok"`
	Error       string `json:"error"`
}

// Candidate represents one discovered proxy port candidate from DiscoverSlots.
type Candidate struct {
	ProbeResult
	URL       string `json:"url"`
	Reachable bool   `json:"reachable"`
}

// StoredSlot represents a persisted proxy slot entry in settings.json matching
// wb_settings._clean_slot_entry.
type StoredSlot struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Enabled     bool   `json:"enabled"`
	IP          string `json:"ip"`
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	IPType      string `json:"ip_type"`
	ISP         string `json:"isp"`
	ASN         string `json:"asn"`
	ProbedAt    int64  `json:"probed_at"`
}

// SlotView matches wb_proxy.py proxy_slots_view() JSON shape.
type SlotView struct {
	StoredSlot
	Bound int    `json:"bound"`
	Label string `json:"label"`
}

// SlotLabel derives the panel display label for a slot: operator Name, else
// auto country+ip_type, else ID (matching wb_proxy.slot_label).
func SlotLabel(slot StoredSlot) string {
	if name := strings.TrimSpace(slot.Name); name != "" {
		return name
	}
	if auto := SlotName(slot.Country, slot.IPType); auto != "" {
		return auto
	}
	return strings.TrimSpace(slot.ID)
}

// BuildSlotViews constructs the proxy_slots_view() list combining stored slots
// with enabled account bindings from pool (and optional extraCounts from e.g. CodeArts).
func BuildSlotViews(slots []StoredSlot, pool *account.Pool, extraCounts map[string]int) []SlotView {
	counts := make(map[string]int, len(slots))
	if pool != nil {
		for _, acc := range pool.ListSnapshot() {
			if acc == nil {
				continue
			}
			snap := acc.Snapshot()
			if snap.ProxySlot != "" && acc.Enabled {
				counts[snap.ProxySlot]++
			}
		}
	}
	for id, n := range extraCounts {
		if id != "" && n > 0 {
			counts[id] += n
		}
	}

	out := make([]SlotView, 0, len(slots))
	for _, s := range slots {
		out = append(out, SlotView{
			StoredSlot: s,
			Bound:      counts[s.ID],
			Label:      SlotLabel(s),
		})
	}
	return out
}

// DefaultDiscoverConfig reads WB_PROXY_DISCOVER_HOST and WB_PROXY_DISCOVER_PORTS
// with defaults matching wb_proxy.py (cli-proxy-mihomo, 17901-17910).
func DefaultDiscoverConfig() (host string, portStart, portEnd int) {
	host = strings.TrimSpace(os.Getenv("WB_PROXY_DISCOVER_HOST"))
	if host == "" {
		host = DefaultDiscoverHost
	}
	portStart, portEnd = ParsePortRange(os.Getenv("WB_PROXY_DISCOVER_PORTS"))
	return host, portStart, portEnd
}

// ParsePortRange parses "17901-17910" or a single port "17901", falling back to 17901-17910.
func ParsePortRange(raw string) (int, int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultDiscoverPortStart, DefaultDiscoverPortEnd
	}
	if loStr, hiStr, hasDash := strings.Cut(s, "-"); hasDash {
		lo, err1 := strconv.Atoi(strings.TrimSpace(loStr))
		hi, err2 := strconv.Atoi(strings.TrimSpace(hiStr))
		if err1 == nil && err2 == nil && lo >= 1 && hi <= 65535 && lo <= hi {
			return lo, hi
		}
		return DefaultDiscoverPortStart, DefaultDiscoverPortEnd
	}
	if p, err := strconv.Atoi(s); err == nil && p >= 1 && p <= 65535 {
		return p, p
	}
	return DefaultDiscoverPortStart, DefaultDiscoverPortEnd
}

// Prober probes HTTP/HTTPS/SOCKS5/SOCKS5h proxies via upstream.ClientPool and
// enriches exit IPs with geo intelligence.
type Prober struct {
	clients         *upstream.ClientPool
	exitEndpoints   []string
	geoEndpointFmt  string
	geoTimeout      time.Duration
	discoverWorkers int
	discoverTimeout time.Duration
	discoverScheme  string
}

// ProberOptions configures a Prober.
type ProberOptions struct {
	Clients         *upstream.ClientPool
	ExitEndpoints   []string
	GeoEndpointFmt  string
	GeoTimeout      time.Duration
	DiscoverWorkers int
	DiscoverTimeout time.Duration
	DiscoverScheme  string
}

// NewProber creates a Prober backed by upstream.ClientPool.
func NewProber(opts ProberOptions) *Prober {
	clients := opts.Clients
	if clients == nil {
		clients = upstream.NewClientPool()
	}
	endpoints := opts.ExitEndpoints
	if len(endpoints) == 0 {
		endpoints = []string{DefaultPrimaryExitURL, DefaultFallbackExitURL}
	}
	geoFmt := opts.GeoEndpointFmt
	if geoFmt == "" {
		geoFmt = DefaultGeoEndpointFmt
	}
	geoTimeout := opts.GeoTimeout
	if geoTimeout <= 0 {
		geoTimeout = DefaultGeoTimeout
	}
	workers := opts.DiscoverWorkers
	if workers <= 0 {
		workers = DefaultDiscoverWorkers
	}
	discTimeout := opts.DiscoverTimeout
	if discTimeout <= 0 {
		discTimeout = DefaultDiscoverTimeout
	}
	scheme := strings.TrimSpace(opts.DiscoverScheme)
	if scheme == "" {
		scheme = "http"
	}
	return &Prober{
		clients:         clients,
		exitEndpoints:   endpoints,
		geoEndpointFmt:  geoFmt,
		geoTimeout:      geoTimeout,
		discoverWorkers: workers,
		discoverTimeout: discTimeout,
		discoverScheme:  scheme,
	}
}

var (
	defaultProberOnce sync.Once
	defaultProber     *Prober
)

func getDefaultProber() *Prober {
	defaultProberOnce.Do(func() {
		defaultProber = NewProber(ProberOptions{})
	})
	return defaultProber
}

// ProbeExit probes a proxy URL (HTTP, HTTPS, SOCKS5, or SOCKS5h) using the
// default ClientPool-backed Prober.
func ProbeExit(ctx context.Context, proxyURL string, timeout time.Duration) (string, int64, error) {
	return getDefaultProber().ProbeExit(ctx, proxyURL, timeout)
}

// ProbeIntel probes a proxy URL for connectivity + exit IP and performs a direct
// geo lookup using the default Prober.
func ProbeIntel(ctx context.Context, proxyURL string, timeout time.Duration) ProbeResult {
	return getDefaultProber().ProbeIntel(ctx, proxyURL, timeout)
}

// DiscoverSlots concurrently scans [portStart, portEnd] on host with 5 workers
// and a 3s timeout per slot using the default Prober.
func DiscoverSlots(ctx context.Context, host string, portStart, portEnd int) []Candidate {
	return getDefaultProber().DiscoverSlots(ctx, host, portStart, portEnd)
}

// ProbeExit probes exit IP endpoints through proxyURL via upstream.ClientPool.
// Tries https://api.ipify.org?format=json first, then falls back to https://ifconfig.me/ip.
func (p *Prober) ProbeExit(ctx context.Context, proxyURL string, timeout time.Duration) (string, int64, error) {
	norm := config.NormalizeProxyURL(proxyURL)
	if norm == "" {
		return "", 0, errors.New("empty proxy url")
	}
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	started := time.Now()
	accountKey := "__probe__|" + norm
	headers := []upstream.HeaderPair{
		{Key: "User-Agent", Value: "wb-proxy"},
		{Key: "Accept", Value: "application/json, text/plain, */*"},
	}

	var lastErr error
	for _, endpoint := range p.exitEndpoints {
		if probeCtx.Err() != nil {
			lastErr = probeCtx.Err()
			break
		}
		resp, err := p.clients.Do(probeCtx, accountKey, norm, http.MethodGet, endpoint, nil, headers, timeout)
		if err != nil {
			lastErr = err
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("probe endpoint %s returned HTTP %d", endpoint, resp.StatusCode)
			continue
		}
		ip, parseErr := extractIPFromBody(raw)
		if parseErr != nil {
			lastErr = parseErr
			continue
		}
		return ip, time.Since(started).Milliseconds(), nil
	}

	if lastErr == nil {
		lastErr = errors.New("no probe endpoints configured")
	}
	return "", time.Since(started).Milliseconds(), lastErr
}

// LookupGeo performs a direct (non-proxied) geo lookup for exitIP.
// Never returns an error to callers: failures yield an empty GeoInfo so proxy
// connectivity remains usable when the geo service is unavailable or rate-limited.
func (p *Prober) LookupGeo(ctx context.Context, exitIP string) GeoInfo {
	addr := strings.TrimSpace(exitIP)
	if addr == "" {
		return GeoInfo{}
	}
	geoURL := fmt.Sprintf(p.geoEndpointFmt, url.PathEscape(addr))
	lookupCtx, cancel := context.WithTimeout(ctx, p.geoTimeout)
	defer cancel()

	headers := []upstream.HeaderPair{
		{Key: "User-Agent", Value: "wb-proxy"},
		{Key: "Accept", Value: "application/json"},
	}
	// Empty proxyURL -> direct request, matching wb_ipintel.lookup.
	resp, err := p.clients.Do(lookupCtx, "__geo_direct__", "", http.MethodGet, geoURL, nil, headers, p.geoTimeout)
	if err != nil {
		return GeoInfo{}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return GeoInfo{}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return GeoInfo{}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return GeoInfo{}
	}
	return ClassifyGeo(payload)
}

// ProbeIntel probes proxyURL for exit IP & latency and enriches it with geo info.
// If geo lookup fails, OK remains true as long as the proxy itself connected.
func (p *Prober) ProbeIntel(ctx context.Context, proxyURL string, timeout time.Duration) ProbeResult {
	exitIP, latencyMS, err := p.ProbeExit(ctx, proxyURL, timeout)
	if err != nil {
		errText := err.Error()
		if len(errText) > 160 {
			errText = errText[:160]
		}
		return ProbeResult{
			OK:        false,
			LatencyMS: latencyMS,
			Error:     errText,
		}
	}

	geo := p.LookupGeo(ctx, exitIP)
	return ProbeResult{
		OK:          true,
		IP:          exitIP,
		ExitIP:      exitIP,
		Country:     geo.Country,
		CountryCode: geo.CountryCode,
		IPType:      geo.IPType,
		ISP:         geo.ISP,
		ASN:         geo.ASN,
		LatencyMS:   latencyMS,
		IntelOK:     geo.HasData(),
		Error:       "",
	}
}

// DiscoverSlots concurrently probes host:[portStart..portEnd] with bounded
// concurrency (default 5 workers) and 3s timeout per candidate, returning
// candidates in deterministic port order.
func (p *Prober) DiscoverSlots(ctx context.Context, host string, portStart, portEnd int) []Candidate {
	return p.DiscoverSlotsWithScheme(ctx, host, portStart, portEnd, "")
}

// DiscoverSlotsWithScheme is like DiscoverSlots but allows overriding the
// proxy scheme (http, https, socks5, socks5h). Empty scheme uses p.discoverScheme.
func (p *Prober) DiscoverSlotsWithScheme(ctx context.Context, host string, portStart, portEnd int, scheme string) []Candidate {
	host = strings.TrimSpace(host)
	if host == "" {
		host, portStart, portEnd = DefaultDiscoverConfig()
	}
	if portStart <= 0 || portEnd <= 0 || portEnd < portStart {
		portStart, portEnd = DefaultDiscoverPortStart, DefaultDiscoverPortEnd
	}
	scheme = normalizeDiscoverScheme(scheme)
	if scheme == "" {
		scheme = normalizeDiscoverScheme(p.discoverScheme)
	}
	if scheme == "" {
		scheme = "http"
	}

	total := portEnd - portStart + 1
	if total > 100 {
		total = 100
		portEnd = portStart + total - 1
	}
	results := make([]Candidate, total)

	workers := p.discoverWorkers
	if workers <= 0 {
		workers = DefaultDiscoverWorkers
	}
	if workers > total {
		workers = total
	}
	timeout := p.discoverTimeout
	if timeout <= 0 {
		timeout = DefaultDiscoverTimeout
	}

	jobs := make(chan int, total)
	for i := 0; i < total; i++ {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				port := portStart + idx
				proxyURL := fmt.Sprintf("%s://%s:%d", scheme, host, port)
				probe := p.ProbeIntel(ctx, proxyURL, timeout)
				results[idx] = Candidate{
					ProbeResult: probe,
					URL:         proxyURL,
					Reachable:   probe.OK,
				}
			}
		}()
	}
	wg.Wait()
	return results
}

func normalizeDiscoverScheme(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "http":
		return "http"
	case "https":
		return "https"
	case "socks", "socks5":
		return "socks5"
	case "socks5h":
		return "socks5h"
	default:
		return ""
	}
}

func extractIPFromBody(raw []byte) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", errors.New("empty exit IP response")
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
			if ipStr := strVal(obj["ip"]); ipStr != "" {
				if ip := net.ParseIP(ipStr); ip != nil {
					return ip.String(), nil
				}
			}
		}
	}
	if ip := net.ParseIP(trimmed); ip != nil {
		return ip.String(), nil
	}
	return "", fmt.Errorf("invalid IP in probe response: %q", truncate(trimmed, 80))
}

// -----------------------------------------------------------------------------
// SlotStore & HTTP Handler for /proxy/slots, /proxy/slots/save,
// /proxy/slots/test, /proxy/discover
// -----------------------------------------------------------------------------

// SlotStore reads and atomically writes proxy_slots in accountsDir/settings.json,
// preserving all other settings fields and maintaining a monotonic proxy_slot_seq.
type SlotStore struct {
	accountsDir string
	mu          sync.Mutex
}

// NewSlotStore creates a SlotStore backed by accountsDir/settings.json.
func NewSlotStore(accountsDir string) *SlotStore {
	return &SlotStore{accountsDir: accountsDir}
}

func (s *SlotStore) settingsPath() string {
	return filepath.Join(s.accountsDir, "settings.json")
}

// CleanSlotEntry normalizes one raw slot map matching wb_settings._clean_slot_entry.
func CleanSlotEntry(raw map[string]any) (StoredSlot, bool) {
	if raw == nil {
		return StoredSlot{}, false
	}
	normURL := config.NormalizeProxyURL(strVal(raw["url"]))
	if normURL == "" {
		return StoredSlot{}, false
	}
	enabled := true
	if v, ok := raw["enabled"]; ok {
		if b, okBool := v.(bool); okBool && !b {
			enabled = false
		}
	}
	var probedAt int64
	switch v := raw["probed_at"].(type) {
	case float64:
		probedAt = int64(v)
	case int64:
		probedAt = v
	case int:
		probedAt = int64(v)
	case json.Number:
		probedAt, _ = v.Int64()
	case string:
		probedAt, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	}
	return StoredSlot{
		ID:          strVal(raw["id"]),
		Name:        strVal(raw["name"]),
		URL:         normURL,
		Enabled:     enabled,
		IP:          strVal(raw["ip"]),
		Country:     strVal(raw["country"]),
		CountryCode: strings.ToUpper(strVal(raw["country_code"])),
		IPType:      strings.ToLower(strVal(raw["ip_type"])),
		ISP:         strVal(raw["isp"]),
		ASN:         strVal(raw["asn"]),
		ProbedAt:    probedAt,
	}, true
}

// List reads all configured proxy slots in stored order.
func (s *SlotStore) List() []StoredSlot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

func (s *SlotStore) listLocked() []StoredSlot {
	data := s.loadRawLocked()
	rawList, ok := data["proxy_slots"].([]any)
	if !ok || len(rawList) == 0 {
		return []StoredSlot{}
	}
	out := make([]StoredSlot, 0, len(rawList))
	seen := make(map[string]bool, len(rawList))
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		entry, valid := CleanSlotEntry(m)
		if !valid || seen[entry.URL] {
			continue
		}
		seen[entry.URL] = true
		if entry.ID == "" {
			entry.ID = nextSlotID(out)
		}
		out = append(out, entry)
	}
	return out
}

// Find returns the stored slot with slotID, or nil if not found.
func (s *SlotStore) Find(slotID string) *StoredSlot {
	slotID = strings.TrimSpace(slotID)
	if slotID == "" {
		return nil
	}
	for _, entry := range s.List() {
		if entry.ID == slotID {
			cp := entry
			return &cp
		}
	}
	return nil
}

// Save replaces the slot list atomically using a monotonically increasing
// proxy_slot_seq counter (never recycling deleted slot IDs), matching wb_settings.set_proxy_slots.
func (s *SlotStore) Save(incoming []StoredSlot) ([]StoredSlot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data := s.loadRawLocked()
	seq := intField(data["proxy_slot_seq"])
	existingRaw, _ := data["proxy_slots"].([]any)
	for _, item := range existingRaw {
		if m, ok := item.(map[string]any); ok {
			seq = max(seq, slotIDNum(strVal(m["id"])))
		}
	}
	for _, item := range incoming {
		seq = max(seq, slotIDNum(item.ID))
	}
	if len(existingRaw) > seq {
		seq = len(existingRaw)
	}

	cleaned := make([]StoredSlot, 0, len(incoming))
	seenURL := make(map[string]bool, len(incoming))
	seenID := make(map[string]bool, len(incoming))
	for _, item := range incoming {
		normURL := config.NormalizeProxyURL(item.URL)
		if normURL == "" || seenURL[normURL] {
			continue
		}
		seenURL[normURL] = true
		entry := StoredSlot{
			ID:          strings.TrimSpace(item.ID),
			Name:        strings.TrimSpace(item.Name),
			URL:         normURL,
			Enabled:     item.Enabled,
			IP:          strings.TrimSpace(item.IP),
			Country:     strings.TrimSpace(item.Country),
			CountryCode: strings.ToUpper(strings.TrimSpace(item.CountryCode)),
			IPType:      strings.ToLower(strings.TrimSpace(item.IPType)),
			ISP:         strings.TrimSpace(item.ISP),
			ASN:         strings.TrimSpace(item.ASN),
			ProbedAt:    item.ProbedAt,
		}
		if entry.ID == "" || seenID[entry.ID] {
			seq++
			entry.ID = fmt.Sprintf("slot-%d", seq)
		}
		seenID[entry.ID] = true
		cleaned = append(cleaned, entry)
	}

	data["proxy_slots"] = cleaned
	data["proxy_slot_seq"] = seq
	if err := s.saveRawLocked(data); err != nil {
		return nil, err
	}
	return cleaned, nil
}

// UpdateProbe merges probe fields into slotID under the store lock.
// When probe.IntelOK is false, previously stored geo fields are preserved rather
// than wiped with blanks (matching wb_proxy.py _handle_proxy_slots /proxy/slots/test).
func (s *SlotStore) UpdateProbe(slotID string, probe ProbeResult, probedAt int64) (*StoredSlot, error) {
	slotID = strings.TrimSpace(slotID)
	if slotID == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	slots := s.listLocked()
	var updated *StoredSlot
	for i := range slots {
		if slots[i].ID == slotID {
			slots[i].IP = probe.ExitIP
			slots[i].ProbedAt = probedAt
			if probe.IntelOK {
				slots[i].Country = probe.Country
				slots[i].CountryCode = probe.CountryCode
				slots[i].IPType = probe.IPType
				slots[i].ISP = probe.ISP
				slots[i].ASN = probe.ASN
			}
			cp := slots[i]
			updated = &cp
			break
		}
	}
	if updated == nil {
		return nil, nil
	}
	data := s.loadRawLocked()
	data["proxy_slots"] = slots
	if err := s.saveRawLocked(data); err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *SlotStore) loadRawLocked() map[string]any {
	raw := make(map[string]any)
	if s.accountsDir == "" {
		return raw
	}
	b, err := os.ReadFile(s.settingsPath())
	if err != nil || len(bytes.TrimSpace(b)) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	_ = dec.Decode(&raw)
	if raw == nil {
		raw = make(map[string]any)
	}
	return raw
}

func (s *SlotStore) saveRawLocked(data map[string]any) error {
	if s.accountsDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.accountsDir, 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	path := s.settingsPath()
	tmp := fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), atomicTmpSeq.Add(1))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Handler serves GET /proxy/slots, POST /proxy/slots/save, POST /proxy/slots/test,
// and POST /proxy/discover with exact wb_proxy.py response shapes.
type Handler struct {
	store       *SlotStore
	pool        *account.Pool
	prober      *Prober
	probeTimout time.Duration
	onSave      func(saved []StoredSlot)
}

// HandlerOptions configures a proxyintel HTTP Handler.
type HandlerOptions struct {
	AccountsDir  string
	Pool         *account.Pool
	Prober       *Prober
	ProbeTimeout time.Duration
	OnSave       func(saved []StoredSlot)
}

// NewHandler creates a Handler for proxy slot management & discovery endpoints.
func NewHandler(opts HandlerOptions) *Handler {
	prober := opts.Prober
	if prober == nil {
		prober = NewProber(ProberOptions{})
	}
	timeout := opts.ProbeTimeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	return &Handler{
		store:       NewSlotStore(opts.AccountsDir),
		pool:        opts.Pool,
		prober:      prober,
		probeTimout: timeout,
		onSave:      opts.OnSave,
	}
}

// ServeHTTP dispatches /proxy/slots, /proxy/slots/save, /proxy/slots/test, and /proxy/discover.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/proxy/slots":
		if r.Method != http.MethodGet {
			writeProxyError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.HandleSlots(w, r)
	case "/proxy/slots/save":
		if r.Method != http.MethodPost {
			writeProxyError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.HandleSlotsSave(w, r)
	case "/proxy/slots/test":
		if r.Method != http.MethodPost {
			writeProxyError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.HandleSlotsTest(w, r)
	case "/proxy/discover":
		if r.Method != http.MethodPost && r.Method != http.MethodGet {
			writeProxyError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h.HandleDiscover(w, r)
	default:
		writeProxyError(w, http.StatusNotFound, "not found")
	}
}

// HandleSlots handles GET /proxy/slots.
func (h *Handler) HandleSlots(w http.ResponseWriter, _ *http.Request) {
	views := BuildSlotViews(h.store.List(), h.pool, nil)
	writeProxyJSON(w, http.StatusOK, map[string]any{"slots": views})
}

// HandleSlotsSave handles POST /proxy/slots/save.
func (h *Handler) HandleSlotsSave(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	dec := json.NewDecoder(io.LimitReader(r.Body, 4*1024*1024))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil || payload == nil {
		writeProxyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	rawList, ok := payload["slots"].([]any)
	if !ok {
		writeProxyError(w, http.StatusBadRequest, "slots must be a list")
		return
	}
	cleaned := make([]StoredSlot, 0, len(rawList))
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if entry, valid := CleanSlotEntry(m); valid {
			cleaned = append(cleaned, entry)
		}
	}
	saved, err := h.store.Save(cleaned)
	if err != nil {
		writeProxyError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save slots: %v", err))
		return
	}
	if h.onSave != nil {
		h.onSave(saved)
	}
	if h.pool != nil {
		_ = h.pool.Reload()
	}
	views := BuildSlotViews(saved, h.pool, nil)
	writeProxyJSON(w, http.StatusOK, map[string]any{"slots": views})
}

// HandleSlotsTest handles POST /proxy/slots/test.
func (h *Handler) HandleSlotsTest(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	dec := json.NewDecoder(io.LimitReader(r.Body, 1*1024*1024))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil || payload == nil {
		writeProxyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	slotID := strVal(payload["id"])
	slot := h.store.Find(slotID)
	if slot == nil {
		writeProxyError(w, http.StatusNotFound, "no such proxy slot")
		return
	}
	probe := h.prober.ProbeIntel(r.Context(), slot.URL, h.probeTimout)
	reply := map[string]any{
		"ok":           probe.OK,
		"ip":           probe.IP,
		"exit_ip":      probe.ExitIP,
		"latency_ms":   probe.LatencyMS,
		"error":        probe.Error,
		"intel_ok":     probe.IntelOK,
		"country":      probe.Country,
		"country_code": probe.CountryCode,
		"ip_type":      probe.IPType,
		"isp":          probe.ISP,
		"asn":          probe.ASN,
		"id":           slotID,
		"slot":         nil,
	}
	if probe.OK {
		updated, err := h.store.UpdateProbe(slotID, probe, time.Now().Unix())
		if err == nil && updated != nil {
			reply["slot"] = updated
			reply["name"] = updated.Name
		}
	}
	writeProxyJSON(w, http.StatusOK, reply)
}

// HandleDiscover handles POST /proxy/discover.
// Accepts optional JSON fields: host, ports ("17901-17910"), port_start, port_end, scheme (http/https/socks5/socks5h).
func (h *Handler) HandleDiscover(w http.ResponseWriter, r *http.Request) {
	host, portStart, portEnd := DefaultDiscoverConfig()
	scheme := ""
	if r.Body != nil {
		var payload map[string]any
		dec := json.NewDecoder(io.LimitReader(r.Body, 64*1024))
		dec.UseNumber()
		if err := dec.Decode(&payload); err == nil && payload != nil {
			if customHost := strVal(payload["host"]); customHost != "" {
				host = customHost
			}
			if portsStr := strVal(payload["ports"]); portsStr != "" {
				portStart, portEnd = ParsePortRange(portsStr)
			} else {
				ps := intField(payload["port_start"])
				pe := intField(payload["port_end"])
				if ps >= 1 && ps <= 65535 {
					portStart = ps
					if pe >= ps && pe <= 65535 {
						portEnd = pe
					} else if portEnd < ps {
						portEnd = ps
					}
				}
			}
			if sc := strVal(payload["scheme"]); sc != "" {
				norm := normalizeDiscoverScheme(sc)
				if norm == "" {
					writeProxyError(w, http.StatusBadRequest, "unsupported proxy scheme (must be http, https, socks5, or socks5h)")
					return
				}
				scheme = norm
			}
		}
	}
	candidates := h.prober.DiscoverSlotsWithScheme(r.Context(), host, portStart, portEnd, scheme)
	writeProxyJSON(w, http.StatusOK, map[string]any{"candidates": candidates})
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

func nextSlotID(existing []StoredSlot) string {
	highest := 0
	for _, s := range existing {
		if n := slotIDNum(s.ID); n > highest {
			highest = n
		}
	}
	return fmt.Sprintf("slot-%d", highest+1)
}

func slotIDNum(id string) int {
	m := slotIDRe.FindStringSubmatch(strings.TrimSpace(id))
	if len(m) == 2 {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

func strVal(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func intField(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		i, _ := x.Int64()
		return int(i)
	default:
		return 0
	}
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func writeProxyJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeProxyError(w http.ResponseWriter, status int, message string) {
	writeProxyJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "invalid_request_error",
			"code":    status,
		},
	})
}
