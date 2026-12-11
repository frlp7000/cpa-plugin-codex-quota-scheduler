package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type fakeRecoveryHost struct {
	mu        sync.Mutex
	auths     map[string]json.RawMessage
	getErrors map[string]error
	listError error
	saveError error
	writes    int
	cooldowns int
}

func newRecoveryHost() *fakeRecoveryHost {
	return &fakeRecoveryHost{auths: map[string]json.RawMessage{}, getErrors: map[string]error{}}
}

func (h *fakeRecoveryHost) add(index string, disabled bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{
		"type": "codex", "account_id": "account-" + index,
		"access_token": "test-access-" + index, "refresh_token": "test-refresh-" + index,
		"disabled": disabled, "custom_field": "preserve-me",
	})
	h.auths[index] = raw
}

func (h *fakeRecoveryHost) ListAuths() ([]pluginapi.HostAuthFileEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listError != nil {
		return nil, h.listError
	}
	var entries []pluginapi.HostAuthFileEntry
	for index, raw := range h.auths {
		var doc struct{ Disabled bool }
		_ = json.Unmarshal(raw, &doc)
		entries = append(entries, pluginapi.HostAuthFileEntry{ID: "id-" + index, AuthIndex: index, Name: index + ".json", Provider: "codex", Disabled: doc.Disabled})
	}
	return entries, nil
}

func (h *fakeRecoveryHost) GetAuth(index string) (pluginapi.HostAuthGetResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.getErrors[index]; err != nil {
		return pluginapi.HostAuthGetResponse{}, err
	}
	return pluginapi.HostAuthGetResponse{AuthIndex: index, Name: index + ".json", JSON: append(json.RawMessage(nil), h.auths[index]...)}, nil
}

func (h *fakeRecoveryHost) SaveAuth(name string, raw json.RawMessage) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.saveError != nil {
		return h.saveError
	}
	h.writes++
	h.auths[strings.TrimSuffix(name, ".json")] = append(json.RawMessage(nil), raw...)
	return nil
}

func (h *fakeRecoveryHost) ResetRoutingCooldown(string) (pluginapi.HostRoutingResetCooldownResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cooldowns++
	return pluginapi.HostRoutingResetCooldownResponse{}, nil
}

func (h *fakeRecoveryHost) disabled(index string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	var doc struct{ Disabled bool }
	_ = json.Unmarshal(h.auths[index], &doc)
	return doc.Disabled
}

func exhaustion(index string, reset time.Time) pluginapi.UsageRecord {
	return pluginapi.UsageRecord{
		AuthID: "id-" + index, AuthIndex: index, Provider: "codex", Failed: true,
		Failure: pluginapi.UsageFailure{StatusCode: 429, Body: fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_at":%d}}`, reset.Unix())},
	}
}

func testManager(t *testing.T, host *fakeRecoveryHost, now *time.Time) *RecoveryManager {
	t.Helper()
	manager, err := NewRecoveryManager(host, filepath.Join(t.TempDir(), "recovery.json"), DefaultConfig(), func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func TestPauseAtExhaustionEnableAtDeadlineThenVerifyNormalRequest(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	host := newRecoveryHost()
	host.add("plus", false)
	manager := testManager(t, host, &now)
	reset := now.Add(2 * time.Hour)
	if err := manager.ProcessUsage(exhaustion("plus", reset)); err != nil {
		t.Fatal(err)
	}
	if !host.disabled("plus") || manager.data.Records["plus"].Phase != "disabled" {
		t.Fatal("explicit exhaustion did not disable the account")
	}
	if err := manager.RunDue(); err != nil {
		t.Fatal(err)
	}
	if host.writes != 1 {
		t.Fatal("account was enabled before its reset deadline")
	}
	// Restart preserves ownership and the upstream deadline without quota reads.
	restarted, err := NewRecoveryManager(host, manager.path, DefaultConfig(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	now = reset
	if err := restarted.RunDue(); err != nil {
		t.Fatal(err)
	}
	if host.disabled("plus") || restarted.data.Records["plus"].Phase != "pending_verification" || host.cooldowns != 1 {
		t.Fatal("deadline did not enable the account while awaiting real-request verification")
	}
	stale := exhaustion("plus", now.Add(time.Hour))
	stale.RequestedAt = now.Add(-time.Minute)
	if err := restarted.ProcessUsage(stale); err != nil {
		t.Fatal(err)
	}
	stale.Failed = false
	if err := restarted.ProcessUsage(stale); err != nil {
		t.Fatal(err)
	}
	if host.disabled("plus") || restarted.data.Records["plus"].Phase != "pending_verification" {
		t.Fatal("old in-flight feedback altered or verified the newly enabled account")
	}
	if err := restarted.ProcessUsage(pluginapi.UsageRecord{Provider: "codex", AuthIndex: "plus"}); err != nil {
		t.Fatal(err)
	}
	if restarted.data.Records["plus"].Phase != "verified" || host.writes != 2 {
		t.Fatal("normal success did not confirm recovery, or wrote auth unexpectedly")
	}
	if err := restarted.ProcessUsage(exhaustion("plus", now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if !host.disabled("plus") {
		t.Fatal("renewed exhaustion did not pause the recovered account")
	}
	if !strings.Contains(string(host.auths["plus"]), `"custom_field":"preserve-me"`) {
		t.Fatal("auth flag changes discarded an unrelated field")
	}
	raw, err := os.ReadFile(manager.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"test-access-plus", "test-refresh-plus", "account-plus"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("state file persisted credential material")
		}
	}
}

func TestMissingResetAndOtherFailuresNeverWriteAuth(t *testing.T) {
	now := time.Now().UTC()
	host := newRecoveryHost()
	host.add("free", false)
	manager := testManager(t, host, &now)
	for _, usage := range []pluginapi.UsageRecord{
		{Provider: "codex", AuthIndex: "free", Failed: true, Failure: pluginapi.UsageFailure{StatusCode: 429, Body: `{"error":{"type":"usage_limit_reached"}}`}},
		{Provider: "codex", AuthIndex: "free", Failed: true, Failure: pluginapi.UsageFailure{StatusCode: 429, Body: `{"error":{"type":"rate_limit_exceeded"}}`}},
		{Provider: "codex", AuthIndex: "free", Failed: true, Failure: pluginapi.UsageFailure{StatusCode: 401, Body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":300}}`}},
		{Provider: "xai", AuthIndex: "free", Failed: true, Failure: pluginapi.UsageFailure{StatusCode: 429, Body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":300}}`}},
		exhaustion("free", now.Add(-time.Hour)),
	} {
		if err := manager.ProcessUsage(usage); err != nil {
			t.Fatal(err)
		}
	}
	if host.writes != 0 || len(manager.data.Records) != 0 {
		t.Fatal("unsupported errors or missing deadlines changed the account")
	}
	if len(manager.data.Logs) != 2 || manager.data.Logs[0].Event != "delegated" {
		t.Fatal("missing or expired deadlines were not visibly delegated to CPA")
	}
}

func TestManualDisableAndCredentialRotationRemainUntouched(t *testing.T) {
	now := time.Now().UTC()
	host := newRecoveryHost()
	host.add("manual", true)
	host.add("rotated", false)
	manager := testManager(t, host, &now)
	if err := manager.ProcessUsage(exhaustion("manual", now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, owned := manager.data.Records["manual"]; owned || host.writes != 0 {
		t.Fatal("plugin adopted a manually disabled credential")
	}
	reset := now.Add(time.Hour)
	if err := manager.ProcessUsage(exhaustion("rotated", reset)); err != nil {
		t.Fatal(err)
	}
	host.auths["rotated"] = json.RawMessage(`{"access_token":"new-access","refresh_token":"new-refresh","account_id":"new-account","disabled":true}`)
	now = reset
	if err := manager.RunDue(); err != nil {
		t.Fatal(err)
	}
	if !host.disabled("rotated") || manager.data.Records["rotated"].Phase != "needs_attention" || host.writes != 1 {
		t.Fatal("rotated credential was enabled without matching ownership")
	}
}

func TestOneBrokenAccountDoesNotBlockOtherDueRecoveries(t *testing.T) {
	now := time.Now().UTC()
	host := newRecoveryHost()
	for _, index := range []string{"a-broken", "b-good", "c-deleted"} {
		host.add(index, false)
	}
	manager := testManager(t, host, &now)
	reset := now.Add(time.Hour)
	for _, index := range []string{"a-broken", "b-good", "c-deleted"} {
		if err := manager.ProcessUsage(exhaustion(index, reset)); err != nil {
			t.Fatal(err)
		}
	}
	host.getErrors["a-broken"] = errors.New("unreadable file")
	delete(host.auths, "c-deleted")
	now = reset
	if err := manager.RunDue(); err != nil {
		t.Fatal(err)
	}
	if host.disabled("b-good") || !host.disabled("a-broken") || !manager.data.Records["a-broken"].NextActionAt.After(now) {
		t.Fatal("one broken account interrupted recovery or was not rescheduled")
	}
	if _, exists := manager.data.Records["c-deleted"]; exists {
		t.Fatal("deleted account retained an orphan ownership record")
	}
}

func TestWriteFailuresRetryAndSettingOffStillRestoresOwnedAccounts(t *testing.T) {
	now := time.Now().UTC()
	host := newRecoveryHost()
	host.add("a", false)
	host.add("b", false)
	manager := testManager(t, host, &now)
	reset := now.Add(time.Hour)
	host.saveError = errors.New("disk full")
	if err := manager.ProcessUsage(exhaustion("a", reset)); err != nil {
		t.Fatal(err)
	}
	if host.disabled("a") || manager.data.Records["a"].Phase != "disable_pending" {
		t.Fatal("failed disable did not retain a retryable plan")
	}
	host.saveError = nil
	now = now.Add(hostWriteRetryInterval)
	if err := manager.RunDue(); err != nil {
		t.Fatal(err)
	}
	if !host.disabled("a") {
		t.Fatal("pending disable was not retried")
	}
	cfg := manager.data.Config
	cfg.EnableManagedQuotaDisable = false
	if err := manager.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := manager.ProcessUsage(exhaustion("b", reset)); err != nil {
		t.Fatal(err)
	}
	now = reset
	host.saveError = errors.New("disk full")
	if err := manager.RunDue(); err != nil {
		t.Fatal(err)
	}
	if !host.disabled("a") || manager.data.Records["a"].Phase != "enable_pending" {
		t.Fatal("failed enable did not retain a retryable ownership record")
	}
	host.saveError = nil
	now = now.Add(hostWriteRetryInterval)
	if err := manager.RunDue(); err != nil {
		t.Fatal(err)
	}
	if host.disabled("a") || host.disabled("b") {
		t.Fatal("turning off new disables stranded an owned account or disabled another account")
	}
}

func TestStateSaveFailureNeverAuthorizesHostWrite(t *testing.T) {
	now := time.Now().UTC()
	host := newRecoveryHost()
	host.add("a", false)
	manager := testManager(t, host, &now)
	manager.path = filepath.Join(manager.path, "invalid-child.json")
	if err := manager.ProcessUsage(exhaustion("a", now.Add(time.Hour))); err == nil {
		t.Fatal("state save failure was hidden")
	}
	if host.writes != 0 || len(manager.data.Records) != 0 {
		t.Fatal("host write ran without a durable ownership plan")
	}
}

func TestTurningOffCancelsAPlanThatNeverDisabledTheAccount(t *testing.T) {
	now := time.Now().UTC()
	host := newRecoveryHost()
	host.add("a", false)
	manager := testManager(t, host, &now)
	host.saveError = errors.New("write rejected")
	if err := manager.ProcessUsage(exhaustion("a", now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	cfg := manager.data.Config
	cfg.EnableManagedQuotaDisable = false
	if err := manager.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	host.saveError = nil
	now = now.Add(hostWriteRetryInterval)
	if err := manager.RunDue(); err != nil {
		t.Fatal(err)
	}
	if host.disabled("a") || host.writes != 0 || len(manager.data.Records) != 0 {
		t.Fatal("turning off automatic pauses still applied an unexecuted disable plan")
	}
}

func TestLegacyOwnershipMigratesWithoutQuotaOrRoutingState(t *testing.T) {
	now := time.Now().UTC()
	host := newRecoveryHost()
	host.add("a", true)
	fingerprint, err := authFingerprint(host.auths["a"], "a")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	old := map[string]any{"managed_lifecycle": map[string]any{"a": map[string]any{"disable_applied": true, "reset_at": now.Add(-time.Minute), "fingerprint": fingerprint}}}
	raw, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(dir, ".runtime-state.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".user-data.json"), []byte(`{"config":{"EnableManagedQuotaDisable":true,"MaxLogEntries":100,"LogRetention":86400000000000,"LifecycleEventLimit":0,"EnableResetProbe":true,"RetryEnabled":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	manager, err := NewRecoveryManager(host, filepath.Join(dir, "recovery.json"), DefaultConfig(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if manager.data.Config.MaxLogEntries != 100 || manager.data.Config.LifecycleEventLimit != 50 {
		t.Fatal("legacy settings did not normalize into the reduced settings")
	}
	if err := manager.RunDue(); err != nil {
		t.Fatal(err)
	}
	if host.disabled("a") || manager.data.Records["a"].Phase != "pending_verification" {
		t.Fatal("legacy owned account did not recover at its preserved deadline")
	}
	unchanged, _ := os.ReadFile(filepath.Join(dir, ".runtime-state.json"))
	if string(unchanged) != string(raw) {
		t.Fatal("migration changed the original runtime file")
	}
	backupDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(backupDir, ".runtime-state.json.bak"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, ".runtime-state.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	fromBackup, err := NewRecoveryManager(host, filepath.Join(backupDir, "recovery.json"), DefaultConfig(), func() time.Time { return now })
	if err != nil || len(fromBackup.data.Records) != 1 {
		t.Fatalf("legacy backup ownership was not imported: %v", err)
	}
}

func TestRecoveryTimerRunsWithoutOpenManagementPage(t *testing.T) {
	host := newRecoveryHost()
	host.add("a", false)
	manager, err := NewRecoveryManager(host, filepath.Join(t.TempDir(), "recovery.json"), DefaultConfig(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Add(150 * time.Millisecond)
	usage := exhaustion("a", reset)
	usage.Failure.Body = fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_at":%q}}`, reset.Format(time.RFC3339Nano))
	if err := manager.ProcessUsage(usage); err != nil {
		t.Fatal(err)
	}
	manager.Start()
	defer manager.Stop()
	deadline := time.Now().Add(3 * time.Second)
	for host.disabled("a") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if host.disabled("a") {
		t.Fatal("background timer did not re-enable the account")
	}
}
