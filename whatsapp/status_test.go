package whatsapp

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// Contacts' status posts arrive as messages of the status@broadcast chat.
func TestStatusPostsAreNotStored(t *testing.T) {
	c, db := newRetryTestClient(t, nil)

	c.handleMessage((&events.Message{
		Info: types.MessageInfo{
			ID:            "STATUS1",
			Timestamp:     time.Unix(1700000000, 0),
			MessageSource: types.MessageSource{Chat: types.StatusBroadcastJID, Sender: alice, IsFromMe: true},
		},
		RawMessage: plainText("my status"),
	}).UnwrapRaw())

	c.handleHistorySync(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{
			ID: proto.String(types.StatusBroadcastJID.String()),
			Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{
				Key:              &waCommon.MessageKey{ID: proto.String("STATUS2"), RemoteJID: proto.String(types.StatusBroadcastJID.String()), Participant: proto.String(alice.String())},
				Message:          plainText("old status"),
				MessageTimestamp: proto.Uint64(1700000000),
			}}},
		}},
	}})

	var messages, chats int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM messages), (SELECT COUNT(*) FROM chats)`).Scan(&messages, &chats); err != nil {
		t.Fatal(err)
	}
	if messages != 0 || chats != 0 {
		t.Errorf("stored %d messages and %d chats, want none", messages, chats)
	}
}
