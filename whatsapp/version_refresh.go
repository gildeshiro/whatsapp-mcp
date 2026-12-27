package whatsapp

import (
	"context"
	"net/http"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// versionRefresher recovers from a "client outdated" (405) rejection, which
// whatsmeow does not retry. WhatsApp stops accepting the web version compiled
// into whatsmeow after a few weeks; the current one is published by
// web.whatsapp.com, so the server can reconnect with it without a rebuild.
type versionRefresher struct {
	fetch     func(ctx context.Context) (*store.WAVersionContainer, error)
	reconnect func(version store.WAVersionContainer) error
	// delays before each try since the last good connection; the last repeats
	delays []time.Duration
	log    waLog.Logger

	mu      sync.Mutex
	pending bool // a try is scheduled or fetching
	tries   int
}

func newVersionRefresher(wa *whatsmeow.Client, log waLog.Logger) *versionRefresher {
	httpClient := &http.Client{Timeout: 30 * time.Second}
	return &versionRefresher{
		fetch: func(ctx context.Context) (*store.WAVersionContainer, error) {
			return whatsmeow.GetLatestVersion(ctx, httpClient)
		},
		reconnect: func(version store.WAVersionContainer) error {
			wa.Disconnect() // the rejected socket may still be closing
			store.SetWAVersion(version)
			return wa.Connect()
		},
		delays: []time.Duration{0, time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour},
		log:    log,
	}
}

// onOutdated schedules a reconnect with a version newer than the rejected one.
// It returns at once and does nothing if a try is already pending.
func (r *versionRefresher) onOutdated(ctx context.Context, rejected store.WAVersionContainer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending {
		return
	}
	r.pending = true
	go r.run(ctx, rejected)
}

// onConnected makes the next rejection start over from the shortest delay.
func (r *versionRefresher) onConnected() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tries = 0
}

func (r *versionRefresher) nextDelay() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	delay := r.delays[min(r.tries, len(r.delays)-1)]
	r.tries++
	return delay
}

func (r *versionRefresher) run(ctx context.Context, rejected store.WAVersionContainer) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.nextDelay()):
		}
		if ctx.Err() != nil {
			return
		}

		latest, err := r.fetch(ctx)
		if err != nil {
			r.log.Errorf("Client outdated: could not fetch the latest WhatsApp Web version: %v", err)
			continue
		}
		if !rejected.LessThan(*latest) {
			r.log.Errorf("Client outdated: WhatsApp rejects %s and web.whatsapp.com has nothing newer (%s); whatsmeow may need an update", rejected, latest)
			continue
		}

		// The new version may be rejected while reconnect is still returning, so
		// stop being pending first or that event would be ignored.
		r.mu.Lock()
		r.pending = false
		r.mu.Unlock()
		r.log.Warnf("Client outdated: reconnecting with WhatsApp Web version %s instead of %s", latest, rejected)
		if err := r.reconnect(*latest); err != nil {
			r.log.Errorf("Client outdated: reconnect failed: %v", err)
			r.onOutdated(ctx, rejected)
		}
		return
	}
}
