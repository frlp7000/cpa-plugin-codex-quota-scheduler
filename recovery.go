package main

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const hostWriteRetryInterval = time.Minute

type RecoveryManager struct {
	mu     sync.Mutex
	host   HostClient
	path   string
	data   RecoveryData
	now    func() time.Time
	events chan pluginapi.UsageRecord
	wake   chan struct{}
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
}

func NewRecoveryManager(host HostClient, path string, cfg Config, now func() time.Time) (*RecoveryManager, error) {
	if now == nil {
		now = time.Now
	}
	data, err := loadRecoveryData(path, NormalizeConfig(cfg))
	if err != nil {
		return nil, err
	}
	return &RecoveryManager{
		host: host, path: path, data: data, now: now,
		events: make(chan pluginapi.UsageRecord, 128), wake: make(chan struct{}, 1),
		stop: make(chan struct{}), done: make(chan struct{}),
	}, nil
}

func (m *RecoveryManager) Start() { go m.run() }

func (m *RecoveryManager) Stop() {
	m.once.Do(func() { close(m.stop) })
	<-m.done
}

func (m *RecoveryManager) Enqueue(record pluginapi.UsageRecord) {
	select {
	case <-m.stop:
		return
	default:
	}
	select {
	case m.events <- record:
	case <-m.stop:
	}
}

func (m *RecoveryManager) run() {
	defer close(m.done)
	var retryNotBefore time.Time
	for {
		delay, scheduled := m.nextDelay()
		if scheduled && retryNotBefore.After(m.now()) && delay < retryNotBefore.Sub(m.now()) {
			delay = retryNotBefore.Sub(m.now())
		}
		var timer *time.Timer
		var deadline <-chan time.Time
		if scheduled {
			timer = time.NewTimer(delay)
			deadline = timer.C
		}
		select {
		case <-m.stop:
			if timer != nil {
				timer.Stop()
			}
			for {
				select {
				case record := <-m.events:
					_ = m.ProcessUsage(record)
				default:
					return
				}
			}
		case record := <-m.events:
			_ = m.ProcessUsage(record)
		case <-deadline:
			if err := m.RunDue(); err != nil {
				retryNotBefore = m.now().Add(hostWriteRetryInterval)
			} else {
				retryNotBefore = time.Time{}
			}
		case <-m.wake:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (m *RecoveryManager) nextDelay() (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var next time.Time
	for _, record := range m.data.Records {
		if !actionPending(record.Phase) {
			continue
		}
		if next.IsZero() || record.NextActionAt.Before(next) {
			next = record.NextActionAt
		}
	}
	if next.IsZero() {
		return 0, false
	}
	delay := next.Sub(m.now())
	if delay < 0 {
		delay = 0
	}
	return delay, true
}

func actionPending(phase string) bool {
	return phase == "disable_pending" || phase == "disabled" || phase == "enable_pending"
}

// Every host write has a durable plan first. Only commit state in memory after
// the atomic state file is saved, so a failed save cannot authorize a write.
func (m *RecoveryManager) updateLocked(change func(*RecoveryData)) error {
	raw, err := json.Marshal(m.data)
	if err != nil {
		return err
	}
	var next RecoveryData
	if err := json.Unmarshal(raw, &next); err != nil {
		return err
	}
	change(&next)
	if err := saveRecoveryData(m.path, next); err != nil {
		return err
	}
	m.data = next
	return nil
}

func appendLog(data *RecoveryData, entry LogEntry) {
	cutoff := entry.At.Add(-data.Config.LogRetention)
	kept := data.Logs[:0]
	for _, log := range data.Logs {
		if !log.At.Before(cutoff) {
			kept = append(kept, log)
		}
	}
	data.Logs = append(kept, entry)
	if extra := len(data.Logs) - data.Config.MaxLogEntries; extra > 0 {
		data.Logs = append([]LogEntry(nil), data.Logs[extra:]...)
	}
	if record, ok := data.Records[entry.AuthIndex]; ok {
		record.Events = append(record.Events, entry)
		if extra := len(record.Events) - data.Config.LifecycleEventLimit; extra > 0 {
			record.Events = append([]LogEntry(nil), record.Events[extra:]...)
		}
		data.Records[entry.AuthIndex] = record
	}
}

func (m *RecoveryManager) logLocked(index, event, level, message string) error {
	return m.updateLocked(func(data *RecoveryData) {
		appendLog(data, LogEntry{At: m.now(), AuthIndex: index, Event: event, Level: level, Message: message})
	})
}

func (m *RecoveryManager) ProcessUsage(usage pluginapi.UsageRecord) error {
	if !strings.EqualFold(usage.Provider, "codex") {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !usage.RequestedAt.IsZero() {
		for _, record := range m.data.Records {
			matches := (usage.AuthIndex != "" && usage.AuthIndex == record.AuthIndex) ||
				(usage.AuthIndex == "" && usage.AuthID != "" && usage.AuthID == record.AuthID)
			if matches && !record.EnabledAt.IsZero() && usage.RequestedAt.Before(record.EnabledAt) {
				// A request started before re-enabling cannot validate the new
				// window or pause it again from delayed failure feedback.
				return nil
			}
		}
	}
	if !usage.Failed {
		return m.confirmSuccessLocked(usage)
	}
	resetAt, exhausted := quotaFailureDeadline(usage, m.now())
	if !exhausted || !m.data.Config.EnableManagedQuotaDisable {
		return nil
	}
	if resetAt.IsZero() {
		return m.logLocked(usage.AuthIndex, "delegated", "info", "额度耗尽但缺少有效重置时间，交由 CPA 冷却处理")
	}
	auths, err := m.host.ListAuths()
	if err != nil {
		return m.logLocked(usage.AuthIndex, "disable_failed", "error", "读取 CPA 账号列表失败，未停用账号")
	}
	var entry pluginapi.HostAuthFileEntry
	for _, auth := range auths {
		if strings.EqualFold(auth.Provider, "codex") && ((usage.AuthIndex != "" && auth.AuthIndex == usage.AuthIndex) || (usage.AuthIndex == "" && usage.AuthID != "" && auth.ID == usage.AuthID)) {
			entry = auth
			break
		}
	}
	if entry.AuthIndex == "" || entry.RuntimeOnly {
		return m.logLocked(usage.AuthIndex, "delegated", "warn", "无法确认对应的 Codex 认证文件，交由 CPA 处理")
	}
	response, raw, disabled, err := m.readAuth(entry.AuthIndex)
	if err != nil {
		return m.logLocked(entry.AuthIndex, "disable_failed", "error", "读取 CPA 认证文件失败，未停用账号")
	}
	fingerprint, err := authFingerprint(response.JSON, entry.AuthIndex)
	if err != nil {
		return m.logLocked(entry.AuthIndex, "delegated", "warn", err.Error())
	}
	previous, owned := m.data.Records[entry.AuthIndex]
	owned = owned && (actionPending(previous.Phase) || previous.Phase == "pending_verification") && previous.Fingerprint == fingerprint
	if disabled && !owned {
		return m.logLocked(entry.AuthIndex, "manual_disabled", "info", "账号已被人工或其他组件停用，插件不接管")
	}
	if response.Name == "" {
		response.Name = entry.Name
	}
	record := RecoveryRecord{
		AuthID: entry.ID, AuthIndex: entry.AuthIndex, Name: response.Name,
		Phase: "disable_pending", ResetAt: resetAt, DisabledAt: m.now(),
		NextActionAt: m.now(), Fingerprint: fingerprint, Events: previous.Events,
	}
	if err := m.updateLocked(func(data *RecoveryData) {
		data.Records[entry.AuthIndex] = record
		appendLog(data, LogEntry{At: m.now(), AuthIndex: entry.AuthIndex, Event: "disable_planned", Level: "info", Message: "确认额度耗尽，准备停用至上游重置时间"})
	}); err != nil {
		return err
	}
	return m.applyDisableLocked(record, raw, disabled)
}

func (m *RecoveryManager) readAuth(index string) (pluginapi.HostAuthGetResponse, map[string]json.RawMessage, bool, error) {
	response, err := m.host.GetAuth(index)
	if err != nil {
		return response, nil, false, errors.New("读取认证文件失败")
	}
	if response.AuthIndex != "" && response.AuthIndex != index {
		return response, nil, false, errors.New("认证文件索引不匹配")
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(response.JSON, &raw) != nil || raw == nil {
		return response, nil, false, errors.New("认证文件不是有效 JSON 对象")
	}
	var disabled bool
	if value, present := raw["disabled"]; present && json.Unmarshal(value, &disabled) != nil {
		return response, nil, false, errors.New("认证文件停用标记无效")
	}
	return response, raw, disabled, nil
}

func (m *RecoveryManager) writeFlag(name string, raw map[string]json.RawMessage, disabled bool) error {
	if !strings.HasSuffix(strings.ToLower(name), ".json") {
		return errors.New("缺少有效认证文件名")
	}
	raw["disabled"], _ = json.Marshal(disabled)
	encoded, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return m.host.SaveAuth(name, encoded)
}

func (m *RecoveryManager) applyDisableLocked(record RecoveryRecord, raw map[string]json.RawMessage, disabled bool) error {
	if !disabled {
		if err := m.writeFlag(record.Name, raw, true); err != nil {
			return m.retryLocked(record, "disable_failed", "停用写入失败，稍后重试")
		}
	}
	record.Phase = "disabled"
	record.NextActionAt = record.ResetAt
	record.LastError = ""
	return m.saveRecordLocked(record, "disabled", "info", "已在 CPA 中停用，等待重置时间")
}

func (m *RecoveryManager) saveRecordLocked(record RecoveryRecord, event, level, message string) error {
	return m.updateLocked(func(data *RecoveryData) {
		data.Records[record.AuthIndex] = record
		appendLog(data, LogEntry{At: m.now(), AuthIndex: record.AuthIndex, Event: event, Level: level, Message: message})
	})
}

func (m *RecoveryManager) retryLocked(record RecoveryRecord, event, message string) error {
	record.NextActionAt = m.now().Add(hostWriteRetryInterval)
	record.LastError = message
	return m.saveRecordLocked(record, event, "error", message)
}

func (m *RecoveryManager) RunDue() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var indices []string
	for index, record := range m.data.Records {
		if actionPending(record.Phase) && !record.NextActionAt.After(m.now()) {
			indices = append(indices, index)
		}
	}
	if len(indices) == 0 {
		return nil
	}
	sort.Strings(indices)
	auths, listErr := m.host.ListAuths()
	var firstErr error
	for _, index := range indices {
		record := m.data.Records[index]
		var err error
		if listErr != nil {
			err = m.retryLocked(record, "enable_failed", "读取 CPA 账号列表失败，保留停用状态并稍后重试")
		} else {
			err = m.reconcileLocked(record, auths)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (m *RecoveryManager) reconcileLocked(record RecoveryRecord, auths []pluginapi.HostAuthFileEntry) error {
	var entry pluginapi.HostAuthFileEntry
	for _, auth := range auths {
		if auth.AuthIndex == record.AuthIndex && strings.EqualFold(auth.Provider, "codex") {
			entry = auth
			break
		}
	}
	if entry.AuthIndex == "" {
		return m.updateLocked(func(data *RecoveryData) {
			delete(data.Records, record.AuthIndex)
			appendLog(data, LogEntry{At: m.now(), AuthIndex: record.AuthIndex, Event: "account_removed", Level: "info", Message: "账号已从 CPA 移除，已清理插件记录"})
		})
	}
	response, raw, disabled, err := m.readAuth(record.AuthIndex)
	if err != nil {
		return m.retryLocked(record, "enable_failed", "读取认证文件失败，稍后重试")
	}
	fingerprint, err := authFingerprint(response.JSON, record.AuthIndex)
	if err != nil || fingerprint != record.Fingerprint {
		record.Phase = "needs_attention"
		record.NextActionAt = time.Time{}
		record.LastError = "账号凭据已变化或无法验证，交由人工处理"
		return m.saveRecordLocked(record, "credential_changed", "warn", record.LastError)
	}
	record.AuthID, record.Name = entry.ID, response.Name
	if record.Name == "" {
		record.Name = entry.Name
	}
	if record.Phase == "disable_pending" && !m.data.Config.EnableManagedQuotaDisable && !disabled {
		return m.updateLocked(func(data *RecoveryData) {
			delete(data.Records, record.AuthIndex)
			appendLog(data, LogEntry{At: m.now(), AuthIndex: record.AuthIndex, Event: "disable_cancelled", Level: "info", Message: "自动停用已关闭，取消尚未写入的停用计划"})
		})
	}
	if record.Phase == "disable_pending" && record.ResetAt.After(m.now()) {
		return m.applyDisableLocked(record, raw, disabled)
	}
	if !disabled {
		record.Phase = "pending_verification"
		record.EnabledAt = m.now()
		record.NextActionAt = time.Time{}
		record.LastError = ""
		return m.saveRecordLocked(record, "already_enabled", "info", "账号已启用，等待正常请求验证")
	}
	// Persist the enabling plan before writing, including restart recovery of
	// a previous save whose acknowledgement was lost.
	record.Phase = "enable_pending"
	if err := m.saveRecordLocked(record, "enable_planned", "info", "已到重置时间，准备重新启用"); err != nil {
		return err
	}
	if err := m.writeFlag(record.Name, raw, false); err != nil {
		return m.retryLocked(record, "enable_failed", "重新启用写入失败，稍后重试")
	}
	record.Phase = "pending_verification"
	record.EnabledAt = m.now()
	record.NextActionAt = time.Time{}
	record.LastError = ""
	if err := m.saveRecordLocked(record, "enabled", "info", "已重新启用，等待下一次正常请求验证"); err != nil {
		return err
	}
	if _, err := m.host.ResetRoutingCooldown(record.AuthIndex); err != nil {
		return m.logLocked(record.AuthIndex, "cooldown_reset_failed", "warn", "账号已启用；CPA 冷却清理失败，后续由 CPA 处理")
	}
	return nil
}

func (m *RecoveryManager) confirmSuccessLocked(usage pluginapi.UsageRecord) error {
	for _, record := range m.data.Records {
		if record.Phase != "pending_verification" || !((usage.AuthIndex != "" && usage.AuthIndex == record.AuthIndex) || (usage.AuthIndex == "" && usage.AuthID != "" && usage.AuthID == record.AuthID)) {
			continue
		}
		response, _, disabled, err := m.readAuth(record.AuthIndex)
		if err != nil {
			return m.logLocked(record.AuthIndex, "verification_failed", "warn", "请求成功但账号状态读取失败，暂不确认恢复")
		}
		fingerprint, err := authFingerprint(response.JSON, record.AuthIndex)
		if err != nil || fingerprint != record.Fingerprint || disabled {
			return nil
		}
		record.Phase = "verified"
		record.VerifiedAt = m.now()
		return m.saveRecordLocked(record, "verified", "info", "正常 Codex 请求成功，已确认恢复")
	}
	return nil
}

func (m *RecoveryManager) UpdateConfig(cfg Config) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.updateLocked(func(data *RecoveryData) {
		data.Config = NormalizeConfig(cfg)
		appendLog(data, LogEntry{At: m.now(), Event: "settings_saved", Level: "info", Message: "设置已保存；已有停用记录继续按计划恢复"})
	})
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return err
}
