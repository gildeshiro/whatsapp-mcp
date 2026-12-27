package whatsapp

import (
	"testing"

	"whatsapp-mcp/storage"
)

// Re-saving media that is already on disk must not queue another download: on
// an expired CDN link the failure would overwrite the good "downloaded" state.
func TestSaveMediaForDownloadSkipsMediaAlreadyOnDisk(t *testing.T) {
	c, db := newRetryTestClient(t, nil)
	seedRetryMedia(t, db, "ONDISK", "5521900000001@s.whatsapp.net", false, "/v/old")
	seedRetryMedia(t, db, "FRESH", "5521900000001@s.whatsapp.net", false, "/v/old")
	path := "x/voice.ogg"
	if err := c.mediaStore.UpdateDownloadStatus("ONDISK", "downloaded", &path, nil); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]bool{"ONDISK": false, "FRESH": true} {
		got, err := c.saveMediaForDownload(storage.MediaMetadata{MessageID: id, FileName: "voice.ogg", MimeType: "audio/ogg", DownloadStatus: "pending"})
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: needs download = %v, want %v", id, got, want)
		}
	}
}
