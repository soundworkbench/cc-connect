package orca

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	maxAttachmentBytes = 50 << 20 // Orca per-file attachment cap (50 MiB)
	maxImageCount      = 20       // Orca per-message image cap
	maxFileCount       = 10       // Orca per-message non-image file cap
)

// pathMapping maps a bridge-host directory prefix to the corresponding path
// prefix visible inside a containerized Orca runtime.
type pathMapping struct {
	hostPrefix string
	botPrefix  string
}

func parseAttachmentsPathMap(raw any) ([]pathMapping, error) {
	if raw == nil {
		return nil, nil
	}

	var entries []pathMapping
	addPair := func(hostRaw, botRaw string) error {
		host := strings.TrimSpace(hostRaw)
		bot := strings.TrimSpace(botRaw)
		if host == "" || bot == "" {
			return fmt.Errorf("orca: invalid attachments_path_map entry %q=%q (both host and bot prefixes are required)", hostRaw, botRaw)
		}
		entries = append(entries, pathMapping{
			hostPrefix: filepath.Clean(host),
			botPrefix:  cleanBotPrefix(bot),
		})
		return nil
	}
	parseRule := func(rule string) error {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			return nil
		}
		host, bot, ok := strings.Cut(rule, "=")
		if !ok {
			return fmt.Errorf("orca: invalid attachments_path_map rule %q (expected hostPrefix=botPrefix)", rule)
		}
		return addPair(host, bot)
	}

	switch v := raw.(type) {
	case string:
		for _, tok := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' }) {
			if err := parseRule(tok); err != nil {
				return nil, err
			}
		}
	case []string:
		for _, tok := range v {
			if err := parseRule(tok); err != nil {
				return nil, err
			}
		}
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("orca: invalid attachments_path_map list element %T (expected string)", item)
			}
			if err := parseRule(s); err != nil {
				return nil, err
			}
		}
	case map[string]string:
		for k, val := range v {
			if err := addPair(k, val); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k, val := range v {
			s, ok := val.(string)
			if !ok {
				return nil, fmt.Errorf("orca: invalid attachments_path_map value for %q: %T (expected string)", k, val)
			}
			if err := addPair(k, s); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("orca: unsupported attachments_path_map type %T", raw)
	}

	if len(entries) == 0 {
		return nil, nil
	}

	// Sort longest hostPrefix first so more specific prefixes win deterministically.
	sort.Slice(entries, func(i, j int) bool {
		if len(entries[i].hostPrefix) != len(entries[j].hostPrefix) {
			return len(entries[i].hostPrefix) > len(entries[j].hostPrefix)
		}
		return entries[i].hostPrefix < entries[j].hostPrefix
	})
	return entries, nil
}

func cleanBotPrefix(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	return path.Clean(p)
}

func mapAttachmentPath(hostPath string, mappings []pathMapping) string {
	if len(mappings) == 0 || strings.TrimSpace(hostPath) == "" {
		return hostPath
	}
	cleanHost := filepath.Clean(hostPath)
	for _, m := range mappings {
		if rel, ok := matchHostPrefix(cleanHost, m.hostPrefix); ok {
			return joinBotPrefix(m.botPrefix, rel)
		}
	}
	return hostPath
}

func matchesAnyPathMapping(hostPath string, mappings []pathMapping) bool {
	if len(mappings) == 0 || strings.TrimSpace(hostPath) == "" {
		return false
	}
	cleanHost := filepath.Clean(hostPath)
	for _, m := range mappings {
		if _, ok := matchHostPrefix(cleanHost, m.hostPrefix); ok {
			return true
		}
	}
	return false
}

func matchHostPrefix(cleanHost, cleanPrefix string) (string, bool) {
	if cleanPrefix == string(filepath.Separator) {
		if strings.HasPrefix(cleanHost, string(filepath.Separator)) {
			return strings.TrimPrefix(cleanHost, string(filepath.Separator)), true
		}
		return "", false
	}
	if cleanHost == cleanPrefix {
		return "", true
	}
	withSep := cleanPrefix + string(filepath.Separator)
	if strings.HasPrefix(cleanHost, withSep) {
		return cleanHost[len(withSep):], true
	}
	return "", false
}

func joinBotPrefix(botPrefix, rel string) string {
	if rel == "" {
		return botPrefix
	}
	rel = filepath.ToSlash(rel)
	if botPrefix == "/" {
		return "/" + rel
	}
	return botPrefix + "/" + rel
}

func formatPathMappings(mappings []pathMapping) string {
	if len(mappings) == 0 {
		return ""
	}
	parts := make([]string, len(mappings))
	for i, m := range mappings {
		parts[i] = m.hostPrefix + "=" + m.botPrefix
	}
	return strings.Join(parts, ", ")
}

func resolveAttachmentsRoot(dataDir, attachmentsDir string) string {
	if custom := strings.TrimSpace(attachmentsDir); custom != "" {
		abs, err := filepath.Abs(custom)
		if err != nil {
			return filepath.Clean(custom)
		}
		return abs
	}
	if strings.TrimSpace(dataDir) == "" {
		dataDir = ".cc-connect"
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		absDataDir = dataDir
	}
	return filepath.Join(absDataDir, "orca-attachments")
}

type attachmentCheckResult struct {
	Level   slog.Level
	Code    string
	Message string
	Reason  string
}

// inspectAttachmentVisibility checks whether orca_bin looks like a wrapper or
// containerized invocation and whether attachment path configuration is coherent.
func inspectAttachmentVisibility(orcaBin, attachmentsRoot string, customDir bool, pathMap []pathMapping) attachmentCheckResult {
	nonNative, reason := detectNonNativeOrcaBin(orcaBin)

	if len(pathMap) > 0 {
		if !matchesAnyPathMapping(attachmentsRoot, pathMap) {
			return attachmentCheckResult{
				Level:   slog.LevelWarn,
				Code:    "mapped_uncovered",
				Reason:  reason,
				Message: "orca: attachments_dir is not covered by any attachments_path_map host prefix; attachment paths will not be rewritten",
			}
		}
		return attachmentCheckResult{
			Level:   slog.LevelInfo,
			Code:    "mapped",
			Reason:  reason,
			Message: "orca: attachment path mapping enabled for containerized Orca",
		}
	}

	if nonNative {
		if customDir {
			return attachmentCheckResult{
				Level:   slog.LevelInfo,
				Code:    "container_custom_dir",
				Reason:  reason,
				Message: "orca: non-native/containerized orca_bin detected with custom attachments_dir; ensure this directory is mounted at the same path inside the container or configure attachments_path_map",
			}
		}
		return attachmentCheckResult{
			Level:   slog.LevelWarn,
			Code:    "container_unmapped",
			Reason:  reason,
			Message: "orca: non-native/containerized orca_bin detected without attachments_dir or attachments_path_map; mount the attachment directory into the container at the same path or configure attachments_dir + attachments_path_map",
		}
	}

	return attachmentCheckResult{
		Level: slog.LevelDebug,
		Code:  "ok",
	}
}

var containerRemoteCommands = map[string]struct{}{
	"docker":         {},
	"docker-compose": {},
	"podman":         {},
	"nerdctl":        {},
	"kubectl":        {},
	"nsenter":        {},
	"ssh":            {},
	"lima":           {},
	"limactl":        {},
	"colima":         {},
}

func detectNonNativeOrcaBin(orcaBin string) (bool, string) {
	bin := strings.TrimSpace(orcaBin)
	if bin == "" {
		return false, ""
	}
	lowerBase := strings.ToLower(filepath.Base(bin))
	for _, hint := range []string{"docker", "podman", "nerdctl", "kubectl", "container", "wrapper"} {
		if strings.Contains(lowerBase, hint) {
			return true, "binary_name_" + hint
		}
	}

	f, err := os.Open(bin)
	if err != nil {
		return false, ""
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false, ""
	}
	buf := make([]byte, 4096)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return false, ""
	}
	head := buf[:n]
	if !bytes.HasPrefix(head, []byte("#!")) {
		return false, ""
	}
	if scriptHasContainerOrRemoteExec(string(head)) {
		return true, "container_wrapper_script"
	}
	return false, ""
}

func scriptHasContainerOrRemoteExec(script string) bool {
	lines := strings.Split(script, "\n")
	for i, rawLine := range lines {
		if i == 0 && strings.HasPrefix(rawLine, "#!") {
			continue
		}
		line := strings.TrimSpace(stripShellComment(rawLine))
		if line == "" {
			continue
		}
		fields := strings.FieldsFunc(line, func(r rune) bool {
			switch r {
			case ' ', '\t', '\r', ';', '|', '&', '(', ')', '`':
				return true
			default:
				return false
			}
		})
		for _, field := range fields {
			tok := strings.Trim(field, `"'`)
			if tok == "" || strings.Contains(tok, "=") {
				continue
			}
			cmd := strings.ToLower(path.Base(strings.ReplaceAll(tok, "\\", "/")))
			if _, ok := containerRemoteCommands[cmd]; ok {
				return true
			}
		}
	}
	return false
}

func stripShellComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && !inSingle {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if c == '#' && !inSingle && !inDouble {
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

type savedAttachments struct {
	ImagePaths []string
	FilePaths  []string
}

func (a savedAttachments) AllPaths() []string {
	if len(a.ImagePaths) == 0 && len(a.FilePaths) == 0 {
		return nil
	}
	out := make([]string, 0, len(a.ImagePaths)+len(a.FilePaths))
	out = append(out, a.ImagePaths...)
	out = append(out, a.FilePaths...)
	return out
}

func (a savedAttachments) Empty() bool {
	return len(a.ImagePaths) == 0 && len(a.FilePaths) == 0
}

// appendRefsToBody formats local attachment paths into the message body for
// normal (non-item) Orca bot messages, since `orca orchestration send --file`
// is only accepted together with `--item <n>`.
func (a savedAttachments) appendRefsToBody(body string) string {
	if a.Empty() {
		return body
	}
	var lines []string
	lines = append(lines, "[飞书附件，已保存至本机，请直接读取查看]")
	for _, p := range a.ImagePaths {
		lines = append(lines, "- 图片："+p)
	}
	for _, p := range a.FilePaths {
		lines = append(lines, "- 文件："+p)
	}
	block := strings.Join(lines, "\n")
	if strings.TrimSpace(body) == "" {
		return block
	}
	return body + "\n\n" + block
}

// prepareAttachments persists incoming Feishu images and files to
// <attachmentsRoot>/<msgDir>/ (default <dataDir>/orca-attachments/<msgDir>/,
// mode 0700/0600). When pathMap is non-empty, returned paths are rewritten from
// bridge-host prefixes to bot-visible prefixes. Any attachment that exceeds
// Orca limits or fails to write is noted in the returned prompt so the bot knows.
func prepareAttachments(attachmentsRoot, messageID, prompt string, images []core.ImageAttachment, files []core.FileAttachment, pathMap []pathMapping) (string, savedAttachments) {
	if len(images) == 0 && len(files) == 0 {
		return prompt, savedAttachments{}
	}
	root := strings.TrimSpace(attachmentsRoot)
	if root == "" {
		root = resolveAttachmentsRoot("", "")
	} else if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	scope := sanitizeBaseName(messageID)
	if scope == "" {
		scope = fmt.Sprintf("msg-%d-%s", time.Now().UnixNano(), shortRandHex(4))
	}
	dir := filepath.Join(root, scope)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		slog.Warn("orca: create attachments dir failed", "dir", dir, "error", err)
		return appendAttachmentNotes(prompt, []string{"附件目录创建失败，附件未能传入"}), savedAttachments{}
	}

	var saved savedAttachments
	var notes []string

	for i, img := range images {
		if len(img.Data) == 0 {
			continue
		}
		name := buildImageFileName(img, i)
		if len(saved.ImagePaths) >= maxImageCount {
			notes = append(notes, fmt.Sprintf("图片 %s 超过单次数量上限（%d 张），未传入", name, maxImageCount))
			continue
		}
		if len(img.Data) > maxAttachmentBytes {
			notes = append(notes, fmt.Sprintf("图片 %s 超过 50 MB 限制，未传入", name))
			continue
		}
		p, err := writeUniqueFile(dir, name, img.Data)
		if err != nil {
			slog.Warn("orca: write image attachment failed", "name", name, "error", err)
			notes = append(notes, fmt.Sprintf("图片 %s 保存失败，未传入", name))
			continue
		}
		saved.ImagePaths = append(saved.ImagePaths, mapAttachmentPath(p, pathMap))
	}

	for i, f := range files {
		if len(f.Data) == 0 {
			continue
		}
		name := sanitizeBaseName(f.FileName)
		if name == "" {
			name = fmt.Sprintf("file-%d", i+1)
		}
		if len(saved.FilePaths) >= maxFileCount {
			notes = append(notes, fmt.Sprintf("文件 %s 超过单次数量上限（%d 个），未传入", name, maxFileCount))
			continue
		}
		if len(f.Data) > maxAttachmentBytes {
			notes = append(notes, fmt.Sprintf("文件 %s 超过 50 MB 限制，未传入", name))
			continue
		}
		p, err := writeUniqueFile(dir, name, f.Data)
		if err != nil {
			slog.Warn("orca: write file attachment failed", "name", name, "error", err)
			notes = append(notes, fmt.Sprintf("文件 %s 保存失败，未传入", name))
			continue
		}
		saved.FilePaths = append(saved.FilePaths, mapAttachmentPath(p, pathMap))
	}

	return appendAttachmentNotes(prompt, notes), saved
}

func appendAttachmentNotes(prompt string, notes []string) string {
	if len(notes) == 0 {
		return prompt
	}
	if strings.TrimSpace(prompt) != "" {
		prompt += "\n\n"
	}
	return prompt + "（" + strings.Join(notes, "；") + "）"
}

func buildImageFileName(img core.ImageAttachment, idx int) string {
	mimeType := strings.ToLower(strings.TrimSpace(strings.SplitN(img.MimeType, ";", 2)[0]))
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType = strings.ToLower(strings.TrimSpace(strings.SplitN(http.DetectContentType(img.Data), ";", 2)[0]))
	}
	ext := core.ExtFromMime(mimeType)
	base := sanitizeBaseName(img.FileName)
	if base == "" {
		return fmt.Sprintf("image-%d%s", idx+1, ext)
	}
	if existingExt := filepath.Ext(base); existingExt == "" {
		return base + ext
	}
	return base
}

func sanitizeBaseName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '\x00') {
		return ""
	}
	return name
}

func writeUniqueFile(dir, name string, data []byte) (string, error) {
	for i := 0; ; i++ {
		candidate := name
		if i > 0 {
			ext := filepath.Ext(name)
			stem := strings.TrimSuffix(name, ext)
			candidate = fmt.Sprintf("%s_%d%s", stem, i, ext)
		}
		fullPath := filepath.Join(dir, candidate)
		f, err := os.OpenFile(fullPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(fullPath)
			return "", err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(fullPath)
			return "", err
		}
		return fullPath, nil
	}
}

func shortRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
