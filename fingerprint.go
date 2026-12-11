package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
)

// Preserve the v0.4.x hash format to recognize migrated ownership records.
type CredentialFingerprint struct {
	SubjectHash      [32]byte `json:"subject_hash"`
	RefreshTokenHash [32]byte `json:"refresh_token_hash"`
	MetadataHash     [32]byte `json:"metadata_hash"`
	CompositeHash    [32]byte `json:"composite_hash"`
}

func authFingerprint(raw json.RawMessage, index string) (CredentialFingerprint, error) {
	credentials, err := ExtractCodexCredentials(raw)
	if err != nil || credentials.ChatGPTAccountID == "" || credentials.RefreshToken == "" {
		return CredentialFingerprint{}, errors.New("账号身份信息不完整，无法确认停用所有权")
	}
	fingerprint := CredentialFingerprint{
		SubjectHash:      sha256.Sum256([]byte(credentials.ChatGPTAccountID)),
		RefreshTokenHash: sha256.Sum256([]byte(credentials.RefreshToken)),
		MetadataHash:     sha256.Sum256([]byte(strings.TrimSpace(index))),
	}
	var combined []byte
	combined = append(combined, fingerprint.SubjectHash[:]...)
	combined = append(combined, fingerprint.RefreshTokenHash[:]...)
	combined = append(combined, fingerprint.MetadataHash[:]...)
	fingerprint.CompositeHash = sha256.Sum256(combined)
	return fingerprint, nil
}
