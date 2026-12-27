package storage

import (
	"database/sql"
	"fmt"
	"time"
)

// MediaMetadata represents metadata for a media file attached to a message.
type MediaMetadata struct {
	MessageID         string
	FilePath          string // relative path from data/media/ (empty if not downloaded)
	FileName          string
	FileSize          int64
	MimeType          string
	Width             *int
	Height            *int
	Duration          *int
	MediaKey          []byte
	DirectPath        string
	FileSHA256        []byte
	FileEncSHA256     []byte
	DownloadStatus    string // pending, skipped, downloaded, failed, expired, not_on_phone, retry_undecryptable
	DownloadTimestamp *time.Time
	DownloadError     string
	CreatedAt         time.Time
}

// MediaStore handles media metadata operations on the database.
type MediaStore struct {
	db *sql.DB
}

// NewMediaStore creates a new media store instance.
func NewMediaStore(db *sql.DB) *MediaStore {
	return &MediaStore{db: db}
}

// SaveMediaMetadata inserts or updates media metadata in the database.
//
// Re-saving media that is already on disk (history sync describes it again,
// without a file) keeps the file and its download state; any other state is
// replaced by the incoming one.
func (s *MediaStore) SaveMediaMetadata(meta MediaMetadata) error {
	query := `
	INSERT INTO media_metadata
	(message_id, file_path, file_name, file_size, mime_type, width, height, duration,
	 media_key, direct_path, file_sha256, file_enc_sha256, download_status, download_timestamp, download_error)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(message_id) DO UPDATE SET
		file_name = excluded.file_name,
		file_size = excluded.file_size,
		mime_type = excluded.mime_type,
		width = COALESCE(excluded.width, media_metadata.width),
		height = COALESCE(excluded.height, media_metadata.height),
		duration = COALESCE(excluded.duration, media_metadata.duration),
		media_key = CASE WHEN length(excluded.media_key) > 0 THEN excluded.media_key ELSE media_metadata.media_key END,
		direct_path = CASE WHEN length(excluded.direct_path) > 0 THEN excluded.direct_path ELSE media_metadata.direct_path END,
		file_sha256 = CASE WHEN length(excluded.file_sha256) > 0 THEN excluded.file_sha256 ELSE media_metadata.file_sha256 END,
		file_enc_sha256 = CASE WHEN length(excluded.file_enc_sha256) > 0 THEN excluded.file_enc_sha256 ELSE media_metadata.file_enc_sha256 END,
		file_path = CASE WHEN media_metadata.download_status = 'downloaded' AND COALESCE(media_metadata.file_path, '') <> ''
			AND excluded.download_status <> 'downloaded'
			THEN media_metadata.file_path ELSE excluded.file_path END,
		download_timestamp = CASE WHEN media_metadata.download_status = 'downloaded' AND COALESCE(media_metadata.file_path, '') <> ''
			AND excluded.download_status <> 'downloaded'
			THEN media_metadata.download_timestamp ELSE excluded.download_timestamp END,
		download_error = CASE WHEN media_metadata.download_status = 'downloaded' AND COALESCE(media_metadata.file_path, '') <> ''
			AND excluded.download_status <> 'downloaded'
			THEN media_metadata.download_error ELSE excluded.download_error END,
		download_status = CASE WHEN media_metadata.download_status = 'downloaded' AND COALESCE(media_metadata.file_path, '') <> ''
			AND excluded.download_status <> 'downloaded'
			THEN media_metadata.download_status ELSE excluded.download_status END
	`

	var downloadTimestampUnix *int64
	if meta.DownloadTimestamp != nil {
		ts := meta.DownloadTimestamp.Unix()
		downloadTimestampUnix = &ts
	}

	_, err := s.db.Exec(
		query,
		meta.MessageID,
		meta.FilePath,
		meta.FileName,
		meta.FileSize,
		meta.MimeType,
		meta.Width,
		meta.Height,
		meta.Duration,
		meta.MediaKey,
		meta.DirectPath,
		meta.FileSHA256,
		meta.FileEncSHA256,
		meta.DownloadStatus,
		downloadTimestampUnix,
		meta.DownloadError,
	)

	return err
}

// GetMediaMetadata retrieves media metadata by message ID.
// It returns nil if the metadata is not found.
func (s *MediaStore) GetMediaMetadata(messageID string) (*MediaMetadata, error) {
	query := `
	SELECT message_id, file_path, file_name, file_size, mime_type, width, height, duration,
	       media_key, direct_path, file_sha256, file_enc_sha256, download_status,
	       download_timestamp, download_error, created_at
	FROM media_metadata
	WHERE message_id = ?
	`

	var meta MediaMetadata
	var filePath sql.NullString
	var width, height, duration sql.NullInt64
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var directPath, downloadError sql.NullString
	var downloadTimestampUnix sql.NullInt64
	var createdAtStr string

	err := s.db.QueryRow(query, messageID).Scan(
		&meta.MessageID,
		&filePath,
		&meta.FileName,
		&meta.FileSize,
		&meta.MimeType,
		&width,
		&height,
		&duration,
		&mediaKey,
		&directPath,
		&fileSHA256,
		&fileEncSHA256,
		&meta.DownloadStatus,
		&downloadTimestampUnix,
		&downloadError,
		&createdAtStr,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get media metadata: %w", err)
	}

	// handle nullable fields
	if filePath.Valid {
		meta.FilePath = filePath.String
	}
	if width.Valid {
		w := int(width.Int64)
		meta.Width = &w
	}
	if height.Valid {
		h := int(height.Int64)
		meta.Height = &h
	}
	if duration.Valid {
		d := int(duration.Int64)
		meta.Duration = &d
	}
	if directPath.Valid {
		meta.DirectPath = directPath.String
	}
	if downloadError.Valid {
		meta.DownloadError = downloadError.String
	}
	if downloadTimestampUnix.Valid {
		ts := time.Unix(downloadTimestampUnix.Int64, 0)
		meta.DownloadTimestamp = &ts
	}

	meta.MediaKey = mediaKey
	meta.FileSHA256 = fileSHA256
	meta.FileEncSHA256 = fileEncSHA256

	// parse created_at
	meta.CreatedAt, _ = time.Parse("2006-01-02 15:04:05", createdAtStr)

	return &meta, nil
}

// UpdateDownloadStatus updates the download status and timestamp for a media file.
func (s *MediaStore) UpdateDownloadStatus(messageID, status string, filePath *string, downloadErr error) error {
	query := `
	UPDATE media_metadata
	SET download_status = ?, file_path = COALESCE(?, file_path), download_timestamp = ?, download_error = ?
	WHERE message_id = ?
	`

	now := time.Now().Unix()
	var errMsg *string
	if downloadErr != nil {
		msg := downloadErr.Error()
		errMsg = &msg
	}

	_, err := s.db.Exec(query, status, filePath, now, errMsg, messageID)
	return err
}

// UpdateDirectPath replaces the CDN direct_path for a message's media. Used
// after a media-retry receipt: the phone re-uploads the same encrypted blob
// and hands back a freshly-signed path. media_key and every other column are
// deliberately left untouched (the key does not change on re-upload).
// Returns sql.ErrNoRows (wrapped) if no media row exists for messageID.
func (s *MediaStore) UpdateDirectPath(messageID, directPath string) error {
	if directPath == "" {
		return fmt.Errorf("update direct_path for %s: empty path", messageID)
	}
	res, err := s.db.Exec(`UPDATE media_metadata SET direct_path = ? WHERE message_id = ?`, directPath, messageID)
	if err != nil {
		return fmt.Errorf("update direct_path for %s: %w", messageID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update direct_path for %s: rows affected: %w", messageID, err)
	}
	if n == 0 {
		return fmt.Errorf("update direct_path for %s: %w", messageID, sql.ErrNoRows)
	}
	return nil
}

// ListMediaByType returns media filtered by MIME type prefix.
func (s *MediaStore) ListMediaByType(mimeTypePrefix string, limit int) ([]MediaMetadata, error) {
	query := `
	SELECT message_id, file_path, file_name, file_size, mime_type, width, height, duration,
	       download_status, download_timestamp, download_error
	FROM media_metadata
	WHERE mime_type LIKE ?
	ORDER BY created_at DESC
	LIMIT ?
	`

	rows, err := s.db.Query(query, mimeTypePrefix+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []MediaMetadata
	for rows.Next() {
		var meta MediaMetadata
		var filePath sql.NullString
		var width, height, duration sql.NullInt64
		var downloadTimestampUnix sql.NullInt64
		var downloadError sql.NullString

		err := rows.Scan(
			&meta.MessageID,
			&filePath,
			&meta.FileName,
			&meta.FileSize,
			&meta.MimeType,
			&width,
			&height,
			&duration,
			&meta.DownloadStatus,
			&downloadTimestampUnix,
			&downloadError,
		)
		if err != nil {
			return nil, err
		}

		// handle nullable fields
		if filePath.Valid {
			meta.FilePath = filePath.String
		}
		if width.Valid {
			w := int(width.Int64)
			meta.Width = &w
		}
		if height.Valid {
			h := int(height.Int64)
			meta.Height = &h
		}
		if duration.Valid {
			d := int(duration.Int64)
			meta.Duration = &d
		}
		if downloadTimestampUnix.Valid {
			ts := time.Unix(downloadTimestampUnix.Int64, 0)
			meta.DownloadTimestamp = &ts
		}
		if downloadError.Valid {
			meta.DownloadError = downloadError.String
		}

		results = append(results, meta)
	}

	return results, rows.Err()
}

// GetMediaByChat returns all media from a specific chat.
func (s *MediaStore) GetMediaByChat(chatJID string, limit int) ([]MediaMetadata, error) {
	query := `
	SELECT m.message_id, m.file_path, m.file_name, m.file_size, m.mime_type,
	       m.width, m.height, m.duration, m.download_status, m.download_timestamp, m.download_error
	FROM media_metadata m
	JOIN messages msg ON m.message_id = msg.id
	WHERE msg.chat_jid = ?
	ORDER BY msg.timestamp DESC
	LIMIT ?
	`

	rows, err := s.db.Query(query, chatJID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []MediaMetadata
	for rows.Next() {
		var meta MediaMetadata
		var filePath sql.NullString
		var width, height, duration sql.NullInt64
		var downloadTimestampUnix sql.NullInt64
		var downloadError sql.NullString

		err := rows.Scan(
			&meta.MessageID,
			&filePath,
			&meta.FileName,
			&meta.FileSize,
			&meta.MimeType,
			&width,
			&height,
			&duration,
			&meta.DownloadStatus,
			&downloadTimestampUnix,
			&downloadError,
		)
		if err != nil {
			return nil, err
		}

		// handle nullable fields
		if filePath.Valid {
			meta.FilePath = filePath.String
		}
		if width.Valid {
			w := int(width.Int64)
			meta.Width = &w
		}
		if height.Valid {
			h := int(height.Int64)
			meta.Height = &h
		}
		if duration.Valid {
			d := int(duration.Int64)
			meta.Duration = &d
		}
		if downloadTimestampUnix.Valid {
			ts := time.Unix(downloadTimestampUnix.Int64, 0)
			meta.DownloadTimestamp = &ts
		}
		if downloadError.Valid {
			meta.DownloadError = downloadError.String
		}

		results = append(results, meta)
	}

	return results, rows.Err()
}

// DeleteMediaMetadata removes metadata from the database.
// File deletion must be handled separately.
func (s *MediaStore) DeleteMediaMetadata(messageID string) error {
	query := `DELETE FROM media_metadata WHERE message_id = ?`
	_, err := s.db.Exec(query, messageID)
	return err
}

// QueryFlushCandidates runs an arbitrary SELECT prepared by the whatsapp
// package's FlushMediaCache and returns a minimal MediaMetadata projection.
// The caller assembles the WHERE clause; this method only enforces the
// expected column order: message_id, file_path, file_name, file_size,
// mime_type, download_status.
func (s *MediaStore) QueryFlushCandidates(query string, args ...any) ([]MediaMetadata, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []MediaMetadata
	for rows.Next() {
		var meta MediaMetadata
		var filePath sql.NullString
		err := rows.Scan(
			&meta.MessageID,
			&filePath,
			&meta.FileName,
			&meta.FileSize,
			&meta.MimeType,
			&meta.DownloadStatus,
		)
		if err != nil {
			return nil, err
		}
		if filePath.Valid {
			meta.FilePath = filePath.String
		}
		results = append(results, meta)
	}
	return results, rows.Err()
}

// ResetDownloadState clears file_path and sets download_status='skipped'
// without touching media_key/direct_path, so EnsureMediaDownloaded can
// later re-fetch from the CDN. Distinct from UpdateDownloadStatus because
// COALESCE in that statement cannot blank the file_path.
func (s *MediaStore) ResetDownloadState(messageID string) error {
	query := `
	UPDATE media_metadata
	SET file_path = '', download_status = 'skipped', download_timestamp = NULL, download_error = NULL
	WHERE message_id = ?
	`
	_, err := s.db.Exec(query, messageID)
	return err
}
