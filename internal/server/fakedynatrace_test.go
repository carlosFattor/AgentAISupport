package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const dynatraceToken = "dt0s16.SERVERTEST.PLATFORMTOKENSECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRET"

// dtRequest is a query as the fake tenant received it.
type dtRequest struct {
	Query string
	Start string
	End   string
}

// dtAnswer scripts how the fake tenant answers the queries it matches. The
// last registered matching answer wins; queries nobody scripted get an empty
// successful result.
type dtAnswer struct {
	match    func(dtRequest) bool
	records  []map[string]any
	grail    map[string]any // result metadata: sampled, notifications, scanned volume
	status   int            // HTTP status; 0 means the fake's default status
	delay    time.Duration
	holdOpen bool // never answer: the call is cancelled or times out
}

// whenQuery matches queries that contain every given fragment.
func whenQuery(fragments ...string) func(dtRequest) bool {
	return func(r dtRequest) bool {
		for _, f := range fragments {
			if !strings.Contains(r.Query, f) {
				return false
			}
		}
		return true
	}
}

// fakeDynatrace answers the Grail query API the way a tenant would: status is
// what every unscripted query call returns, answers scripts individual
// queries, and the counters and records say how it was reached.
type fakeDynatrace struct {
	ts     *httptest.Server
	status atomic.Int32 // HTTP status for execute and verify; 200 by default
	calls  atomic.Int32
	auth   atomic.Value // Authorization header of the last call
	// beforeAnswer, when set, runs after a query call arrives and before it is
	// answered, to hold a call in flight.
	beforeAnswer atomic.Pointer[func()]

	mu       sync.Mutex
	answers  []dtAnswer
	received []dtRequest
}

func (f *fakeDynatrace) arrived(r *http.Request) {
	f.calls.Add(1)
	f.auth.Store(r.Header.Get("Authorization"))
	if hook := f.beforeAnswer.Load(); hook != nil {
		(*hook)()
	}
}

// answer scripts the queries a matcher selects.
func (f *fakeDynatrace) answer(a dtAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, a)
}

// queries returns the DQL of every query received so far.
func (f *fakeDynatrace) queries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.received))
	for _, r := range f.received {
		out = append(out, r.Query)
	}
	return out
}

func (f *fakeDynatrace) lookup(req dtRequest) (dtAnswer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.received = append(f.received, req)
	for i := len(f.answers) - 1; i >= 0; i-- {
		if f.answers[i].match(req) {
			return f.answers[i], true
		}
	}
	return dtAnswer{}, false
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
		var body struct {
			Query string `json:"query"`
			Start string `json:"defaultTimeframeStart"`
			End   string `json:"defaultTimeframeEnd"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a, scripted := f.lookup(dtRequest{Query: body.Query, Start: body.Start, End: body.End})
		if a.holdOpen {
			<-r.Context().Done()
			return
		}
		if a.delay > 0 {
			select {
			case <-time.After(a.delay):
			case <-r.Context().Done():
				return
			}
		}
		status := int(f.status.Load())
		if scripted && a.status != 0 {
			status = a.status
		}
		if status != http.StatusOK {
			writeDynatraceError(w, status)
			return
		}
		records := a.records
		if records == nil {
			records = []map[string]any{}
		}
		result := map[string]any{"records": records}
		if a.grail != nil {
			result["metadata"] = map[string]any{"grail": a.grail}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"state": "SUCCEEDED", "result": result})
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
