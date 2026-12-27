package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

var (
	editGroup = types.NewJID("120363000000000001", types.GroupServer)
	alice     = types.NewJID("5521900000001", types.DefaultUserServer)
	mallory   = types.NewJID("5521900000002", types.DefaultUserServer)
)

// editProto is what an edit looks like once unwrapped or decrypted.
func editProto(targetID string, content *waE2E.Message) *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           &waCommon.MessageKey{ID: proto.String(targetID), FromMe: proto.Bool(true)},
		EditedMessage: content,
	}}
}

func plainText(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

// editEvent wraps msg in an event with its own stanza ID, as whatsmeow
// dispatches it: Info.ID is never the ID of the edited message.
func editEvent(sender types.JID, msg *waE2E.Message) *events.Message {
	return (&events.Message{
		Info: types.MessageInfo{
			ID:            "EDIT-STANZA",
			Timestamp:     time.Unix(1700000060, 0),
			MessageSource: types.MessageSource{Chat: editGroup, Sender: sender, IsGroup: true},
		},
		RawMessage: msg,
	}).UnwrapRaw()
}

func encryptedEdit(targetID string) *waE2E.Message {
	return &waE2E.Message{SecretEncryptedMessage: &waE2E.SecretEncryptedMessage{
		SecretEncType:    waE2E.SecretEncryptedMessage_MESSAGE_EDIT.Enum(),
		TargetMessageKey: &waCommon.MessageKey{ID: proto.String(targetID), FromMe: proto.Bool(true)},
		EncPayload:       []byte{1}, EncIV: []byte{2},
	}}
}

func newEditClient(t *testing.T) (*Client, *sql.DB) {
	t.Helper()
	c, db := newRetryTestClient(t, nil)
	if _, err := db.Exec(`INSERT INTO chats (jid, push_name, last_message_time, is_group) VALUES (?, 'Group', 1700000000, 1)`, editGroup.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO messages (id, chat_jid, sender_jid, text, timestamp, is_from_me, message_type)
		VALUES ('ORIG', ?, ?, 'original', 1700000000, 0, 'text')`, editGroup.String(), alice.String()); err != nil {
		t.Fatal(err)
	}
	return c, db
}

func assertOrig(t *testing.T, db *sql.DB, wantText string, wantEdited bool) {
	t.Helper()
	var text string
	var edited sql.NullInt64
	if err := db.QueryRow(`SELECT text, edited_at FROM messages WHERE id = 'ORIG'`).Scan(&text, &edited); err != nil {
		t.Fatal(err)
	}
	if text != wantText || edited.Valid != wantEdited {
		t.Errorf("original = %q (edited=%v), want %q (edited=%v)", text, edited.Valid, wantText, wantEdited)
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("messages rows = %d, want 1: an edit must not be stored as a message", rows)
	}
}

func TestInboundEditUpdatesOriginal(t *testing.T) {
	wrapped := &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{Message: editProto("ORIG", plainText("corrected"))}}
	cases := []struct {
		name string
		msg  *waE2E.Message
		want string
	}{
		{"wrapped in EditedMessage", wrapped, "corrected"},
		{"bare protocol message", editProto("ORIG", plainText("corrected")), "corrected"},
		{"encrypted", encryptedEdit("ORIG"), "corrected"},
		{"extended text", editProto("ORIG", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("with link")}}), "with link"},
		{"image caption", editProto("ORIG", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("new caption")}}), "new caption"},
		{"caption removed", editProto("ORIG", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}), "[Image]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, db := newEditClient(t)
			c.decryptSecret = func(context.Context, *events.Message) (*waE2E.Message, error) {
				return editProto("ORIG", plainText("corrected")), nil
			}
			c.handleMessage(editEvent(alice, tc.msg))
			assertOrig(t, db, tc.want, true)
		})
	}
}

// The target ID is chosen by whoever sends the edit, so an edit only applies
// to a message of the same sender in the same chat.
func TestInboundEditFromSomeoneElseIsIgnored(t *testing.T) {
	c, db := newEditClient(t)
	c.handleMessage(editEvent(mallory, editProto("ORIG", plainText("forged"))))
	assertOrig(t, db, "original", false)

	other := editEvent(alice, editProto("ORIG", plainText("forged")))
	other.Info.Chat = types.NewJID("120363000000000002", types.GroupServer)
	c.handleMessage(other)
	assertOrig(t, db, "original", false)

	mine := editEvent(alice, editProto("ORIG", plainText("forged")))
	mine.Info.IsFromMe = true
	c.handleMessage(mine)
	assertOrig(t, db, "original", false)
}

func TestInboundEditFailuresStoreNothing(t *testing.T) {
	c, db := newEditClient(t)
	c.decryptSecret = func(context.Context, *events.Message) (*waE2E.Message, error) {
		return nil, errors.New("original message secret key not found")
	}
	c.handleMessage(editEvent(alice, encryptedEdit("ORIG")))
	assertOrig(t, db, "original", false)

	c.handleMessage(editEvent(alice, editProto("NEVER-SEEN", plainText("x"))))
	assertOrig(t, db, "original", false)

	c.handleMessage(editEvent(alice, editProto("ORIG", nil)))
	assertOrig(t, db, "original", false)
}
