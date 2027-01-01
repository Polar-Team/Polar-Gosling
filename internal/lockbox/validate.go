package lockbox

import (
	"fmt"
	"strings"
)

const (
	// MaxYCLockboxLabelValueLen is the maximum length of a Yandex Cloud Lockbox label value
	// (such as the "egg-name" label attached to secrets).
	MaxYCLockboxLabelValueLen = 63

	// MaxYCLockboxSecretNameLen is the maximum length of a Yandex Cloud Lockbox secret name.
	MaxYCLockboxSecretNameLen = 100
)

// ValidateProvider checks that provider is a supported value ("yandex" or "aws").
func ValidateProvider(provider string) error {
	if provider != "yandex" && provider != "aws" {
		return fmt.Errorf("invalid provider %q: must be 'yandex' or 'aws'", provider)
	}
	return nil
}

// ValidateProviderFlags checks provider value and provider-specific required fields
// (folder-id for Yandex). Suitable for list/verify commands that don't need egg-name.
func ValidateProviderFlags(provider, folderID string) error {
	if err := ValidateProvider(provider); err != nil {
		return err
	}
	if provider == "yandex" && folderID == "" {
		return fmt.Errorf("folder-id is required for Yandex Cloud provider")
	}
	return nil
}

// ValidateCreateInput validates all inputs before any cloud API call.
func ValidateCreateInput(params CreateParams) error {
	if err := ValidateProvider(params.Provider); err != nil {
		return err
	}
	if params.EggName == "" {
		return fmt.Errorf("egg-name is required")
	}
	if !IsValidEggName(params.EggName) {
		return fmt.Errorf("invalid egg-name %q: must contain only alphanumeric characters, hyphens, or underscores", params.EggName)
	}
	if params.Provider == "yandex" {
		if err := ValidateYCLockboxNaming(params.EggName); err != nil {
			return err
		}
		if params.FolderID == "" {
			return fmt.Errorf("folder-id is required for Yandex Cloud provider")
		}
	}
	// AWS region: if empty, SDK uses default from config (Requirement 4.5)
	return nil
}

// ValidateSecretEntries checks that all RequiredEntries are present and non-empty.
// Yandex Cloud Lockbox rejects payload entries with empty values.
func ValidateSecretEntries(entries map[string]string) error {
	for _, key := range requiredEntries {
		if strings.TrimSpace(entries[key]) == "" {
			return fmt.Errorf("value for secret entry %q must not be empty", key)
		}
	}
	return nil
}

// ValidateYCLockboxNaming checks that eggName and its derived Yandex Cloud Lockbox
// secret name conform to Yandex Cloud Lockbox naming and label constraints:
// pattern /[-_0-9a-z]*/ (non-empty), egg-name label <= 63 chars, secret name <= 100 chars.
func ValidateYCLockboxNaming(eggName string) error {
	if eggName == "" {
		return fmt.Errorf("egg-name is required")
	}
	if !matchesYCLockboxPattern(eggName) {
		return fmt.Errorf(
			"invalid egg-name %q for Yandex Cloud Lockbox: must match pattern [-_0-9a-z]+ (only lowercase Latin letters, digits, hyphens, or underscores are allowed)",
			eggName,
		)
	}
	if len(eggName) > MaxYCLockboxLabelValueLen {
		return fmt.Errorf(
			"invalid egg-name %q for Yandex Cloud Lockbox: length %d exceeds maximum of %d characters",
			eggName, len(eggName), MaxYCLockboxLabelValueLen,
		)
	}
	secretName := SecretNameForProvider("yandex", eggName)
	if !IsValidYCLockboxName(secretName) {
		return fmt.Errorf(
			"invalid Yandex Cloud Lockbox secret name %q: must match pattern [-_0-9a-z]+ and be at most %d characters",
			secretName, MaxYCLockboxSecretNameLen,
		)
	}
	return nil
}

// IsValidYCLockboxName checks that a Yandex Cloud Lockbox secret name is non-empty,
// at most MaxYCLockboxSecretNameLen characters, and matches /[-_0-9a-z]*/.
func IsValidYCLockboxName(name string) bool {
	if len(name) == 0 || len(name) > MaxYCLockboxSecretNameLen {
		return false
	}
	return matchesYCLockboxPattern(name)
}

func matchesYCLockboxPattern(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, ch := range s {
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

// IsValidEggName checks that a name contains only [a-zA-Z0-9_-].
func IsValidEggName(name string) bool {
	if len(name) == 0 {
		return false
	}
	for _, ch := range name {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}
