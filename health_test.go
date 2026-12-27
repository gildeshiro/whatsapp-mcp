package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeStatus struct{ loggedIn, connected bool }

func (f fakeStatus) IsLoggedIn() bool  { return f.loggedIn }
func (f fakeStatus) IsConnected() bool { return f.connected }

func TestHealthRequiresLiveConnection(t *testing.T) {
	cases := []struct {
		name   string
		status fakeStatus
		want   int
	}{
		{"connected", fakeStatus{true, true}, http.StatusOK},
		{"session stored but offline", fakeStatus{true, false}, http.StatusServiceUnavailable},
		{"waiting for the QR scan", fakeStatus{false, true}, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			healthHandler(tc.status)(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}
