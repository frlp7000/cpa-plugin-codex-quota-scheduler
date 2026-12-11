package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const managementBasePath = "/plugins/" + PluginID

type SettingsPayload struct {
	EnableManagedQuotaDisable bool   `json:"enable_managed_quota_disable"`
	MaxLogEntries             int    `json:"max_log_entries"`
	LogRetention              string `json:"log_retention"`
	LifecycleEventLimit       int    `json:"lifecycle_event_limit"`
}

func settingsFromConfig(cfg Config) SettingsPayload {
	return SettingsPayload{cfg.EnableManagedQuotaDisable, cfg.MaxLogEntries, cfg.LogRetention.String(), cfg.LifecycleEventLimit}
}

type StatusAccount struct {
	AuthID       string     `json:"auth_id"`
	AuthIndex    string     `json:"auth_index"`
	Name         string     `json:"name"`
	Label        string     `json:"label,omitempty"`
	State        string     `json:"state"`
	Disabled     bool       `json:"disabled"`
	ResetAt      *time.Time `json:"reset_at,omitempty"`
	EnabledAt    *time.Time `json:"enabled_at,omitempty"`
	VerifiedAt   *time.Time `json:"verified_at,omitempty"`
	NextActionAt *time.Time `json:"next_action_at,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
	Events       []LogEntry `json:"events,omitempty"`
}

type StatusPayload struct {
	PluginID    string          `json:"plugin_id"`
	Version     string          `json:"version"`
	GeneratedAt time.Time       `json:"generated_at"`
	Settings    SettingsPayload `json:"settings"`
	Accounts    []StatusAccount `json:"accounts"`
	Logs        []LogEntry      `json:"logs"`
	Warning     string          `json:"warning,omitempty"`
}

func (m *RecoveryManager) Snapshot() StatusPayload {
	m.mu.Lock()
	var copy RecoveryData
	raw, _ := json.Marshal(m.data)
	_ = json.Unmarshal(raw, &copy)
	now := m.now()
	m.mu.Unlock()
	result := StatusPayload{PluginID: PluginID, Version: pluginVersion, GeneratedAt: now, Settings: settingsFromConfig(copy.Config), Accounts: []StatusAccount{}, Logs: []LogEntry{}}
	for i := len(copy.Logs) - 1; i >= 0; i-- {
		if !copy.Logs[i].At.Before(now.Add(-copy.Config.LogRetention)) {
			result.Logs = append(result.Logs, copy.Logs[i])
		}
	}
	auths, err := m.host.ListAuths()
	if err != nil {
		result.Warning = "暂时无法读取 CPA 账号列表；以下为插件保存的记录"
		for _, record := range copy.Records {
			result.Accounts = append(result.Accounts, statusFromRecord(record))
		}
	} else {
		for _, auth := range auths {
			if !strings.EqualFold(auth.Provider, "codex") {
				continue
			}
			account := StatusAccount{AuthID: auth.ID, AuthIndex: auth.AuthIndex, Name: auth.Name, Label: auth.Label, Disabled: auth.Disabled, State: "cpa_managed"}
			if auth.Disabled {
				account.State = "manual_disabled"
			}
			if record, ok := copy.Records[auth.AuthIndex]; ok {
				account = statusFromRecord(record)
				account.AuthID, account.Name, account.Label = auth.ID, auth.Name, auth.Label
				account.Disabled = auth.Disabled
				if !auth.Disabled && record.Phase == "disabled" {
					account.State = "cpa_managed"
				}
				if auth.Disabled && (record.Phase == "verified" || record.Phase == "pending_verification") {
					account.State = "manual_disabled"
				}
			}
			result.Accounts = append(result.Accounts, account)
		}
	}
	sort.Slice(result.Accounts, func(i, j int) bool {
		a, b := result.Accounts[i], result.Accounts[j]
		if actionPending(a.State) != actionPending(b.State) {
			return actionPending(a.State)
		}
		if a.ResetAt != nil && b.ResetAt != nil && !a.ResetAt.Equal(*b.ResetAt) {
			return a.ResetAt.Before(*b.ResetAt)
		}
		return a.Name < b.Name
	})
	return result
}

func optionalTime(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

func statusFromRecord(record RecoveryRecord) StatusAccount {
	return StatusAccount{
		AuthID: record.AuthID, AuthIndex: record.AuthIndex, Name: record.Name, State: record.Phase,
		Disabled: actionPending(record.Phase), ResetAt: optionalTime(record.ResetAt),
		EnabledAt: optionalTime(record.EnabledAt), VerifiedAt: optionalTime(record.VerifiedAt),
		NextActionAt: optionalTime(record.NextActionAt), LastError: record.LastError, Events: record.Events,
	}
}

func RegisterManagement() pluginapi.ManagementRegistrationResponse {
	return pluginapi.ManagementRegistrationResponse{
		Resources: []pluginapi.ResourceRoute{{Path: "/status", Menu: "Codex 自动恢复", Description: "Codex 额度耗尽自动停用与到期启用"}},
		Routes: []pluginapi.ManagementRoute{
			{Method: http.MethodGet, Path: managementBasePath + "/status", Description: "Account recovery status"},
			{Method: http.MethodGet, Path: managementBasePath + "/logs", Description: "Recovery event log"},
			{Method: http.MethodGet, Path: managementBasePath + "/settings", Description: "Read settings"},
			{Method: http.MethodPut, Path: managementBasePath + "/settings", Description: "Save settings"},
		},
	}
}

func jsonManagementResponse(status int, value any) pluginapi.ManagementResponse {
	raw, _ := json.Marshal(value)
	return pluginapi.ManagementResponse{StatusCode: status, Headers: http.Header{"Content-Type": {"application/json; charset=utf-8"}, "Cache-Control": {"no-store"}}, Body: raw}
}

func HandleManagementRequest(manager *RecoveryManager, req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	method := strings.ToUpper(req.Method)
	path := req.Path
	resourcePrefix := "/v0/resource" + managementBasePath
	managementPrefix := "/v0/management" + managementBasePath
	resource := path == resourcePrefix || strings.HasPrefix(path, resourcePrefix+"/")
	for _, prefix := range []string{resourcePrefix, managementPrefix, managementBasePath} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			path = strings.TrimPrefix(path, prefix)
			break
		}
	}
	if resource && (method != http.MethodGet || path != "/status") {
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "not found"})
	}
	if method == http.MethodGet && path == "/status" && (resource || req.Query.Get("format") != "json") {
		var body bytes.Buffer
		if err := statusTemplate.Execute(&body, nil); err != nil {
			return jsonManagementResponse(http.StatusInternalServerError, map[string]string{"error": "page rendering failed"})
		}
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": {"text/html; charset=utf-8"}, "Cache-Control": {"no-store"}}, Body: body.Bytes()}
	}
	if manager == nil {
		return jsonManagementResponse(http.StatusServiceUnavailable, map[string]string{"error": "停用恢复后台未启动，请检查插件加载及状态文件"})
	}
	switch {
	case method == http.MethodGet && path == "/status":
		return jsonManagementResponse(http.StatusOK, manager.Snapshot())
	case method == http.MethodGet && path == "/logs":
		return jsonManagementResponse(http.StatusOK, manager.Snapshot().Logs)
	case method == http.MethodGet && path == "/settings":
		manager.mu.Lock()
		cfg := manager.data.Config
		manager.mu.Unlock()
		return jsonManagementResponse(http.StatusOK, settingsFromConfig(cfg))
	case method == http.MethodPut && path == "/settings":
		var payload SettingsPayload
		if json.Unmarshal(req.Body, &payload) != nil || payload.MaxLogEntries <= 0 || payload.LifecycleEventLimit <= 0 {
			return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": "日志及历史条数必须为正整数"})
		}
		duration, err := time.ParseDuration(payload.LogRetention)
		if err != nil || duration <= 0 {
			return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": "日志保留时间必须为正数"})
		}
		cfg := Config{payload.EnableManagedQuotaDisable, payload.MaxLogEntries, duration, payload.LifecycleEventLimit}
		if err := manager.UpdateConfig(cfg); err != nil {
			return jsonManagementResponse(http.StatusInternalServerError, map[string]string{"error": "保存失败，请检查状态目录写入权限"})
		}
		return jsonManagementResponse(http.StatusOK, settingsFromConfig(cfg))
	default:
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "not found"})
	}
}
