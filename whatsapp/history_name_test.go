package whatsapp

import (
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// The first message of a chat may be ours, which names no one: the name comes
// from the first message the other side sent.
func TestHistorySyncNamesChatAfterTheOtherSide(t *testing.T) {
	c, db := newRetryTestClient(t, nil)
	own := mallory
	c.wa = &whatsmeow.Client{Store: &store.Device{ID: &own}}
	msg := func(id string, fromMe bool, pushName string) *waHistorySync.HistorySyncMsg {
		return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
			Key:              &waCommon.MessageKey{ID: proto.String(id), RemoteJID: proto.String(alice.String()), FromMe: proto.Bool(fromMe)},
			Message:          plainText("hi"),
			MessageTimestamp: proto.Uint64(1700000000),
			PushName:         proto.String(pushName),
		}}
	}
	c.handleHistorySync(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{
			ID:       proto.String(alice.String()),
			Messages: []*waHistorySync.HistorySyncMsg{msg("M1", true, "Owner"), msg("M2", false, "Alice")},
		}},
	}})

	var name string
	if err := db.QueryRow(`SELECT push_name FROM chats WHERE jid = ?`, alice.String()).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "Alice" {
		t.Errorf("chat name = %q, want Alice", name)
	}
}
