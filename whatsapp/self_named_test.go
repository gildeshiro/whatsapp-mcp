package whatsapp

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"

	"whatsapp-mcp/storage"
)

func TestRepairedName(t *testing.T) {
	const self = "Owner"
	cases := []struct {
		name               string
		pushNames, contact string
		want               string
		change             bool
	}{
		{"push_names wins", "Siti", "Siti A", "Siti", true},
		{"contact store fallback", "", "Budi", "Budi", true},
		{"genuine same name in push_names: keep", self, "", "", false},
		{"genuine same name in contact store: keep", "", self, "", false},
		{"genuine even when the other source differs", "Siti", self, "", false},
		{"nothing recorded: clear", "", "", "", true},
	}
	for _, tc := range cases {
		got, change := repairedName(self, tc.pushNames, tc.contact)
		if got != tc.want || change != tc.change {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", tc.name, got, change, tc.want, tc.change)
		}
	}
}

func TestGetChatInfoIgnoresOwnPushName(t *testing.T) {
	c := &Client{wa: &whatsmeow.Client{Store: &store.Device{}}} // no contact store: push name path only
	jid := types.NewJID("6281200000000", types.DefaultUserServer)
	if got, _ := c.getChatInfo(context.Background(), jid, false, "Owner", true); got != "" {
		t.Errorf("outgoing message set the DM push name to %q", got)
	}
	if got, _ := c.getChatInfo(context.Background(), jid, false, "Siti", false); got != "Siti" {
		t.Errorf("incoming message push name = %q, want Siti", got)
	}
}

func newRepairClient(t *testing.T) (*Client, *storage.MessageStore, *store.Device, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	container, err := sqlstore.New(ctx, "sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	dev := container.NewDevice()
	dev.ID = &types.JID{User: "6281111", Server: types.DefaultUserServer}
	dev.PushName = "Owner"
	// set by pairing in real life; PutDevice stores these NOT NULL columns
	dev.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{0}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := container.PutDevice(ctx, dev); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(); container.Close() })
	if err := storage.NewMigrator(db).Migrate(); err != nil {
		t.Fatal(err)
	}
	ms := storage.NewMessageStore(db)
	return &Client{wa: &whatsmeow.Client{Store: dev}, store: ms, log: waLog.Noop}, ms, dev, db
}

func TestRepairSelfNamedChats(t *testing.T) {
	ctx := context.Background()
	c, ms, dev, db := newRepairClient(t)
	pn := func(u string) types.JID { return types.NewJID(u, types.DefaultUserServer) }
	lid := types.NewJID("99", types.HiddenUserServer)

	for _, u := range []string{"1", "2", "3", "4", "5"} {
		if err := ms.SaveChat(storage.Chat{JID: pn(u).String(), PushName: "Owner", LastMessageTime: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	dev.Contacts.PutPushName(ctx, pn("1"), "Ana")          // contact store, phone JID
	dev.LIDs.PutLIDMapping(ctx, lid, pn("2"))              // 2 is only known under its LID...
	ms.SavePushNames(map[string]string{"99:3@lid": "Edo"}) // ...in push_names, device form
	dev.Contacts.PutPushName(ctx, pn("3"), "Owner")        // 3 is genuinely named like us
	// an @lid chat with nothing recorded is cleared too (not skipped on GetLIDForPN's non-phone error)
	if err := ms.SaveChat(storage.Chat{JID: "55@lid", PushName: "Owner", LastMessageTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// 4: nothing recorded anywhere -> cleared; 5: renamed by a live message before the write
	ms.SetChatPushName(pn("5").String(), "Owner", "Live")

	c.repairSelfNamedChats(ctx)

	want := map[string]string{
		"1": "Ana", "2": "Edo", "3": "Owner", "4": "", "5": "Live",
	}
	var lidChat string
	db.QueryRow(`SELECT push_name FROM chats WHERE jid = '55@lid'`).Scan(&lidChat)
	if lidChat != "" {
		t.Errorf("@lid chat: got %v, want cleared", lidChat)
	}
	for u, w := range want {
		var got string
		if err := db.QueryRow(`SELECT push_name FROM chats WHERE jid = ?`, pn(u).String()).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Errorf("chat %s: got %v, want %v", u, got, w)
		}
	}
}

func TestRepairSelfNamedChatsStopsWhenCancelled(t *testing.T) {
	c, ms, _, db := newRepairClient(t)
	jid := types.NewJID("4", types.DefaultUserServer).String()
	ms.SaveChat(storage.Chat{JID: jid, PushName: "Owner", LastMessageTime: time.Now()})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.repairSelfNamedChats(ctx)
	var got string
	db.QueryRow(`SELECT push_name FROM chats WHERE jid = ?`, jid).Scan(&got)
	if got != "Owner" {
		t.Errorf("a cancelled repair still wrote: %v", got)
	}
}

func TestRepairSelfNamedChatsSkipsOnLookupError(t *testing.T) {
	c, ms, dev, db := newRepairClient(t)
	jid := types.NewJID("4", types.DefaultUserServer).String() // nothing recorded: a working lookup would clear it
	ms.SaveChat(storage.Chat{JID: jid, PushName: "Owner", LastMessageTime: time.Now()})
	dev.Container.(*sqlstore.Container).Close() // every whatsmeow store lookup now errors, with a live ctx
	c.repairSelfNamedChats(context.Background())
	var got string
	db.QueryRow(`SELECT push_name FROM chats WHERE jid = ?`, jid).Scan(&got)
	if got != "Owner" {
		t.Errorf("a failed lookup cleared the name: %v", got)
	}
}
