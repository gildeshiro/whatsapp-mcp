package whatsapp

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"whatsapp-mcp/storage"
)

// ---------- waiter registry ----------

func TestMediaRetryWaitersSignalDelivers(t *testing.T) {
	w := newMediaRetryWaiters()
	ch, cleanup, err := w.register("M1")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	defer cleanup()

	if !w.signal("M1", mediaRetryResult{directPath: "/v/new"}) {
		t.Fatal("signal returned false for a registered waiter")
	}
	res, err := waitMediaRetry(context.Background(), ch, time.Second)
	if err != nil || res.directPath != "/v/new" {
		t.Fatalf("got (%+v, %v), want /v/new", res, err)
	}
	if n := w.pending(); n != 0 {
		t.Fatalf("pending = %d after signal, want 0", n)
	}
}

func TestMediaRetryWaitersTimeoutCleansUp(t *testing.T) {
	w := newMediaRetryWaiters()
	ch, cleanup, err := w.register("M1")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	_, err = waitMediaRetry(context.Background(), ch, 20*time.Millisecond)
	if !errors.Is(err, ErrMediaRetryTimeout) {
		t.Fatalf("err = %v, want ErrMediaRetryTimeout", err)
	}
	cleanup()
	if n := w.pending(); n != 0 {
		t.Fatalf("pending = %d after cleanup, want 0", n)
	}
	// a late answer must not block and must report there was nobody waiting
	done := make(chan bool, 1)
	go func() { done <- w.signal("M1", mediaRetryResult{directPath: "/late"}) }()
	select {
	case got := <-done:
		if got {
			t.Fatal("late signal reported a waiter after cleanup")
		}
	case <-time.After(time.Second):
		t.Fatal("late signal blocked")
	}
}

func TestMediaRetryWaitersCtxCancelCleansUp(t *testing.T) {
	w := newMediaRetryWaiters()
	ch, cleanup, err := w.register("M1")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := waitMediaRetry(ctx, ch, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	cleanup()
	cleanup() // idempotent
	if n := w.pending(); n != 0 {
		t.Fatalf("pending = %d, want 0", n)
	}
}

func TestMediaRetryWaitersDuplicateRegisterRejected(t *testing.T) {
	w := newMediaRetryWaiters()
	_, cleanup, err := w.register("M1")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	defer cleanup()
	if _, _, err := w.register("M1"); !errors.Is(err, ErrMediaRetryInFlight) {
		t.Fatalf("second register err = %v, want ErrMediaRetryInFlight", err)
	}
}

// A stale cleanup from a previous attempt must not delete a newer waiter.
func TestMediaRetryWaitersStaleCleanupKeepsNewWaiter(t *testing.T) {
	w := newMediaRetryWaiters()
	_, oldCleanup, _ := w.register("M1")
	w.signal("M1", mediaRetryResult{}) // consumes + removes the old waiter
	_, newCleanup, err := w.register("M1")
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}
	defer newCleanup()
	oldCleanup()
	if n := w.pending(); n != 1 {
		t.Fatalf("pending = %d, want 1 (stale cleanup removed the new waiter)", n)
	}
}

// ---------- throttle ----------

func TestMediaRetryThrottleSerializesAndSpaces(t *testing.T) {
	const gap = 80 * time.Millisecond
	th := newMediaRetryThrottle(gap)

	var inFlight, maxInFlight int32
	var mu sync.Mutex
	var starts []time.Time
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := th.acquire(context.Background())
			if err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			n := atomic.AddInt32(&inFlight, 1)
			for {
				m := atomic.LoadInt32(&maxInFlight)
				if n <= m || atomic.CompareAndSwapInt32(&maxInFlight, m, n) {
					break
				}
			}
			mu.Lock()
			starts = append(starts, time.Now())
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			release()
			release() // idempotent
		}()
	}
	wg.Wait()

	if maxInFlight != 1 {
		t.Fatalf("max in-flight = %d, want 1", maxInFlight)
	}
	if len(starts) != 3 {
		t.Fatalf("got %d starts, want 3", len(starts))
	}
	for i := 1; i < len(starts); i++ {
		if d := starts[i].Sub(starts[i-1]); d < gap {
			t.Errorf("gap between retry %d and %d = %s, want >= %s", i-1, i, d, gap)
		}
	}
}

func TestMediaRetryThrottleAcquireHonoursCtx(t *testing.T) {
	th := newMediaRetryThrottle(0)
	release, err := th.acquire(context.Background())
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := th.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second acquire err = %v, want DeadlineExceeded", err)
	}
}

// ---------- CDN error classification ----------

func TestIsExpiredCDNError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&cdnStatusError{StatusCode: 403}, true},
		{&cdnStatusError{StatusCode: 404}, true},
		{&cdnStatusError{StatusCode: 410}, true},
		{&cdnStatusError{StatusCode: 500}, false},
		{&cdnStatusError{StatusCode: 401}, false},
		{errors.New("CDN fetch: dial tcp: timeout"), false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := isExpiredCDNError(tc.err); got != tc.want {
			t.Errorf("isExpiredCDNError(%v) = %v, want %v", tc.err, got, tc.want)
		}
		if tc.err != nil {
			wrapped := errors.Join(errors.New("outer"), tc.err)
			if got := isExpiredCDNError(wrapped); got != tc.want {
				t.Errorf("isExpiredCDNError(wrapped %v) = %v, want %v", tc.err, got, tc.want)
			}
		}
	}
}

func TestFetchCDNErrorTextConsistent(t *testing.T) {
	for _, code := range []int{403, 404, 410} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		setCDNBase(t, srv.URL)
		_, err := fetchCDN(context.Background(), "/v/x")
		srv.Close()
		if !isExpiredCDNError(err) {
			t.Errorf("%d: not classified as expired: %v", code, err)
		}
		if err == nil || !strings.Contains(err.Error(), "expired or revoked") {
			t.Errorf("%d: inconsistent error text: %v", code, err)
		}
	}
}

// ---------- MediaRetry event handler ----------

func TestHandleMediaRetrySuccessSignalsWithoutPersisting(t *testing.T) {
	c, db := newRetryTestClient(t, nil)
	key := seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")

	ch, cleanup, err := c.retry.waiters.register("MSG1")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	defer cleanup()

	c.eventHandler(fakeRetryEvent(t, key, "MSG1", waMmsRetry.MediaRetryNotification_SUCCESS, "/v/fresh"))

	res, err := waitMediaRetry(context.Background(), ch, time.Second)
	if err != nil || res.err != nil || res.directPath != "/v/fresh" {
		t.Fatalf("waiter got (%+v, %v), want /v/fresh", res, err)
	}
	// the handler must NOT persist: a re-uploaded blob can be undecryptable
	// (observed live), so the path is only stored after a successful decrypt.
	meta, _ := c.mediaStore.GetMediaMetadata("MSG1")
	if meta.DirectPath != "/v/old" {
		t.Errorf("direct_path = %q, want /v/old (unchanged)", meta.DirectPath)
	}
	if !bytes.Equal(meta.MediaKey, key) {
		t.Error("media_key changed")
	}
}

func TestHandleMediaRetryNotFoundSignalsNotOnPhone(t *testing.T) {
	c, db := newRetryTestClient(t, nil)
	key := seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")
	ch, cleanup, _ := c.retry.waiters.register("MSG1")
	defer cleanup()

	c.eventHandler(fakeRetryEvent(t, key, "MSG1", waMmsRetry.MediaRetryNotification_NOT_FOUND, ""))

	res, err := waitMediaRetry(context.Background(), ch, time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !errors.Is(res.err, ErrMediaNotOnPhone) {
		t.Fatalf("res.err = %v, want ErrMediaNotOnPhone", res.err)
	}
	if meta, _ := c.mediaStore.GetMediaMetadata("MSG1"); meta.DirectPath != "/v/old" {
		t.Errorf("direct_path changed on NOT_FOUND: %q", meta.DirectPath)
	}
}

func TestHandleMediaRetryErrorCode2SignalsNotOnPhone(t *testing.T) {
	c, db := newRetryTestClient(t, nil)
	seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")
	ch, cleanup, _ := c.retry.waiters.register("MSG1")
	defer cleanup()

	c.eventHandler(&events.MediaRetry{MessageID: "MSG1", Error: &events.MediaRetryError{Code: 2}})

	res, _ := waitMediaRetry(context.Background(), ch, time.Second)
	if !errors.Is(res.err, ErrMediaNotOnPhone) {
		t.Fatalf("res.err = %v, want ErrMediaNotOnPhone", res.err)
	}
}

func TestHandleMediaRetryGeneralErrorIsRejected(t *testing.T) {
	c, db := newRetryTestClient(t, nil)
	key := seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")
	ch, cleanup, _ := c.retry.waiters.register("MSG1")
	defer cleanup()

	c.eventHandler(fakeRetryEvent(t, key, "MSG1", waMmsRetry.MediaRetryNotification_GENERAL_ERROR, ""))

	res, _ := waitMediaRetry(context.Background(), ch, time.Second)
	if !errors.Is(res.err, ErrMediaRetryRejected) || errors.Is(res.err, ErrMediaNotOnPhone) {
		t.Fatalf("res.err = %v, want ErrMediaRetryRejected", res.err)
	}
}

func TestHandleMediaRetryUnsolicitedDoesNotPersist(t *testing.T) {
	c, db := newRetryTestClient(t, nil)
	key := seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")

	c.eventHandler(fakeRetryEvent(t, key, "MSG1", waMmsRetry.MediaRetryNotification_SUCCESS, "/v/fresh"))

	if meta, _ := c.mediaStore.GetMediaMetadata("MSG1"); meta.DirectPath != "/v/old" {
		t.Errorf("direct_path = %q, want /v/old (unverified path must not be stored)", meta.DirectPath)
	}
}

// ---------- requestMediaRetry: MessageInfo construction ----------

func TestRequestMediaRetryBuildsMessageInfo(t *testing.T) {
	cases := []struct {
		name      string
		chat      string
		sender    string
		fromMe    bool
		wantGroup bool
	}{
		{"dm-incoming", "5521900000001@s.whatsapp.net", "5521900000001@s.whatsapp.net", false, false},
		{"dm-outgoing", "5521900000001@s.whatsapp.net", "5521999999999@s.whatsapp.net", true, false},
		{"group", "120363000000000001@g.us", "5521900000002@s.whatsapp.net", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got *types.MessageInfo
			var c *Client
			send := func(ctx context.Context, info *types.MessageInfo, mediaKey []byte) error {
				got = info
				c.eventHandler(fakeRetryEvent(t, mediaKey, string(info.ID), waMmsRetry.MediaRetryNotification_SUCCESS, "/v/fresh"))
				return nil
			}
			var db *sql.DB
			c, db = newRetryTestClient(t, send)
			seedRetryMediaFull(t, db, "MSG1", tc.chat, tc.sender, tc.fromMe, "/v/old")
			meta, _ := c.mediaStore.GetMediaMetadata("MSG1")

			path, err := c.requestMediaRetry(context.Background(), "MSG1", meta)
			if err != nil || path != "/v/fresh" {
				t.Fatalf("requestMediaRetry = (%q, %v)", path, err)
			}
			if got.ID != "MSG1" || got.Chat.String() != tc.chat || got.IsFromMe != tc.fromMe || got.IsGroup != tc.wantGroup {
				t.Errorf("MessageInfo = %+v", got.MessageSource)
			}
			if tc.wantGroup && got.Sender.String() != tc.sender {
				t.Errorf("group sender = %s, want %s", got.Sender, tc.sender)
			}
			if c.retry.waiters.pending() != 0 {
				t.Error("waiter leaked")
			}
		})
	}
}

func TestRequestMediaRetryTimeoutCleansUp(t *testing.T) {
	c, db := newRetryTestClient(t, func(context.Context, *types.MessageInfo, []byte) error { return nil })
	c.retry.cfg.Timeout = 30 * time.Millisecond
	seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")
	meta, _ := c.mediaStore.GetMediaMetadata("MSG1")

	if _, err := c.requestMediaRetry(context.Background(), "MSG1", meta); !errors.Is(err, ErrMediaRetryTimeout) {
		t.Fatalf("err = %v, want ErrMediaRetryTimeout", err)
	}
	if c.retry.waiters.pending() != 0 {
		t.Error("waiter leaked after timeout")
	}
}

func TestRequestMediaRetryDisabled(t *testing.T) {
	c, db := newRetryTestClient(t, func(context.Context, *types.MessageInfo, []byte) error {
		t.Fatal("send called while disabled")
		return nil
	})
	c.retry.cfg.Enabled = false
	seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")
	meta, _ := c.mediaStore.GetMediaMetadata("MSG1")
	if _, err := c.requestMediaRetry(context.Background(), "MSG1", meta); !errors.Is(err, ErrMediaRetryDisabled) {
		t.Fatalf("err = %v, want ErrMediaRetryDisabled", err)
	}
}

// ---------- EnsureMediaDownloaded fallback (integration) ----------

func TestEnsureMediaDownloadedRecoversViaPhone(t *testing.T) {
	plaintext := []byte("OggS fake voice note payload for the retry test")
	var key []byte
	var cdnHits sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := cdnHits.LoadOrStore(r.URL.Path, new(int32))
		atomic.AddInt32(n.(*int32), 1)
		if r.URL.Path == "/v/fresh" {
			w.Write(encryptTestMedia(t, key, hkdfInfoForMime("audio/ogg"), plaintext))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	setCDNBase(t, srv.URL)

	var sends int32
	var c *Client
	c, db := newRetryTestClient(t, func(ctx context.Context, info *types.MessageInfo, mediaKey []byte) error {
		atomic.AddInt32(&sends, 1)
		c.eventHandler(fakeRetryEvent(t, mediaKey, string(info.ID), waMmsRetry.MediaRetryNotification_SUCCESS, "/v/fresh"))
		return nil
	})
	key = seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")

	res, err := c.EnsureMediaDownloaded(context.Background(), "MSG1", false)
	if err != nil {
		t.Fatalf("EnsureMediaDownloaded: %v", err)
	}
	if res.BytesWritten != len(plaintext) {
		t.Errorf("bytes = %d, want %d", res.BytesWritten, len(plaintext))
	}
	onDisk, err := os.ReadFile(res.AbsolutePath)
	if err != nil || !bytes.Equal(onDisk, plaintext) {
		t.Errorf("on-disk content mismatch (err=%v)", err)
	}
	meta, _ := c.mediaStore.GetMediaMetadata("MSG1")
	if meta.DownloadStatus != "downloaded" || meta.DirectPath != "/v/fresh" {
		t.Errorf("status=%q direct_path=%q", meta.DownloadStatus, meta.DirectPath)
	}
	if sends != 1 {
		t.Errorf("retry receipts sent = %d, want 1", sends)
	}
}

func TestEnsureMediaDownloadedNotOnPhone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	setCDNBase(t, srv.URL)

	var sends int32
	var c *Client
	c, db := newRetryTestClient(t, func(ctx context.Context, info *types.MessageInfo, mediaKey []byte) error {
		atomic.AddInt32(&sends, 1)
		c.eventHandler(fakeRetryEvent(t, mediaKey, string(info.ID), waMmsRetry.MediaRetryNotification_NOT_FOUND, ""))
		return nil
	})
	seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")

	_, err := c.EnsureMediaDownloaded(context.Background(), "MSG1", false)
	if !errors.Is(err, ErrMediaNotOnPhone) {
		t.Fatalf("err = %v, want ErrMediaNotOnPhone", err)
	}
	meta, _ := c.mediaStore.GetMediaMetadata("MSG1")
	if meta.DownloadStatus != "not_on_phone" {
		t.Errorf("status = %q, want not_on_phone", meta.DownloadStatus)
	}
	if !strings.Contains(meta.DownloadError, "403") {
		t.Errorf("download_error lost the underlying reason: %q", meta.DownloadError)
	}

	// second call fails fast without bothering the phone again
	if _, err := c.EnsureMediaDownloaded(context.Background(), "MSG1", false); !errors.Is(err, ErrMediaNotOnPhone) {
		t.Fatalf("second call err = %v, want ErrMediaNotOnPhone", err)
	}
	if sends != 1 {
		t.Errorf("retry receipts sent = %d, want 1 (not_on_phone must fail fast)", sends)
	}
	// force=true asks again
	_, _ = c.EnsureMediaDownloaded(context.Background(), "MSG1", true)
	if sends != 2 {
		t.Errorf("retry receipts after force = %d, want 2", sends)
	}
}

func TestEnsureMediaDownloadedNeverLoops(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden) // even the fresh path 403s
	}))
	defer srv.Close()
	setCDNBase(t, srv.URL)

	var sends int32
	var c *Client
	c, db := newRetryTestClient(t, func(ctx context.Context, info *types.MessageInfo, mediaKey []byte) error {
		atomic.AddInt32(&sends, 1)
		c.eventHandler(fakeRetryEvent(t, mediaKey, string(info.ID), waMmsRetry.MediaRetryNotification_SUCCESS, "/v/fresh"))
		return nil
	})
	seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")

	_, err := c.EnsureMediaDownloaded(context.Background(), "MSG1", false)
	if err == nil {
		t.Fatal("expected error when the fresh path also fails")
	}
	if sends != 1 {
		t.Errorf("retry receipts sent = %d, want exactly 1", sends)
	}
	if meta, _ := c.mediaStore.GetMediaMetadata("MSG1"); meta.DownloadStatus != "expired" {
		t.Errorf("status = %q, want expired", meta.DownloadStatus)
	}
}

// Observed live 2026-09-22 (3/3 samples): the phone answers SUCCESS, the fresh
// path downloads, but the blob is encrypted under a different key. Must not
// persist the useless path, must record a distinct status, must fail fast.
func TestEnsureMediaDownloadedRekeyedBlob(t *testing.T) {
	otherKey := bytes.Repeat([]byte{0x42}, 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v/fresh" {
			w.Write(encryptTestMedia(t, otherKey, hkdfInfoForMime("audio/ogg"), []byte("OggS re-keyed payload")))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	setCDNBase(t, srv.URL)

	var sends int32
	var c *Client
	c, db := newRetryTestClient(t, func(ctx context.Context, info *types.MessageInfo, mediaKey []byte) error {
		atomic.AddInt32(&sends, 1)
		c.eventHandler(fakeRetryEvent(t, mediaKey, string(info.ID), waMmsRetry.MediaRetryNotification_SUCCESS, "/v/fresh"))
		return nil
	})
	seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")

	_, err := c.EnsureMediaDownloaded(context.Background(), "MSG1", false)
	if !errors.Is(err, ErrMediaRetryUndecryptable) {
		t.Fatalf("err = %v, want ErrMediaRetryUndecryptable", err)
	}
	meta, _ := c.mediaStore.GetMediaMetadata("MSG1")
	if meta.DownloadStatus != "retry_undecryptable" {
		t.Errorf("status = %q, want retry_undecryptable", meta.DownloadStatus)
	}
	if meta.DirectPath != "/v/old" {
		t.Errorf("direct_path = %q, want /v/old (undecryptable path must not be stored)", meta.DirectPath)
	}
	if _, err := c.EnsureMediaDownloaded(context.Background(), "MSG1", false); !errors.Is(err, ErrMediaRetryUndecryptable) {
		t.Fatalf("second call err = %v, want fail-fast ErrMediaRetryUndecryptable", err)
	}
	if sends != 1 {
		t.Errorf("retry receipts sent = %d, want 1 (must fail fast)", sends)
	}
}

// A transient CDN error (5xx) is not an expired URL: don't bother the phone.
func TestEnsureMediaDownloadedTransientErrorSkipsRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	setCDNBase(t, srv.URL)

	c, db := newRetryTestClient(t, func(context.Context, *types.MessageInfo, []byte) error {
		t.Error("retry receipt sent for a non-expiry CDN error")
		return nil
	})
	seedRetryMedia(t, db, "MSG1", "5521900000001@s.whatsapp.net", false, "/v/old")

	if _, err := c.EnsureMediaDownloaded(context.Background(), "MSG1", false); err == nil {
		t.Fatal("expected error")
	}
	if meta, _ := c.mediaStore.GetMediaMetadata("MSG1"); meta.DownloadStatus != "failed" {
		t.Errorf("status = %q, want failed", meta.DownloadStatus)
	}
}

// ---------- helpers ----------

func setCDNBase(t *testing.T, base string) {
	t.Helper()
	old := cdnBase
	cdnBase = base
	t.Cleanup(func() { cdnBase = old })
}

func newRetryTestClient(t *testing.T, send mediaRetrySendFunc) (*Client, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	db.SetMaxOpenConns(1) // every connection to :memory: is a separate DB
	t.Cleanup(func() { _ = db.Close() })
	if err := storage.NewMigrator(db).Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	mediaDir := t.TempDir()
	t.Setenv("MEDIA_DOWNLOAD_DIR", mediaDir)

	if send == nil {
		send = func(context.Context, *types.MessageInfo, []byte) error { return nil }
	}
	c := &Client{
		store:       storage.NewMessageStore(db),
		mediaStore:  storage.NewMediaStore(db),
		log:         waLog.Noop,
		mediaConfig: MediaConfig{StoragePath: mediaDir},
		retry: newMediaRetryState(MediaRetryConfig{
			Enabled:     true,
			Timeout:     2 * time.Second,
			MinInterval: 0,
		}, send),
	}
	return c, db
}

func seedRetryMedia(t *testing.T, db *sql.DB, msgID, chat string, fromMe bool, directPath string) []byte {
	return seedRetryMediaFull(t, db, msgID, chat, chat, fromMe, directPath)
}

func seedRetryMediaFull(t *testing.T, db *sql.DB, msgID, chat, sender string, fromMe bool, directPath string) []byte {
	t.Helper()
	isGroup := strings.HasSuffix(chat, "@g.us")
	if _, err := db.Exec(`INSERT OR IGNORE INTO chats (jid, last_message_time, is_group) VALUES (?, ?, ?)`, chat, 1700000000, isGroup); err != nil {
		t.Fatalf("seed chat: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO messages (id, chat_jid, sender_jid, text, timestamp, is_from_me, message_type) VALUES (?, ?, ?, '', ?, ?, 'ptt')`,
		msgID, chat, sender, 1700000000, fromMe); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	if err := storage.NewMediaStore(db).SaveMediaMetadata(storage.MediaMetadata{
		MessageID:      msgID,
		FileName:       "voice_note.ogg",
		FileSize:       100,
		MimeType:       "audio/ogg",
		MediaKey:       key,
		DirectPath:     directPath,
		DownloadStatus: "failed",
		DownloadError:  "CDN returned 403",
	}); err != nil {
		t.Fatalf("seed media: %v", err)
	}
	return key
}

// fakeRetryEvent builds a MediaRetry event exactly as the phone would send it:
// a MediaRetryNotification proto, AES-GCM encrypted with the HKDF-derived
// retry key and the message ID as AAD. It is decrypted by whatsmeow's real
// DecryptMediaRetryNotification, so this exercises the true wire format.
func fakeRetryEvent(t *testing.T, mediaKey []byte, msgID string, result waMmsRetry.MediaRetryNotification_ResultType, directPath string) *events.MediaRetry {
	t.Helper()
	notif := &waMmsRetry.MediaRetryNotification{
		StanzaID: proto.String(msgID),
		Result:   result.Enum(),
	}
	if directPath != "" {
		notif.DirectPath = proto.String(directPath)
	}
	plaintext, err := proto.Marshal(notif)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	retryKey := hkdfutil.SHA256(mediaKey, nil, []byte("WhatsApp Media Retry Notification"), 32)
	iv := make([]byte, 12)
	_, _ = rand.Read(iv)
	ct, err := gcmutil.Encrypt(retryKey, iv, plaintext, []byte(msgID))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return &events.MediaRetry{MessageID: types.MessageID(msgID), Ciphertext: ct, IV: iv}
}

// encryptTestMedia is the inverse of decryptMedia: AES-256-CBC + PKCS7 with
// the HKDF-derived keys and a 10-byte truncated HMAC-SHA256 trailer.
func encryptTestMedia(t *testing.T, mediaKey []byte, info string, plaintext []byte) []byte {
	t.Helper()
	derived := hkdfExpand(mediaKey, []byte(info), 112)
	iv, cipherKey, macKey := derived[:16], derived[16:48], derived[48:80]
	pad := aes.BlockSize - len(plaintext)%aes.BlockSize
	padded := append(append([]byte{}, plaintext...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, err := aes.NewCipher(cipherKey)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
	mac := hmac.New(sha256.New, macKey)
	mac.Write(iv)
	mac.Write(ct)
	return append(ct, mac.Sum(nil)[:10]...)
}
