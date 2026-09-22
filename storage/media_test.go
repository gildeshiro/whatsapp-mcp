package storage

import (
	"bytes"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// TestUpdateDirectPath verifies that a media-retry refresh replaces only the
// direct_path: media_key (and every other column) must survive untouched,
// because the phone re-uploads the same ciphertext under the same key.
func TestUpdateDirectPath(t *testing.T) {
	db := newTestDB(t)
	seedChatAndMessage(t, db, "MSG1", "chat@s.whatsapp.net", "u1@s.whatsapp.net", "", time.Unix(1700000000, 0))

	store := NewMediaStore(db)
	key := bytes.Repeat([]byte{0xAB}, 32)
	if err := store.SaveMediaMetadata(MediaMetadata{
		MessageID:      "MSG1",
		FileName:       "voice.ogg",
		FileSize:       1234,
		MimeType:       "audio/ogg",
		MediaKey:       key,
		DirectPath:     "/v/old-path?oe=dead",
		DownloadStatus: "failed",
		DownloadError:  "CDN returned 403",
	}); err != nil {
		t.Fatalf("seed media: %v", err)
	}

	if err := store.UpdateDirectPath("MSG1", "/v/new-path?oe=fresh"); err != nil {
		t.Fatalf("UpdateDirectPath: %v", err)
	}

	got, err := store.GetMediaMetadata("MSG1")
	if err != nil || got == nil {
		t.Fatalf("GetMediaMetadata: %v (nil=%v)", err, got == nil)
	}
	if got.DirectPath != "/v/new-path?oe=fresh" {
		t.Errorf("direct_path = %q, want new path", got.DirectPath)
	}
	if !bytes.Equal(got.MediaKey, key) {
		t.Errorf("media_key changed; must be preserved")
	}
	if got.DownloadStatus != "failed" || got.FileName != "voice.ogg" || got.FileSize != 1234 {
		t.Errorf("unrelated columns changed: %+v", got)
	}
}

func TestUpdateDirectPathUnknownMessage(t *testing.T) {
	db := newTestDB(t)
	store := NewMediaStore(db)
	if err := store.UpdateDirectPath("NOPE", "/v/x"); err == nil {
		t.Fatal("expected error for unknown message_id, got nil")
	}
}

func TestUpdateDirectPathRejectsEmpty(t *testing.T) {
	db := newTestDB(t)
	store := NewMediaStore(db)
	if err := store.UpdateDirectPath("MSG1", ""); err == nil {
		t.Fatal("expected error for empty direct_path, got nil")
	}
}
