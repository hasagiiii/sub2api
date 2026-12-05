package service

import (
	"maps"
	"strings"
)

// IsLegacyPrivateAccountExtraKey identifies retired credentials that may remain
// in older database records. They must never be exposed through account APIs.
func IsLegacyPrivateAccountExtraKey(key string) bool {
	return strings.HasPrefix(key, "codex_turn_ticket:") || key == "codex_harvest_proxy_url"
}

// RedactLegacyAccountExtra removes retired credentials without mutating the
// source account or unrelated backup fields.
func RedactLegacyAccountExtra(extra map[string]any) map[string]any {
	redacted := maps.Clone(extra)
	for key := range redacted {
		if IsLegacyPrivateAccountExtraKey(key) {
			delete(redacted, key)
		}
	}
	return redacted
}
