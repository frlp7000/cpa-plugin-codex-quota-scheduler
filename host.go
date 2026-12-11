package main

import (
	"encoding/json"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Recovery only reads account metadata and changes the disabled flag.
// No host HTTP, model executor or credential refresh callback is exposed here.
type HostClient interface {
	ListAuths() ([]pluginapi.HostAuthFileEntry, error)
	GetAuth(string) (pluginapi.HostAuthGetResponse, error)
	SaveAuth(string, json.RawMessage) error
	ResetRoutingCooldown(string) (pluginapi.HostRoutingResetCooldownResponse, error)
}

var callHostCallback = func(method string, payload any) (json.RawMessage, error) {
	return nil, fmt.Errorf("host callback %s unavailable", method)
}

type ABIHostClient struct{}

func (ABIHostClient) ListAuths() ([]pluginapi.HostAuthFileEntry, error) {
	raw, err := callHostCallback(pluginabi.MethodHostAuthList, map[string]any{})
	if err != nil {
		return nil, err
	}
	var response struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	err = json.Unmarshal(raw, &response)
	return response.Files, err
}

func (ABIHostClient) GetAuth(index string) (pluginapi.HostAuthGetResponse, error) {
	raw, err := callHostCallback(pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: index})
	if err != nil {
		return pluginapi.HostAuthGetResponse{}, err
	}
	var response pluginapi.HostAuthGetResponse
	err = json.Unmarshal(raw, &response)
	return response, err
}

func (ABIHostClient) SaveAuth(name string, raw json.RawMessage) error {
	_, err := callHostCallback(pluginabi.MethodHostAuthSave, pluginapi.HostAuthSaveRequest{Name: name, JSON: raw})
	return err
}

func (ABIHostClient) ResetRoutingCooldown(index string) (pluginapi.HostRoutingResetCooldownResponse, error) {
	raw, err := callHostCallback(pluginabi.MethodHostRoutingResetCooldown, pluginapi.HostRoutingResetCooldownRequest{AuthIndex: index})
	if err != nil {
		return pluginapi.HostRoutingResetCooldownResponse{}, err
	}
	var response pluginapi.HostRoutingResetCooldownResponse
	err = json.Unmarshal(raw, &response)
	return response, err
}
