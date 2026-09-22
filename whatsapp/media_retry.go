package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"whatsapp-mcp/config"
	"whatsapp-mcp/storage"
)

// Media retry ("download from phone").
//
// WhatsApp CDN URLs are signed with an `oe=` expiry. Once it passes, the CDN
// answers 403/404/410 and re-requesting the stored direct_path can never work.
// The fix WhatsApp itself uses is the media retry receipt: this companion
// device asks the primary phone to re-upload the blob; the phone answers
// asynchronously with an encrypted MediaRetryNotification carrying a fresh
// direct_path. The protocol (and whatsmeow/Baileys) assume the media_key is
// unchanged, but that is NOT always true: observed live on 2026-09-22, the
// phone re-uploaded 3/3 expired items (2 to 12 months old, 3 chats) under a
// key the companion never receives, so the fresh blob fails the MAC. The
// fresh path is therefore only persisted after a successful decrypt.

var (
	// ErrMediaNotOnPhone means the phone answered but no longer holds the file
	// (deleted on the phone, or never downloaded there).
	ErrMediaNotOnPhone = errors.New("media no longer available on the phone")
	// ErrMediaRetryTimeout means the phone did not answer in time (offline,
	// asleep, or it silently ignored the request).
	ErrMediaRetryTimeout = errors.New("timed out waiting for the phone to re-upload the media")
	// ErrMediaRetryRejected covers every other non-SUCCESS answer.
	ErrMediaRetryRejected = errors.New("phone rejected the media retry")
	// ErrMediaRetryInFlight means a retry for the same message is already waiting.
	ErrMediaRetryInFlight = errors.New("a media retry for this message is already in flight")
	// ErrMediaRetryDisabled means MEDIA_RETRY_ENABLED=false (or no client wired).
	ErrMediaRetryDisabled = errors.New("media retry is disabled")
	// ErrMediaRetryUndecryptable means the phone re-uploaded the file but the
	// fresh blob does not decrypt with the stored media_key (observed live: the
	// phone re-encrypts old media under a key the companion never receives).
	ErrMediaRetryUndecryptable = errors.New("phone re-uploaded the media but it does not decrypt with the stored media_key")
)

// MediaRetryConfig controls the phone re-upload fallback.
type MediaRetryConfig struct {
	Enabled     bool          // MEDIA_RETRY_ENABLED (default true)
	Timeout     time.Duration // MEDIA_RETRY_TIMEOUT_SECONDS (default 30)
	MinInterval time.Duration // MEDIA_RETRY_MIN_INTERVAL_MS (default 2000)
}

// LoadMediaRetryConfig reads MEDIA_RETRY_* environment variables.
func LoadMediaRetryConfig() MediaRetryConfig {
	timeout := config.GetEnvInt("MEDIA_RETRY_TIMEOUT_SECONDS", 30)
	if timeout < 1 {
		timeout = 30
	}
	interval := config.GetEnvInt("MEDIA_RETRY_MIN_INTERVAL_MS", 2000)
	if interval < 0 {
		interval = 2000
	}
	return MediaRetryConfig{
		Enabled:     config.GetEnvBool("MEDIA_RETRY_ENABLED", true),
		Timeout:     time.Duration(timeout) * time.Second,
		MinInterval: time.Duration(interval) * time.Millisecond,
	}
}

// mediaRetrySendFunc matches (*whatsmeow.Client).SendMediaRetryReceipt; it is
// a field so tests can stand in for the phone without a live connection.
type mediaRetrySendFunc func(ctx context.Context, info *types.MessageInfo, mediaKey []byte) error

// mediaRetryState bundles everything the retry path needs on the Client.
type mediaRetryState struct {
	cfg      MediaRetryConfig
	waiters  *mediaRetryWaiters
	throttle *mediaRetryThrottle
	send     mediaRetrySendFunc
}

func newMediaRetryState(cfg MediaRetryConfig, send mediaRetrySendFunc) *mediaRetryState {
	return &mediaRetryState{
		cfg:      cfg,
		waiters:  newMediaRetryWaiters(),
		throttle: newMediaRetryThrottle(cfg.MinInterval),
		send:     send,
	}
}

// ---------- waiter registry ----------

type mediaRetryResult struct {
	directPath string
	err        error
}

type mediaRetryWaiter struct {
	ch chan mediaRetryResult // buffered(1): signal never blocks
}

// mediaRetryWaiters maps message IDs to the goroutine waiting for the phone's
// answer. The event handler runs on whatsmeow's dispatch goroutine, so every
// access goes through mu.
type mediaRetryWaiters struct {
	mu sync.Mutex
	m  map[string]*mediaRetryWaiter
}

func newMediaRetryWaiters() *mediaRetryWaiters {
	return &mediaRetryWaiters{m: make(map[string]*mediaRetryWaiter)}
}

// register creates a waiter for messageID. It must be called BEFORE the
// receipt is sent so a fast answer cannot be lost. The returned cleanup is
// idempotent and only removes this exact waiter, never a newer one.
func (w *mediaRetryWaiters) register(messageID string) (<-chan mediaRetryResult, func(), error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, exists := w.m[messageID]; exists {
		return nil, nil, ErrMediaRetryInFlight
	}
	entry := &mediaRetryWaiter{ch: make(chan mediaRetryResult, 1)}
	w.m[messageID] = entry
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			w.mu.Lock()
			if w.m[messageID] == entry {
				delete(w.m, messageID)
			}
			w.mu.Unlock()
		})
	}
	return entry.ch, cleanup, nil
}

// signal hands res to the waiter for messageID, if any, and removes it.
// Reports whether someone was waiting.
func (w *mediaRetryWaiters) signal(messageID string, res mediaRetryResult) bool {
	w.mu.Lock()
	entry, ok := w.m[messageID]
	if ok {
		delete(w.m, messageID)
	}
	w.mu.Unlock()
	if !ok {
		return false
	}
	entry.ch <- res // buffered(1) and removed from the map: exactly one send
	return true
}

func (w *mediaRetryWaiters) pending() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.m)
}

// waitMediaRetry blocks until the phone answers, the timeout elapses, or ctx
// is done.
func waitMediaRetry(ctx context.Context, ch <-chan mediaRetryResult, timeout time.Duration) (mediaRetryResult, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res, nil
	case <-timer.C:
		return mediaRetryResult{}, ErrMediaRetryTimeout
	case <-ctx.Done():
		return mediaRetryResult{}, ctx.Err()
	}
}

// ---------- global throttle ----------

// mediaRetryThrottle allows one retry in flight at a time and spaces the
// starts of consecutive retries by at least minInterval. Batch transcription
// can trigger dozens of retries; this keeps us from hammering the phone and
// the WhatsApp server.
type mediaRetryThrottle struct {
	sem         chan struct{}
	minInterval time.Duration
	mu          sync.Mutex
	last        time.Time
}

func newMediaRetryThrottle(minInterval time.Duration) *mediaRetryThrottle {
	return &mediaRetryThrottle{sem: make(chan struct{}, 1), minInterval: minInterval}
}

// acquire waits for the slot and the spacing interval. The returned release
// is idempotent.
func (t *mediaRetryThrottle) acquire(ctx context.Context) (func(), error) {
	select {
	case t.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	release := func() { once.Do(func() { <-t.sem }) }

	t.mu.Lock()
	wait := time.Until(t.last.Add(t.minInterval))
	t.mu.Unlock()
	if wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			release()
			return nil, ctx.Err()
		}
	}
	t.mu.Lock()
	t.last = time.Now()
	t.mu.Unlock()
	return release, nil
}

// ---------- request side ----------

// requestMediaRetry asks the phone to re-upload the media of messageID and
// returns the fresh direct_path. The path is NOT persisted here: the caller
// stores it only after the blob behind it decrypts.
func (c *Client) requestMediaRetry(ctx context.Context, messageID string, meta *storage.MediaMetadata) (string, error) {
	if c.retry == nil || !c.retry.cfg.Enabled || c.retry.send == nil {
		return "", ErrMediaRetryDisabled
	}
	if meta == nil || len(meta.MediaKey) == 0 {
		return "", fmt.Errorf("media retry for %s: missing media_key", messageID)
	}
	if c.store == nil {
		return "", fmt.Errorf("media retry for %s: client not wired with message store", messageID)
	}
	msg, err := c.store.GetMessageByID(messageID)
	if err != nil {
		return "", fmt.Errorf("media retry for %s: lookup message: %w", messageID, err)
	}
	if msg == nil {
		return "", fmt.Errorf("media retry for %s: message not found", messageID)
	}
	info, err := c.buildRetryMessageInfo(ctx, msg)
	if err != nil {
		return "", fmt.Errorf("media retry for %s: %w", messageID, err)
	}

	release, err := c.retry.throttle.acquire(ctx)
	if err != nil {
		return "", fmt.Errorf("media retry for %s: waiting for retry slot: %w", messageID, err)
	}
	defer release()

	ch, cleanup, err := c.retry.waiters.register(messageID)
	if err != nil {
		return "", fmt.Errorf("media retry for %s: %w", messageID, err)
	}
	defer cleanup()

	c.log.Infof("Media retry: asking phone to re-upload %s (chat=%s group=%v from_me=%v)",
		messageID, info.Chat, info.IsGroup, info.IsFromMe)
	started := time.Now()
	if err := c.retry.send(ctx, info, meta.MediaKey); err != nil {
		return "", fmt.Errorf("media retry for %s: send receipt: %w", messageID, err)
	}

	res, err := waitMediaRetry(ctx, ch, c.retry.cfg.Timeout)
	if err != nil {
		c.log.Warnf("Media retry: no answer for %s after %s: %v", messageID, time.Since(started).Round(time.Millisecond), err)
		return "", fmt.Errorf("media retry for %s: %w", messageID, err)
	}
	if res.err != nil {
		return "", fmt.Errorf("media retry for %s: %w", messageID, res.err)
	}
	c.log.Infof("Media retry: phone re-uploaded %s in %s", messageID, time.Since(started).Round(time.Millisecond))
	return res.directPath, nil
}

// buildRetryMessageInfo reconstructs the MessageSource whatsmeow puts in the
// <rmr> node: SendMediaRetryReceipt reads only ID, Chat, IsFromMe, IsGroup and
// (for groups) Sender. The stored JIDs are canonicalized by normalizeJID (LID
// converted to PN when a mapping exists), which matches how DMs from history
// sync arrive. For groups in LID addressing mode the participant must be the
// LID the phone saw, so we map it back when the group reports LID mode.
func (c *Client) buildRetryMessageInfo(ctx context.Context, msg *storage.Message) (*types.MessageInfo, error) {
	chat, err := types.ParseJID(msg.ChatJID)
	if err != nil || chat.IsEmpty() {
		return nil, fmt.Errorf("parse chat jid %q: %v", msg.ChatJID, err)
	}
	isGroup := chat.Server == types.GroupServer || chat.Server == types.BroadcastServer

	var sender types.JID
	if msg.SenderJID != "" {
		sender, _ = types.ParseJID(msg.SenderJID)
	}
	if sender.IsEmpty() && msg.IsFromMe && c.wa != nil && c.wa.Store.ID != nil {
		sender = c.wa.Store.ID.ToNonAD()
	}
	if isGroup {
		if sender.IsEmpty() {
			return nil, errors.New("group media is missing its sender JID")
		}
		sender = c.groupRetryParticipant(ctx, chat, sender)
	}

	return &types.MessageInfo{
		ID: types.MessageID(msg.ID),
		MessageSource: types.MessageSource{
			Chat:     chat,
			Sender:   sender,
			IsFromMe: msg.IsFromMe,
			IsGroup:  isGroup,
		},
	}, nil
}

// groupRetryParticipant maps a PN participant back to its LID when the group
// uses LID addressing. Any lookup failure falls back to the stored JID.
func (c *Client) groupRetryParticipant(ctx context.Context, group, sender types.JID) types.JID {
	if c.wa == nil || sender.Server != types.DefaultUserServer || group.Server != types.GroupServer {
		return sender
	}
	gi, err := c.wa.GetGroupInfo(ctx, group)
	if err != nil || gi == nil || gi.AddressingMode != types.AddressingModeLID {
		return sender
	}
	lid, err := c.wa.Store.LIDs.GetLIDForPN(ctx, sender)
	if err != nil || lid.IsEmpty() {
		return sender
	}
	return lid
}

// ---------- response side ----------

// handleMediaRetry processes the phone's answer to a media retry receipt:
// decrypts it with the stored media_key and wakes up the waiting requester.
// It deliberately does not persist the new direct_path: the re-uploaded blob
// may not decrypt (see top of file), and overwriting the stored path with an
// unverified one would only destroy information. Unsolicited answers (no
// waiter, e.g. after a timeout) are logged and dropped. Never logs keys,
// paths or content.
func (c *Client) handleMediaRetry(evt *events.MediaRetry) {
	messageID := string(evt.MessageID)
	res := c.resolveMediaRetry(messageID, evt)

	signaled := false
	if c.retry != nil {
		signaled = c.retry.waiters.signal(messageID, res)
	}
	switch {
	case res.err != nil:
		c.log.Warnf("Media retry answer for %s: %v (waiter=%v)", messageID, res.err, signaled)
	default:
		c.log.Infof("Media retry answer for %s: fresh direct_path received (waiter=%v)", messageID, signaled)
	}
}

func (c *Client) resolveMediaRetry(messageID string, evt *events.MediaRetry) mediaRetryResult {
	if c.mediaStore == nil {
		return mediaRetryResult{err: errors.New("client not wired with media store")}
	}
	meta, err := c.mediaStore.GetMediaMetadata(messageID)
	if err != nil {
		return mediaRetryResult{err: fmt.Errorf("lookup media: %w", err)}
	}
	if meta == nil || len(meta.MediaKey) == 0 {
		return mediaRetryResult{err: errors.New("no media_key stored for this message")}
	}

	notif, err := whatsmeow.DecryptMediaRetryNotification(evt, meta.MediaKey)
	if err != nil {
		if errors.Is(err, whatsmeow.ErrMediaNotAvailableOnPhone) {
			return mediaRetryResult{err: fmt.Errorf("%w (retry error code 2)", ErrMediaNotOnPhone)}
		}
		return mediaRetryResult{err: fmt.Errorf("%w: %v", ErrMediaRetryRejected, err)}
	}

	switch notif.GetResult() {
	case waMmsRetry.MediaRetryNotification_SUCCESS:
		newPath := notif.GetDirectPath()
		if newPath == "" {
			return mediaRetryResult{err: fmt.Errorf("%w: SUCCESS without a direct_path", ErrMediaRetryRejected)}
		}
		return mediaRetryResult{directPath: newPath}
	case waMmsRetry.MediaRetryNotification_NOT_FOUND:
		return mediaRetryResult{err: fmt.Errorf("%w (result NOT_FOUND)", ErrMediaNotOnPhone)}
	default:
		return mediaRetryResult{err: fmt.Errorf("%w: result %s", ErrMediaRetryRejected, notif.GetResult())}
	}
}
