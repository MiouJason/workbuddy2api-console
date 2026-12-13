package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"workbuddy2api-go/internal/account"
)

const (
	maxImportUploadBytes = 32 << 20 // 32 MiB total multipart upload
	maxImportJSONBytes   = 4 << 20  // 4 MiB per extracted JSON file
	maxImportArchiveJSON = 2000     // max JSON files extracted from one archive
)

type extractedJSON struct {
	Name string
	Data []byte
}

// HandleImportFile serves POST /accounts/import/file, accepting multipart file
// uploads of .json, .zip, and .rar (RAR4/RAR5) files—including multiple files
// in one upload—and normalizing all supported account JSON shapes (bare object,
// single-element array [{...}], array of objects, {accounts:[...]}, desktop
// {account,auth}, snake_case access_token/expires_at ms, camelCase).
func (c *AccountsCRUD) HandleImportFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != "" && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if c.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "account pool unavailable", "server_error")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxImportUploadBytes+1024*1024)
	if err := r.ParseMultipartForm(maxImportUploadBytes); err != nil {
		writeError(w, http.StatusBadRequest, "无法解析上传文件（限制 32 MB）: "+err.Error(), "invalid_request_error")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	dryRun := parseFormBool(r.FormValue("dryRun"), false)
	overwrite := parseFormBool(r.FormValue("overwrite"), false)
	autoAssignProxy := parseFormBool(r.FormValue("autoAssignProxy"), true)
	forcedRealm := strings.ToLower(strings.TrimSpace(r.FormValue("realm")))
	if forcedRealm != "" && forcedRealm != "intl" && forcedRealm != "cn" {
		writeError(w, http.StatusBadRequest, "realm must be intl or cn", "invalid_request_error")
		return
	}

	var fileHeaders []*multipart.FileHeader
	if r.MultipartForm != nil {
		fileHeaders = append(fileHeaders, r.MultipartForm.File["file"]...)
		fileHeaders = append(fileHeaders, r.MultipartForm.File["files"]...)
	}
	if len(fileHeaders) == 0 {
		writeError(w, http.StatusBadRequest, "请先选择要导入的 .json / .zip / .rar 文件", "invalid_request_error")
		return
	}

	var jsonDocs []extractedJSON
	var parseErrs []map[string]any
	for _, fh := range fileHeaders {
		docs, err := extractUploadedAccountJSONs(r.Context(), fh)
		if err != nil {
			parseErrs = append(parseErrs, map[string]any{
				"file":   fh.Filename,
				"reason": err.Error(),
			})
			continue
		}
		jsonDocs = append(jsonDocs, docs...)
	}

	if len(jsonDocs) == 0 {
		msg := "未在上传文件中找到任何有效 JSON 账号文件"
		if len(parseErrs) > 0 {
			msg = asString(parseErrs[0]["reason"])
		}
		writeError(w, http.StatusBadRequest, msg, "invalid_request_error")
		return
	}

	type rawImportEntry struct {
		fileName string
		row      map[string]any
	}
	entries := make([]rawImportEntry, 0, len(jsonDocs))
	invalid := make([]map[string]any, 0, len(parseErrs))
	invalid = append(invalid, parseErrs...)

	for _, doc := range jsonDocs {
		var parsed any
		dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(doc.Data, []byte{0xEF, 0xBB, 0xBF})))
		dec.UseNumber()
		if err := dec.Decode(&parsed); err != nil {
			invalid = append(invalid, map[string]any{
				"file":   doc.Name,
				"reason": "JSON 解析失败: " + err.Error(),
			})
			continue
		}
		rows, problem := coerceAccountRows(parsed)
		if problem != "" {
			invalid = append(invalid, map[string]any{
				"file":   doc.Name,
				"reason": problem,
			})
			continue
		}
		baseNick := fallbackNicknameFromFilename(doc.Name)
		for _, row := range rows {
			if baseNick != "" && strings.TrimSpace(asString(row["nickname"])) == "" && strings.TrimSpace(asString(row["email"])) == "" {
				cp := make(map[string]any, len(row)+1)
				for k, v := range row {
					cp[k] = v
				}
				cp["nickname"] = baseNick
				row = cp
			}
			entries = append(entries, rawImportEntry{fileName: doc.Name, row: row})
		}
	}

	existing := make(map[string]*account.Account)
	for _, a := range c.pool.ListSnapshot() {
		existing[a.UID] = a
	}

	// Prepare cyclic least-loaded proxy slot allocator for new accounts when enabled.
	enabledSlots := c.orderedEnabledProxySlots()
	slotCounts := make(map[string]int, len(enabledSlots))
	if autoAssignProxy && len(enabledSlots) > 0 {
		for _, s := range enabledSlots {
			slotCounts[s.ID] = 0
		}
		for _, a := range c.pool.ListSnapshot() {
			vs := a.ViewSnapshot()
			if vs.Enabled && vs.ProxySlot != "" {
				if _, ok := slotCounts[vs.ProxySlot]; ok {
					slotCounts[vs.ProxySlot]++
				}
			}
		}
	}
	pickNextSlot := func() string {
		if !autoAssignProxy || len(enabledSlots) == 0 {
			return ""
		}
		best := enabledSlots[0].ID
		bestC := slotCounts[best]
		for _, s := range enabledSlots[1:] {
			if slotCounts[s.ID] < bestC {
				bestC = slotCounts[s.ID]
				best = s.ID
			}
		}
		slotCounts[best]++
		return best
	}

	added := make([]string, 0)
	updated := make([]string, 0)
	skipped := make([]map[string]any, 0)
	seen := make(map[string]bool, len(entries))

	for idx, entry := range entries {
		norm, normErr := normalizeImportRow(entry.row, forcedRealm)
		if normErr != nil {
			invalid = append(invalid, map[string]any{
				"index":  idx + 1,
				"file":   entry.fileName,
				"reason": normErr.Error(),
			})
			continue
		}
		uid := asString(norm["uid"])
		if seen[uid] {
			skipped = append(skipped, map[string]any{
				"uid":    uid,
				"file":   entry.fileName,
				"reason": "压缩包/文件内重复 UID",
			})
			continue
		}
		seen[uid] = true

		prev, exists := existing[uid]
		if exists && !overwrite {
			skipped = append(skipped, map[string]any{
				"uid":    uid,
				"file":   entry.fileName,
				"reason": "账号已存在",
			})
			continue
		}

		if dryRun {
			if exists {
				updated = append(updated, uid)
			} else {
				added = append(added, uid)
			}
			continue
		}

		if !exists {
			if strings.TrimSpace(asString(norm["proxySlot"])) == "" && strings.TrimSpace(asString(norm["proxy"])) == "" {
				if slotID := pickNextSlot(); slotID != "" {
					norm["proxySlot"] = slotID
				}
			}
		}

		if err := c.writeImportedAccount(uid, norm, prev); err != nil {
			invalid = append(invalid, map[string]any{
				"index":  idx + 1,
				"file":   entry.fileName,
				"reason": err.Error(),
			})
			continue
		}
		if exists {
			updated = append(updated, uid)
		} else {
			added = append(added, uid)
		}
	}

	if !dryRun && (len(added) > 0 || len(updated) > 0) {
		if err := c.pool.Reload(); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("reload after import failed: %v", err), "server_error")
			return
		}
		c.logf("INFO", "accounts", "file import (%d json files): %d added, %d updated, %d skipped, %d invalid (autoProxy=%v)",
			len(jsonDocs), len(added), len(updated), len(skipped), len(invalid), autoAssignProxy)
	}

	result := map[string]any{
		"added":   added,
		"updated": updated,
		"skipped": skipped,
		"invalid": invalid,
	}
	resp := map[string]any{
		"ok":          true,
		"files":       len(jsonDocs),
		"count":       len(entries),
		"autoProxy":   autoAssignProxy && len(enabledSlots) > 0,
		"proxySlots":  len(enabledSlots),
		"result":      result,
		"accounts":    c.listAccountViews("all"),
	}
	if dryRun {
		resp["dryRun"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

func parseFormBool(raw string, fallback bool) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func fallbackNicknameFromFilename(name string) string {
	base := filepath.Base(name)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if idx := strings.IndexByte(stem, '_'); idx > 0 {
		stem = stem[:idx]
	}
	stem = strings.TrimSpace(stem)
	if len(stem) >= 3 && len(stem) <= 32 {
		return stem
	}
	return ""
}

func isUsableJSONMember(name string) bool {
	clean := strings.ReplaceAll(name, "\\", "/")
	if strings.HasSuffix(clean, "/") {
		return false
	}
	low := strings.ToLower(clean)
	if !strings.HasSuffix(low, ".json") {
		return false
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "__MACOSX" || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

func extractUploadedAccountJSONs(ctx context.Context, fh *multipart.FileHeader) ([]extractedJSON, error) {
	f, err := fh.Open()
	if err != nil {
		return nil, fmt.Errorf("打开上传文件失败: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxImportUploadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取上传文件失败: %w", err)
	}
	if int64(len(data)) > maxImportUploadBytes {
		return nil, fmt.Errorf("文件超过 32 MB 限制")
	}

	ext := strings.ToLower(filepath.Ext(fh.Filename))
	switch {
	case ext == ".json" || looksLikeJSONBytes(data):
		return []extractedJSON{{Name: filepath.Base(fh.Filename), Data: data}}, nil
	case ext == ".zip" || bytes.HasPrefix(data, []byte("PK\x03\x04")):
		return extractJSONsFromZip(data)
	case ext == ".rar" || bytes.HasPrefix(data, []byte("Rar!\x1a\x07")):
		return extractJSONsFromRar(ctx, data)
	default:
		return nil, fmt.Errorf("不支持的文件格式 %q（仅支持 .json / .zip / .rar）", fh.Filename)
	}
}

func looksLikeJSONBytes(data []byte) bool {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
}

func extractJSONsFromZip(data []byte) ([]extractedJSON, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("ZIP 压缩包损坏或无法读取: %w", err)
	}
	var out []extractedJSON
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() || !isUsableJSONMember(zf.Name) {
			continue
		}
		if len(out) >= maxImportArchiveJSON {
			break
		}
		rc, err := zf.Open()
		if err != nil {
			continue
		}
		b, readErr := io.ReadAll(io.LimitReader(rc, maxImportJSONBytes+1))
		_ = rc.Close()
		if readErr != nil || int64(len(b)) > maxImportJSONBytes {
			continue
		}
		out = append(out, extractedJSON{Name: filepath.Base(zf.Name), Data: b})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ZIP 压缩包内未找到任何 .json 文件")
	}
	return out, nil
}

func extractJSONsFromRar(ctx context.Context, data []byte) ([]extractedJSON, error) {
	tmpDir, err := os.MkdirTemp("", "wb-rar-import-*")
	if err != nil {
		return nil, fmt.Errorf("创建临时解压目录失败: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	archivePath := filepath.Join(tmpDir, "upload.rar")
	extractDir := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(extractDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(archivePath, data, 0o600); err != nil {
		return nil, err
	}

	execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := runRarExtractor(execCtx, archivePath, extractDir); err != nil {
		return nil, err
	}

	var out []extractedJSON
	_ = filepath.WalkDir(extractDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		// Never follow symlinks extracted from untrusted archives.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(extractDir, p)
		if err != nil || strings.HasPrefix(rel, "..") || !isUsableJSONMember(rel) {
			return nil
		}
		if len(out) >= maxImportArchiveJSON {
			return io.EOF
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxImportJSONBytes {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		out = append(out, extractedJSON{Name: filepath.Base(p), Data: b})
		return nil
	})
	if len(out) == 0 {
		return nil, fmt.Errorf("RAR 压缩包内未找到任何 .json 文件")
	}
	return out, nil
}

func runRarExtractor(ctx context.Context, archivePath, extractDir string) error {
	// Prefer bsdtar (libarchive-tools on Alpine, supports RAR4 & RAR5 cleanly),
	// with automatic fallback to unrar / 7zz / 7z on host systems.
	type candidate struct {
		bin  string
		args []string
	}
	candidates := []candidate{
		{bin: "bsdtar", args: []string{"-xf", archivePath, "-C", extractDir}},
		{bin: "unrar", args: []string{"x", "-o+", "-inul", archivePath, extractDir + string(os.PathSeparator)}},
		{bin: "7zz", args: []string{"x", "-y", "-bd", "-o" + extractDir, archivePath}},
		{bin: "7z", args: []string{"x", "-y", "-bd", "-o" + extractDir, archivePath}},
	}
	var lastErr error
	foundAny := false
	for _, c := range candidates {
		path, err := exec.LookPath(c.bin)
		if err != nil {
			continue
		}
		foundAny = true
		cmd := exec.CommandContext(ctx, path, c.args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil {
			return nil
		} else {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				lastErr = fmt.Errorf("%s 解压 RAR 失败: %s", c.bin, msg)
			} else {
				lastErr = fmt.Errorf("%s 解压 RAR 失败: %v", c.bin, err)
			}
		}
	}
	if !foundAny {
		return fmt.Errorf("当前运行环境未安装 RAR 解压工具（bsdtar/unrar/7z），请重新构建镜像或改用 .zip/.json")
	}
	return lastErr
}
