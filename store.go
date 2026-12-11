package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

type RecoveryRecord struct {
	AuthID       string                `json:"auth_id"`
	AuthIndex    string                `json:"auth_index"`
	Name         string                `json:"name"`
	Phase        string                `json:"phase"`
	ResetAt      time.Time             `json:"reset_at"`
	DisabledAt   time.Time             `json:"disabled_at"`
	EnabledAt    time.Time             `json:"enabled_at,omitempty"`
	VerifiedAt   time.Time             `json:"verified_at,omitempty"`
	NextActionAt time.Time             `json:"next_action_at,omitempty"`
	LastError    string                `json:"last_error,omitempty"`
	Fingerprint  CredentialFingerprint `json:"fingerprint"`
	Events       []LogEntry            `json:"events,omitempty"`
}

type LogEntry struct {
	At        time.Time `json:"at"`
	Level     string    `json:"level"`
	Event     string    `json:"event"`
	AuthIndex string    `json:"auth_index,omitempty"`
	Message   string    `json:"message"`
}

type RecoveryData struct {
	SchemaVersion int                       `json:"schema_version"`
	Config        Config                    `json:"config"`
	Records       map[string]RecoveryRecord `json:"records"`
	Logs          []LogEntry                `json:"logs"`
}

var defaultStatePath = func() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "CLIProxyAPI", PluginID, "state.json")
}

func recoveryStatePath() string {
	return filepath.Join(filepath.Dir(defaultStatePath()), "recovery.json")
}

func loadRecoveryData(path string, cfg Config) (RecoveryData, error) {
	data := RecoveryData{SchemaVersion: 1, Config: cfg, Records: map[string]RecoveryRecord{}, Logs: []LogEntry{}}
	raw, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(raw, &data); err != nil {
			return RecoveryData{}, err
		}
		if data.SchemaVersion != 1 {
			return RecoveryData{}, errors.New("unsupported recovery state schema")
		}
		data.Config = NormalizeConfig(data.Config)
		if data.Records == nil {
			data.Records = map[string]RecoveryRecord{}
		}
		return data, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return RecoveryData{}, err
	}
	// Keep old files untouched. Import only configuration and owned disables;
	// quota caches, credential transactions and routing rules no longer run.
	dir := filepath.Dir(path)
	for _, name := range []string{".user-data.json", "state.json", "state.json.migrated"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return RecoveryData{}, err
		}
		var old struct {
			Config struct {
				Enabled *bool         `json:"EnableManagedQuotaDisable"`
				Logs    int           `json:"MaxLogEntries"`
				Retain  time.Duration `json:"LogRetention"`
				History int           `json:"LifecycleEventLimit"`
			} `json:"config"`
		}
		if err := json.Unmarshal(raw, &old); err != nil {
			backup, backupErr := os.ReadFile(filepath.Join(dir, name+".bak"))
			old.Config.Enabled = nil
			old.Config.Logs, old.Config.History, old.Config.Retain = 0, 0, 0
			if backupErr != nil || json.Unmarshal(backup, &old) != nil {
				return RecoveryData{}, err
			}
		}
		if old.Config.Enabled != nil {
			data.Config.EnableManagedQuotaDisable = *old.Config.Enabled
		}
		data.Config.MaxLogEntries = old.Config.Logs
		data.Config.LogRetention = old.Config.Retain
		data.Config.LifecycleEventLimit = old.Config.History
		data.Config = NormalizeConfig(data.Config)
		break
	}
	raw, err = os.ReadFile(filepath.Join(dir, ".runtime-state.json"))
	if errors.Is(err, os.ErrNotExist) {
		raw, err = os.ReadFile(filepath.Join(dir, ".runtime-state.json.bak"))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return RecoveryData{}, err
	}
	if err == nil {
		var old struct {
			Managed map[string]struct {
				Applied     bool                  `json:"disable_applied"`
				ResetAt     time.Time             `json:"reset_at"`
				DisabledAt  time.Time             `json:"disabled_at"`
				Fingerprint CredentialFingerprint `json:"fingerprint"`
			} `json:"managed_lifecycle"`
			Roster *struct {
				Entries []struct {
					ID        string `json:"id"`
					AuthIndex string `json:"auth_index"`
				} `json:"entries"`
			} `json:"last_confirmed_roster"`
		}
		if err := json.Unmarshal(raw, &old); err != nil {
			backup, backupErr := os.ReadFile(filepath.Join(dir, ".runtime-state.json.bak"))
			old.Managed, old.Roster = nil, nil
			if backupErr != nil || json.Unmarshal(backup, &old) != nil {
				return RecoveryData{}, err
			}
		}
		for index, record := range old.Managed {
			phase := "disable_pending"
			if record.Applied {
				phase = "disabled"
			}
			imported := RecoveryRecord{AuthIndex: index, Phase: phase, ResetAt: record.ResetAt, DisabledAt: record.DisabledAt, Fingerprint: record.Fingerprint, NextActionAt: record.ResetAt}
			if old.Roster != nil {
				for _, entry := range old.Roster.Entries {
					if entry.AuthIndex == index {
						imported.AuthID = entry.ID
					}
				}
			}
			if record.ResetAt.IsZero() {
				// The new policy must not invent a recovery deadline. Keep the
				// old disable visible for manual handling without enabling it.
				imported.Phase = "needs_attention"
				imported.LastError = "旧版停用记录缺少重置时间，请在 CPA 中手动处理"
			}
			data.Records[index] = imported
		}
	}
	if err := saveRecoveryData(path, data); err != nil {
		return RecoveryData{}, err
	}
	return data, nil
}

func saveRecoveryData(path string, data RecoveryData) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".recovery-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if _, err = file.Write(append(raw, '\n')); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := replaceFileAtomic(temporary, path); err != nil {
		return err
	}
	return syncDirectory(dir)
}
