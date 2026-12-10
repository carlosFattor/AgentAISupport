package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

const dynatraceToken = "dt0s16.SERVERTEST.PLATFORMTOKENSECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRET"

// fakeDynatrace answers the Grail query API well enough for health checks. It
// is a stand-in for a tenant: status is what every query call returns, and the
// counters say how often it was reached.
type fakeDynatrace struct {
	ts     *httptest.Server
	status atomic.Int32 // HTTP status for execute; 200 by default
	calls  atomic.Int32
	auth   atomic.Value // Authorization header of the last call
	// beforeAnswer, when set, runs after a query call arrives and before it is
	// answered, to hold a call in flight.
	beforeAnswer atomic.Pointer[func()]
}

func (f *fakeDynatrace) arrived(r *http.Request) {
	f.calls.Add(1)
	f.auth.Store(r.Header.Get("Authorization"))
	if hook := f.beforeAnswer.Load(); hook != nil {
		(*hook)()
	}
}

func newFakeDynatrace(t *testing.T) *fakeDynatrace {
	t.Helper()
	f := &fakeDynatrace{}
	f.status.Store(http.StatusOK)
	mux := http.NewServeMux()
	const api = "/platform/storage/query/v1/query"
	mux.HandleFunc("POST "+api+":verify", func(w http.ResponseWriter, r *http.Request) {
		f.arrived(r)
		if st := int(f.status.Load()); st != http.StatusOK {
			writeDynatraceError(w, st)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"valid": true})
	})
	mux.HandleFunc("POST "+api+":execute", func(w http.ResponseWriter, r *http.Request) {
		f.arrived(r)
		if st := int(f.status.Load()); st != http.StatusOK {
			writeDynatraceError(w, st)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state":  "SUCCEEDED",
			"result": map[string]any{"records": []map[string]any{{"ok": true}}},
		})
	})
	f.ts = httptest.NewServer(mux)
	t.Cleanup(f.ts.Close)
	return f
}

func writeDynatraceError(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "message": http.StatusText(status)}})
}
