package mcp

import (
	"testing"
	"time"
)

func TestParseTimestamp(t *testing.T) {
	loc := time.FixedZone("BRT", -3*3600)
	m := &MCPServer{timezone: loc}
	cases := map[string]time.Time{
		// absolute: the offset in the string wins over the server's timezone
		"2026-12-20T15:04:05Z":          time.Date(2026, 12, 20, 15, 4, 5, 0, time.UTC),
		"2026-12-20T15:04:05.123Z":      time.Date(2026, 12, 20, 15, 4, 5, 123e6, time.UTC),
		"2026-12-20T15:04:05-03:00":     time.Date(2026, 12, 20, 18, 4, 5, 0, time.UTC),
		"2026-12-20T15:04:05.123+05:30": time.Date(2026, 12, 20, 9, 34, 5, 123e6, time.UTC),
		"2026-12-20T15:04:05-0300":      time.Date(2026, 12, 20, 18, 4, 5, 0, time.UTC),
		"2026-12-20 15:04:05-03:00":     time.Date(2026, 12, 20, 18, 4, 5, 0, time.UTC),
		"2026-12-20 15:04:05Z":          time.Date(2026, 12, 20, 15, 4, 5, 0, time.UTC),
		"2026-12-20T15:04Z":             time.Date(2026, 12, 20, 15, 4, 0, 0, time.UTC),
		"2026-12-20T15:04-03:00":        time.Date(2026, 12, 20, 18, 4, 0, 0, time.UTC),
		// local: no offset means the server's timezone
		"2026-12-20T15:04:05":     time.Date(2026, 12, 20, 15, 4, 5, 0, loc),
		"2026-12-20T15:04:05.123": time.Date(2026, 12, 20, 15, 4, 5, 123e6, loc),
		"2026-12-20 15:04:05":     time.Date(2026, 12, 20, 15, 4, 5, 0, loc),
		"2026-12-20T15:04":        time.Date(2026, 12, 20, 15, 4, 0, 0, loc),
		"2026-12-20 15:04":        time.Date(2026, 12, 20, 15, 4, 0, 0, loc),
		"2026-12-20":              time.Date(2026, 12, 20, 0, 0, 0, 0, loc),
	}
	for in, want := range cases {
		got, err := m.parseTimestamp(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
		} else if !got.Equal(want) {
			t.Errorf("%s = %s, want %s", in, got.UTC(), want.UTC())
		}
	}
	for _, in := range []string{"", "yesterday", "2026-13-01", "20/12/2026", "2026-12-20T15:04:05 -03:00 x"} {
		if got, err := m.parseTimestamp(in); err == nil {
			t.Errorf("%q parsed as %s, want an error", in, got)
		}
	}
}
