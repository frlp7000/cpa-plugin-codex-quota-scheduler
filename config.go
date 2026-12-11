package main

import (
	"fmt"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const PluginID = "codex-quota-scheduler"

var pluginVersion = "0.5.0"

type Config struct {
	EnableManagedQuotaDisable bool          `json:"enable_managed_quota_disable" yaml:"enable_managed_quota_disable"`
	MaxLogEntries             int           `json:"max_log_entries" yaml:"max_log_entries"`
	LogRetention              time.Duration `json:"log_retention" yaml:"-"`
	LifecycleEventLimit       int           `json:"lifecycle_event_limit" yaml:"lifecycle_event_limit"`
}

func DefaultConfig() Config {
	return Config{
		EnableManagedQuotaDisable: true,
		MaxLogEntries:             200,
		LogRetention:              24 * time.Hour,
		LifecycleEventLimit:       50,
	}
}

func NormalizeConfig(cfg Config) Config {
	defaults := DefaultConfig()
	if cfg.MaxLogEntries <= 0 {
		cfg.MaxLogEntries = defaults.MaxLogEntries
	}
	if cfg.LogRetention <= 0 {
		cfg.LogRetention = defaults.LogRetention
	}
	if cfg.LifecycleEventLimit <= 0 {
		cfg.LifecycleEventLimit = defaults.LifecycleEventLimit
	}
	return cfg
}

func DecodeConfig(raw []byte) (Config, error) {
	cfg := DefaultConfig()
	var values struct {
		Enabled *bool  `yaml:"enable_managed_quota_disable"`
		Logs    *int   `yaml:"max_log_entries"`
		History *int   `yaml:"lifecycle_event_limit"`
		Retain  string `yaml:"log_retention"`
	}
	// Old quota, scheduler and retry options are deliberately ignored on upgrade.
	if err := yaml.Unmarshal(raw, &values); err != nil {
		return Config{}, err
	}
	if values.Enabled != nil {
		cfg.EnableManagedQuotaDisable = *values.Enabled
	}
	if values.Logs != nil {
		cfg.MaxLogEntries = *values.Logs
	}
	if values.History != nil {
		cfg.LifecycleEventLimit = *values.History
	}
	if values.Retain != "" {
		duration, err := time.ParseDuration(values.Retain)
		if err != nil || duration <= 0 {
			return Config{}, fmt.Errorf("log_retention must be a positive duration")
		}
		cfg.LogRetention = duration
	}
	if cfg.MaxLogEntries <= 0 || cfg.LifecycleEventLimit <= 0 {
		return Config{}, fmt.Errorf("log and history limits must be positive integers")
	}
	return cfg, nil
}

type registration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  struct {
		UsagePlugin   bool `json:"usage_plugin"`
		ManagementAPI bool `json:"management_api"`
	} `json:"capabilities"`
}

func PluginRegistration() registration {
	value := registration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             PluginID,
			Version:          pluginVersion,
			Author:           "frlp7000",
			GitHubRepository: "https://github.com/frlp7000/cpa-plugin-codex-quota-scheduler",
		},
	}
	value.Capabilities.UsagePlugin = true
	value.Capabilities.ManagementAPI = true
	return value
}
