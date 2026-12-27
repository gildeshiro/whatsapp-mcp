package whatsapp

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/store"
	waLog "go.mau.fi/whatsmeow/util/log"
)

var (
	oldVersion = store.WAVersionContainer{2, 3000, 100}
	newVersion = store.WAVersionContainer{2, 3000, 200}
)

// fakeWeb stands for WhatsApp: each fetch and each reconnect takes the next
// scripted result, and the last one repeats.
type fakeWeb struct {
	mu         sync.Mutex
	fetched    int
	versions   []store.WAVersionContainer // a zero version is a fetch error
	connected  []store.WAVersionContainer
	connectErr []error
	onConnect  func()
}

func (w *fakeWeb) fetch(context.Context) (*store.WAVersionContainer, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	v := w.versions[min(w.fetched, len(w.versions)-1)]
	w.fetched++
	if v.IsZero() {
		return nil, errors.New("web.whatsapp.com unreachable")
	}
	return &v, nil
}

func (w *fakeWeb) reconnect(v store.WAVersionContainer) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.connected = append(w.connected, v)
	if n := len(w.connected); n <= len(w.connectErr) {
		return w.connectErr[n-1]
	}
	if w.onConnect != nil {
		w.onConnect()
	}
	return nil
}

func (w *fakeWeb) counts() (fetched int, connected []store.WAVersionContainer) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fetched, append([]store.WAVersionContainer(nil), w.connected...)
}

func newTestRefresher(w *fakeWeb, delays ...time.Duration) *versionRefresher {
	return &versionRefresher{fetch: w.fetch, reconnect: w.reconnect, delays: delays, log: waLog.Noop}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func TestOutdatedClientReconnectsWithLatestVersion(t *testing.T) {
	w := &fakeWeb{versions: []store.WAVersionContainer{newVersion}}
	newTestRefresher(w, 0, time.Hour).onOutdated(t.Context(), oldVersion)
	eventually(t, "a reconnect", func() bool { _, c := w.counts(); return len(c) == 1 && c[0] == newVersion })
}

func TestOutdatedRefreshRetriesFetchAndConnectFailures(t *testing.T) {
	w := &fakeWeb{
		versions:   []store.WAVersionContainer{{}, newVersion},
		connectErr: []error{errors.New("no network")},
	}
	newTestRefresher(w, 0, time.Millisecond).onOutdated(t.Context(), oldVersion)
	// fetch fails, then connect fails, then the same version connects
	eventually(t, "a second reconnect", func() bool { f, c := w.counts(); return f == 3 && len(c) == 2 && c[1] == newVersion })
}

func TestOutdatedRefreshDoesNotReconnectWithTheRejectedVersion(t *testing.T) {
	w := &fakeWeb{versions: []store.WAVersionContainer{oldVersion}}
	newTestRefresher(w, 0, time.Millisecond).onOutdated(t.Context(), oldVersion)
	eventually(t, "several fetches", func() bool { f, _ := w.counts(); return f >= 3 })
	if _, c := w.counts(); len(c) != 0 {
		t.Errorf("reconnected with %v, the version WhatsApp had just rejected", c)
	}
}

// If the new version is rejected as well, the next try waits longer instead of
// hammering the server; a successful connection starts over.
func TestOutdatedRefreshBacksOffUntilConnected(t *testing.T) {
	w := &fakeWeb{versions: []store.WAVersionContainer{newVersion}}
	r := newTestRefresher(w, 0, time.Hour)
	r.onOutdated(t.Context(), oldVersion)
	eventually(t, "first try", func() bool { _, c := w.counts(); return len(c) == 1 })

	r.onOutdated(t.Context(), newVersion)
	r.onOutdated(t.Context(), newVersion) // one pending try at most
	time.Sleep(30 * time.Millisecond)
	if f, _ := w.counts(); f != 1 {
		t.Errorf("fetched %d times, want the second try to wait", f)
	}

	r2 := newTestRefresher(w, 0, time.Hour)
	r2.onOutdated(t.Context(), oldVersion)
	eventually(t, "try before connecting", func() bool { _, c := w.counts(); return len(c) == 2 })
	r2.onConnected()
	r2.onOutdated(t.Context(), oldVersion)
	eventually(t, "an immediate try after a good connection", func() bool { _, c := w.counts(); return len(c) == 3 })
}

func TestOutdatedRejectionDuringReconnectIsNotLost(t *testing.T) {
	w := &fakeWeb{versions: []store.WAVersionContainer{newVersion, {2, 3000, 300}}}
	r := newTestRefresher(w, 0, 0)
	once := sync.Once{}
	w.onConnect = func() { once.Do(func() { r.onOutdated(t.Context(), newVersion) }) }
	r.onOutdated(t.Context(), oldVersion)
	eventually(t, "a reconnect with the third version", func() bool { _, c := w.counts(); return len(c) == 2 && c[1][2] == 300 })
}

func TestOutdatedRefreshStopsOnShutdown(t *testing.T) {
	w := &fakeWeb{versions: []store.WAVersionContainer{newVersion}}
	ctx, cancel := context.WithCancel(context.Background())
	r := newTestRefresher(w, 20*time.Millisecond)
	r.onOutdated(ctx, oldVersion)
	cancel()
	time.Sleep(50 * time.Millisecond)
	if f, c := w.counts(); f != 0 || len(c) != 0 {
		t.Errorf("fetched %d times and reconnected %d times after shutdown", f, len(c))
	}
}
