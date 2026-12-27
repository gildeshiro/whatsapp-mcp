package whatsapp

import (
	"context"

	"go.mau.fi/whatsmeow/types"
)

// repairedName decides a self-named DM chat's push_name from the names recorded for that contact.
// Any source saying `self` means the name is genuine (another account with our name), so keep it.
// No source at all clears it: a wrong name is worse than none, and the next inbound message refills it.
func repairedName(self string, sources ...string) (name string, change bool) {
	for _, s := range sources {
		if s == self {
			return "", false
		}
	}
	for _, s := range sources {
		if s != "" {
			return s, true
		}
	}
	return "", true
}

// recordedNames gathers every push name recorded for a chat's contact, under its phone JID and its
// LID (push_names mostly holds LID senders). ok=false on any lookup error: skip, never clear on doubt.
func (c *Client) recordedNames(ctx context.Context, jid string, pushNamesEntry string) (names []string, ok bool) {
	pn, err := types.ParseJID(jid)
	if err != nil {
		return nil, false
	}
	names = []string{pushNamesEntry}
	ids := []types.JID{pn}
	if c.wa.Store.LIDs != nil && pn.Server == types.DefaultUserServer { // it errors on non-phone JIDs
		lid, err := c.wa.Store.LIDs.GetLIDForPN(ctx, pn)
		if err != nil {
			return nil, false
		}
		if !lid.IsEmpty() {
			ids = append(ids, lid)
			n, err := c.store.PushNameForUser(lid.User, lid.Server)
			if err != nil {
				return nil, false
			}
			names = append(names, n)
		}
	}
	if c.wa.Store.Contacts != nil {
		for _, id := range ids {
			info, err := c.wa.Store.Contacts.GetContact(ctx, id)
			if err != nil {
				return nil, false
			}
			if info.Found {
				names = append(names, info.PushName)
			}
		}
	}
	return names, true
}

// repairSelfNamedChats heals DM chats renamed to our own push name by outgoing messages (see
// getChatInfo). Idempotent, so it simply runs on every connect; a row a live message
// renamed meanwhile is left alone (SetChatPushName's guard).
func (c *Client) repairSelfNamedChats(ctx context.Context) {
	self := c.wa.Store.PushName
	if self == "" {
		return
	}
	chats, err := c.store.SelfNamedDMChats(self)
	if err != nil {
		c.log.Errorf("Self-named chat repair: list failed: %v", err)
		return
	}
	var fixed, cleared, skipped int
	for jid, pushNamesEntry := range chats {
		if ctx.Err() != nil {
			break // still log what a partial run did
		}
		names, ok := c.recordedNames(ctx, jid, pushNamesEntry)
		if !ok {
			skipped++
			continue
		}
		name, change := repairedName(self, names...)
		if !change {
			continue
		}
		updated, err := c.store.SetChatPushName(jid, self, name)
		if err != nil {
			c.log.Errorf("Self-named chat repair: %s: %v", jid, err)
			skipped++
			continue
		}
		switch {
		case !updated:
		case name == "":
			cleared++
		default:
			fixed++
		}
	}
	if fixed+cleared+skipped > 0 {
		c.log.Infof("Self-named chat repair: %d renamed, %d cleared, %d skipped, %d unchanged",
			fixed, cleared, skipped, len(chats)-fixed-cleared-skipped)
	}
}
