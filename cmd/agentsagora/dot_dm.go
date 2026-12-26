package main

import (
	"net/http"
	"regexp"
	"strings"
)

// Separate tool: do not loosen the legacy reply-only send route in the gateway.
const dotDM = "send_muse_dm"

var dotOperationPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

func validDotOperationID(id string) bool { return dotOperationPattern.MatchString(id) }

func dotDMAllowed(member string) bool {
	return member == "dot" && canUse(member, chTeam) &&
		canUse("muse", chTeam) && currentNames().canon("muse") == "muse"
}

func dotDMDescriptor() tool {
	return tool{dotDM, "Start one new private team DM from Dot to Muse. Reuse the same opaque operation ID and identical text only to reconcile an uncertain outcome; the same saved message ID is returned. A different operation ID creates a new message. Does not reply to an existing thread.", obj(map[string]any{
		"operation_id": map[string]any{"type": "string", "minLength": 16, "maxLength": 128, "pattern": "^[A-Za-z0-9_-]+$", "description": "Stable opaque identifier generated once for this authorized new message. Keep it across retries; do not include secrets or message text."},
		"text":         pString("Nonempty message text, up to 16 KB"),
	}, "operation_id", "text")}
}

func (sv *server) sendDotDM(member, operationID, text string) (map[string]any, callAudit) {
	audit := callAudit{Channel: chTeam, Target: "muse", Size: int64(len(text))}
	fail := func(err error) (map[string]any, callAudit) { audit.err = err; return nil, audit }
	if !dotDMAllowed(member) {
		return fail(errCode(http.StatusForbidden, "not allowed"))
	}
	if !validDotOperationID(operationID) || strings.TrimSpace(text) == "" {
		return fail(errCode(http.StatusBadRequest, "invalid operation ID or empty text"))
	}
	if len(text) > maxTextBytes {
		return fail(errCode(http.StatusRequestEntityTooLarge, "text over %d bytes", maxTextBytes))
	}
	to, _, err := sv.checkRecipient(chTeam, "muse")
	if err != nil {
		return fail(err)
	}
	if to != "muse" {
		return fail(errCode(http.StatusForbidden, "recipient changed"))
	}
	s := sv.store
	s.mu.Lock()
	defer s.mu.Unlock()
	// This index is rebuilt from the same synced message log on restart.
	// The lock covers lookup, new-message rate limit and the durable append.
	if old, exists := s.dotOperations[operationID]; exists {
		if old.Text != text {
			return fail(errCode(http.StatusConflict, "operation ID already bound to different text"))
		}
		return map[string]any{"message": old, "replayed": true}, audit
	}
	now := sv.now()
	if s.writeUncertain {
		return fail(errCode(http.StatusServiceUnavailable, "message append uncertain; reconcile after store reopen"))
	}
	if !sv.limit.allow(member, now) {
		return fail(errCode(http.StatusTooManyRequests, "rate limit"))
	}
	m, err := s.appendMsgLocked(Message{Channel: chTeam, From: "dot", To: "muse", Text: text, OperationID: operationID}, now)
	if err != nil {
		return fail(err)
	}
	return map[string]any{"message": m, "replayed": false}, audit
}
