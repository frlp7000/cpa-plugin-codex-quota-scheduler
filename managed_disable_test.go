package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func managedDisableTestRefresher(t *testing.T, now time.Time, cfg Config) (*QuotaRefresher, *fakeHostClient, *PluginState) {
	t.Helper()
	if cfg.LifecycleEventLimit == 0 {
		cfg.LifecycleEventLimit = 50
	}
	token := makeUnsignedJWT(t, map[string]any{"chatgpt_account_id": "acct-team"})
	host := &fakeHostClient{
		authList: []pluginapi.HostAuthFileEntry{
			{ID: "team", AuthIndex: "idx-team", Provider: "codex"},
		},
		authJSON: map[string]json.RawMessage{
			"idx-team": json.RawMessage(`{"access_token":"access-team","refresh_token":"refresh-team","id_token":"` + token + `"}`),
		},
	}
	store := NewPluginState(cfg)
	store.UpsertQuota(AccountState{AuthID: "team", AuthIndex: "idx-team", Provider: "codex", LastSuccessAt: now})
	r := newAdmittedQuotaRefresherForTest(host, store, func() time.Time { return now })
	r.runtimeStore = NewStateStore(filepath.Join(t.TempDir(), "state.json"), OSFileHooks(), nil)
	return r, host, store
}

func TestManagedQuotaDisableRecordsOwnershipAndWritesHost(t *testing.T) {
	now := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.EnableManagedQuotaDisable = true
	r, host, _ := managedDisableTestRefresher(t, now, cfg)

	if err := r.ApplyManagedQuotaDisable(context.Background(), QuotaFailureEvent{
		AuthID: "team", AuthIndex: "idx-team", ResetAt: now.Add(3 * time.Hour), Reason: usageLimitReachedReason,
	}); err != nil {
		t.Fatal(err)
	}
	saved := string(host.saved["idx-team.json"])
	if !strings.Contains(saved, `"disabled":true`) {
		t.Fatalf("host auth not disabled: %s", saved)
	}
	persisted, err := r.runtimeStore.PersistentSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	record, ok := persisted.ManagedLifecycle["idx-team"]
	if !ok || !record.DisableApplied {
		t.Fatalf("ownership record = %#v", record)
	}
	if !record.Fingerprint.ValidHashes() {
		t.Fatal("ownership record missing credential fingerprint")
	}
}

func TestManagedQuotaDisableNeverAdoptsManualDisable(t *testing.T) {
	now := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.EnableManagedQuotaDisable = true
	r, host, _ := managedDisableTestRefresher(t, now, cfg)
	// The operator disabled this account manually.
	host.authJSON["idx-team"] = json.RawMessage(`{"access_token":"access-team","refresh_token":"refresh-team","disabled":true}`)

	if err := r.ApplyManagedQuotaDisable(context.Background(), QuotaFailureEvent{
		AuthID: "team", AuthIndex: "idx-team", ResetAt: now.Add(3 * time.Hour), Reason: usageLimitReachedReason,
	}); err != nil {
		t.Fatal(err)
	}
	persisted, _ := r.runtimeStore.PersistentSnapshot()
	if _, adopted := persisted.ManagedLifecycle["idx-team"]; adopted {
		t.Fatal("manual disable was adopted by the plugin")
	}
	if _, wrote := host.saved["idx-team.json"]; wrote {
		t.Fatal("plugin wrote a manually disabled auth file")
	}
}

func TestManagedQuotaRecoveryEnablesOnlyOnUsableQuota(t *testing.T) {
	now := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.EnableManagedQuotaDisable = true
	r, host, _ := managedDisableTestRefresher(t, now, cfg)

	if err := r.ApplyManagedQuotaDisable(context.Background(), QuotaFailureEvent{
		AuthID: "team", AuthIndex: "idx-team", ResetAt: now, Reason: usageLimitReachedReason,
	}); err != nil {
		t.Fatal(err)
	}
	// The host now carries the disabled credential; simulate its shape.
	host.authJSON["idx-team"] = host.saved["idx-team.json"]
	disabledJSON := append(json.RawMessage(nil), host.saved["idx-team.json"]...)

	// Still exhausted: recovery must keep the account disabled.
	host.httpBody = []byte(`{"rate_limit":{"primary_window":{"used_percent":100,"limit_reached":true,"limit_window_seconds":18000,"reset_after_seconds":18000},"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`)
	if err := r.RecoverManagedQuotaAccounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	persisted, _ := r.runtimeStore.PersistentSnapshot()
	if _, exists := persisted.ManagedLifecycle["idx-team"]; !exists {
		t.Fatal("recovery dropped ownership while quota was still exhausted")
	}
	if string(host.saved["idx-team.json"]) != string(disabledJSON) {
		t.Fatal("recovery re-enabled an exhausted account")
	}

	// Recovered quota in both windows: the account returns to CPA once the
	// next scheduled check is due.
	host.httpBody = []byte(`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_after_seconds":18000},"secondary_window":{"used_percent":5,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`)
	if _, err := r.runtimeStore.Update(func(state *PersistentState) error {
		if record, ok := state.ManagedLifecycle["idx-team"]; ok {
			record.NextQuotaCheckAt = now
			state.ManagedLifecycle["idx-team"] = record
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.RecoverManagedQuotaAccounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	persisted, _ = r.runtimeStore.PersistentSnapshot()
	if _, still := persisted.ManagedLifecycle["idx-team"]; still {
		t.Fatal("ownership record survived a verified recovery")
	}
	if !strings.Contains(string(host.saved["idx-team.json"]), `"disabled":false`) {
		t.Fatalf("account not re-enabled: %s", host.saved["idx-team.json"])
	}
}

func TestManagedQuotaRecoveryRefusesRotatedCredential(t *testing.T) {
	now := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.EnableManagedQuotaDisable = true
	r, host, _ := managedDisableTestRefresher(t, now, cfg)

	if err := r.ApplyManagedQuotaDisable(context.Background(), QuotaFailureEvent{
		AuthID: "team", AuthIndex: "idx-team", ResetAt: now, Reason: usageLimitReachedReason,
	}); err != nil {
		t.Fatal(err)
	}
	// A different credential now lives under the same auth file name.
	token := makeUnsignedJWT(t, map[string]any{"chatgpt_account_id": "acct-other"})
	host.authJSON["idx-team"] = json.RawMessage(`{"access_token":"access-other","refresh_token":"refresh-other","id_token":"` + token + `","disabled":true}`)
	host.httpBody = []byte(`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_after_seconds":18000},"secondary_window":{"used_percent":5,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`)

	if err := r.RecoverManagedQuotaAccounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	persisted, _ := r.runtimeStore.PersistentSnapshot()
	if _, still := persisted.ManagedLifecycle["idx-team"]; still {
		t.Fatal("ownership record survived a credential rotation")
	}
	saved, written := host.saved["idx-team.json"]
	if written && strings.Contains(string(saved), `"disabled":false`) {
		t.Fatal("recovery enabled a rotated credential it never disabled")
	}
}

func TestManagedPlannedRecordReconcilesAfterCrash(t *testing.T) {
	now := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.EnableManagedQuotaDisable = true
	r, _, _ := managedDisableTestRefresher(t, now, cfg)

	// A planned record whose host write never happened (crash between the
	// ownership persist and SaveAuth).
	if _, err := r.runtimeStore.Update(func(state *PersistentState) error {
		state.ManagedLifecycle["idx-team"] = ManagedDisableRecord{DisabledAt: now.Add(-time.Hour), NextQuotaCheckAt: now}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.RecoverManagedQuotaAccounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	persisted, _ := r.runtimeStore.PersistentSnapshot()
	if _, still := persisted.ManagedLifecycle["idx-team"]; still {
		t.Fatal("stale planned record was not reconciled away")
	}
}

func TestManagedQuotaRecoveryKeepsAccountWhenFiveHourStillExhausted(t *testing.T) {
	now := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.EnableManagedQuotaDisable = true
	r, host, _ := managedDisableTestRefresher(t, now, cfg)

	if err := r.ApplyManagedQuotaDisable(context.Background(), QuotaFailureEvent{
		AuthID: "team", AuthIndex: "idx-team", ResetAt: now, Reason: usageLimitReachedReason,
	}); err != nil {
		t.Fatal(err)
	}
	host.authJSON["idx-team"] = host.saved["idx-team.json"]
	// The long window recovered but the five-hour window is still exhausted:
	// the original fork would have re-enabled here; the hardened evidence
	// requires both windows usable.
	host.httpBody = []byte(`{"rate_limit":{"primary_window":{"used_percent":100,"limit_reached":true,"limit_window_seconds":18000,"reset_after_seconds":18000},"secondary_window":{"used_percent":5,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`)
	if err := r.RecoverManagedQuotaAccounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	persisted, _ := r.runtimeStore.PersistentSnapshot()
	if _, exists := persisted.ManagedLifecycle["idx-team"]; !exists {
		t.Fatal("recovery enabled an account whose five-hour window is still exhausted")
	}
}

func TestManagedRecoveryRejectsIncompleteOrExpiredQuota(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	longWindow := `"secondary_window":{"used_percent":20,"limit_window_seconds":604800,"reset_after_seconds":86400}`
	cases := []struct {
		name string
		body string
	}{
		{"no capacity or reset", `{"rate_limit":{"secondary_window":{"limit_window_seconds":604800}}}`},
		{"missing capacity", `{"rate_limit":{"secondary_window":{"limit_window_seconds":604800,"reset_after_seconds":86400}}}`},
		{"missing reset", `{"rate_limit":{"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`},
		{"expired short window still full", `{"rate_limit":{` + longWindow + `,"primary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_after_seconds":-1}}}`},
		{"negative usage", `{"rate_limit":{"secondary_window":{"used_percent":-1,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.EnableManagedQuotaDisable = true
			refresher, host, _ := managedDisableTestRefresher(t, now, cfg)
			if err := refresher.ApplyManagedQuotaDisable(context.Background(), QuotaFailureEvent{
				AuthID: "team", AuthIndex: "idx-team", ResetAt: now, Reason: usageLimitReachedReason,
			}); err != nil {
				t.Fatal(err)
			}
			host.authJSON["idx-team"] = host.saved["idx-team.json"]
			host.httpBody = []byte(test.body)
			if err := refresher.RecoverManagedQuotaAccounts(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(host.saved["idx-team.json"]), `"disabled":true`) {
				t.Fatal("incomplete or exhausted quota caused the account to be enabled")
			}
			state, err := refresher.runtimeStore.PersistentSnapshot()
			if err != nil {
				t.Fatal(err)
			}
			if !state.ManagedLifecycle["idx-team"].NextQuotaCheckAt.After(now) {
				t.Fatal("rejected recovery did not schedule another check")
			}
		})
	}
}

func TestManagedRecoveryContinuesAfterMissingOrMalformedAccount(t *testing.T) {
	for _, missing := range []bool{true, false} {
		now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		cfg := DefaultConfig()
		cfg.EnableManagedQuotaDisable = true
		refresher, host, _ := managedDisableTestRefresher(t, now, cfg)
		if err := refresher.ApplyManagedQuotaDisable(context.Background(), QuotaFailureEvent{
			AuthID: "team", AuthIndex: "idx-team", ResetAt: now, Reason: usageLimitReachedReason,
		}); err != nil {
			t.Fatal(err)
		}
		host.authJSON["idx-team"] = host.saved["idx-team.json"]
		host.httpBody = []byte(`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_after_seconds":18000},"secondary_window":{"used_percent":5,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`)
		if !missing {
			host.authList = append(host.authList, pluginapi.HostAuthFileEntry{ID: "broken", AuthIndex: "00-broken", Provider: "codex"})
		}
		if _, err := refresher.runtimeStore.Update(func(state *PersistentState) error {
			state.ManagedLifecycle["00-broken"] = ManagedDisableRecord{DisableApplied: true, DisabledAt: now.Add(-time.Hour), NextQuotaCheckAt: now}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		err := refresher.RecoverManagedQuotaAccounts(context.Background())
		if missing && err != nil {
			t.Fatal(err)
		}
		if !missing && err == nil {
			t.Fatal("malformed account error was not reported")
		}
		if !strings.Contains(string(host.saved["idx-team.json"]), `"disabled":false`) {
			t.Fatalf("broken account prevented the healthy account from recovering: %v", err)
		}
		state, err := refresher.runtimeStore.PersistentSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		broken, retained := state.ManagedLifecycle["00-broken"]
		if missing && retained {
			t.Fatal("removed account retained its managed record")
		}
		if !missing && (!retained || !broken.NextQuotaCheckAt.After(now)) {
			t.Fatal("malformed account was not retained with a retry deadline")
		}
	}
}

func TestManagedRecoveryDoesNotDiscardOwnershipWhenRosterFails(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.EnableManagedQuotaDisable = true
	refresher, host, _ := managedDisableTestRefresher(t, now, cfg)
	if err := refresher.ApplyManagedQuotaDisable(context.Background(), QuotaFailureEvent{
		AuthID: "team", AuthIndex: "idx-team", ResetAt: now, Reason: usageLimitReachedReason,
	}); err != nil {
		t.Fatal(err)
	}
	host.listErr = context.DeadlineExceeded
	if err := refresher.RecoverManagedQuotaAccounts(context.Background()); err == nil {
		t.Fatal("host roster failure was not returned")
	}
	state, err := refresher.runtimeStore.PersistentSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, retained := state.ManagedLifecycle["idx-team"]; !retained {
		t.Fatal("a failed roster query discarded managed ownership")
	}
}
