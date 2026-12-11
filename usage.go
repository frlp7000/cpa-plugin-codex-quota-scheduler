package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const usageLimitReachedReason = "usage_limit_reached"

type quotaFailureDetails struct {
	Type            string          `json:"type"`
	ResetsAt        json.RawMessage `json:"resets_at"`
	ResetsInSeconds json.RawMessage `json:"resets_in_seconds"`
}

// Exhaustion without a usable reset deadline is reported separately so the
// caller can delegate to CPA without inventing a cooldown or disabling an auth.
func quotaFailureDeadline(record pluginapi.UsageRecord, now time.Time) (time.Time, bool) {
	if !strings.EqualFold(record.Provider, "codex") || !record.Failed || record.Failure.StatusCode != 429 {
		return time.Time{}, false
	}
	var body struct {
		quotaFailureDetails
		Error *quotaFailureDetails `json:"error"`
	}
	if json.Unmarshal([]byte(record.Failure.Body), &body) != nil {
		return time.Time{}, false
	}
	if !strings.EqualFold(strings.TrimSpace(body.Type), usageLimitReachedReason) &&
		(body.Error == nil || !strings.EqualFold(strings.TrimSpace(body.Error.Type), usageLimitReachedReason)) {
		return time.Time{}, false
	}
	for _, details := range []*quotaFailureDetails{body.Error, &body.quotaFailureDetails} {
		if details == nil {
			continue
		}
		if deadline, ok := parseResetAt(details.ResetsAt); ok && deadline.After(now) {
			return deadline, true
		}
		if seconds, err := strconv.ParseInt(jsonScalar(details.ResetsInSeconds), 10, 64); err == nil && seconds > 0 && seconds <= int64((365*24*time.Hour)/time.Second) {
			return now.Add(time.Duration(seconds) * time.Second), true
		}
	}
	return time.Time{}, true
}

func parseResetAt(raw json.RawMessage) (time.Time, bool) {
	text := jsonScalar(raw)
	if deadline, err := time.Parse(time.RFC3339Nano, text); err == nil && deadline.Year() <= 9999 {
		return deadline.UTC(), true
	}
	seconds, err := strconv.ParseInt(text, 10, 64)
	if err != nil || seconds <= 0 || seconds > 253402300799 {
		return time.Time{}, false
	}
	return time.Unix(seconds, 0).UTC(), true
}

func jsonScalar(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return number.String()
	}
	return ""
}
