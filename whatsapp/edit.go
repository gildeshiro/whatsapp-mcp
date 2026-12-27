package whatsapp

import (
	"context"
	"database/sql"
	"errors"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"whatsapp-mcp/storage"
)

// decryptSecretFunc matches whatsmeow's Client.DecryptSecretEncryptedMessage.
type decryptSecretFunc func(ctx context.Context, evt *events.Message) (*waE2E.Message, error)

// handleEdit applies an inbound edit to the message it targets and reports
// whether evt was an edit at all (applied or not), in which case it must not
// be stored as a message of its own.
//
// Edits arrive either as a ProtocolMessage, which whatsmeow unwraps from
// EditedMessage, or encrypted with the original message's secret
// (SecretEncryptedMessage). Decrypting the second yields the first. In both,
// evt.Info.ID is the edit's own ID: the original's is in the message key.
func (c *Client) handleEdit(ctx context.Context, evt *events.Message) bool {
	info := evt.Info
	msg := evt.Message

	if enc := msg.GetSecretEncryptedMessage(); enc.GetSecretEncType() == waE2E.SecretEncryptedMessage_MESSAGE_EDIT {
		decrypted, err := c.decryptSecret(ctx, evt)
		if err != nil {
			// expected when the original predates the current device link
			c.log.Warnf("Could not decrypt edit %s of message %s in chat %s: %v",
				info.ID, enc.GetTargetMessageKey().GetID(), info.Chat, err)
			return true
		}
		msg = decrypted
	} else if !evt.IsEdit && msg.GetProtocolMessage().GetType() != waE2E.ProtocolMessage_MESSAGE_EDIT {
		return false
	}

	pm := msg.GetProtocolMessage()
	targetID := pm.GetKey().GetID()
	if targetID == "" || pm.GetEditedMessage() == nil {
		c.log.Warnf("Edit %s in chat %s has no target message or no content", info.ID, info.Chat)
		return true
	}

	original, err := c.store.GetMessageByID(targetID)
	if err != nil {
		c.log.Errorf("Failed to look up message %s for edit: %v", targetID, err)
		return true
	}
	if original == nil {
		c.log.Debugf("Edit arrived for unknown message %s (not in local cache)", targetID)
		return true
	}
	// The sender of the edit picks the target ID, so check it is theirs.
	if !c.sameAuthor(original, info) {
		c.log.Warnf("Ignoring edit %s: message %s has another author or chat", info.ID, targetID)
		return true
	}

	newText := messageText(pm.GetEditedMessage())
	if newText == "" {
		c.log.Warnf("Edit %s of message %s has an unsupported content type", info.ID, targetID)
		return true
	}
	if err := c.store.MarkMessageEdited(targetID, newText, info.Timestamp); err != nil && !errors.Is(err, sql.ErrNoRows) {
		c.log.Errorf("Failed to apply edit for %s: %v", targetID, err)
		return true
	}
	c.log.Infof("Applied edit to message %s in chat %s", targetID, info.Chat)
	return true
}

// sameAuthor reports whether info has the chat and sender of a stored message.
// Stored JIDs are normalized again because a LID saved before its phone number
// was known may resolve now.
func (c *Client) sameAuthor(stored *storage.Message, info types.MessageInfo) bool {
	if stored.IsFromMe != info.IsFromMe || c.renormalize(stored.ChatJID) != c.normalizeJID(info.Chat) {
		return false
	}
	return info.IsFromMe || c.renormalize(stored.SenderJID) == c.normalizeJID(info.Sender)
}

func (c *Client) renormalize(jid string) string {
	parsed, err := types.ParseJID(jid)
	if err != nil {
		return jid
	}
	return c.normalizeJID(parsed)
}
