package storage

import (
	"database/sql"
	"fmt"
	"time"
)

// Chat represents a WhatsApp conversation.
type Chat struct {
	JID             string // canonical JID (required)
	PushName        string // sender's WhatsApp display name (from PushName in messages)
	ContactName     string // saved contact name (from WhatsApp contact store)
	LastMessageTime time.Time
	UnreadCount     int
	IsGroup         bool
}

// GetChatByJID retrieves a chat by its canonical JID.
// It returns nil if the chat is not found.
func (s *MessageStore) GetChatByJID(jid string) (*Chat, error) {
	query := `
	SELECT jid, push_name, contact_name, last_message_time, unread_count, is_group
	FROM chats
	WHERE jid = ?
	`

	row := s.db.QueryRow(query, jid)

	var chat Chat
	var lastMsgUnix int64

	err := row.Scan(
		&chat.JID,
		&chat.PushName,
		&chat.ContactName,
		&lastMsgUnix,
		&chat.UnreadCount,
		&chat.IsGroup,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	chat.LastMessageTime = time.Unix(lastMsgUnix, 0)
	return &chat, nil
}

// SaveChat saves or updates chat information in the database.
func (s *MessageStore) SaveChat(chat Chat) error {
	if chat.JID == "" {
		return fmt.Errorf("chat JID cannot be empty")
	}

	query := `
	INSERT INTO chats (jid, push_name, contact_name, last_message_time, unread_count, is_group)
	VALUES (?, ?, ?, ?, ?, ?)
	ON CONFLICT(jid) DO UPDATE SET
	    push_name = COALESCE(NULLIF(excluded.push_name, ''), chats.push_name),
	    contact_name = COALESCE(NULLIF(excluded.contact_name, ''), chats.contact_name),
	    last_message_time = excluded.last_message_time,
	    unread_count = excluded.unread_count,
	    is_group = excluded.is_group
	`

	_, err := s.db.Exec(
		query,
		chat.JID,
		chat.PushName,
		chat.ContactName,
		chat.LastMessageTime.Unix(),
		chat.UnreadCount,
		chat.IsGroup,
	)

	return err
}

// ListChats returns all chats ordered by last message timestamp.
func (s *MessageStore) ListChats(limit int) ([]Chat, error) {
	query := `
	SELECT jid, push_name, contact_name, last_message_time, unread_count, is_group
	FROM chats
	ORDER BY last_message_time DESC
	LIMIT ?
	`

	rows, err := s.db.Query(query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []Chat
	for rows.Next() {
		var chat Chat
		var lastMsgUnix int64

		err := rows.Scan(
			&chat.JID,
			&chat.PushName,
			&chat.ContactName,
			&lastMsgUnix,
			&chat.UnreadCount,
			&chat.IsGroup,
		)
		if err != nil {
			return nil, err
		}

		chat.LastMessageTime = time.Unix(lastMsgUnix, 0)
		chats = append(chats, chat)
	}

	return chats, rows.Err()
}

// SearchChatsFiltered searches chats with pattern matching.
// It uses GLOB patterns if useGlob is true, otherwise uses LIKE for fuzzy matching.
func (s *MessageStore) SearchChatsFiltered(search string, useGlob bool, limit int) ([]Chat, error) {
	var query string
	var searchPattern string

	// choose LIKE or GLOB based on pattern type
	if useGlob {
		query = `
		SELECT jid, push_name, contact_name, last_message_time, unread_count, is_group
		FROM chats
		WHERE push_name GLOB ? OR contact_name GLOB ? OR jid GLOB ?
		ORDER BY last_message_time DESC
		LIMIT ?
		`
		searchPattern = search
	} else {
		query = `
		SELECT jid, push_name, contact_name, last_message_time, unread_count, is_group
		FROM chats
		WHERE push_name LIKE ? OR contact_name LIKE ? OR jid LIKE ?
		ORDER BY last_message_time DESC
		LIMIT ?
		`
		searchPattern = "%" + search + "%"
	}

	rows, err := s.db.Query(query, searchPattern, searchPattern, searchPattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []Chat
	for rows.Next() {
		var chat Chat
		var lastMsgUnix int64

		err := rows.Scan(
			&chat.JID,
			&chat.PushName,
			&chat.ContactName,
			&lastMsgUnix,
			&chat.UnreadCount,
			&chat.IsGroup,
		)
		if err != nil {
			return nil, err
		}

		chat.LastMessageTime = time.Unix(lastMsgUnix, 0)
		chats = append(chats, chat)
	}

	return chats, rows.Err()
}

// SearchChats searches chats by name or JID with fuzzy matching.
func (s *MessageStore) SearchChats(search string, limit int) ([]Chat, error) {
	query := `
	SELECT jid, push_name, contact_name, last_message_time, unread_count, is_group
	FROM chats
	WHERE push_name LIKE ? OR contact_name LIKE ? OR jid LIKE ?
	ORDER BY last_message_time DESC
	LIMIT ?
	`

	searchPattern := "%" + search + "%"
	rows, err := s.db.Query(query, searchPattern, searchPattern, searchPattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []Chat
	for rows.Next() {
		var chat Chat
		var lastMsgUnix int64

		err := rows.Scan(
			&chat.JID,
			&chat.PushName,
			&chat.ContactName,
			&lastMsgUnix,
			&chat.UnreadCount,
			&chat.IsGroup,
		)
		if err != nil {
			return nil, err
		}

		chat.LastMessageTime = time.Unix(lastMsgUnix, 0)
		chats = append(chats, chat)
	}

	return chats, rows.Err()
}

// SelfNamedDMChats returns the DM chats whose push_name is exactly name, each
// with its push_names entry ("" when there is none).
func (s *MessageStore) SelfNamedDMChats(name string) (map[string]string, error) {
	rows, err := s.db.Query(`
		SELECT c.jid, COALESCE(pn.push_name, '')
		FROM chats c LEFT JOIN push_names pn ON pn.jid = c.jid
		WHERE c.is_group = 0 AND c.push_name = ?`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]string)
	for rows.Next() {
		var jid, pushName string
		if err := rows.Scan(&jid, &pushName); err != nil {
			return nil, err
		}
		chats[jid] = pushName
	}
	return chats, rows.Err()
}

// SetChatPushName replaces a chat's push_name while it still equals expected,
// so a name written meanwhile by a live message wins. Unlike SaveChat it can
// clear the name; it stores an empty string, not NULL, which chat readers cannot scan.
func (s *MessageStore) SetChatPushName(jid, expected, name string) (bool, error) {
	res, err := s.db.Exec(`UPDATE chats SET push_name = ? WHERE jid = ? AND push_name = ?`, name, jid, expected)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
