package storage

import (
	"database/sql"
	"testing"
	"time"
)

const (
	upChat   = "chat@s.whatsapp.net"
	upSender = "u1@s.whatsapp.net"
)

// saveAgain re-saves msg through either write path: live (SaveMessage) or
// history sync (SaveBulk). Both must be upserts.
var savePaths = map[string]func(*MessageStore, Message) error{
	"SaveMessage": func(s *MessageStore, m Message) error { return s.SaveMessage(m) },
	"SaveBulk":    func(s *MessageStore, m Message) error { return s.SaveBulk([]Message{m}) },
}

func resaved(id, text string) Message {
	return Message{ID: id, ChatJID: upChat, SenderJID: upSender, Text: text, Timestamp: time.Unix(1700000000, 0), MessageType: "text"}
}

func textAndStates(t *testing.T, db *sql.DB, id string) (text, msgType string, edited, deleted sql.NullInt64) {
	t.Helper()
	if err := db.QueryRow(`SELECT text, message_type, edited_at, deleted_at FROM messages WHERE id = ?`, id).
		Scan(&text, &msgType, &edited, &deleted); err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return
}

func TestResaveKeepsReactionsAndMedia(t *testing.T) {
	for name, save := range savePaths {
		t.Run(name, func(t *testing.T) {
			db := newTestDB(t)
			store, media := NewMessageStore(db), NewMediaStore(db)
			ts := time.Unix(1700000000, 0)
			seedChatAndMessage(t, db, "M1", upChat, upSender, "hello", ts)
			if err := store.SaveReaction(Reaction{MessageID: "M1", ChatJID: upChat, SenderJID: "u2@s.whatsapp.net", Emoji: "👍", Timestamp: ts}); err != nil {
				t.Fatal(err)
			}
			if err := media.SaveMediaMetadata(MediaMetadata{MessageID: "M1", FilePath: "a/b.jpg", FileName: "b.jpg", MimeType: "image/jpeg", DownloadStatus: "downloaded"}); err != nil {
				t.Fatal(err)
			}

			if err := save(store, resaved("M1", "hello")); err != nil {
				t.Fatal(err)
			}

			if r, err := store.GetReactionsForMessage("M1"); err != nil || len(r) != 1 {
				t.Errorf("reactions after re-save = %v (err %v), want 1", r, err)
			}
			if m, err := media.GetMediaMetadata("M1"); err != nil || m == nil || m.FilePath != "a/b.jpg" {
				t.Errorf("media after re-save = %+v (err %v), want the downloaded row", m, err)
			}
		})
	}
}

func TestResaveKeepsEditAndDeleteState(t *testing.T) {
	for name, save := range savePaths {
		t.Run(name, func(t *testing.T) {
			db := newTestDB(t)
			store := NewMessageStore(db)
			ts := time.Unix(1700000000, 0)
			seedChatAndMessage(t, db, "EDITED", upChat, upSender, "original", ts)
			seedChatAndMessage(t, db, "DELETED", upChat, upSender, "secret plan", ts)
			if err := store.MarkMessageEdited("EDITED", "corrected", ts.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := store.MarkMessageDeleted("DELETED", ts.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}

			for _, m := range []Message{resaved("EDITED", "original"), resaved("DELETED", "[Unknown message type]")} {
				if err := save(store, m); err != nil {
					t.Fatal(err)
				}
			}

			if text, _, edited, _ := textAndStates(t, db, "EDITED"); text != "corrected" || !edited.Valid {
				t.Errorf("edited row = %q, edited_at valid=%v; want the corrected text and its stamp", text, edited.Valid)
			}
			if text, _, _, deleted := textAndStates(t, db, "DELETED"); text != "secret plan" || !deleted.Valid {
				t.Errorf("deleted row = %q, deleted_at valid=%v; want the kept text and its stamp", text, deleted.Valid)
			}
		})
	}
}

// A re-save still improves a row (placeholder -> text) but never degrades one
// (text -> placeholder or empty).
func TestResaveOnlyImprovesText(t *testing.T) {
	cases := []struct{ name, stored, incoming, want string }{
		{"new text wins", "old", "new", "new"},
		{"placeholder is replaced", "[Unknown message type]", "hello", "hello"},
		{"placeholder does not erase text", "hello", "[Media or unknown]", "hello"},
		{"empty does not erase text", "caption", "", "caption"},
	}
	for name, save := range savePaths {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				db := newTestDB(t)
				seedChatAndMessage(t, db, "M1", upChat, upSender, tc.stored, time.Unix(1700000000, 0))
				if err := save(NewMessageStore(db), resaved("M1", tc.incoming)); err != nil {
					t.Fatal(err)
				}
				if text, _, _, _ := textAndStates(t, db, "M1"); text != tc.want {
					t.Errorf("text = %q, want %q", text, tc.want)
				}
			})
		}
	}
}

func TestResaveDoesNotDowngradeTypeToUnknown(t *testing.T) {
	db := newTestDB(t)
	seedChatAndMessage(t, db, "M1", upChat, upSender, "hello", time.Unix(1700000000, 0))
	m := resaved("M1", "[Unknown message type]")
	m.MessageType = "unknown"
	if err := NewMessageStore(db).SaveMessage(m); err != nil {
		t.Fatal(err)
	}
	if _, typ, _, _ := textAndStates(t, db, "M1"); typ != "text" {
		t.Errorf("message_type = %q, want text", typ)
	}
}

func TestResaveMediaKeepsDownload(t *testing.T) {
	db := newTestDB(t)
	seedChatAndMessage(t, db, "M1", upChat, upSender, "", time.Unix(1700000000, 0))
	store := NewMediaStore(db)
	when := time.Unix(1700000500, 0)
	if err := store.SaveMediaMetadata(MediaMetadata{
		MessageID: "M1", FilePath: "x/v.ogg", FileName: "v.ogg", FileSize: 10, MimeType: "audio/ogg",
		MediaKey: []byte{1, 2}, DirectPath: "/v/old", DownloadStatus: "downloaded", DownloadTimestamp: &when,
	}); err != nil {
		t.Fatal(err)
	}

	// history sync re-describes the same media, without a file and as pending
	if err := store.SaveMediaMetadata(MediaMetadata{
		MessageID: "M1", FileName: "v.ogg", FileSize: 10, MimeType: "audio/ogg", DirectPath: "/v/new", DownloadStatus: "pending",
	}); err != nil {
		t.Fatal(err)
	}

	got, err := store.GetMediaMetadata("M1")
	if err != nil || got == nil {
		t.Fatalf("GetMediaMetadata: %v", err)
	}
	if got.DownloadStatus != "downloaded" || got.FilePath != "x/v.ogg" || got.DownloadTimestamp == nil {
		t.Errorf("download state lost: status=%q path=%q ts=%v", got.DownloadStatus, got.FilePath, got.DownloadTimestamp)
	}
	if got.DirectPath != "/v/new" {
		t.Errorf("direct_path = %q, want the incoming one", got.DirectPath)
	}
	if len(got.MediaKey) != 2 {
		t.Errorf("media_key = %v, want the stored key kept when the incoming one is empty", got.MediaKey)
	}
}

func TestResaveMediaResetsFailedState(t *testing.T) {
	db := newTestDB(t)
	seedChatAndMessage(t, db, "M1", upChat, upSender, "", time.Unix(1700000000, 0))
	store := NewMediaStore(db)
	for _, m := range []MediaMetadata{
		{MessageID: "M1", FileName: "a", MimeType: "image/jpeg", DirectPath: "/v/old", DownloadStatus: "failed", DownloadError: "403"},
		{MessageID: "M1", FileName: "a", MimeType: "image/jpeg", DirectPath: "/v/new", DownloadStatus: "pending"},
	} {
		if err := store.SaveMediaMetadata(m); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := store.GetMediaMetadata("M1")
	if got.DownloadStatus != "pending" || got.DownloadError != "" {
		t.Errorf("status=%q err=%q, want a fresh pending state", got.DownloadStatus, got.DownloadError)
	}
}
