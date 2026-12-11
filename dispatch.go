package main

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

var serviceMu sync.Mutex
var globalRecovery *RecoveryManager

func okEnvelope(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{Error: &envelopeError{Code: code, Message: message}})
	return raw
}

func stopRecoveryManager() {
	serviceMu.Lock()
	defer serviceMu.Unlock()
	if globalRecovery != nil {
		globalRecovery.Stop()
		globalRecovery = nil
	}
}

func configure(raw []byte) error {
	var request struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &request); err != nil {
			return err
		}
	}
	cfg, err := DecodeConfig(request.ConfigYAML)
	if err != nil {
		return err
	}
	serviceMu.Lock()
	defer serviceMu.Unlock()
	if globalRecovery != nil {
		globalRecovery.Stop()
		globalRecovery = nil
	}
	manager, err := NewRecoveryManager(ABIHostClient{}, recoveryStatePath(), cfg, nil)
	if err != nil {
		return fmt.Errorf("无法读取停用恢复记录，后台未启动：%w", err)
	}
	globalRecovery = manager
	manager.Start()
	return nil
}

func handleMethod(method string, raw []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := configure(raw); err != nil {
			return nil, err
		}
		return okEnvelope(PluginRegistration())
	case pluginabi.MethodPluginQuiesce:
		stopRecoveryManager()
		return okEnvelope(struct{}{})
	case pluginabi.MethodSchedulerPick:
		// Compatibility with a host that cached the previous capability list.
		// Never pick an auth, alter candidates or delegate to a different strategy.
		return okEnvelope(pluginapi.SchedulerPickResponse{Handled: false})
	case pluginabi.MethodUsageHandle:
		var usage pluginapi.UsageRecord
		if err := json.Unmarshal(raw, &usage); err != nil {
			return nil, err
		}
		serviceMu.Lock()
		manager := globalRecovery
		serviceMu.Unlock()
		if manager != nil {
			manager.Enqueue(usage)
		}
		return okEnvelope(struct{}{})
	case pluginabi.MethodManagementRegister:
		return okEnvelope(RegisterManagement())
	case pluginabi.MethodManagementHandle:
		var request pluginapi.ManagementRequest
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		serviceMu.Lock()
		manager := globalRecovery
		serviceMu.Unlock()
		return okEnvelope(HandleManagementRequest(manager, request))
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}
