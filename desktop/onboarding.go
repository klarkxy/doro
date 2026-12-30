package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/llm"
)

const (
	onboardingProtoOpenAI          = "openai"
	onboardingProtoOpenAIResponses = "openai-responses"
	onboardingProtoAnthropic       = "anthropic"
)

var onboardingProtocols = []string{
	onboardingProtoOpenAI,
	onboardingProtoOpenAIResponses,
	onboardingProtoAnthropic,
}

var onboardingEffortLabels = []string{"默认", "低", "中", "高"}

type onboardingState struct {
	protocol       *ui.Signal[string]
	baseURL        *ui.Signal[string]
	apiKey         *ui.Signal[string]
	modelID        *ui.Signal[string]
	effortLabel    *ui.Signal[string]
	fetchedModels  *ui.Signal[[]string]
	testing        *ui.Signal[bool]
	saving         *ui.Signal[bool]
	testOK         *ui.Signal[bool]
	testStatus     *ui.Signal[string]
	errText        *ui.Signal[string]
	corruptPath    *ui.Signal[string]
	existingHasKey *ui.Signal[bool]
	configPath     *ui.Signal[string]

	probeCancel context.CancelFunc
	probeSeq    uint64
}

func newOnboardingState() *onboardingState {
	return &onboardingState{
		protocol:       ui.NewSignal(onboardingProtoOpenAI),
		baseURL:        ui.NewSignal(""),
		apiKey:         ui.NewSignal(""),
		modelID:        ui.NewSignal(""),
		effortLabel:    ui.NewSignal("默认"),
		fetchedModels:  ui.NewSignalFunc([]string(nil), slices.Equal),
		testing:        ui.NewSignal(false),
		saving:         ui.NewSignal(false),
		testOK:         ui.NewSignal(false),
		testStatus:     ui.NewSignal(""),
		errText:        ui.NewSignal(""),
		corruptPath:    ui.NewSignal(""),
		existingHasKey: ui.NewSignal(false),
		configPath:     ui.NewSignal(""),
	}
}

var errProbeCrossOriginRedirect = errors.New("连接测试已拒绝跨来源重定向，以防止 API 密钥泄露给其他主机。")

func defaultBaseURLForProtocol(proto string) string {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case onboardingProtoAnthropic:
		return "https://api.anthropic.com/v1"
	default:
		return "https://api.openai.com/v1"
	}
}

func effectiveProbeBaseURL(proto, rawBase string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if trimmed != "" {
		return trimmed
	}
	return defaultBaseURLForProtocol(proto)
}

func onboardingAuthFamily(proto string) string {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case onboardingProtoAnthropic:
		return onboardingProtoAnthropic
	case onboardingProtoOpenAI, onboardingProtoOpenAIResponses:
		return onboardingProtoOpenAI
	default:
		return ""
	}
}

func normalizedURLOrigin(u *url.URL) (string, bool) {
	if u == nil {
		return "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return fmt.Sprintf("%s://%s:%s", scheme, host, port), true
}

func sameProbeURLOrigin(a, b *url.URL) bool {
	oa, okA := normalizedURLOrigin(a)
	ob, okB := normalizedURLOrigin(b)
	return okA && okB && oa == ob
}

func canonicalEndpointOrigin(proto, rawBase string) (origin string, authFamily string, ok bool) {
	proto = strings.ToLower(strings.TrimSpace(proto))
	if !slices.Contains(onboardingProtocols, proto) {
		return "", "", false
	}
	effBase := effectiveProbeBaseURL(proto, rawBase)
	parsed, err := url.Parse(effBase)
	if err != nil {
		return "", "", false
	}
	origin, ok = normalizedURLOrigin(parsed)
	if !ok {
		return "", "", false
	}
	return origin, onboardingAuthFamily(proto), true
}

func resolveRawMapProtocol(rawMap map[string]json.RawMessage) (proto string, explicitProvider string, supported bool) {
	readStr := func(key string) string {
		val, ok := rawMap[key]
		if !ok {
			return ""
		}
		var s string
		if json.Unmarshal(val, &s) == nil {
			return strings.ToLower(strings.TrimSpace(s))
		}
		return ""
	}
	proto = readStr("protocol")
	explicitProvider = readStr("provider")
	if proto == "" {
		proto = explicitProvider
	}
	return proto, explicitProvider, slices.Contains(onboardingProtocols, proto)
}

func evalPathResolvingParent(p string) string {
	clean := filepath.Clean(p)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	dir := filepath.Dir(clean)
	base := filepath.Base(clean)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(filepath.Clean(resolvedDir), base)
	}
	return clean
}

func sameConfigPath(a, b string) bool {
	ca := evalPathResolvingParent(a)
	cb := evalPathResolvingParent(b)
	if runtime.GOOS == "windows" {
		if strings.EqualFold(ca, cb) {
			return true
		}
	} else if ca == cb {
		return true
	}
	if fia, err := os.Stat(ca); err == nil {
		if fib, err := os.Stat(cb); err == nil && os.SameFile(fia, fib) {
			return true
		}
	}
	return false
}

func isWorkspaceConfigPathTarget(candidate string, wsDirs []string) bool {
	trimmed := strings.TrimSpace(candidate)
	if trimmed == "" {
		return false
	}
	clean := filepath.Clean(trimmed)
	resolved := evalPathResolvingParent(clean)
	// `.doro.json` is reserved exclusively for project/workspace configs and
	// must never receive plaintext API keys from the desktop wizard.
	if strings.EqualFold(filepath.Base(clean), ".doro.json") || strings.EqualFold(filepath.Base(resolved), ".doro.json") {
		return true
	}
	for _, dir := range wsDirs {
		d := strings.TrimSpace(dir)
		if d == "" {
			continue
		}
		wsCfg := filepath.Join(d, ".doro.json")
		if sameConfigPath(clean, wsCfg) {
			return true
		}
	}
	return false
}

func (a *workspace) workspaceConfigDirs() []string {
	seen := make(map[string]bool)
	var dirs []string
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		clean := filepath.Clean(d)
		key := clean
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if seen[key] {
			return
		}
		seen[key] = true
		dirs = append(dirs, clean)
	}
	add(a.dir)
	if a.projects != nil {
		for _, proj := range a.projects.Peek() {
			if proj == nil {
				continue
			}
			add(proj.Dir)
			add(proj.Boundary.PrimaryWorkDir)
			for _, wd := range proj.Boundary.WorkDirs {
				add(wd)
			}
		}
	}
	if a.sheets != nil {
		for _, sh := range a.sheets.Peek() {
			if sh == nil {
				continue
			}
			add(sh.project)
			if sh.cwd != nil {
				add(sh.cwd.Peek())
			}
			add(sh.boundary.PrimaryWorkDir)
			for _, wd := range sh.boundary.WorkDirs {
				add(wd)
			}
		}
	}
	if wd, err := os.Getwd(); err == nil {
		add(wd)
	}
	return dirs
}

func redactOnboardingError(msg, secret string) string {
	out := redactErrorLiterals(msg, nil)
	if sec := strings.TrimSpace(secret); sec != "" {
		out = strings.ReplaceAll(out, sec, "[已隐藏密钥]")
	}
	return out
}

func (a *workspace) resolveUserConfigTarget() (cfgPath string, explicitOnly bool, unsafeEnvPath string) {
	wsDirs := a.workspaceConfigDirs()
	if a.configPathFn != nil {
		if p := strings.TrimSpace(a.configPathFn()); p != "" {
			return p, true, ""
		}
	}
	if p := extractExtraCLIArgValue(a.extraCLIArgs, "config"); p != "" {
		if isWorkspaceConfigPathTarget(p, wsDirs) {
			if a.configGetenv != nil {
				return cli.UserDoroConfigPath(a.configGetenv, true), false, p
			}
			return cli.UserDoroConfigPath(os.Getenv, false), false, p
		}
		return p, true, ""
	}
	if a.configGetenv != nil {
		if p := strings.TrimSpace(a.configGetenv(cli.EnvConfigFile)); p != "" {
			if isWorkspaceConfigPathTarget(p, wsDirs) {
				return cli.UserDoroConfigPath(a.configGetenv, true), false, p
			}
			return p, true, ""
		}
		return cli.UserDoroConfigPath(a.configGetenv, true), false, ""
	}
	if p := strings.TrimSpace(os.Getenv(cli.EnvConfigFile)); p != "" {
		if isWorkspaceConfigPathTarget(p, wsDirs) {
			return cli.UserDoroConfigPath(os.Getenv, false), false, p
		}
		return p, true, ""
	}
	return cli.UserDoroConfigPath(os.Getenv, false), false, ""
}

func (a *workspace) resolveUserConfigPathChecked() (cfgPath string, unsafeEnvPath string) {
	p, _, unsafe := a.resolveUserConfigTarget()
	return p, unsafe
}

func (a *workspace) resolveUserConfigPath() string {
	p, _ := a.resolveUserConfigPathChecked()
	return p
}

func (a *workspace) openOnboardingDialog() {
	if a.onboarding == nil {
		a.onboarding = newOnboardingState()
	}
	ob := a.onboarding
	ob.probeSeq++
	if ob.probeCancel != nil {
		ob.probeCancel()
		ob.probeCancel = nil
	}
	// Always clear any transient API key before loading.
	ob.apiKey.Set("")
	ob.testing.Set(false)
	ob.saving.Set(false)
	ob.testOK.Set(false)
	ob.testStatus.Set("")
	ob.errText.Set("")
	ob.corruptPath.Set("")
	ob.existingHasKey.Set(false)

	cfgPath, unsafeEnvPath := a.resolveUserConfigPathChecked()
	ob.configPath.Set(cfgPath)
	a.loadExistingOnboardingConfig(cfgPath)
	if unsafeEnvPath != "" && ob.errText.Peek() == "" {
		ob.errText.Set("检测到环境变量 DORO_CONFIG 指向工作区配置文件（.doro.json 或其别名），已自动改用用户全局配置路径，不会向项目工作区写入 API 密钥。")
	}
	a.onboardingOpen.Set(true)
}

func (a *workspace) closeOnboardingDialog(asPureJS bool) {
	if a.onboarding != nil {
		a.onboarding.probeSeq++
		if a.onboarding.probeCancel != nil {
			a.onboarding.probeCancel()
			a.onboarding.probeCancel = nil
		}
		// Immediately wipe any unsaved API key from UI memory.
		a.onboarding.apiKey.Set("")
		a.onboarding.testing.Set(false)
		a.onboarding.saving.Set(false)
	}
	if asPureJS {
		a.onboardingDismissed = true
		a.onboardingBannerDismissed.Set(true)
	}
	a.onboardingOpen.Set(false)
	if a.c != nil && !a.closed.Load() {
		a.c.Post(a.focus)
	}
}

func (a *workspace) closeOnboarding() {
	if a.onboarding == nil {
		return
	}
	a.onboarding.probeSeq++
	if a.onboarding.probeCancel != nil {
		a.onboarding.probeCancel()
		a.onboarding.probeCancel = nil
	}
	a.onboarding.apiKey.Set("")
	a.onboarding.testing.Set(false)
	a.onboarding.saving.Set(false)
}

func (a *workspace) loadExistingOnboardingConfig(cfgPath string) {
	ob := a.onboarding
	if ob == nil {
		return
	}
	if strings.TrimSpace(cfgPath) == "" {
		ob.protocol.Set(onboardingProtoOpenAI)
		ob.baseURL.Set("")
		ob.modelID.Set("")
		ob.effortLabel.Set("默认")
		ob.fetchedModels.Set(nil)
		return
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			ob.protocol.Set(onboardingProtoOpenAI)
			ob.baseURL.Set("")
			ob.modelID.Set("")
			ob.effortLabel.Set("默认")
			ob.fetchedModels.Set(nil)
			return
		}
		ob.errText.Set("无法读取现有用户配置文件，请检查文件权限。")
		return
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil || rawMap == nil {
		ob.corruptPath.Set(cfgPath)
		ob.errText.Set("检测到现有 config.json 格式损坏。不会自动覆盖；你可以手动修复，或点击下方按钮备份旧文件并重新写入。")
		ob.protocol.Set(onboardingProtoOpenAI)
		ob.baseURL.Set("")
		ob.modelID.Set("")
		ob.effortLabel.Set("默认")
		ob.fetchedModels.Set(nil)
		return
	}

	readStr := func(key string) string {
		val, ok := rawMap[key]
		if !ok {
			return ""
		}
		var s string
		if json.Unmarshal(val, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	effCfg, effOK := a.resolveEffectiveSavedUserConfig(cfgPath)
	proto, _, supported := resolveRawMapProtocol(rawMap)
	baseURL := readStr("base_url")
	modelID := readStr("model")
	effStr := readStr("effort")
	if effOK {
		if effProto := strings.ToLower(strings.TrimSpace(effCfg.Protocol)); slices.Contains(onboardingProtocols, effProto) {
			proto = effProto
			supported = true
		}
		if baseURL == "" && strings.TrimSpace(effCfg.BaseURL) != "" {
			baseURL = strings.TrimSpace(effCfg.BaseURL)
		}
		if modelID == "" && strings.TrimSpace(effCfg.Model) != "" {
			modelID = strings.TrimSpace(effCfg.Model)
		}
		if effStr == "" && strings.TrimSpace(string(effCfg.Effort)) != "" {
			effStr = strings.TrimSpace(string(effCfg.Effort))
		}
	}
	if !supported {
		proto = onboardingProtoOpenAI
	}
	ob.protocol.Set(proto)
	ob.baseURL.Set(baseURL)
	ob.modelID.Set(modelID)
	// Only advertise saved-key reuse when the saved key's effective protocol and
	// endpoint origin can be resolved unambiguously through the shared user-config
	// loader (never silently forwarding a layered gateway key to an official host).
	_, originChanged, hasSaved := a.readExistingAPIKeyForTarget(cfgPath, proto, baseURL)
	ob.existingHasKey.Set(hasSaved && !originChanged)

	eff := llm.NormalizeEffort(effStr)
	if eff == "" {
		eff = llm.EffortDefault
	}
	lbl := effortLabel(eff)
	if !slices.Contains(onboardingEffortLabels, lbl) {
		lbl = "默认"
	}
	ob.effortLabel.Set(lbl)

	var models []string
	if rawModels, ok := rawMap["models"]; ok {
		_ = json.Unmarshal(rawModels, &models)
	}
	ob.fetchedModels.Set(normalizeModelIDList(models))
}

// resolveEffectiveSavedUserConfig runs the shared CLI user-config resolution
// (including lower-priority default user configs merged with ~/.doro/config.json)
// with all model/credential env overrides stripped, so the wizard knows the
// true protocol and base_url that a persisted api_key belongs to.
func (a *workspace) resolveEffectiveSavedUserConfig(cfgPath string) (cli.ModelConfig, bool) {
	cleanPath := strings.TrimSpace(cfgPath)
	if cleanPath == "" {
		return cli.ModelConfig{}, false
	}
	baseGetenv := os.Getenv
	customEnv := false
	if a.configGetenv != nil {
		baseGetenv = a.configGetenv
		customEnv = true
	}
	pathOnlyGetenv := func(k string) string {
		switch k {
		case "HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "LOCALAPPDATA", "HOMEDRIVE", "HOMEPATH", "SystemRoot", "WINDIR":
			return baseGetenv(k)
		default:
			return ""
		}
	}
	opts := cli.ModelConfigOptions{
		Getenv:               pathOnlyGetenv,
		SkipEffortValidation: true,
	}
	_, explicitOnly, _ := a.resolveUserConfigTarget()
	defaultUserPath := cli.UserDoroConfigPath(baseGetenv, customEnv)
	if explicitOnly || defaultUserPath == "" || !sameConfigPath(cleanPath, defaultUserPath) {
		opts.ConfigPath = cleanPath
	}
	eff, err := cli.ResolveModelConfigWithOptions(opts)
	if err != nil && !errors.Is(err, cli.ErrModelConfigMissing) {
		return cli.ModelConfig{}, false
	}
	return eff, true
}

func normalizeModelIDList(in []string) []string {
	var out []string
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		m := strings.TrimSpace(raw)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

func (a *workspace) readExistingAPIKey(cfgPath string) string {
	proto := onboardingProtoOpenAI
	baseURL := ""
	if a.onboarding != nil {
		proto = a.onboarding.protocol.Peek()
		baseURL = a.onboarding.baseURL.Peek()
	}
	key, _, _ := a.readExistingAPIKeyForTarget(cfgPath, proto, baseURL)
	return key
}

// readExistingAPIKeyForTarget returns the saved API key from cfgPath ONLY when
// the target protocol family and canonical endpoint origin (scheme/host/port)
// match the saved configuration's effective endpoint. If a saved key exists but
// the origin or auth protocol changed, it returns originChanged=true and "" so
// neither connection probes nor saves ever send an old key to a different host.
func (a *workspace) readExistingAPIKeyForTarget(cfgPath, targetProto, targetBaseURL string) (key string, originChanged bool, hasSaved bool) {
	if strings.TrimSpace(cfgPath) == "" {
		return "", false, false
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return "", false, false
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil || rawMap == nil {
		return "", false, false
	}
	readStr := func(k string) string {
		v, ok := rawMap[k]
		if !ok {
			return ""
		}
		var s string
		if json.Unmarshal(v, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	savedKey := readStr("api_key")
	if savedKey == "" {
		return "", false, false
	}
	// Resolve the saved key's true effective protocol and base_url via the shared
	// layered user-config merger so a gateway base_url inherited from a lower-priority
	// user config is never misread as the official provider endpoint.
	effCfg, effOK := a.resolveEffectiveSavedUserConfig(cfgPath)
	if !effOK {
		return "", true, true
	}
	if strings.TrimSpace(effCfg.APIKey) != savedKey {
		return "", true, true
	}
	savedProto := strings.ToLower(strings.TrimSpace(effCfg.Protocol))
	if !slices.Contains(onboardingProtocols, savedProto) {
		return "", true, true
	}
	savedBase := strings.TrimSpace(effCfg.BaseURL)
	if savedBase == "" {
		if ep := strings.ToLower(strings.TrimSpace(effCfg.ExplicitProvider)); ep != "" && !slices.Contains(onboardingProtocols, ep) {
			// Non-official provider preset without an explicit base_url: cannot
			// treat as official OpenAI/Anthropic; require explicit re-entry.
			return "", true, true
		}
	}
	savedOrigin, savedAuth, ok1 := canonicalEndpointOrigin(savedProto, savedBase)
	targetOrigin, targetAuth, ok2 := canonicalEndpointOrigin(targetProto, targetBaseURL)
	if !ok1 || !ok2 || savedOrigin != targetOrigin || savedAuth != targetAuth {
		return "", true, true
	}
	return savedKey, false, true
}

func probeModelEndpoint(ctx context.Context, client *http.Client, proto, baseURL, apiKey, requestedModel string) ([]string, error) {
	proto = strings.ToLower(strings.TrimSpace(proto))
	if !slices.Contains(onboardingProtocols, proto) {
		return nil, fmt.Errorf("不支持的协议 %q，请选择 openai、openai-responses 或 anthropic。", proto)
	}
	effBase := effectiveProbeBaseURL(proto, baseURL)
	parsed, err := url.Parse(effBase)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("Base URL 格式无效，请填写以 http:// 或 https:// 开头的完整地址。")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("请先输入 API Key 再测试连接。")
	}
	var probeClient http.Client
	if client != nil {
		probeClient = *client
	} else {
		probeClient = http.Client{Timeout: 10 * time.Second}
	}
	origCheck := probeClient.CheckRedirect
	probeClient.CheckRedirect = func(redirReq *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameProbeURLOrigin(via[0].URL, redirReq.URL) {
			redirReq.Header.Del("Authorization")
			redirReq.Header.Del("X-Api-Key")
			return errProbeCrossOriginRedirect
		}
		if origCheck != nil {
			return origCheck(redirReq, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	reqURL := effBase + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, errors.New("构建连接请求失败，请检查 Base URL 格式。")
	}
	req.Header.Set("Accept", "application/json")
	if proto == onboardingProtoAnthropic {
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := probeClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(err, errProbeCrossOriginRedirect) {
			return nil, errProbeCrossOriginRedirect
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("连接超时：模型网关未在限定时间内响应，请检查网络、代理或 Base URL，或先进入纯 JS 模式。")
		}
		return nil, errors.New("无法连接到模型网关（网络离线、DNS 失败或服务未启动）：请检查网络与 Base URL，或先进入纯 JS 模式。")
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("认证失败（HTTP %d）：请检查 API Key 是否正确、未过期且具备访问权限。", resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound:
		return nil, errors.New("接口返回 HTTP 404：请检查 Base URL 是否包含正确前缀（如 /v1）以及所选协议是否匹配。")
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, errors.New("服务端限流（HTTP 429）：请稍后重试连接。")
	case resp.StatusCode >= 500:
		return nil, fmt.Errorf("模型网关服务端异常（HTTP %d）：请稍后重试。", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("连接测试失败（HTTP %d）：请检查 Base URL、协议与凭据。", resp.StatusCode)
	}

	models := parseModelsListPayload(body)
	reqModel := strings.TrimSpace(requestedModel)
	if reqModel != "" && len(models) > 0 && !modelIDMatchesList(reqModel, models) {
		return models, fmt.Errorf("连接成功，但网关返回列表中未找到模型 %q；请从下方可用模型点击选择，或确认模型 ID。", reqModel)
	}
	return models, nil
}

func parseModelsListPayload(body []byte) []string {
	var envelope struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []any `json:"models"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil
	}
	var ids []string
	for _, item := range envelope.Data {
		if id := strings.TrimSpace(item.ID); id != "" {
			ids = append(ids, id)
		}
	}
	for _, raw := range envelope.Models {
		switch v := raw.(type) {
		case string:
			if id := strings.TrimSpace(v); id != "" {
				ids = append(ids, id)
			}
		case map[string]any:
			if id, ok := v["id"].(string); ok && strings.TrimSpace(id) != "" {
				ids = append(ids, strings.TrimSpace(id))
			} else if name, ok := v["name"].(string); ok && strings.TrimSpace(name) != "" {
				ids = append(ids, strings.TrimSpace(name))
			}
		}
	}
	out := normalizeModelIDList(ids)
	slices.Sort(out)
	return out
}

func modelIDMatchesList(target string, models []string) bool {
	if slices.Contains(models, target) {
		return true
	}
	if idx := strings.Index(target, "/"); idx > 0 && idx < len(target)-1 {
		short := target[idx+1:]
		if slices.Contains(models, short) {
			return true
		}
	}
	return false
}

func (a *workspace) testOnboardingConnection() {
	ob := a.onboarding
	if ob == nil || ob.testing.Peek() {
		return
	}
	proto := ob.protocol.Peek()
	baseURL := strings.TrimSpace(ob.baseURL.Peek())
	modelID := strings.TrimSpace(ob.modelID.Peek())
	apiKey := strings.TrimSpace(ob.apiKey.Peek())
	cfgPath := ob.configPath.Peek()
	if apiKey == "" {
		savedKey, originChanged, hasSaved := a.readExistingAPIKeyForTarget(cfgPath, proto, baseURL)
		if originChanged {
			ob.testOK.Set(false)
			ob.testStatus.Set("")
			ob.errText.Set("目标协议或服务地址已变更，为防止凭据泄露，不会自动复用原有 API Key；请重新输入新服务对应的 API Key。")
			return
		}
		if hasSaved {
			apiKey = savedKey
		}
	}
	if apiKey == "" {
		ob.testOK.Set(false)
		ob.testStatus.Set("")
		ob.errText.Set("请先输入 API Key 再测试连接（失败不会覆盖已有配置）。")
		return
	}

	if ob.probeCancel != nil {
		ob.probeCancel()
	}
	ob.probeSeq++
	seq := ob.probeSeq
	parentCtx := a.closeCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 12*time.Second)
	ob.probeCancel = cancel
	ob.testing.Set(true)
	ob.testOK.Set(false)
	ob.testStatus.Set("正在测试连接并获取模型列表…")
	ob.errText.Set("")

	client := a.probeHTTPClient
	post := a.c.Post
	go func() {
		models, err := probeModelEndpoint(ctx, client, proto, baseURL, apiKey, modelID)
		// Clear local secret copy promptly after request completes.
		keyCopy := apiKey
		apiKey = ""
		if a.closed.Load() || post == nil {
			cancel()
			return
		}
		post(func() {
			cancel()
			if a.closed.Load() || a.onboarding != ob || ob.probeSeq != seq {
				return
			}
			ob.testing.Set(false)
			if len(models) > 0 {
				ob.fetchedModels.Set(models)
				if strings.TrimSpace(ob.modelID.Peek()) == "" {
					ob.modelID.Set(models[0])
				}
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					ob.testStatus.Set("")
					return
				}
				ob.testOK.Set(false)
				ob.testStatus.Set("")
				ob.errText.Set(redactOnboardingError(err.Error(), keyCopy))
				return
			}
			ob.testOK.Set(true)
			ob.errText.Set("")
			if len(models) > 0 {
				ob.testStatus.Set(fmt.Sprintf("连接成功 · 发现 %d 个可用模型（现有配置尚未修改，点击“保存并应用”生效）", len(models)))
			} else {
				ob.testStatus.Set("连接成功 · 网关响应正常（如未返回列表，请手动填写模型 ID 后保存）")
			}
		})
	}()
}

// saveOnboardingConfig atomically saves model configuration into user-level
// config.json (0600) while preserving ALL existing providers, model_options,
// host_caps, guardrails, extra_secret_env_vars, and unknown JSON fields.
func (a *workspace) saveOnboardingConfig(backupCorrupt bool) error {
	ob := a.onboarding
	if ob == nil {
		return errors.New("配置面板未初始化")
	}
	cfgPath := strings.TrimSpace(ob.configPath.Peek())
	if cfgPath == "" {
		cfgPath = a.resolveUserConfigPath()
		ob.configPath.Set(cfgPath)
	}
	cleanPath := filepath.Clean(cfgPath)
	if cfgPath == "" || !filepath.IsAbs(cleanPath) {
		err := errors.New("无法解析用户全局配置目录，无法安全写入 config.json")
		ob.errText.Set(err.Error())
		return err
	}
	if isWorkspaceConfigPathTarget(cleanPath, a.workspaceConfigDirs()) {
		err := errors.New("拒绝将 API 密钥写入项目工作区配置文件（.doro.json）或其路径别名；请取消或修正 DORO_CONFIG 环境变量。")
		ob.errText.Set(err.Error())
		return err
	}

	proto := strings.ToLower(strings.TrimSpace(ob.protocol.Peek()))
	if !slices.Contains(onboardingProtocols, proto) {
		err := errors.New("请选择有效的协议（openai / openai-responses / anthropic）")
		ob.errText.Set(err.Error())
		return err
	}
	baseURL := strings.TrimSpace(ob.baseURL.Peek())
	if baseURL != "" {
		if parsed, err := url.Parse(baseURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			err := errors.New("Base URL 格式无效，请填写以 http:// 或 https:// 开头的地址（或留空使用官方默认）")
			ob.errText.Set(err.Error())
			return err
		}
	}
	modelID := strings.TrimSpace(ob.modelID.Peek())
	if modelID == "" {
		err := errors.New("请输入或选择一个模型 ID")
		ob.errText.Set(err.Error())
		return err
	}

	// Load existing JSON preserving ALL unknown & non-model keys.
	rawMap := map[string]json.RawMessage{}
	if existingBytes, err := os.ReadFile(cleanPath); err == nil {
		existingBytes = bytes.TrimPrefix(existingBytes, []byte{0xEF, 0xBB, 0xBF})
		if unmarshalErr := json.Unmarshal(existingBytes, &rawMap); unmarshalErr != nil || rawMap == nil {
			if !backupCorrupt {
				ob.corruptPath.Set(cleanPath)
				err := errors.New("现有 config.json 语法损坏，已拒绝覆盖；请先修复或点击“备份损坏配置并重写”。")
				ob.errText.Set(err.Error())
				return err
			}
			bakPath := fmt.Sprintf("%s.corrupt-%d.bak", cleanPath, time.Now().UnixNano())
			if renErr := os.Rename(cleanPath, bakPath); renErr != nil {
				err := fmt.Errorf("备份损坏配置文件失败：%w", renErr)
				ob.errText.Set(err.Error())
				return err
			}
			rawMap = map[string]json.RawMessage{}
			ob.corruptPath.Set("")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		err := fmt.Errorf("读取现有配置失败：%w", err)
		ob.errText.Set(err.Error())
		return err
	}

	typedKey := strings.TrimSpace(ob.apiKey.Peek())
	effectiveKey := typedKey
	if effectiveKey == "" {
		savedKey, originChanged, hasSaved := a.readExistingAPIKeyForTarget(cleanPath, proto, baseURL)
		if originChanged {
			err := errors.New("目标协议或服务地址已变更，为防止凭据泄露，不会自动复用原有 API Key；请重新输入新服务对应的 API Key。")
			ob.errText.Set(err.Error())
			return err
		}
		if hasSaved {
			effectiveKey = savedKey
		}
	}
	if effectiveKey == "" {
		err := errors.New("请输入 API Key（将写入用户全局 ~/.doro/config.json，权限 0600）")
		ob.errText.Set(err.Error())
		return err
	}

	eff := effortFromLabel(ob.effortLabel.Peek())
	// Merge models: chosen model first, followed by previously saved models & fetched models (capped).
	var existingModels []string
	if rawModels, ok := rawMap["models"]; ok {
		_ = json.Unmarshal(rawModels, &existingModels)
	}
	mergedModels := make([]string, 0, 1+len(existingModels)+len(ob.fetchedModels.Peek()))
	mergedModels = append(mergedModels, modelID)
	mergedModels = append(mergedModels, existingModels...)
	for _, fm := range ob.fetchedModels.Peek() {
		if len(mergedModels) >= 24 {
			break
		}
		mergedModels = append(mergedModels, fm)
	}
	mergedModels = normalizeModelIDList(mergedModels)

	nextRawMap := make(map[string]json.RawMessage, len(rawMap)+6)
	for k, v := range rawMap {
		nextRawMap[k] = v
	}
	marshalField := func(v any) json.RawMessage {
		b, _ := json.Marshal(v)
		return json.RawMessage(b)
	}
	savedProto, savedProvider, _ := resolveRawMapProtocol(rawMap)
	nextRawMap["protocol"] = marshalField(proto)
	if savedProvider != "" && (slices.Contains(onboardingProtocols, savedProvider) || savedProto != proto) {
		delete(nextRawMap, "provider")
	}
	effectiveBaseURL := effectiveProbeBaseURL(proto, baseURL)
	nextRawMap["base_url"] = marshalField(effectiveBaseURL)
	nextRawMap["model"] = marshalField(modelID)
	nextRawMap["models"] = marshalField(mergedModels)
	nextRawMap["api_key"] = marshalField(effectiveKey)
	if eff != "" && eff != llm.EffortDefault {
		nextRawMap["effort"] = marshalField(string(eff))
	} else {
		delete(nextRawMap, "effort")
	}

	// Validate the fully merged config through the shared CLI resolution pipeline
	// (including multi-file user config precedence, model_options, workspace .doro.json,
	// env overrides, effort/capability validation, and final endpoint origin check)
	// BEFORE replacing the working config on disk.
	if err := a.validateMergedOnboardingConfig(cleanPath, proto, effectiveBaseURL, nextRawMap, effectiveKey); err != nil {
		safeErr := redactOnboardingError(err.Error(), effectiveKey)
		ob.errText.Set("配置校验未通过（未写入磁盘）：" + safeErr)
		return errors.New(safeErr)
	}

	if err := writeJSONMapAtomic0600(cleanPath, nextRawMap); err != nil {
		safeErr := redactOnboardingError(err.Error(), effectiveKey)
		ob.errText.Set("保存配置文件失败：" + safeErr)
		return errors.New(safeErr)
	}

	// Scrub plaintext API key from UI signal immediately after atomic save.
	ob.apiKey.Set("")
	ob.existingHasKey.Set(true)
	ob.corruptPath.Set("")
	ob.errText.Set("")
	ob.testStatus.Set("配置已安全保存至 " + filepath.ToSlash(cleanPath))
	a.onboardingBannerDismissed.Set(true)
	a.onboardingOpen.Set(false)

	// Open a fresh window so the saved model config activates immediately without
	// disrupting any existing windows or losing their drafts / JS variables.
	if err := a.addSheet(); err != nil {
		a.errorText.Set("配置已保存，但新建窗口加载配置失败：" + redactOnboardingError(err.Error(), effectiveKey))
	} else {
		a.errorText.Set("")
	}
	if a.c != nil && !a.closed.Load() {
		a.c.Post(a.focus)
	}
	return nil
}

func defaultUserConfigPathForEnv(getenv func(string) string, customEnv bool) string {
	if !customEnv || getenv == nil {
		return cli.DefaultConfigPath()
	}
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "doro", "config.json")
	}
	if appData := strings.TrimSpace(getenv("APPDATA")); appData != "" && filepath.IsAbs(appData) {
		return filepath.Join(appData, "doro", "config.json")
	}
	if home := strings.TrimSpace(getenv("HOME")); home != "" && filepath.IsAbs(home) {
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, "Library", "Application Support", "doro", "config.json")
		}
		return filepath.Join(home, ".config", "doro", "config.json")
	}
	return ""
}

func copyFileIfExists(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dst, raw, 0o600)
}

func (a *workspace) validateMergedOnboardingConfig(targetPath, wantProto, wantBaseURL string, payload map[string]json.RawMessage, effectiveKey string) error {
	wantOrigin, wantAuth, okWant := canonicalEndpointOrigin(wantProto, wantBaseURL)
	if !okWant {
		return errors.New("目标协议或服务地址无效")
	}

	var tmpPath string
	var cleanup func()
	targetDir := filepath.Dir(filepath.Clean(targetPath))
	if fi, err := os.Stat(targetDir); err == nil && fi.IsDir() {
		f, err := os.CreateTemp(targetDir, ".doro-validate-*.json.tmp")
		if err != nil {
			return err
		}
		tmpPath = f.Name()
		_ = f.Close()
		cleanup = func() { _ = os.Remove(tmpPath) }
	} else {
		tmpDir, err := os.MkdirTemp("", "doro-onboarding-validate-*")
		if err != nil {
			return err
		}
		tmpPath = filepath.Join(tmpDir, "config.json")
		cleanup = func() { _ = os.RemoveAll(tmpDir) }
	}
	defer cleanup()

	if err := writeJSONMapAtomic0600(tmpPath, payload); err != nil {
		return err
	}

	workDir := a.dir
	var workDirs []string
	if a.sheets != nil {
		if cur := a.activeOrNil(); cur != nil {
			if cur.project != "" {
				workDir = cur.project
			}
			if len(cur.boundary.WorkDirs) > 0 {
				workDirs = slices.Clone(cur.boundary.WorkDirs)
			}
		}
	}
	customEnv := a.configGetenv != nil
	getenv := a.configGetenv
	if getenv == nil {
		getenv = os.Getenv
	}
	verifyResolved := func(cfg cli.ModelConfig) error {
		gotOrigin, gotAuth, okGot := canonicalEndpointOrigin(cfg.Protocol, cfg.BaseURL)
		gotBaseURL := effectiveProbeBaseURL(cfg.Protocol, cfg.BaseURL)
		if !okGot || gotOrigin != wantOrigin || gotAuth != wantAuth ||
			!strings.EqualFold(gotBaseURL, wantBaseURL) ||
			strings.TrimSpace(cfg.APIKey) != effectiveKey {
			return errors.New("最终合并配置解析到的目标协议、服务地址或凭据来源与向导选择不一致（可能被环境变量或更高优先级配置文件覆盖），已拒绝保存以防止凭据发往错误服务。")
		}
		if _, err := llm.NewClient(cfg.ToLLMConfig()); err != nil {
			return err
		}
		return nil
	}

	// 1. Validate the candidate file directly with workspace .doro.json & env overrides.
	directResolved, err := cli.ResolveModelConfigWithOptions(cli.ModelConfigOptions{
		ConfigPath:      tmpPath,
		WorkDir:         workDir,
		WorkDirs:        workDirs,
		FallbackWorkDir: a.dir,
		Getenv:          getenv,
	})
	if err != nil {
		return err
	}
	if err := verifyResolved(directResolved); err != nil {
		return err
	}

	// 2. When no explicit DORO_CONFIG override is active, also validate the real
	// multi-file user config precedence (%APPDATA%/XDG default config + ~/.doro/config.json
	// + workspace .doro.json + env overrides) that new windows will load.
	envCfgPath := strings.TrimSpace(getenv(cli.EnvConfigFile))
	if envCfgPath == "" || isWorkspaceConfigPathTarget(envCfgPath, a.workspaceConfigDirs()) {
		realDefault := defaultUserConfigPathForEnv(getenv, customEnv)
		realUser := cli.UserDoroConfigPath(getenv, customEnv)
		matchesDefault := realDefault != "" && sameConfigPath(targetPath, realDefault)
		matchesUser := realUser != "" && sameConfigPath(targetPath, realUser)
		if matchesDefault || matchesUser {
			stageRoot, err := os.MkdirTemp("", "doro-onboarding-hierarchy-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(stageRoot)
			stageHome := filepath.Join(stageRoot, "home")
			stageXDG := filepath.Join(stageRoot, "xdg")
			// cli.ResolveModelConfigWithOptions with custom Getenv checks XDG_CONFIG_HOME
			// first on all OSes, so pinning XDG_CONFIG_HOME=stageXDG and APPDATA=""
			// deterministically exercises [stagedDefault, stagedUser] precedence everywhere.
			stagedGetenv := func(k string) string {
				switch k {
				case "HOME", "USERPROFILE":
					return stageHome
				case "APPDATA":
					return ""
				case "XDG_CONFIG_HOME":
					return stageXDG
				case cli.EnvConfigFile:
					return ""
				default:
					return getenv(k)
				}
			}
			stagedDefault := filepath.Join(stageXDG, "doro", "config.json")
			stagedUser := cli.UserDoroConfigPath(stagedGetenv, true)

			if realDefault != "" && !matchesDefault {
				if err := copyFileIfExists(realDefault, stagedDefault); err != nil {
					return err
				}
			}
			if realUser != "" && !matchesUser && stagedUser != "" {
				if err := copyFileIfExists(realUser, stagedUser); err != nil {
					return err
				}
			}
			if matchesDefault {
				if err := writeJSONMapAtomic0600(stagedDefault, payload); err != nil {
					return err
				}
			} else if stagedUser != "" {
				if err := writeJSONMapAtomic0600(stagedUser, payload); err != nil {
					return err
				}
			}
			mergedResolved, err := cli.ResolveModelConfigWithOptions(cli.ModelConfigOptions{
				WorkDir:         workDir,
				WorkDirs:        workDirs,
				FallbackWorkDir: a.dir,
				Getenv:          stagedGetenv,
			})
			if err != nil {
				return err
			}
			if err := verifyResolved(mergedResolved); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeJSONMapAtomic0600(path string, payload map[string]json.RawMessage) error {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("refusing to write config to non-absolute path %q", path)
	}
	dir := filepath.Dir(clean)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".config-*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, clean); err != nil {
		cleanup()
		return err
	}
	_ = os.Chmod(clean, 0o600)
	return nil
}

func (a *workspace) onboardingBanner() {
	ui.Show(func() bool {
		if a.onboardingBannerDismissed.Get() {
			return false
		}
		cur := a.active()
		return cur.state.Get() == stateHot &&
			!cur.ended.Get() &&
			cur.model.Get() == "" &&
			cur.modelState.Get() != modelStateNested
	}, func() {
		ui.Row().Style(s.Padding(8, 14), s.Align(s.Center), s.Gap(10), s.Background(side)).Children(func() {
			ui.Icon(icon.Must("sparkles")).Style(s.Width(16), s.Height(16), s.TextColor(pink), s.Shrink(0))
			ui.Text(func() string {
				if a.active().modelState.Get() == modelStateBroken {
					return "模型配置异常（当前以纯 JS 模式运行）。你可以在应用内重新配置或修复模型连接。"
				}
				return "欢迎使用 doro！当前运行在纯 JS 模式；配置模型网关后即可启用 AI 编程协作。"
			}).Style(s.FontSize(12), s.Grow(1), s.MinWidth(0))
			ui.PrimaryButton("配置模型").KeepFocus().OnClick(a.openOnboardingDialog).Style(s.FontSize(12), s.Padding(4, 10))
			ui.Button("进入纯 JS 模式").KeepFocus().OnClick(func() {
				a.onboardingDismissed = true
				a.onboardingBannerDismissed.Set(true)
				a.focus()
			}).Style(s.FontSize(12), s.Padding(4, 10))
		})
		ui.Divider()
	})
}

func (a *workspace) onboardingDialog() {
	if a.onboarding == nil {
		a.onboarding = newOnboardingState()
	}
	ob := a.onboarding
	ui.Dialog(a.onboardingOpen, func(panel ui.Element) {
		panel.Style(s.Width(520), s.MaxWidth(560), s.Padding(20), s.Gap(12), s.Background(surface), s.Radius(12))
		panel.OnShortcut(0, ui.KeyEscape, func() { a.closeOnboardingDialog(false) })

		ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Icon(icon.Must("sparkles")).Style(s.Width(18), s.Height(18), s.TextColor(pink))
			ui.Text("模型与提供商配置").Style(s.FontWeight(s.Semibold), s.FontSize(16), s.Grow(1))
			kit.Chip("全局配置 0600", ink)
		})
		ui.Text("配置后将原子保存至用户全局配置文件（~/.doro/config.json），完整保留你已有的其他提供商与高级字段；不会写入项目工作区。").Style(muted, s.FontSize(12))

		ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
			ui.Text("提供商协议").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			choice.Segments("提供商协议", onboardingProtocols, ob.protocol)
		})

		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			ui.Text("API Base URL（留空使用官方默认地址）").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.TextInput(ob.baseURL).Placeholder(func() string {
				return "默认：" + defaultBaseURLForProtocol(ob.protocol.Get())
			}).Label("API Base URL")
		})

		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Text("API Key（遮罩输入，不回显、不写入对话或日志）").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.Grow(1))
				ui.Show(func() bool { return ob.existingHasKey.Get() }, func() {
					kit.Chip("已保存密钥", ink)
				})
			})
			ui.TextInput(ob.apiKey).Password(true).Placeholder(func() string {
				if ob.existingHasKey.Get() {
					return "留空以保留已保存的 API Key，或输入新密钥覆盖"
				}
				return "输入 API Key（不会以明文展示）"
			}).Label("API Key")
		})

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Button(func() string {
				if ob.testing.Get() {
					return "正在测试连接…"
				}
				if ob.errText.Get() != "" {
					return "重试连接"
				}
				return "测试连接"
			}).Disabled(func() bool { return ob.testing.Get() || ob.saving.Get() }).OnClick(a.testOnboardingConnection)
			ui.Text("失败不会修改或覆盖当前已有配置。").Style(muted, s.FontSize(11), s.Grow(1), s.MinWidth(0))
		})

		ui.Show(func() bool { return ob.testStatus.Get() != "" }, func() {
			ui.Row().Style(s.Width(s.Fill), s.Padding(8, 10), s.Radius(6), s.Background(side), s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Icon(icon.Must("check-circle-2")).Style(s.Width(14), s.Height(14), s.TextColor(s.Palette.Success), s.Shrink(0))
				ui.Text(ob.testStatus).Style(s.FontSize(12), s.TextColor(s.Palette.Success), s.Grow(1), s.MinWidth(0))
			})
		})

		ui.Show(func() bool { return ob.errText.Get() != "" }, func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(8, 10), s.Radius(6), s.Background(s.Palette.Danger.Alpha(0.08)), s.BorderWidth(1), s.BorderColor(s.Palette.Danger.Alpha(0.35)), s.Gap(6)).Children(func() {
				ui.Text(ob.errText).Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
				ui.Show(func() bool { return ob.corruptPath.Get() != "" }, func() {
					ui.Row().Style(s.Gap(8)).Children(func() {
						ui.Button("备份损坏配置并重写").OnClick(func() {
							_ = a.saveOnboardingConfig(true)
						}).Style(s.FontSize(12), s.Padding(4, 10))
					})
				})
			})
		})

		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			ui.Text("默认模型 ID（可手动输入，或从连接测试返回的模型中点选）").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.TextInput(ob.modelID).Placeholder("例如 gpt-4o / claude-sonnet-4-20250514 / deepseek-chat").Label("模型 ID")
			ui.DynamicOn(func() string {
				return strings.Join(ob.fetchedModels.Get(), "\x00") + "\x01" + ob.modelID.Get()
			}, func(_ string) {
				models := ob.fetchedModels.Peek()
				if len(models) == 0 {
					return
				}
				shown := models
				if len(shown) > 12 {
					shown = shown[:12]
				}
				ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(6), s.Padding(4, 0, 0, 0)).Children(func() {
					for _, m := range shown {
						id := m
						selected := ob.modelID.Peek() == id
						btn := ui.Button(id).OnClick(func() {
							ob.modelID.Set(id)
							ob.errText.Set("")
						}).Style(s.FontSize(11), s.Padding(3, 8))
						if selected {
							btn.Style(s.BorderColor(pink), s.TextColor(pink))
						}
					}
				})
			})
		})

		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			ui.Text("默认推理强度").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			choice.Segments("默认推理强度", onboardingEffortLabels, ob.effortLabel)
		})

		ui.Text(func() string {
			p := ob.configPath.Get()
			if p == "" {
				p = "~/.doro/config.json"
			}
			return fmt.Sprintf("作用域说明：此处保存将写入全局 %s；平时在窗口顶栏切换模型/推理强度仅作用于当前窗口，不影响全局文件。", filepath.ToSlash(p))
		}).Style(muted, s.FontSize(11))

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Padding(4, 0, 0, 0)).Children(func() {
			ui.Button("进入纯 JS 模式").OnClick(func() { a.closeOnboardingDialog(true) })
			ui.Spacer()
			ui.Button("取消").OnClick(func() { a.closeOnboardingDialog(false) })
			ui.PrimaryButton("保存并应用").Disabled(func() bool { return ob.testing.Get() || ob.saving.Get() }).OnClick(func() {
				_ = a.saveOnboardingConfig(false)
			})
		})
	})
}
