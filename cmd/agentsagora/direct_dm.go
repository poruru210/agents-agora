package main

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

const directDM = "send_dm"

var dmOperationPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

func validDMOperationID(id string) bool { return dmOperationPattern.MatchString(id) }

func directDMDescriptor(member string) tool {
	chs := channelsOf(member)
	return tool{directDM, "Start one new direct message to a registered member of the selected channel (" + channelNote(chs) + "). No broadcast and no thread reply. Recipient need not be online. Reuse an operation ID with the same channel, recipient and text to reconcile uncertain delivery; a different operation ID sends a separate message.", obj(map[string]any{
		"channel":      map[string]any{"type": "string", "enum": chs},
		"to":           pString("Current member name from members, never all or empty"),
		"operation_id": map[string]any{"type": "string", "minLength": 16, "maxLength": 128, "pattern": "^[A-Za-z0-9_-]+$", "description": "Stable opaque identifier in this authenticated sender's namespace; reuse only with the identical arguments."},
		"text":         pString("Nonempty message text, up to 16 KB"),
	}, "channel", "to", "operation_id", "text")}
}

// Index uses the history's original sender. On lookup, old/current aliases resolve
// using the current name table. This preserves old rows even after a member rename,
// and permits a different authenticated sender to use the same operation ID.
func (s *store) rememberDMOperation(m Message) error {
	if !validDMOperationID(m.OperationID) || !slices.Contains(allChannels, m.Channel) ||
		m.From == "" || m.To == "" || m.From == allTarget || m.To == allTarget ||
		m.From == viewerName || m.To == viewerName || m.From == systemSender || m.To == systemSender ||
		m.ReplyTo != 0 || m.Kind != "" || m.FileID != "" || m.ReplyBy != "" || len(m.Tags) != 0 ||
		strings.TrimSpace(m.Text) == "" || len(m.Text) > maxTextBytes {
		return fmt.Errorf("invalid direct-message operation record")
	}
	if s.dmOperations[m.OperationID] == nil {
		s.dmOperations[m.OperationID] = make(map[string]Message)
	}
	if _, exists := s.dmOperations[m.OperationID][m.From]; exists {
		return fmt.Errorf("duplicate direct-message operation record")
	}
	s.dmOperations[m.OperationID][m.From] = m
	return nil
}

func (s *store) findDMOperation(nt nameTable, member, operationID string) (Message, bool, error) {
	var result Message
	found := false
	for original, record := range s.dmOperations[operationID] {
		if nt.canon(original) != member {
			continue
		}
		if found {
			return Message{}, false, fmt.Errorf("ambiguous direct-message operation history")
		}
		result, found = nt.showMsg(record), true
	}
	return result, found, nil
}

func (sv *server) sendDirectDM(member, channel, to, operationID, text string) (map[string]any, callAudit) {
	audit := callAudit{Channel: channel, Target: to, Size: int64(len(text))}
	fail := func(err error) (map[string]any, callAudit) { audit.err = err; return nil, audit }
	nt := currentNames()
	if !sv.isMember(nt, member) {
		return fail(errCode(http.StatusForbidden, "not a registered sender"))
	}
	if channel == "" || to == "" || to == allTarget || !validDMOperationID(operationID) || strings.TrimSpace(text) == "" {
		return fail(errCode(http.StatusBadRequest, "channel, explicit recipient, valid operation ID and nonempty text required"))
	}
	if len(text) > maxTextBytes {
		return fail(errCode(http.StatusRequestEntityTooLarge, "text over %d bytes", maxTextBytes))
	}
	ch, err := sv.resolveChannel(member, channel)
	if err != nil {
		return fail(err)
	}
	recipient, _, err := sv.checkRecipient(ch, to)
	if err != nil {
		return fail(err)
	}
	// Explicit current names make the returned recipient identity independently
	// checkable by the gateway. Discover current names with members.
	if recipient != to || !sv.isMember(nt, to) || !slices.Contains(nt.channels(to), ch) {
		return fail(errCode(http.StatusBadRequest, "use a current member name of the selected channel"))
	}

	m, replayed, err := sv.saveDirectDM(nt, member, ch, to, operationID, text)
	if err != nil {
		return fail(err)
	}
	// Liveness is a notice only. The synced message is success, online or not.
	out := map[string]any{"message": m, "replayed": replayed}
	if away := sv.awayNotice(m, nt, sv.now()); away != "" {
		m.Away = away
		out["message"], out["away"] = m, away
	}
	return out, audit
}

func (sv *server) saveDirectDM(nt nameTable, member, ch, to, operationID, text string) (Message, bool, error) {
	s := sv.store
	s.mu.Lock()
	defer s.mu.Unlock()
	old, exists, err := s.findDMOperation(nt, member, operationID)
	if err != nil {
		return Message{}, false, err
	}
	if exists {
		if old.Channel != ch || old.To != to || old.Text != text {
			return Message{}, false, errCode(http.StatusConflict, "operation ID already bound to different channel, recipient or text")
		}
		return old, true, nil
	}
	// New writes use the same content rules and rate limit as ordinary send.
	// A previously committed replay does not consume another send slot.
	if err := sv.lint(ch, text); err != nil {
		return Message{}, false, err
	}
	if s.writeUncertain {
		return Message{}, false, errCode(http.StatusServiceUnavailable, "message append uncertain; reconcile after store reopen")
	}
	now := sv.now()
	if !sv.limit.allow(member, now) {
		return Message{}, false, errCode(http.StatusTooManyRequests, "rate limit")
	}
	m, err := s.appendMsgLocked(Message{Channel: ch, From: member, To: to, Text: text, OperationID: operationID}, now)
	return m, false, err
}
