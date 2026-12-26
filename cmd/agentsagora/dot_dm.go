package main

import "net/http"

// Separate tool: do not loosen the legacy reply-only send route in the gateway.
const dotDM = "send_muse_dm"

func dotDMAllowed(member string) bool {
	return member == "dot" && canUse(member, chTeam) &&
		canUse("muse", chTeam) && currentNames().canon("muse") == "muse"
}

func dotDMDescriptor() tool {
	return tool{dotDM, "Compatibility tool for Dot-to-Muse only. Prefer the general send_dm tool. Reuse the same opaque operation ID and identical text only to reconcile an uncertain outcome; the same saved message ID is returned. A different operation ID creates a new message. Does not reply to an existing thread.", obj(map[string]any{
		"operation_id": map[string]any{"type": "string", "minLength": 16, "maxLength": 128, "pattern": "^[A-Za-z0-9_-]+$", "description": "Stable opaque identifier generated once for this authorized new message. Keep it across retries; do not include secrets or message text."},
		"text":         pString("Nonempty message text, up to 16 KB"),
	}, "operation_id", "text")}
}

func (sv *server) sendDotDM(member, operationID, text string) (map[string]any, callAudit) {
	if !dotDMAllowed(member) {
		return nil, callAudit{err: errCode(http.StatusForbidden, "not allowed")}
	}
	return sv.sendDirectDM(member, chTeam, "muse", operationID, text)
}
