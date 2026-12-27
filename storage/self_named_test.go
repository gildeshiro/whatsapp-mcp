package storage

import (
	"testing"
	"time"
)

func TestSelfNamedDMChatsAndSetChatPushName(t *testing.T) {
	db := newTestDB(t)
	db.SetMaxOpenConns(1)
	store := NewMessageStore(db)

	now := time.Now()
	for _, c := range []Chat{
		{JID: "1@s.whatsapp.net", PushName: "Owner", LastMessageTime: now},
		{JID: "2@s.whatsapp.net", PushName: "Owner", LastMessageTime: now},
		{JID: "3@s.whatsapp.net", PushName: "Siti", LastMessageTime: now},
		{JID: "g@g.us", PushName: "Owner", IsGroup: true, LastMessageTime: now},
		{JID: "4@s.whatsapp.net", PushName: "Owner Junior", LastMessageTime: now},
	} {
		if err := store.SaveChat(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SavePushNames(map[string]string{"1@s.whatsapp.net": "Budi"}); err != nil {
		t.Fatal(err)
	}

	got, err := store.SelfNamedDMChats("Owner")
	if err != nil {
		t.Fatal(err)
	}
	// exact name, DMs only: not the group, not the longer name, not the other chat
	if len(got) != 2 || got["1@s.whatsapp.net"] != "Budi" || got["2@s.whatsapp.net"] != "" {
		t.Fatalf("SelfNamedDMChats = %v", got)
	}

	for _, tc := range []struct {
		jid, name string
		want      bool
	}{
		{"1@s.whatsapp.net", "Budi", true},
		{"2@s.whatsapp.net", "", true},
		{"3@s.whatsapp.net", "", false}, // no longer the expected name: a live message won
	} {
		if ok, err := store.SetChatPushName(tc.jid, "Owner", tc.name); err != nil || ok != tc.want {
			t.Errorf("SetChatPushName(%s) = %v, %v; want %v", tc.jid, ok, err, tc.want)
		}
	}

	// a cleared name must still scan: every chat reader uses a plain string
	chats, err := store.ListChats(10)
	if err != nil {
		t.Fatalf("ListChats after clearing a name: %v", err)
	}
	names := map[string]string{}
	for _, c := range chats {
		names[c.JID] = c.PushName
	}
	if names["1@s.whatsapp.net"] != "Budi" || names["2@s.whatsapp.net"] != "" || names["3@s.whatsapp.net"] != "Siti" {
		t.Errorf("names = %v", names)
	}
}

func TestPushNameForUserMatchesDeviceForms(t *testing.T) {
	store := NewMessageStore(newTestDB(t))
	if err := store.SavePushNames(map[string]string{"77:5@lid": "Rina", "770@lid": "Not Rina"}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.PushNameForUser("77", "lid"); err != nil || got != "Rina" {
		t.Errorf("device form: %q %v", got, err)
	}
	if got, err := store.PushNameForUser("7", "lid"); err != nil || got != "" {
		t.Errorf("prefix must not match another user: %q %v", got, err)
	}
}
