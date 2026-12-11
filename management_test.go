package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPublicResourceOnlyServesStaticShell(t *testing.T) {
	for _, request := range []pluginapi.ManagementRequest{
		{Method: "GET", Path: "/v0/resource" + managementBasePath + "/settings"},
		{Method: "PUT", Path: "/v0/resource" + managementBasePath + "/settings"},
		{Method: "GET", Path: "/v0/resource" + managementBasePath + "/logs"},
	} {
		if response := HandleManagementRequest(nil, request); response.StatusCode != http.StatusNotFound {
			t.Fatal("public resource exposed a management operation")
		}
	}
	response := HandleManagementRequest(nil, pluginapi.ManagementRequest{Method: "GET", Path: "/v0/resource" + managementBasePath + "/status", Query: url.Values{"format": {"json"}}})
	if response.StatusCode != http.StatusOK || !strings.Contains(string(response.Body), "<!doctype html>") {
		t.Fatal("public resource did not serve the static shell")
	}
	for _, removed := range []string{"data-tab=\"retry\"", "quota_refresh_interval", "enable_reset_probe", "SchedulerPick"} {
		if strings.Contains(string(response.Body), removed) {
			t.Fatalf("shell still contains removed feature %q", removed)
		}
	}
}

func TestRegistrationHandsAllAccountSelectionBackToCPA(t *testing.T) {
	raw, err := json.Marshal(PluginRegistration())
	if err != nil {
		t.Fatal(err)
	}
	var value struct{ Capabilities map[string]bool }
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"scheduler", "scheduler_across_priorities", "model_router", "executor", "quota_provider", "response_stream_interceptor"} {
		if value.Capabilities[name] {
			t.Fatalf("plugin still claims removed capability %q", name)
		}
	}
	response, err := handleMethod(pluginabi.MethodSchedulerPick, []byte(`{"candidates":[{"id":"a","provider":"codex"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Result pluginapi.SchedulerPickResponse
	}
	if json.Unmarshal(response, &env) != nil || env.Result.Handled || env.Result.AuthID != "" || env.Result.DelegateBuiltin != "" {
		t.Fatal("compatibility callback altered CPA account selection")
	}
}

func TestSettingsAndAccountStatesReflectRecoveryInsteadOfQuota(t *testing.T) {
	now := time.Now().UTC()
	host := newRecoveryHost()
	host.add("a", false)
	host.add("manual", true)
	manager := testManager(t, host, &now)
	if err := manager.ProcessUsage(exhaustion("a", now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	status := manager.Snapshot()
	if len(status.Accounts) != 2 || status.Accounts[0].State != "disabled" || status.Accounts[0].ResetAt == nil {
		t.Fatal("status did not expose the owned disable and its deadline")
	}
	response := HandleManagementRequest(manager, pluginapi.ManagementRequest{Method: "PUT", Path: managementBasePath + "/settings", Body: []byte(`{"enable_managed_quota_disable":false,"max_log_entries":10,"log_retention":"12h","lifecycle_event_limit":5}`)})
	if response.StatusCode != http.StatusOK || manager.data.Config.EnableManagedQuotaDisable || manager.data.Config.LogRetention != 12*time.Hour {
		t.Fatal("reduced settings failed to persist")
	}
	for _, path := range []string{"/refresh", "/refresh/account", "/retry/status", "/annotations", "/import"} {
		if response := HandleManagementRequest(manager, pluginapi.ManagementRequest{Method: "POST", Path: managementBasePath + path}); response.StatusCode != http.StatusNotFound {
			t.Fatalf("removed endpoint %s is still accessible", path)
		}
	}
}

func TestDumpPageScript(t *testing.T) {
	path := os.Getenv("DUMP_PAGE_SCRIPT")
	if path == "" {
		t.Skip("DUMP_PAGE_SCRIPT is unset")
	}
	start := strings.Index(statusTemplateSource, "<script>") + len("<script>")
	end := strings.LastIndex(statusTemplateSource, "</script>")
	if start < len("<script>") || end <= start {
		t.Fatal("page script missing")
	}
	if err := os.WriteFile(path, []byte(statusTemplateSource[start:end]), 0600); err != nil {
		t.Fatal(err)
	}
}
