package rpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPNotifyEmptyResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		status int
		wantErr bool
	}{
		{"no content", http.StatusNoContent, false},
		{"empty OK", http.StatusOK, false},
		{"server error", http.StatusInternalServerError, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var msg jsonrpcMessage
				if err := json.NewDecoder(r.Body).Decode(&msg); err != nil || !msg.isNotification() {
					t.Errorf("expected notification, got %v (decode: %v)", msg, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			c, err := DialHTTP(srv.URL)
			if err != nil { t.Fatal(err) }
			defer c.Close()
			if err := c.Notify(context.Background(), "test_notify"); (err != nil) != tc.wantErr {
				t.Fatalf("Notify error = %v, want error: %v", err, tc.wantErr)
			}
		})
	}
}
